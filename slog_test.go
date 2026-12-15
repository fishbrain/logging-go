package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/getsentry/sentry-go"
	"github.com/nsqio/go-nsq"
	"github.com/stretchr/testify/assert"
)

func slogLine(t *testing.T, logLevel string, log func(*slog.Logger)) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	logger := newLogger()
	logger.configure(LoggingConfig{LogLevel: logLevel}, false)
	logger.Out = &buf
	log(slog.New(logger.slogHandler(false)))

	if buf.Len() == 0 {
		return nil
	}
	dec := json.NewDecoder(&buf)
	dec.UseNumber()
	var line map[string]any
	if err := dec.Decode(&line); err != nil {
		t.Fatalf("decoding log line %q: %s", buf.String(), err)
	}
	return line
}

// The time differs between two calls, so compare its format only.
func withoutTime(t *testing.T, line map[string]any) map[string]any {
	t.Helper()
	_, err := time.Parse(time.RFC3339Nano, fmt.Sprint(line["time"]))
	assert.NoError(t, err)
	delete(line, "time")
	return line
}

func TestSlogMatchesLogrus(t *testing.T) {
	cases := []struct {
		name   string
		logrus func(*Logger)
		slog   func(*slog.Logger)
	}{
		{
			"info with fields",
			func(l *Logger) { l.WithField("custom", "value").WithField("count", 3).Info("hello") },
			func(l *slog.Logger) { l.Info("hello", "custom", "value", "count", 3) },
		},
		{
			"debug",
			func(l *Logger) { l.Debug("details") },
			func(l *slog.Logger) { l.Debug("details") },
		},
		{
			"warning",
			func(l *Logger) { l.Warn("careful") },
			func(l *slog.Logger) { l.Warn("careful") },
		},
		{
			"error level",
			func(l *Logger) { l.Error("failed") },
			func(l *slog.Logger) { l.Error("failed") },
		},
		{
			"fields named like built-in keys",
			func(l *Logger) {
				l.WithField("level", "high").WithField("message", "m").WithField("time", "t").Info("x")
			},
			func(l *slog.Logger) { l.Info("x", "level", "high", "message", "m", "time", "t") },
		},
		{
			"error",
			func(l *Logger) { l.WithError(errors.New("boom")).Error("failed") },
			func(l *slog.Logger) { l.Error("failed", Err(errors.New("boom"))) },
		},
		{
			"field helpers",
			func(l *Logger) {
				l.NewEntry().WithUser(1<<63 + 1).WithDuration(1500 * time.Millisecond).WithHTTPMethod("GET").
					WithHTTPResponseCode(404).WithChannel("fcm").WithRelation("follow").
					WithNSQMessageID(nsq.MessageID{'a', 'b'}).Info("m")
			},
			func(l *slog.Logger) {
				l.Info("m", User(1<<63+1), Duration(1500*time.Millisecond), HTTPMethod("GET"),
					HTTPResponseCode(404), Channel("fcm"), Relation("follow"),
					NSQMessageID(nsq.MessageID{'a', 'b'}))
			},
		},
		{
			"relation left out when blank",
			func(l *Logger) { l.NewEntry().WithRelation(" ").Info("m") },
			func(l *slog.Logger) { l.Info("m", Relation(" ")) },
		},
		{
			"uint64 above float64 precision",
			func(l *Logger) { l.WithField("id", uint64(1<<63+1)).Info("big") },
			func(l *slog.Logger) { l.Info("big", "id", uint64(1<<63+1)) },
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := withoutTime(t, logLine(t, c.logrus))
			got := withoutTime(t, slogLine(t, "DEBUG", c.slog))
			assert.Equal(t, want, got)
		})
	}
}

func TestSlogFollowsLogrusLevel(t *testing.T) {
	assert.Nil(t, slogLine(t, "INFO", func(l *slog.Logger) { l.Debug("hidden") }))
	assert.NotNil(t, slogLine(t, "INFO", func(l *slog.Logger) { l.Info("shown") }))
	assert.Nil(t, slogLine(t, "ERROR", func(l *slog.Logger) { l.Warn("hidden") }))
}

func TestSlogLevelNames(t *testing.T) {
	for level, name := range map[slog.Level]string{
		slog.LevelDebug - 4: "trace",
		levelFatal:          "fatal",
		levelPanic:          "panic",
	} {
		line := slogLine(t, "TRACE", func(l *slog.Logger) { l.Log(context.Background(), level, "msg") })
		assert.Equal(t, name, line["level"])
	}
}

