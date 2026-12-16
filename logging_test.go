package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/getsentry/sentry-go"
	"github.com/nsqio/go-nsq"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

type mockLogFile struct {
	out *os.File
	in  *os.File
}

func newMockLogFile(t *testing.T) mockLogFile {
	r, w, err := os.Pipe()
	assert.NoError(t, err)

	return mockLogFile{r, w}
}

func (f mockLogFile) getLogFileContent(t *testing.T) string {
	err := f.in.Close()
	assert.NoError(t, err)
	out, err := io.ReadAll(f.out)
	assert.NoError(t, err)

	return string(out)
}

func TestMain(m *testing.M) {
	Init(LoggingConfig{})
	os.Exit(m.Run())
}

func TestParseLogLevel(t *testing.T) {
	tests := []struct {
		in    string
		level logrus.Level
		ok    bool
	}{
		{"", logrus.InfoLevel, true},
		{"ERROR", logrus.ErrorLevel, true},
		{"WARNING", logrus.WarnLevel, true},
		{"warn", logrus.WarnLevel, true},
		{"Info", logrus.InfoLevel, true},
		{"debug", logrus.DebugLevel, true},
		{"verbose", logrus.InfoLevel, false},
	}
	for _, test := range tests {
		level, ok := parseLogLevel(test.in)
		assert.Equal(t, test.level, level, "level for %q", test.in)
		assert.Equal(t, test.ok, ok, "ok for %q", test.in)
	}
}

func TestConfigureWarnsOnUnknownLogLevel(t *testing.T) {
	line := logLine(t, func(l *Logger) {
		l.configure(LoggingConfig{LogLevel: "verbose"}, false)
	})
	assert.Equal(t, "warning", line["level"])
	assert.Equal(t, "verbose", line["log_level"])
}

func TestNew(t *testing.T) {
	logFile := newMockLogFile(t)

	Log.Out = logFile.in
	Log.Level = logrus.InfoLevel

	Log.Debug("test debug")
	Log.Info("test info")
	Log.Warning("test warning")
	Log.Error("test error")

	_log := logFile.getLogFileContent(t)

	if strings.Contains(_log, "test debug") {
		t.Error("log should not contain debug since the level is ignored")
	}
	if !strings.Contains(_log, "test info") {
		t.Error("failed to log info")
	}
	if !strings.Contains(_log, "test warning") {
		t.Error("failed to log warning")
	}
	if !strings.Contains(_log, "test error") {
		t.Error("failed to log error")
	}
}

func TestConcurrentUseOfEntry(t *testing.T) {
	logFile := newMockLogFile(t)
	Log.Logger.Out = logFile.in
	Log.Logger.Level = logrus.DebugLevel
	entry := Log.NewEntry()
	userEntry := entry.WithUser(10)

	wg := sync.WaitGroup{}
	wg.Add(5)
	go func() { defer wg.Done(); userEntry.WithChannel("asdf").Info("test1") }()
	go func() { defer wg.Done(); entry.WithChannel("asdgegege").Info("test2") }()
	go func() { defer wg.Done(); entry.WithChannel("asdgegege").Debug("test3") }()
	go func() { defer wg.Done(); entry.WithChannel("asdgegege").Error("test4") }()
	go func() { defer wg.Done(); Log.Info("test5") }()
	wg.Wait()

	logFileContent := logFile.getLogFileContent(t)

	assert.Contains(t, logFileContent, "test1")
	assert.Contains(t, logFileContent, "test2")
	assert.Contains(t, logFileContent, "test3")
	assert.Contains(t, logFileContent, "test4")
	assert.Contains(t, logFileContent, "test5")
}

