# AGENTS.md — logging-go

## Overview

Shared logging library for Fishbrain's Go services. Single-package Go module (`package logging`) that wraps [logrus](https://github.com/sirupsen/logrus) with Sentry error reporting, Datadog trace correlation, and NSQ log-level bridging.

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
logging.go        # All library code — types, logger init, entry helpers, Sentry hook
logging_test.go   # All tests
go.mod / go.sum   # Module definition: `go` is the minimum for consumers, `toolchain` the version we build with
tools/go.mod      # Separate module pinning lint tools, kept out of consumers' module graph
staticcheck.conf  # All checks on
revive.toml       # Default rules; `exported` off until the API is trimmed for v2
```

This is a **single-file library** — everything lives in `logging.go` and `logging_test.go`. No `cmd/`, no `internal/`.

## Architecture & Key Types

### Global singleton

`Log` is a working JSON logger at INFO from package load, without Sentry. `Init(LoggingConfig)` configures that same logger in place (level, Sentry hook) under a `sync.Once`, so entries created before `Init` pick up the configuration and later `Init` calls are ignored. `TestMain` calls `Init(LoggingConfig{})` before tests run.

### Type hierarchy

- **`Logger`** — wraps `*logrus.Logger`. Provides `WithField`, `WithError`, `WithDDTrace`, `NewEntry`, and `NSQLogger`.
- **`Entry`** — wraps `*logrus.Entry`. Provides domain-specific field helpers (`WithUser`, `WithEvent`, `WithChannel`, `WithDuration`, etc.) that return `*Entry` for chaining.
- **`NSQLogger`** — adaptor that implements `Output(int, string) error` so it can be passed to `nsq.SetLogger`.
- **`sentryHook`** — logrus hook that fires on Error/Fatal/Panic levels, forwarding to Sentry with metadata and extra fields.

### Initialization flow

```
Init(config) →
  1. sentry.Init(...)             — sets up Sentry client (if SentryDSN is set and environment matches ErrorNotifyReleaseStages)
  2. Log.configure(config, withSentry) — sets the level and attaches the Sentry hook, in place
  3. returns flush — services call it before exiting so queued Sentry events are sent
```

## Key Dependencies

| Dependency | Purpose |
|---|---|
| `github.com/sirupsen/logrus` | Structured logging (JSON formatter) |
| `github.com/DataDog/dd-trace-go/v2` | Datadog APM trace/span ID injection |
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
