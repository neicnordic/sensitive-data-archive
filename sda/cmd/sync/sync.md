# sync Service

The sync service is used in the [Bigpicture](https://bigpicture.eu/) project.

Copies files from the archive to the sync destination, including the header so that the files can be ingested at the remote site.

## Service Description

The sync service copies files from the archive storage to sync storage.

When running, sync reads messages from the `mapping_stream` RabbitMQ queue.  
For each message, these steps are taken (if not otherwise noted, errors halts progress, the message is Nack'ed, and the service moves on to the next message):

1. The message is validated as valid JSON that matches the "dataset-mapping" schema. If the message can’t be validated it is sent to the error queue for later analysis.
2. Checks where the dataset is created by comparing the configured prefix(SYNC_DATASET_WITH_PREFIX) with the dataset ID, if it is a does not have the provided ID processing stops.
3. For each stable ID in the dataset the following is performed:
    1. The archive file path and file size is fetched from the database.
    2. The file size on disk is requested from the storage system.
    3. A file reader is created for the archive storage file, and a file writer is created for the sync storage file.
        1. The header is read from the database.
        2. The header is decrypted.
        3. The header is reencrypted with the destinations public key.
        4. The header is written to the sync file writer.
    4. The file data is copied from the archive file reader to the sync file writer.
4. Once all files have been copied to the destination a JSON structure is created according to `file-sync` schema.
5. A POST message is sent to the remote api host with the JSON data.
6. The message is Ack'ed.

## Communication

- Sync reads messages from one rabbitmq stream (`mapping_stream`)
- Sync reads file information and headers from the database and can not be started without a database connection.
- Sync re-encrypts the header with the receiving end's public key.
- Sync reads data from archive storage and writes data to sync destination storage with the re-encrypted headers attached.

## Configuration

There are a number of options that can be set for the sync service.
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

### Service settings

- `REMOTE_PASSWORD`: Password for the API user
- `REMOTE_URL`: URL to the remote API host (including scheme, port, and path)
- `REMOTE_USER`: Username for connecting to the remote API
- `SYNC_C4GH_PUB_KEY_PATH`: path to the crypt4gh public key to use for reencrypting file headers.
- `SYNC_DATASET_WITH_PREFIX`: Prefix of the dataset ID to detect if the dataset was minted locally or not, if not set all datasets will be synced

### Keyfile settings

These settings control which crypt4gh keyfile is loaded.

- `C4GH_FILEPATH`: path to the crypt4gh keyfile
- `C4GH_PASSPHRASE`: pass phrase to unlock the keyfile

### RabbitMQ broker settings

These settings control how sync connects to the RabbitMQ message broker.

- `BROKER_HOST`: hostname of the rabbitmq server
- `BROKER_PASSWORD`: password to connect to rabbitmq
- `BROKER_PORT`: rabbitmq broker port (commonly `5671` with TLS and `5672` without)
- `BROKER_PREFETCH_COUNT`: Number of messages to pull from the message server at the time (default to 2)
- `BROKER_USER`: username to connect to rabbitmq
- `SOURCE_QUEUE`: message queue or stream to read messages from (commonly `mapping_stream`)

### PostgreSQL Database settings

- `DB_HOST`: hostname for the postgresql database
- `DB_PORT`: database port (commonly 5432)
- `DB_USER`: username for the database
- `DB_PASSWORD`: password for the database
- `DB_DATABASE`: database name
- `DB_SSLMODE`: The TLS encryption policy to use for database connections. Valid options are:
    - `disable`
    - `allow`
    - `prefer`
    - `require`
    - `verify-ca`
    - `verify-full`

  More information is available
  [in the postgresql documentation](https://www.postgresql.org/docs/current/libpq-ssl.html#LIBPQ-SSL-PROTECTION)

  Note that if `DB_SSLMODE` is set to anything but `disable`, then `DB_CACERT` needs to be set,
  and if set to `verify-full`, then `DB_CLIENTCERT`, and `DB_CLIENTKEY` must also be set.

- `DB_CLIENTKEY`: key-file for the database client certificate
- `DB_CLIENTCERT`: database client certificate file
- `DB_CACERT`: Certificate Authority (CA) certificate for the database to use


### Storage settings
The sync service requires access to the "archive" and "sync" storage backends. To configure these, the following configuration is required:
```yaml
storage:
  archive:
    ${STORAGE_IMPLEMENTATION}:
  sync:
    ${STORAGE_IMPLEMENTATION}:
```
For more details on available configuration see [storage/v2 README.md](https://github.com/neicnordic/sensitive-data-archive/blob/main/sda/pkg/storage/v2/README.md)

Sync operates by reading file data from the "archive" backend and replicating it to the "sync" backend for all files associated with a dataset.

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
The sync service initializes the observability package, for configuration options and additional details see
[Observability README.md](../../pkg/observability/README.md).