func TestWithStringFieldIgnoreEmpty(t *testing.T) {
	Log.Logger.Level = logrus.DebugLevel

	t.Run("no field if string empty", func(t *testing.T) {
		logFile := newMockLogFile(t)
		Log.Logger.Out = logFile.in

		Log.NewEntry().WithStringFieldIgnoreEmpty("nsq", "").Info("crap")
		logFileContent := logFile.getLogFileContent(t)
		assert.NotContains(t, logFileContent, "nsq", "nsq should not be in the log since value is empty")
	})
	t.Run("field present if string is non empty", func(t *testing.T) {
		logFile := newMockLogFile(t)
		Log.Logger.Out = logFile.in

		Log.NewEntry().WithStringFieldIgnoreEmpty("nsq", "asdf").Info("crap")
		logFileContent := logFile.getLogFileContent(t)
		assert.Contains(t, logFileContent, "nsq", "nsq should be in the log since value is non empty")
	})
}

func TestSentryHookBuildEvent(t *testing.T) {
	hook := &sentryHook{}

	t.Run("plain error gets a fallback stacktrace", func(t *testing.T) {
		event := hook.buildEvent(&logrus.Entry{
			Level:   logrus.ErrorLevel,
			Message: "context",
			Data:    logrus.Fields{logrus.ErrorKey: fmt.Errorf("plain")},
		})
		assert.NotEmpty(t, event.Exception)
		outer := event.Exception[len(event.Exception)-1]
		assert.NotNil(t, outer.Stacktrace)
		assert.NotEmpty(t, outer.Stacktrace.Frames)
	})

	t.Run("entry without error key still gets a stacktrace", func(t *testing.T) {
		event := hook.buildEvent(&logrus.Entry{
			Level:   logrus.ErrorLevel,
			Message: "no error attached",
			Data:    logrus.Fields{},
		})
		assert.NotEmpty(t, event.Exception)
		outer := event.Exception[len(event.Exception)-1]
		assert.NotNil(t, outer.Stacktrace)
		assert.NotEmpty(t, outer.Stacktrace.Frames)
	})

	t.Run("ErrorWithStacktrace's captured frames win over fallback", func(t *testing.T) {
		wrapped := ErrorWithStacktrace(fmt.Errorf("inner"))
		var errSt *errorWithStacktrace
		assert.True(t, errors.As(wrapped, &errSt))

		event := hook.buildEvent(&logrus.Entry{
			Level:   logrus.ErrorLevel,
			Message: "ctx",
			Data:    logrus.Fields{logrus.ErrorKey: wrapped},
		})
		outer := event.Exception[len(event.Exception)-1]
		assert.Same(t, errSt.stacktrace, outer.Stacktrace)
	})

	t.Run("outermost exception type uses errorClass for grouping", func(t *testing.T) {
		base := &customError{msg: "boom"}
		event := hook.buildEvent(&logrus.Entry{
			Level:   logrus.ErrorLevel,
			Message: "ctx",
			Data:    logrus.Fields{logrus.ErrorKey: base},
		})
		outer := event.Exception[len(event.Exception)-1]
		assert.Equal(t, "*logging.customError", outer.Type)
	})

	t.Run("wrapped chain produces multiple exceptions", func(t *testing.T) {
		base := &customError{msg: "boom"}
		wrapped := fmt.Errorf("middle: %w", base)
		event := hook.buildEvent(&logrus.Entry{
			Level:   logrus.ErrorLevel,
			Message: "outer",
			Data:    logrus.Fields{logrus.ErrorKey: wrapped},
		})
		// hook's fmt.Errorf wrapping + middle wrap + base
		assert.Len(t, event.Exception, 3)
		assert.Equal(t, "*logging.customError", event.Exception[len(event.Exception)-1].Type)
	})

	t.Run("fatal level maps to sentry fatal", func(t *testing.T) {
		event := hook.buildEvent(&logrus.Entry{
			Level:   logrus.FatalLevel,
			Message: "dead",
			Data:    logrus.Fields{logrus.ErrorKey: fmt.Errorf("err")},
		})
		assert.Equal(t, sentry.LevelFatal, event.Level)
	})

	t.Run("non-error fields land in extra context", func(t *testing.T) {
		event := hook.buildEvent(&logrus.Entry{
			Level:   logrus.ErrorLevel,
			Message: "msg",
			Data: logrus.Fields{
				logrus.ErrorKey: fmt.Errorf("err"),
				"user_id":       42,
			},
		})
		extra, ok := event.Contexts["extra"]
		assert.True(t, ok)
		assert.Equal(t, 42, extra["user_id"])
		_, hasErr := extra[logrus.ErrorKey]
		assert.False(t, hasErr)
	})
}

