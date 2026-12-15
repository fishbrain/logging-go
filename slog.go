package logging

import (
	"log/slog"

	"github.com/sirupsen/logrus"
)

// slog has no fatal or panic level; these continue its steps of 4 above error.
const (
	levelFatal = slog.Level(12)
	levelPanic = slog.Level(16)
)

// slogHandler writes the same JSON lines as l, at l's current level.
func (l *Logger) slogHandler() slog.Handler {
	return slog.NewJSONHandler(l.Out, &slog.HandlerOptions{
		Level:       logrusLeveler{l.Logger},
		ReplaceAttr: replaceWithLogrusKeys,
	})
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
