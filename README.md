# logging-go

Shared logging functionality for our Go services.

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