func TestSentryHookLevels(t *testing.T) {
	hook := &sentryHook{}
	levels := hook.Levels()
	assert.Contains(t, levels, logrus.ErrorLevel)
	assert.Contains(t, levels, logrus.FatalLevel)
	assert.Contains(t, levels, logrus.PanicLevel)
	assert.NotContains(t, levels, logrus.WarnLevel)
	assert.NotContains(t, levels, logrus.InfoLevel)
	assert.NotContains(t, levels, logrus.DebugLevel)
}

func TestShouldNotify(t *testing.T) {
	t.Run("returns true when release stages is empty", func(t *testing.T) {
		assert.True(t, shouldNotify([]string{}, "production"))
	})

	t.Run("returns true when environment matches", func(t *testing.T) {
		assert.True(t, shouldNotify([]string{"production", "staging"}, "production"))
	})

	t.Run("returns false when environment does not match", func(t *testing.T) {
		assert.False(t, shouldNotify([]string{"production", "staging"}, "development"))
	})

	t.Run("returns true when nil release stages", func(t *testing.T) {
		assert.True(t, shouldNotify(nil, "production"))
	})
}

func TestNewWithSentry(t *testing.T) {
	logger := newLogger()
	logger.configure(LoggingConfig{LogLevel: "INFO"}, true)
	assert.NotNil(t, logger)

	hasSentryHook := false
	for _, hooks := range logger.Hooks {
		for _, hook := range hooks {
			if _, ok := hook.(*sentryHook); ok {
				hasSentryHook = true
			}
		}
	}
	assert.True(t, hasSentryHook, "logger should have sentry hook")
}

func TestNewWithoutSentry(t *testing.T) {
	logger := newLogger()
	logger.configure(LoggingConfig{LogLevel: "INFO"}, false)
	assert.NotNil(t, logger)

	hasSentryHook := false
	for _, hooks := range logger.Hooks {
		for _, hook := range hooks {
			if _, ok := hook.(*sentryHook); ok {
				hasSentryHook = true
			}
		}
	}
	assert.False(t, hasSentryHook, "logger should not have sentry hook")
}

func TestErrorWithStacktrace(t *testing.T) {
	t.Run("wraps error and preserves message", func(t *testing.T) {
		original := fmt.Errorf("something broke")
		wrapped := ErrorWithStacktrace(original)

		assert.Equal(t, "something broke", wrapped.Error())
		assert.True(t, errors.Is(wrapped, original))
	})

	t.Run("captures a sentry stacktrace", func(t *testing.T) {
		original := fmt.Errorf("boom")
		wrapped := ErrorWithStacktrace(original)

		var errSt *errorWithStacktrace
		assert.True(t, errors.As(wrapped, &errSt))
		assert.NotNil(t, errSt.stacktrace)
		assert.NotEmpty(t, errSt.stacktrace.Frames)
	})

}

func TestErrorf(t *testing.T) {
	t.Run("formats and wraps error", func(t *testing.T) {
		inner := fmt.Errorf("db miss")
		err := Errorf("user %d not found: %w", 42, inner)
		assert.Equal(t, "user 42 not found: db miss", err.Error())
		assert.True(t, errors.Is(err, inner))
	})

	t.Run("captures a sentry stacktrace", func(t *testing.T) {
		err := Errorf("boom")
		var errSt *errorWithStacktrace
		assert.True(t, errors.As(err, &errSt))
		assert.NotNil(t, errSt.stacktrace)
		assert.NotEmpty(t, errSt.stacktrace.Frames)
	})

	t.Run("top stacktrace frame is the caller, not Errorf", func(t *testing.T) {
		err := Errorf("boom")
		var errSt *errorWithStacktrace
		assert.True(t, errors.As(err, &errSt))
		top := errSt.stacktrace.Frames[len(errSt.stacktrace.Frames)-1]
		assert.NotEqual(t, "Errorf", top.Function)
	})
}

