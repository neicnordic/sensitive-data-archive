# Reencrypt

External Go services can import `github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/reencrypt` for the gRPC service definitions and client helper.

```go
cfg := reencrypt.Config{
    Host:    "reencrypt.example.org",
    Port:    50051,
    Timeout: 10, // seconds
}
header, err := reencrypt.CallReencryptHeader(oldHeader, publicKey, cfg)
```

Handle the error before using the returned header.
Set `ClientCreds` to gRPC transport credentials to use TLS; a nil value uses an insecure connection.
