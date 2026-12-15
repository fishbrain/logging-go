# logging-go

Shared logging functionality for our Go services.

## Usage

```go
flush := logging.Init(logging.LoggingConfig{
	LogLevel:    "INFO",
	Environment: "production",
	AppVersion:  version,
	SentryDSN:   dsn,
})
defer flush() // runs when main returns, not on os.Exit or an unhandled SIGTERM

// logrus, as before
logging.Log.WithDDTrace(ctx).WithUser(id).WithError(err).Error("could not send")

// slog, same JSON and Sentry events; trace IDs come from ctx
slog.ErrorContext(ctx, "could not send", logging.User(id), logging.Err(err))
logging.Fatal(ctx, "could not connect", logging.Err(err))
```

## Developing

To test and lint, as CI does:

```sh
go test -race ./...
go vet ./...
go tool -modfile=tools/go.mod staticcheck ./...
go tool -modfile=tools/go.mod errcheck -ignoretests ./...
go tool -modfile=tools/go.mod revive -config revive.toml -set_exit_status ./...
```

## Releasing

Create a Release in Github.
