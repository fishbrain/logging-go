// Package logging is the logrus and slog setup shared by Fishbrain's Go services.
package logging

import (
	"context"
	"errors"
	"fmt"
	stdlog "log"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/getsentry/sentry-go"
	nsq "github.com/nsqio/go-nsq"
	"github.com/sirupsen/logrus"
)

var (
	nsqDebugLevel = nsq.LogLevelDebug.String()
	nsqInfoLevel  = nsq.LogLevelInfo.String()
	nsqWarnLevel  = nsq.LogLevelWarning.String()
	nsqErrLevel   = nsq.LogLevelError.String()
	Log           = newLogger()
	initOnce      sync.Once
)

type LoggingConfig struct {
	LogLevel                 string
	Environment              string
	AppVersion               string
	ErrorNotifyReleaseStages []string // Empty means every environment.
	SentryDSN                string
}

type Logger struct {
	*logrus.Logger
}

type sentryHook struct{}

type errorWithStacktrace struct {
	err        error
	stacktrace *sentry.Stacktrace
}

func (e *errorWithStacktrace) Error() string {
	return e.err.Error()
}

func (e *errorWithStacktrace) Unwrap() error {
	return e.err
}

func (l Logger) getNSQLogLevel() nsq.LogLevel {
	switch l.Level {
	case logrus.DebugLevel:
		return nsq.LogLevelDebug
	case logrus.InfoLevel:
		return nsq.LogLevelInfo
	case logrus.WarnLevel:
		return nsq.LogLevelWarning
	case logrus.ErrorLevel:
		return nsq.LogLevelError
	case logrus.FatalLevel:
		return nsq.LogLevelError
	case logrus.PanicLevel:
		return nsq.LogLevelError
	}

	return nsq.LogLevelInfo
}

type Entry struct {
	*logrus.Entry
}

// NSQLogger is an adaptor between go-nsq Logger and our
// standard logrus logger.
type NSQLogger struct{ *Entry }

// NSQLogger returns the arguments for nsq.SetLogger, at this logger's level.
func (l *Logger) NSQLogger() (NSQLogger, nsq.LogLevel) {
	return NSQLogger{l.NewEntry().WithField("component", "nsq")}, l.getNSQLogLevel()
}

// Output implements stdlib log.Logger.Output using logrus
// Decodes the go-nsq log messages to figure out the log level
func (n NSQLogger) Output(_ int, s string) error {
	if len(s) > 3 {
		msg := strings.TrimSpace(s[3:])
		switch s[:3] {
		case nsqDebugLevel:
			n.Debugln(msg)
		case nsqInfoLevel:
			n.Infoln(msg)
		case nsqWarnLevel:
			n.Warnln(msg)
		case nsqErrLevel:
			n.Errorln(msg)
		default:
			n.Infoln(msg)
		}
	}
	return nil
}

func (l *Logger) WithField(field string, value interface{}) *Entry {
	return l.NewEntry().WithField(field, value)
}

func (l *Logger) NewEntry() *Entry {
	return &Entry{logrus.NewEntry(l.Logger)}
}

func (l *Logger) WithDDTrace(ctx context.Context) *Entry {
	return l.NewEntry().WithDDTrace(ctx)
}

func (l *Logger) WithError(err error) *Entry {
	return l.NewEntry().WithError(err)
}

func (e *Entry) WithField(field string, value interface{}) *Entry {
	return &Entry{e.Entry.WithField(field, value)}
}

func (e *Entry) WithRutilus() *Entry {
	return &Entry{e.Entry.WithField("service", "rutilus")}
}

func (e *Entry) WithHTTPMethod(method string) *Entry {
	return &Entry{e.Entry.WithField("http.method", method)}
}

func (e *Entry) WithHTTPResponseCode(code int) *Entry {
	return &Entry{e.Entry.WithField("http.status_code", strconv.Itoa(code))}
}

// WithStringFieldIgnoreEmpty adds string value is empty - otherwise noop
func (e *Entry) WithStringFieldIgnoreEmpty(field string, value string) *Entry {
	if len(strings.TrimSpace(value)) > 0 {
		return e.WithField(field, value)
	}
	return e
}

func (e *Entry) WithUser(userID uint64) *Entry {
	return e.WithField("usr.id", userID)
}