func TestErrorWithStacktracePreservesUnwrap(t *testing.T) {
	inner := fmt.Errorf("inner")
	outer := fmt.Errorf("outer: %w", inner)
	wrapped := ErrorWithStacktrace(outer)

	assert.True(t, errors.Is(wrapped, inner))
}

type customError struct{ msg string }

func (e *customError) Error() string { return e.msg }

func TestErrorClassUnwrapsWrappers(t *testing.T) {
	t.Run("returns underlying type for fmt-wrapped error", func(t *testing.T) {
		base := &customError{msg: "boom"}
		wrapped := fmt.Errorf("context: %w", base)
		assert.Equal(t, "*logging.customError", errorClass(wrapped))
	})

	t.Run("returns underlying type for errorWithStacktrace", func(t *testing.T) {
		base := &customError{msg: "boom"}
		wrapped := ErrorWithStacktrace(base)
		assert.Equal(t, "*logging.customError", errorClass(wrapped))
	})

	t.Run("returns underlying type for nested wrappers", func(t *testing.T) {
		base := &customError{msg: "boom"}
		wrapped := fmt.Errorf("outer: %w", ErrorWithStacktrace(fmt.Errorf("inner: %w", base)))
		assert.Equal(t, "*logging.customError", errorClass(wrapped))
	})

	t.Run("returns wrapper type when chain terminates without unwrapping", func(t *testing.T) {
		bare := fmt.Errorf("just a string")
		assert.Equal(t, "*errors.errorString", errorClass(bare))
	})
}

func TestNSQLogger(t *testing.T) {
	Log.Level = logrus.DebugLevel
	_, level := Log.NSQLogger()
	assert.EqualValues(t, level, nsq.LogLevelDebug)

	Log.Level = logrus.InfoLevel
	_, level = Log.NSQLogger()
	assert.EqualValues(t, level, nsq.LogLevelInfo)

	Log.Level = logrus.WarnLevel
	_, level = Log.NSQLogger()
	assert.EqualValues(t, level, nsq.LogLevelWarning)

	Log.Level = logrus.ErrorLevel
	_, level = Log.NSQLogger()
	assert.EqualValues(t, level, nsq.LogLevelError)

	Log.Level = logrus.FatalLevel
	_, level = Log.NSQLogger()
	assert.EqualValues(t, level, nsq.LogLevelError)

	Log.Level = logrus.PanicLevel
	_, level = Log.NSQLogger()
	assert.EqualValues(t, level, nsq.LogLevelError)
}

func logLine(t *testing.T, log func(*Logger)) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	logger := newLogger()
	logger.configure(LoggingConfig{LogLevel: "DEBUG"}, false)
	logger.Out = &buf
	log(logger)

	dec := json.NewDecoder(&buf)
	dec.UseNumber() // float64 would round 64-bit trace IDs
	var line map[string]any
	if err := dec.Decode(&line); err != nil {
		t.Fatalf("decoding log line %q: %s", buf.String(), err)
	}
	return line
}

func keys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

func TestJSONOutput(t *testing.T) {
	line := logLine(t, func(l *Logger) {
		l.WithError(errors.New("boom")).WithField("custom", "value").Error("failed")
	})

	assert.ElementsMatch(t, []string{"time", "level", "message", "error.message", "custom"}, keys(line))
	assert.Equal(t, "error", line["level"])
	assert.Equal(t, "failed", line["message"])
	assert.Equal(t, "boom", line["error.message"])
	assert.Equal(t, "value", line["custom"])
	_, err := time.Parse(time.RFC3339Nano, line["time"].(string))
	assert.NoError(t, err)
}

func TestEntryWithError(t *testing.T) {
	line := logLine(t, func(l *Logger) {
		l.NewEntry().WithError(errors.New("boom")).Warn("failed")
	})
	assert.Equal(t, "boom", line["error.message"])
}

