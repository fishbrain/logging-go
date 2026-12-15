# AGENTS.md — logging-go

## Overview

Shared logging library for Fishbrain's Go services. Single-package Go module (`package logging`) that wraps [logrus](https://github.com/sirupsen/logrus) with Sentry error reporting, Datadog trace correlation, and NSQ log-level bridging. It also sets up `log/slog` to write the same JSON, so services can move from logrus to slog call by call.

**Module path**: `github.com/fishbrain/logging-go`

## Commands

| Task        | Command                                                                   |
|-------------|---------------------------------------------------------------------------|
| Build       | `go build ./...`                                                          |
| Test        | `go test -race ./...`                                                     |
| Vet         | `go vet ./...`                                                            |
| Staticcheck | `go tool -modfile=tools/go.mod staticcheck ./...`                         |
| Errcheck    | `go tool -modfile=tools/go.mod errcheck -ignoretests ./...`               |
| Revive      | `go tool -modfile=tools/go.mod revive -config revive.toml -set_exit_status ./...` |

CI runs on pushes to `main` and on pull requests: `lint.yml` checks that both modules are tidy, then runs gofmt, vet, staticcheck, errcheck and revive; `test.yml` runs the race-enabled tests and fails below the coverage floor set in the workflow.

## Project Structure

```
logging.go        # logrus setup — types, logger init, entry helpers, Sentry hook
logging_test.go   # logrus tests
slog.go           # slog handler writing the same JSON as logrus
slog_test.go      # slog tests, including side-by-side comparisons with logrus
go.mod / go.sum   # Module definition: `go` is the minimum for consumers, `toolchain` the version we build with
tools/go.mod      # Separate module pinning lint tools, kept out of consumers' module graph
staticcheck.conf  # All checks on
revive.toml       # Default rules; `exported` off until the API is trimmed for v2
```

A single package: no `cmd/`, no `internal/`.

## Architecture & Key Types

### Global singleton

`Log` is a working JSON logger at INFO from package load, without Sentry. `Init(LoggingConfig)` configures that same logger in place (level, Sentry hook) under a `sync.Once`, so entries created before `Init` pick up the configuration and later `Init` calls are ignored. `TestMain` calls `Init(LoggingConfig{})` before tests run.

### Type hierarchy

- **`Logger`** — wraps `*logrus.Logger`. Provides `WithField`, `WithError`, `WithDDTrace`, `NewEntry`, and `NSQLogger`.
- **`Entry`** — wraps `*logrus.Entry`. Provides domain-specific field helpers (`WithUser`, `WithEvent`, `WithChannel`, `WithDuration`, etc.) that return `*Entry` for chaining.
- **`NSQLogger`** — adaptor that implements `Output(int, string) error` so it can be passed to `nsq.SetLogger`.
- **`sentryHook`** — logrus hook that fires on Error/Fatal/Panic levels, forwarding to Sentry with metadata and extra fields.
- **`sentryHandler`** — slog handler wrapper that does the same for slog records at error and above.

### Initialization flow

```
Init(config) →
  1. sentry.Init(...)             — sets up Sentry client (if SentryDSN is set and environment matches ErrorNotifyReleaseStages)
  2. Log.configure(config, withSentry) — sets the level and attaches the Sentry hook, in place
  3. slog.SetDefault(...)          — slog writes the same JSON to the same output, following Log's level
  4. returns flush — services call it before exiting so queued Sentry events are sent
```

## Key Dependencies

| Dependency | Purpose |
|---|---|
| `github.com/sirupsen/logrus` | Structured logging (JSON formatter) |
| `github.com/DataDog/dd-trace-go/v2` | Datadog APM trace/span ID injection |
| `github.com/DataDog/dd-trace-go/contrib/log/slog/v2` | Datadog trace/span IDs on slog records |
| `github.com/getsentry/sentry-go` | Error reporting to Sentry |
| `github.com/nsqio/go-nsq` | NSQ message queue log-level bridging |
| `github.com/stretchr/testify` | Test assertions |

## Code Patterns & Conventions

### Fluent entry builder

All `With*` methods return `*Entry` to support chaining:

```go
Log.WithDDTrace(ctx).WithUser(userID).WithDuration(d).Info("processed request")
```

When adding new field helpers, follow this pattern: method on `*Entry`, return `*Entry`, delegate to `e.WithField(...)`.

### JSON log output

Logrus is configured with `JSONFormatter` and custom field mapping:
- `msg` → `message`
- `func` → `logger.method_name`
- `file` → `logger.name`
- `error` key → `error.message`
- Timestamp format: `RFC3339Nano`