// WithEvent parses and event given as string and returns an entry
// with event name, objectID and subjectID. If given event parses
// into more less than 2 or more than 3 parts, the full event string is
// returned as is.
func (e *Entry) WithEvent(event string) *Entry {
	split := strings.Split(event, ",")
	var objectID, subjectID int

	eventName := split[0]
	if len(split) == 2 {
		objectID, _ = strconv.Atoi(split[1])
		return e.
			WithStringFieldIgnoreEmpty("event_name", eventName).
			WithField("object_id", objectID)
	} else if len(split) == 3 {
		objectID, _ = strconv.Atoi(split[1])
		subjectID, _ = strconv.Atoi(split[2])
		return e.
			WithStringFieldIgnoreEmpty("event_name", eventName).
			WithField("object_id", objectID).
			WithField("subject_id", subjectID)
	}
	return e.WithStringFieldIgnoreEmpty("event", event)
}

func (e *Entry) WithRelation(relation string) *Entry {
	return e.WithStringFieldIgnoreEmpty("relation", relation)
}

func (e *Entry) WithNSQMessageID(id nsq.MessageID) *Entry {
	return e.WithStringFieldIgnoreEmpty("nsq_message_id", fmt.Sprintf("%s", id))
}

func (e *Entry) WithDuration(d time.Duration) *Entry {
	return e.
		WithField("duration", d.Nanoseconds())
}

func (e *Entry) WithE2EDuration(d time.Duration) *Entry {
	return e.WithField(
		"e2e_duration",
		d.Nanoseconds(),
	)
}

func (e *Entry) WithFCM() *Entry {
	return e.WithChannel("fcm")
}

func (e *Entry) WithNotificationlist() *Entry {
	return e.WithChannel("notificationlist")
}

func (e *Entry) WithChannel(channel string) *Entry {
	return e.WithField("channel", channel)
}

func (e *Entry) WithError(err error) *Entry {
	return &Entry{e.Entry.WithError(err)}
}

func (e *Entry) WithDDTrace(ctx context.Context) *Entry {
	var traceID, spanID uint64
	span, ok := tracer.SpanFromContext(ctx)
	if ok {
		traceID, spanID = span.Context().TraceIDLower(), span.Context().SpanID()
		return &Entry{e.Entry.WithFields(logrus.Fields{
			"dd.trace_id": traceID,
			"dd.span_id":  spanID,
		})}
	}
	return e
}

func ErrorWithStacktrace(err error) error {
	st := sentry.NewStacktrace()
	if st != nil && len(st.Frames) > 0 {
		st.Frames = st.Frames[:len(st.Frames)-1]
	}
	return &errorWithStacktrace{
		err:        err,
		stacktrace: st,
	}
}

func Errorf(format string, a ...interface{}) error {
	st := sentry.NewStacktrace()
	if st != nil && len(st.Frames) > 0 {
		st.Frames = st.Frames[:len(st.Frames)-1]
	}
	return &errorWithStacktrace{
		err:        fmt.Errorf(format, a...),
		stacktrace: st,
	}
}

func parseLogLevel(level string) (logrus.Level, bool) {
	if level == "" {
		return logrus.InfoLevel, true
	}
	parsed, err := logrus.ParseLevel(level)
	if err != nil {
		return logrus.InfoLevel, false
	}
	return parsed, true
}

func (s *sentryHook) buildEvent(entry *logrus.Entry) *sentry.Event {
	err, _ := entry.Data[logrus.ErrorKey].(error)
	level := sentry.LevelError
	if entry.Level == logrus.FatalLevel {
		level = sentry.LevelFatal
	}
	extra := make(map[string]any, len(entry.Data))
	for key, val := range entry.Data {
		if key != logrus.ErrorKey {
			extra[key] = val
		}
	}
	return newSentryEvent(entry.Message, err, level, extra)
}