func TestInitSetsSlogDefault(t *testing.T) {
	assert.False(t, slog.Default().Enabled(context.Background(), slog.LevelDebug))
	assert.NotEqual(t, "*slog.defaultHandler", fmt.Sprintf("%T", slog.Default().Handler()))
}

func TestSlogTimeHasNanoseconds(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger()
	logger.Out = &buf
	at := time.Date(2026, 1, 5, 9, 30, 0, 123456789, time.UTC)

	err := logger.slogHandler(false).Handle(context.Background(), slog.NewRecord(at, slog.LevelInfo, "msg", 0))
	assert.NoError(t, err)
	assert.Contains(t, buf.String(), `"time":"2026-01-05T09:30:00.123456789Z"`)
}

func TestSlogLeavesGroupedAttrsAlone(t *testing.T) {
	line := slogLine(t, "INFO", func(l *slog.Logger) { l.WithGroup("req").Info("x", "message", "m") })
	assert.Equal(t, map[string]any{"message": "m"}, line["req"])
}

func sentryEvents(t *testing.T, log func()) []*sentry.Event {
	t.Helper()
	transport := captureSentryEvents(t)
	log()
	return transport.sent()
}

// The parts of an event that decide how Sentry groups and shows it.
func eventSummary(t *testing.T, e *sentry.Event) map[string]any {
	t.Helper()
	extra, err := json.Marshal(e.Contexts["extra"])
	assert.NoError(t, err)
	last := e.Exception[len(e.Exception)-1]
	return map[string]any{
		"message":    e.Message,
		"level":      e.Level,
		"exceptions": len(e.Exception),
		"type":       last.Type,
		"value":      last.Value,
		"extra":      string(extra),
	}
}

func TestSlogReportsToSentryLikeLogrus(t *testing.T) {
	logrusLogger := newLogger()
	logrusLogger.configure(LoggingConfig{}, true)
	logrusLogger.Out = io.Discard
	slogLogger := slog.New(logrusLogger.slogHandler(true))

	withStacktrace := Errorf("created here")
	cases := []struct {
		name   string
		logrus func(*Logger)
		slog   func(*slog.Logger)
	}{
		{
			"error with fields",
			func(l *Logger) { l.WithError(&customError{msg: "boom"}).WithField("user_id", 42).Error("ctx") },
			func(l *slog.Logger) { l.Error("ctx", Err(&customError{msg: "boom"}), "user_id", 42) },
		},
		{
			"message only",
			func(l *Logger) { l.Error("failed") },
			func(l *slog.Logger) { l.Error("failed") },
		},
		{
			"error with a stacktrace",
			func(l *Logger) { l.WithError(withStacktrace).Error("") },
			func(l *slog.Logger) { l.Error("", Err(withStacktrace)) },
		},
		{
			"attrs from With and groups",
			func(l *Logger) { l.WithField("a", 1).WithField("g.b", 2).WithField("g.c", 3).Error("m") },
			func(l *slog.Logger) { l.With("a", 1).WithGroup("g").With("b", 2).Error("m", "c", 3) },
		},
		{
			"inline groups, empty attrs and LogValuers",
			func(l *Logger) { l.WithField("g.b", 2).WithField("v", "resolved").Error("m") },
			func(l *slog.Logger) { l.Error("m", slog.Group("g", "b", 2), slog.Attr{}, "v", resolvesTo{"resolved"}) },
		},
		{
			"an error under another key is a field",
			func(l *Logger) { l.WithField("cause", errors.New("x")).Error("m") },
			func(l *slog.Logger) { l.Error("m", "cause", errors.New("x")) },
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := sentryEvents(t, func() { c.logrus(logrusLogger) })
			got := sentryEvents(t, func() { c.slog(slogLogger) })
			if assert.Len(t, got, 1) && assert.Len(t, want, 1) {
				assert.Equal(t, eventSummary(t, want[0]), eventSummary(t, got[0]))
			}
		})
	}

	t.Run("keeps the stacktrace from where the error was created", func(t *testing.T) {
		want := sentryEvents(t, func() { logrusLogger.WithError(withStacktrace).Error("") })
		got := sentryEvents(t, func() { slogLogger.Error("", Err(withStacktrace)) })
		last := func(e *sentry.Event) *sentry.Stacktrace { return e.Exception[len(e.Exception)-1].Stacktrace }
		assert.Equal(t, last(want[0]), last(got[0]))
	})

	t.Run("warnings are not reported", func(t *testing.T) {
		assert.Empty(t, sentryEvents(t, func() { slogLogger.Warn("careful") }))
	})
}

