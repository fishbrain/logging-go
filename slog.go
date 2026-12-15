package logging

import (
	"context"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	slogtrace "github.com/DataDog/dd-trace-go/contrib/log/slog/v2"
	"github.com/getsentry/sentry-go"
	nsq "github.com/nsqio/go-nsq"
	"github.com/sirupsen/logrus"
)

// slog has no fatal or panic level; these continue its steps of 4 above error.
const (
	levelFatal = slog.Level(12)
	levelPanic = slog.Level(16)
)

// Err attaches err under the key WithError uses, which Sentry reports as the error.
func Err(err error) slog.Attr {
	return slog.Any(errorKey, err)
}

// Fatal logs through the slog default, then exits with status 1 like logrus's
// Fatal, so deferred calls do not run. With Sentry on, the event is flushed first.
func Fatal(ctx context.Context, msg string, args ...any) {
	slog.Default().Log(ctx, levelFatal, msg, args...)
	exit(1)
}

// Panic logs through the slog default, then panics with msg. logrus panics
// with the log entry instead.
func Panic(ctx context.Context, msg string, args ...any) {
	slog.Default().Log(ctx, levelPanic, msg, args...)
	panic(msg)
}

var exit = os.Exit

// slog attrs with the keys and value types of the matching Entry helpers.

func User(id uint64) slog.Attr {
	return slog.Uint64("usr.id", id)
}

func Duration(d time.Duration) slog.Attr {
	return slog.Int64("duration", d.Nanoseconds())
}

func HTTPMethod(method string) slog.Attr {
	return slog.String("http.method", method)
}

func HTTPResponseCode(code int) slog.Attr {
	return slog.String("http.status_code", strconv.Itoa(code))
}

func Channel(channel string) slog.Attr {
	return slog.String("channel", channel)
}

func Relation(relation string) slog.Attr {
	return nonBlank("relation", relation)
}

func NSQMessageID(id nsq.MessageID) slog.Attr {
	return nonBlank("nsq_message_id", string(id[:]))
}

func nonBlank(key, value string) slog.Attr {
	if strings.TrimSpace(value) == "" {
		return slog.Attr{}
	}
	return slog.String(key, value)
}

func (l *Logger) slogHandler(withSentry bool) slog.Handler {
	var h slog.Handler = slog.NewJSONHandler(l.Out, &slog.HandlerOptions{
		Level:       logrusLeveler{l.Logger},
		ReplaceAttr: replaceWithLogrusKeys,
	})
	if withSentry {
		h = &sentryHandler{Handler: h}
	}
	return slogtrace.WrapHandler(h)
}

type logrusLeveler struct{ *logrus.Logger }

func (l logrusLeveler) Level() slog.Level {
	switch l.GetLevel() {
	case logrus.PanicLevel:
		return levelPanic
	case logrus.FatalLevel:
		return levelFatal
	case logrus.ErrorLevel:
		return slog.LevelError
	case logrus.WarnLevel:
		return slog.LevelWarn
	case logrus.InfoLevel:
		return slog.LevelInfo
	case logrus.DebugLevel:
		return slog.LevelDebug
	}
	return slog.LevelDebug - 4
}

func replaceWithLogrusKeys(groups []string, a slog.Attr) slog.Attr {
	if len(groups) > 0 {
		return a
	}
	// Attrs that clash with the built-in keys get a "fields." prefix, as in logrus.
	switch a.Key {
	case slog.TimeKey:
		if a.Value.Kind() == slog.KindTime {
			return a
		}
		return slog.Attr{Key: "fields.time", Value: a.Value}
	case slog.LevelKey:
		if level, ok := a.Value.Any().(slog.Level); ok {
			return slog.String(slog.LevelKey, logrusLevelName(level))
		}
		return slog.Attr{Key: "fields.level", Value: a.Value}
	case slog.MessageKey:
		return slog.Attr{Key: "message", Value: a.Value}
	case "message":
		return slog.Attr{Key: "fields.message", Value: a.Value}
	}
	return a
}

func logrusLevelName(level slog.Level) string {
	switch {
	case level >= levelPanic:
		return "panic"
	case level >= levelFatal:
		return "fatal"
	case level >= slog.LevelError:
		return "error"
	case level >= slog.LevelWarn:
		return "warning"
	case level >= slog.LevelInfo:
		return "info"
	case level >= slog.LevelDebug:
		return "debug"
	}
	return "trace"
}

type sentryHandler struct {
	slog.Handler
	attrs  []prefixedAttr
	prefix string
}

type prefixedAttr struct {
	prefix string
	attr   slog.Attr
}

func (h *sentryHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		h.report(r)
	}
	return h.Handler.Handle(ctx, r)
}

func (h *sentryHandler) report(r slog.Record) {
	var err error
	extra := make(map[string]any)
	for _, a := range h.attrs {
		collectExtra(extra, &err, a.prefix, a.attr)
	}
	r.Attrs(func(a slog.Attr) bool {
		collectExtra(extra, &err, h.prefix, a)
		return true
	})

	level := sentry.LevelError
	if r.Level >= levelFatal && r.Level < levelPanic {
		level = sentry.LevelFatal
	}
	sentry.CaptureEvent(newSentryEvent(r.Message, err, level, extra))
	if r.Level >= levelFatal {
		sentry.Flush(shutdownFlushTimeout)
	}
}

func collectExtra(extra map[string]any, err *error, prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		if a.Key != "" {
			prefix += a.Key + "."
		}
		for _, member := range a.Value.Group() {
			collectExtra(extra, err, prefix, member)
		}
		return
	}
	key := prefix + a.Key
	if e, ok := a.Value.Any().(error); ok && key == errorKey {
		*err = e
		return
	}
	extra[key] = a.Value.Any()
}

func (h *sentryHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	added := slices.Clone(h.attrs)
	for _, a := range attrs {
		added = append(added, prefixedAttr{h.prefix, a})
	}
	return &sentryHandler{Handler: h.Handler.WithAttrs(attrs), attrs: added, prefix: h.prefix}
}

func (h *sentryHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &sentryHandler{Handler: h.Handler.WithGroup(name), attrs: h.attrs, prefix: h.prefix + name + "."}
}