func newSentryEvent(message string, err error, level sentry.Level, extra map[string]any) *sentry.Event {
	notifyErr, origErr := err, err
	switch {
	case err == nil:
		notifyErr = errors.New(message)
		origErr = notifyErr
	case message != "":
		notifyErr = fmt.Errorf("%s: %w", message, err)
	}

	event := sentry.NewEvent()
	event.Level = level
	event.Message = notifyErr.Error()

	// SetException walks the error chain, calls ExtractStacktrace on each
	// link, and falls back to a fresh NewStacktrace() on the outermost
	// exception when none is found — so events always carry frames.
	event.SetException(notifyErr, -1)
	if len(event.Exception) > 0 {
		outermost := &event.Exception[len(event.Exception)-1]
		// Group on the underlying error type, not the fmt.Errorf wrapper
		// introduced above.
		outermost.Type = errorClass(origErr)
		// Prefer a stacktrace captured at the error's creation site over
		// the fallback captured here.
		if errSt, ok := errors.AsType[*errorWithStacktrace](notifyErr); ok && errSt.stacktrace != nil {
			outermost.Stacktrace = errSt.stacktrace
		}
	}

	if len(extra) > 0 {
		event.Contexts["extra"] = sentry.Context(extra)
	}
	return event
}

func (s *sentryHook) Fire(entry *logrus.Entry) error {
	sentry.CaptureEvent(s.buildEvent(entry))

	if entry.Level == logrus.FatalLevel || entry.Level == logrus.PanicLevel {
		sentry.Flush(shutdownFlushTimeout)
	}
	return nil
}

// errorClass returns a stable type name for Sentry grouping by unwrapping
// transparent wrappers (fmt.Errorf with %w, errorWithStacktrace) up to a
// bounded depth so events group on the underlying error type rather than the
// wrapper.
func errorClass(err error) string {
	for i := 0; i < 11; i++ {
		t := reflect.TypeOf(err).String()
		if t != "*fmt.wrapError" && t != "*logging.errorWithStacktrace" {
			return t
		}
		unwrapped := errors.Unwrap(err)
		if unwrapped == nil {
			return t
		}
		err = unwrapped
	}
	return reflect.TypeOf(err).String()
}

const shutdownFlushTimeout = 2 * time.Second

const errorKey = "error.message"

// Flush waits up to timeout for queued Sentry events to be sent.
func Flush(timeout time.Duration) bool {
	return sentry.Flush(timeout)
}

func (s *sentryHook) Levels() []logrus.Level {
	return []logrus.Level{
		logrus.ErrorLevel,
		logrus.FatalLevel,
		logrus.PanicLevel,
	}
}

func newLogger() *Logger {
	log := logrus.New()
	logrus.ErrorKey = errorKey
	log.Formatter = &logrus.JSONFormatter{
		TimestampFormat: time.RFC3339Nano,
		FieldMap: logrus.FieldMap{
			logrus.FieldKeyMsg:  "message",
			logrus.FieldKeyFunc: "logger.method_name",
			logrus.FieldKeyFile: "logger.name",
		},
	}
	return &Logger{log}
}

// In place, not a new Logger: entries created before Init hold this one.
func (l *Logger) configure(config LoggingConfig, withSentry bool) {
	level, ok := parseLogLevel(config.LogLevel)
	l.SetLevel(level)
	if !ok {
		l.WithField("log_level", config.LogLevel).Warn("Unknown log level, logging at INFO")
	}
	if withSentry {
		l.AddHook(&sentryHook{})
	}
}

func shouldNotify(releaseStages []string, environment string) bool {
	return len(releaseStages) == 0 || slices.Contains(releaseStages, environment)
}

// Init configures Log and the slog default on its first call; later calls
// only return the flush.
// Call flush before the process exits so the last Sentry events are sent.
// A deferred call in main is skipped by os.Exit and by an unhandled SIGTERM.
func Init(config LoggingConfig) (flush func()) {
	initOnce.Do(func() {
		withSentry := false
		if config.SentryDSN != "" && shouldNotify(config.ErrorNotifyReleaseStages, config.Environment) {
			err := sentry.Init(sentry.ClientOptions{
				Dsn:         config.SentryDSN,
				Environment: config.Environment,
				Release:     config.AppVersion,
			})
			if err != nil {
				stdlog.Printf("sentry.Init: %s", err)
			} else {
				withSentry = true
			}
		}

		Log.configure(config, withSentry)
		slog.SetDefault(slog.New(Log.slogHandler(withSentry)))
	})
	return func() { Flush(shutdownFlushTimeout) }
}