### Log levels

The `LogLevel` config string is parsed case-insensitively by `logrus.ParseLevel` (`debug`, `info`, `warn`/`warning`, `error`, ...). Unset means INFO; any other unrecognized value also falls back to INFO and logs a warning naming it.

### slog

The slog handler matches the logrus output: `message` instead of `msg`, logrus level names (`warning`, plus `trace`, `fatal` and `panic` through custom levels), RFC3339Nano time, and a `fields.` prefix on attrs named `time`, `level` or `message`. Its level is read from `Log` on every record. `TestSlogMatchesLogrus` logs the same thing through both and compares the decoded JSON; extend it when adding to either side.

Records at error and above go to Sentry through `sentryHandler`, which builds events with the same `newSentryEvent` as the logrus hook, so issues group the same whichever API logged them. Attach errors with `logging.Err(err)`: only an error under the `error.message` key becomes the event's exception; anything else is an extra. `TestSlogReportsToSentryLikeLogrus` compares the events. sentry-go's own `sentryslog` package is no help here: since v0.48 it only sends Sentry Logs, never issues.

`*Context` calls get `dd.trace_id` and `dd.span_id` from the context's span through Datadog's own wrapper (`contrib/log/slog`). Unlike `WithDDTrace`, it writes them as strings, and the trace ID as the full 128-bit hex ID unless `DD_TRACE_128_BIT_TRACEID_LOGGING_ENABLED=false`; Datadog links both formats to the trace.

For the `Entry` helpers services use, there are slog attrs with the same key and value type, named without `With`: `User`, `Duration`, `HTTPMethod`, `HTTPResponseCode`, `Channel`, `Relation`, `NSQMessageID`, plus `Err` for `WithError`. Add one only when a service needs it, with a case in `TestSlogMatchesLogrus`.

slog has no Fatal or Panic, so `logging.Fatal(ctx, msg, args...)` and `logging.Panic(ctx, msg, args...)` log at the custom levels through the slog default (Sentry event and flush included), then call `os.Exit(1)` or `panic(msg)`. logrus panics with the entry, not the message. Tests swap the package-level `exit`.

Setting the slog default also routes the standard `log` package through it, at INFO.

### NSQ log bridging

`Logger.NSQLogger()` returns an `(NSQLogger, nsq.LogLevel)` tuple for plugging into `nsq.SetLogger`. The `NSQLogger.Output` method parses the 3-character prefix from NSQ log messages to route them to the correct logrus level.

## Testing

- **Framework**: stdlib `testing` + `testify/assert`
- **Setup**: `TestMain` initializes the global `Log` singleton via `Init(LoggingConfig{})`
- **Log capture**: `logLine` writes through a fresh logger into a buffer and decodes the JSON line, for asserting on output fields; older tests swap `Log.Out` for an `os.Pipe()` and match the captured string
- **Concurrency test**: `TestConcurrentUseOfEntry` verifies entries are safe for concurrent use across goroutines
- **Table-driven tests**: `TestParseLogLevel`
- **Sentry hook tests**: `TestSentryHookReportsToSentry` checks that events reach Sentry through a fake transport; `TestSentryHookLevels`, `TestNewWithSentry`, and `TestNewWithoutSentry` cover which levels fire and when the hook is attached
- **Release-stage gating tests**: `TestShouldNotify` verifies the `shouldNotify` helper used for conditional Sentry activation (an empty list means every environment)

## Gotchas

1. **Lint tools live in their own module**: never add them to the root `go.mod`; run them with `go tool -modfile=tools/go.mod`.
2. **Configure `Log`, never replace it**: entries already created hold the underlying logrus logger, so a new `Logger` would leave them unconfigured.
3. **`logrus.ErrorKey` is mutated globally**: `newLogger()` sets `logrus.ErrorKey = "error.message"` when the package loads — this affects all logrus loggers in the process, not just this one.
4. **Sentry is conditional**: Sentry is only initialized when `SentryDSN` is non-empty and the current `Environment` is in `ErrorNotifyReleaseStages` (or that list is empty). If `sentry.Init` fails, it logs to stderr and proceeds without the Sentry hook.

## Releasing

Create a GitHub Release. The module is imported by other Fishbrain Go services via its module path. Versioning follows Go module semantics (semver tags).

## Ownership

Owned by `@fishbrain/platform-team` (see `CODEOWNERS`). Dependency updates managed by Renovate (see `renovate.json`).
