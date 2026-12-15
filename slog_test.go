package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func slogLine(t *testing.T, logLevel string, log func(*slog.Logger)) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	logger := newLogger()
	logger.configure(LoggingConfig{LogLevel: logLevel}, false)
	logger.Out = &buf
	log(slog.New(logger.slogHandler()))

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
			"error",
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

	err := logger.slogHandler().Handle(context.Background(), slog.NewRecord(at, slog.LevelInfo, "msg", 0))
	assert.NoError(t, err)
	assert.Contains(t, buf.String(), `"time":"2026-01-05T09:30:00.123456789Z"`)
}

func TestSlogLeavesGroupedAttrsAlone(t *testing.T) {
	line := slogLine(t, "INFO", func(l *slog.Logger) { l.WithGroup("req").Info("x", "message", "m") })
	assert.Equal(t, map[string]any{"message": "m"}, line["req"])
}