// A struct, so it marshals to {} if left unresolved.
type resolvesTo struct{ s string }

func (r resolvesTo) LogValue() slog.Value { return slog.StringValue(r.s) }

func TestSentryHandlerIgnoresEmptyGroup(t *testing.T) {
	var h slog.Handler = &sentryHandler{Handler: slog.DiscardHandler}
	assert.Same(t, h, h.WithGroup(""))
}

func TestSlogFatalAndPanicLevelsFlushSentry(t *testing.T) {
	logger := newLogger()
	logger.Out = io.Discard
	slogLogger := slog.New(logger.slogHandler(true))

	for level, want := range map[slog.Level]struct {
		sentryLevel sentry.Level
		flushes     int
	}{
		slog.LevelError: {sentry.LevelError, 0},
		levelFatal:      {sentry.LevelFatal, 1},
		levelPanic:      {sentry.LevelError, 1},
	} {
		transport := captureSentryEvents(t)
		slogLogger.Log(context.Background(), level, "m")
		if assert.Len(t, transport.sent(), 1) {
			assert.Equal(t, want.sentryLevel, transport.sent()[0].Level, level)
		}
		transport.mu.Lock()
		assert.Equal(t, want.flushes, transport.flushes, level)
		transport.mu.Unlock()
	}
}

func TestSlogWithoutSentryReportsNothing(t *testing.T) {
	assert.Empty(t, sentryEvents(t, func() {
		slogLine(t, "INFO", func(l *slog.Logger) { l.Error("m") })
	}))
}

func TestSlogAddsDatadogTraceFromContext(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	root := tracer.StartSpan("root")
	defer root.Finish()
	span := root.StartChild("child")
	defer span.Finish()
	ctx := tracer.ContextWithSpan(context.Background(), span)

	line := slogLine(t, "INFO", func(l *slog.Logger) { l.InfoContext(ctx, "traced") })
	assert.Equal(t, span.Context().TraceID(), line["dd.trace_id"])
	assert.Equal(t, strconv.FormatUint(span.Context().SpanID(), 10), line["dd.span_id"])

	// logrus writes the trace ID's lower 64 bits as a number, slog all 128 in hex.
	logrusLine := logLine(t, func(l *Logger) { l.WithDDTrace(ctx).Info("traced") })
	hexID := line["dd.trace_id"].(string)
	lower, err := strconv.ParseUint(hexID[len(hexID)-16:], 16, 64)
	assert.NoError(t, err)
	assert.Equal(t, json.Number(strconv.FormatUint(lower, 10)), logrusLine["dd.trace_id"])
	assert.Equal(t, json.Number(line["dd.span_id"].(string)), logrusLine["dd.span_id"])

	untraced := slogLine(t, "INFO", func(l *slog.Logger) { l.InfoContext(context.Background(), "untraced") })
	assert.NotContains(t, untraced, "dd.trace_id")
}

func useSlogDefault(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	logger := newLogger()
	logger.Out = &buf
	previous := slog.Default()
	slog.SetDefault(slog.New(logger.slogHandler(true)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func TestFatal(t *testing.T) {
	buf := useSlogDefault(t)
	transport := captureSentryEvents(t)
	var code int
	exit = func(c int) { code = c }
	t.Cleanup(func() { exit = os.Exit })

	Fatal(context.Background(), "unrecoverable", "key", "value")

	assert.Equal(t, 1, code)
	assert.Contains(t, buf.String(), `"level":"fatal"`)
	assert.Contains(t, buf.String(), `"key":"value"`)
	if assert.Len(t, transport.sent(), 1) {
		assert.Equal(t, sentry.LevelFatal, transport.sent()[0].Level)
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	assert.Equal(t, 1, transport.flushes)
}

func TestPanic(t *testing.T) {
	buf := useSlogDefault(t)
	transport := captureSentryEvents(t)

	assert.PanicsWithValue(t, "unrecoverable", func() {
		Panic(context.Background(), "unrecoverable", "key", "value")
	})

	assert.Contains(t, buf.String(), `"level":"panic"`)
	assert.Contains(t, buf.String(), `"key":"value"`)
	assert.Len(t, transport.sent(), 1)
	transport.mu.Lock()
	defer transport.mu.Unlock()
	assert.Equal(t, 1, transport.flushes)
}