func TestWithDuration(t *testing.T) {
	line := logLine(t, func(l *Logger) {
		l.NewEntry().WithDuration(1500 * time.Millisecond).Info("done")
	})
	assert.Equal(t, json.Number("1500000000"), line["duration"])
}

func TestWithDDTrace(t *testing.T) {
	t.Run("adds trace and span IDs from the context's span", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		root, ctx := tracer.StartSpanFromContext(context.Background(), "root")
		defer root.Finish()
		// A root span's ID is its trace ID; a child's differs.
		child, ctx := tracer.StartSpanFromContext(ctx, "child")
		defer child.Finish()

		line := logLine(t, func(l *Logger) { l.WithDDTrace(ctx).Info("traced") })

		assert.Equal(t, json.Number(strconv.FormatUint(child.Context().TraceIDLower(), 10)), line["dd.trace_id"])
		assert.Equal(t, json.Number(strconv.FormatUint(child.Context().SpanID(), 10)), line["dd.span_id"])
	})

	t.Run("adds nothing without a span", func(t *testing.T) {
		line := logLine(t, func(l *Logger) { l.WithDDTrace(context.Background()).Info("untraced") })

		assert.NotContains(t, line, "dd.trace_id")
		assert.NotContains(t, line, "dd.span_id")
	})
}

type recordingTransport struct {
	mu      sync.Mutex
	events  []*sentry.Event
	flushes int
}

func (r *recordingTransport) Configure(sentry.ClientOptions) {}
func (r *recordingTransport) Flush(time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushes++
	return true
}
func (r *recordingTransport) FlushWithContext(context.Context) bool {
	return r.Flush(0)
}
func (r *recordingTransport) Close() {}
func (r *recordingTransport) SendEvent(e *sentry.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recordingTransport) sent() []*sentry.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.events
}

func captureSentryEvents(t *testing.T) *recordingTransport {
	t.Helper()
	transport := &recordingTransport{}
	client, err := sentry.NewClient(sentry.ClientOptions{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	hub := sentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(previous) })
	return transport
}

func TestSentryHookReportsToSentry(t *testing.T) {
	logger := newLogger()
	logger.configure(LoggingConfig{LogLevel: "DEBUG"}, true)
	logger.Out = io.Discard

	t.Run("errors become events with their fields", func(t *testing.T) {
		transport := captureSentryEvents(t)
		logger.WithError(&customError{msg: "boom"}).WithField("user_id", 42).Error("ctx")

		events := transport.sent()
		if assert.Len(t, events, 1) {
			assert.Equal(t, "ctx: boom", events[0].Message)
			assert.Equal(t, "*logging.customError", events[0].Exception[len(events[0].Exception)-1].Type)
			assert.Equal(t, 42, events[0].Contexts["extra"]["user_id"])
		}
	})

	t.Run("panics become events", func(t *testing.T) {
		transport := captureSentryEvents(t)
		assert.Panics(t, func() { logger.Panic("unrecoverable") })
		assert.Len(t, transport.sent(), 1)
	})

	t.Run("warnings are not reported", func(t *testing.T) {
		transport := captureSentryEvents(t)
		logger.Warn("careful")
		assert.Empty(t, transport.sent())
	})
}

func TestEntryCreatedBeforeInitGetsConfiguration(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger()
	logger.Out = &buf
	entry := logger.NewEntry()

	logger.configure(LoggingConfig{LogLevel: "DEBUG"}, true)
	transport := captureSentryEvents(t)
	entry.Debug("debug after configure")
	entry.Error("error after configure")

	assert.Contains(t, buf.String(), "debug after configure")
	assert.Len(t, transport.sent(), 1)
}

func TestInitReturnsSentryFlush(t *testing.T) {
	transport := captureSentryEvents(t)
	flush := Init(LoggingConfig{})
	flush()

	transport.mu.Lock()
	defer transport.mu.Unlock()
	assert.Equal(t, 1, transport.flushes)
}
