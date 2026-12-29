# s3inbox Service

The `s3inbox` proxies uploads to the an S3 compatible storage backend. Users are authenticated with a JWT instead of `access_key` and `secret_key` used normally for `S3`.

## Service Description

The `s3inbox` proxies uploads to an S3 compatible storage backend.

1. Parses and validates the JWT token (`access_token` in the S3 config file) against the public keys, either locally provisioned or from OIDC JWK endpoints, and checks that its `aud` claim contains one of the accepted audiences.
2. If the token is valid the file is passed on to the S3 backend
3. The file is registered in the database
4. The `inbox-upload` message is sent to the `inbox` queue, with the `sub` field from the token as the `user` in the message. If this fails an error will be written to the logs.

## Communication

- `s3inbox` proxies uploads to inbox storage.
- `s3inbox` inserts file information in the database using the `RegisterFile` database function and marks it as uploaded in the `file_event_log`
- `s3inbox` writes messages to one RabbitMQ queue (commonly: `inbox`).

## Configuration

There are a number of options that can be set for the `s3inbox` service.
These settings can be set by mounting a yaml-file at `/config.yaml` with settings.

ex.

```yaml
log:
  level: "debug"
  format: "json"
```

They may also be set using environment variables like:

```bash
export LOG_LEVEL="debug"
export LOG_FORMAT="json"
```

### Server settings

These settings control the TLS status and where the service gets the public keys to validate the JWT tokens.

- `SERVER_CERT`: path to the x509 certificate used by the service
- `SERVER_JWT_PUB_KEY_PATH`: full path to the folder containing public keys used to validate JWT tokens
- `SERVER_JWT_PUB_KEY_URL`: URL to OIDC JWK endpoint
- `SERVER_KEY`: path to the x509 private key used by the service

### Authentication settings

- `AUTH_ALLOWED_AUDIENCES`: comma-separated list of accepted JWT audiences (required); a token is only accepted when its `aud` claim contains at least one of them, normally the client ID of the OIDC client that users log in with

### RabbitMQ broker settings

These settings control how verify connects to the RabbitMQ message broker.

- `BROKER_HOST`: hostname of the RabbitMQ server
- `BROKER_PASSWORD`: password to connect to RabbitMQ
- `BROKER_PORT`: RabbitMQ broker port (commonly: `5671` with TLS and `5672` without)
- `BROKER_USER`: username to connect to RabbitMQ
- `ROUTING_KEY`: Routing key for publishing messages (commonly: `inbox`)

### PostgreSQL Database settings

- `DB_HOST`: hostname for the postgresql database
- `DB_PORT`: database port (commonly: `5432`)
- `DB_PASSWORD`: password for the database
- `DB_DATABASE`: database name
- `DB_SSLMODE`: The TLS encryption policy to use for database connections, valid options are:
    - `disable`
    - `allow`
    - `prefer`
    - `require`
    - `verify-ca`
    - `verify-full`

  More information is available
  [in the postgresql documentation](https://www.postgresql.org/docs/current/libpq-ssl.html#LIBPQ-SSL-PROTECTION)  

  Note that if `DB_SSLMODE` is set to anything but `disable`, then `DB_CACERT` needs to be set, and if set to `verify-full`, then `DB_CLIENTCERT`, and `DB_CLIENTKEY` must also be set.

- `DB_CLIENTKEY`: key-file for the database client certificate
- `DB_CLIENTCERT`: database client certificate file
- `DB_CACERT`: Certificate Authority (CA) certificate for the database to use

### Storage settings

- `S3INBOX_ACCESS_KEY`: The S3 access key (username equivalent), used to authenticate to S3 [more info at AWS](https://docs.aws.amazon.com/general/latest/gr/aws-sec-cred-types.html#access-keys-and-secret-access-keys)
- `S3INBOX_BUCKET`: The S3 bucket to be used for storage of uploaded files when forwarding upload requests
- `S3INBOX_CA_CERT`: Path to the Certificate Authority (CA) certificate file for the storage system, this is only needed if the S3 server has a certificate signed by a private entity
- `S3INBOX_ENDPOINT`: Endpoint to the S3 service including the port (e.g., https://s3.example.com:9000)
- `S3INBOX_READY_PATH`: Path to use when pinging to check if the s3 bucket is healthy and ready for requests, final URL will be S3INBOX_ENDPOINT + S3INBOX_READY_PATH when calling
- `S3INBOX_REGION`: S3 region
- `S3INBOX_SECRET_KEY`: The S3 secret key (password equivalent), used to authenticate to S3 [more info at AWS](https://docs.aws.amazon.com/general/latest/gr/aws-sec-cred-types.html#access-keys-and-secret-access-keys)

### Logging settings

- `LOG_FORMAT` can be set to “json” to get logs in json format. All other values result in text logging
- `LOG_LEVEL` can be set to one of the following, in increasing order of severity:
    - `trace`
    - `debug`
    - `info`
    - `warn` (or `warning`)
    - `error`
    - `fatal`
    - `panic`

### Observability
The s3inbox service initializes the observability package, for configuration options and additional details see
[Observability README.md](../../pkg/observability/README.md).