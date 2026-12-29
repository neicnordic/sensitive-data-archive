# Changelog - Sensitive Data Archive

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- postgresql: the entrypoint logs how long each migration script takes and appends one line per script run to `migration_timings.log` in `PGDATA`
- auth: `auth.jwt.audience` sets the `aud` claim on the tokens auth signs itself (EGA login and resigned OIDC tokens); it is required when tokens are resigned

### Changed

- api, s3inbox: tokens are rejected unless their `aud` claim contains one of the audiences in the new, required `auth.allowed_audiences` setting, so tokens issued for other OIDC clients no longer work; tokens resigned by auth before the upgrade carry no `aud`, so users must log in again
- download: the optional `oidc.audience` setting is replaced by the required `jwt.allowed_audiences` list, and tokens without a matching `aud` claim are rejected
- download: audit logging is on by default (`audit.required` now defaults to `true`), so deployments that kept the default start writing `"type":"audit"` lines to stdout; with `audit.required: false` the service logs a warning at startup, and with `app.environment: production` it refuses to start
- postgresql: schema migration 24 fills `files.last_event` in committed batches, in physical table order, and records the schema version last, so an interrupted migration resumes instead of starting over; large databases can run the backfill before the upgrade, see `postgresql/data_migration.docs/24_pre_backfill_last_event.md`

### Removed

- download: opaque (non-JWT) access tokens are no longer accepted, since they carry no audience to check; the `auth.allow-opaque` setting is removed, and `jwt.pubkey-path` or `jwt.pubkey-url` is always required

### Fixed

- download: a visa signed with a key missing from the cached JWKS (e.g. after issuer key rotation) triggers one refetch of that `jku`, at most once per minute; if the key still cannot be looked up, the authentication result is not cached and no session cookie is set; a `jku` whose fetch failed is not fetched again for a minute

## [4.1.0] - 2026-11-03

### Added

- Add observability package which adds support for tracing and metrics collecting and exporting with OpenTelemetry
  - See [Observability README.md](pkg/observability/README.md) for additional information
  - Add OpenTelemetry instrumentation for the PostgreSQL database connection
  - Add support for injecting/extracting trace headers on the broker rabbitmq to support distributed tracing
  - Add tracing in the storage reader/writer libraries for s3 and posix
- Initialize observability package and otel middleware for http/grpc client and servers, and add span creating in the following
  - api, auth, download, finalize, ingest, mapper, reencrypt, rotatekey, s3inbox, sync, and verify
- api: add new API `/dataset/{datasetID}/files` to list files in a dataset
- postgresql: Add new index on file_dataset(dataset_id, id)
- database: Add new func ListDatasetFiles
  - Replaces both GetDatasetFiles, and GetDatasetFileIDs by calling ListDatasetFiles with limit 0 to get full result 
- api: new API `/dataset/{datasetID}/files/{accessionID}` to request a file to be removed from a dataset
- Add new schemas for dataset file removal messages
- Add new database func: `CheckIfFileInDataset` to check if a file accession id is associated with a dataset accession id
- Add new database func: `RemoveFileFromDataset` to remove association between a file and a dataset
- mapper: add handling of dataset file removal message
  - Requires v29 of the postgres schema to start 
- Add new dataset event type: `file_removed` to be used to indicate a file has been removed from a dataset
  - After a file removal the dataset should be released again to indicate that the desired modifications are complete and dataset should be available for download, etc again.
  - If dataset is already deprecated allow file removal but do not "undeprecate" dataset with a file_removed event  

### Changed

- api: `/files` and `/users/{username}/files` now list files with `fileStatus` `disabled`.
- api: files deleted with `DELETE /file/{username}/{fileID}` are logged as `removed` instead of `disabled`.
- auth: replace the unmaintained Iris web framework with `net/http`, which unblocks the move to Go 1.27. Routes, templates and configuration are unchanged. The `_session_id` cookie is now only set when there is a message or s3cmd config to carry to the next request, it expires after 10 minutes instead of never, and it is marked `Secure` when sda-auth serves TLS or `oidc.redirectUrl` is https; previously every request, including probes, started a session that was kept in memory for the lifetime of the pod. CORS preflight requests are now answered when `cors.origins` is set, a request with the wrong method, including `HEAD`, gets `405` instead of `404`, a path with a trailing slash such as `/oidc/` gets `404` instead of a redirect, and the HTTPS server now has the same timeouts as the HTTP one, with a 30 second write timeout for both.
- auth: the `state` cookie is only marked `Secure` when sda-auth serves TLS or `oidc.redirectUrl` is https, so the OIDC login works over plain HTTP (#1101).
- postgresql: document how to move an existing database from the PostgreSQL 15 image (`v3.1.63` and earlier) to the PostgreSQL 18 image (`v3.1.64` and later). The data directory is not compatible across the major version; dump with the old image and restore into the new one, see `postgresql/README.md`.
- api: update /dataset/${datasetID}/release to only reject requests when the dataset has `deprecated`, or `released` status
  - i.e. allow triggering release of datasets with statuses: `registered`, and `file_removed`
- Update GO to version 1.27
  - sda: includes some library updates
  - sda-admin
  - sda-download
  - sda-validator/orchestrator
  - All containers in the integration tests

### Fixed

- api: successful admin calls had no audit trail from v3.1.75 through v4.0.3; only failed authentication and denied requests were logged. Every request behind authentication now writes one `"type":"audit"` JSON event to stdout with the user, method, path, status and trace id, independent of the log level, in the same schema as the download service. Log filters that match the old `"audit": true` field must be updated. The `api.audit` option is gone, audit logging in the api cannot be turned off, and the request log line now reports the real `status_code` instead of always 200 (#2687, #2656). The audit logger shared by api and download also no longer stops writing for good after one failed write to stdout; a failed write is reported in the application log instead.
- api, mapper, ingest and finalize: a storage endpoint that sets neither `max_objects` nor `max_size` no longer runs a size query over all of `sda.files` at startup and on writes (#2695). With only `max_objects` set, the object count of an archive or backup location is now a plain count on its index. Endpoints that set `max_size` still run the full size query. The count assumes that a location is used in only one role, for example that the inbox and the archive never share a bucket.
- download: listing a dataset's files with `filePath` now pages correctly when several files share that path. Previously every page returned the same files and a new `nextPageToken`, so a client following the tokens never finished. All matching files are now returned once, ordered by file ID, and the API docs no longer promise at most one result.
- s3inbox: Check if the bucket exists before trying to create it.
- download: a JWT signed with a key that is not in the loaded key set, for example after the issuer rotates its keys, is no longer rejected until a restart. The JWKS is refetched from `jwt.pubkey-url`, at most once per minute and with a 10 s timeout, and verification is retried once.

## [4.0.3] - 2026-10-09

### Fixed

- api: `GET /users/{username}/files` is much faster on large `files` tables; the `path_prefix` filter and the pagination cursor are now served by indexes instead of scanning every file of the user, or the whole table (on a 4.7M-row table, listing a folder of about 8,000 files went from 149 s to under 1 s)
- api: a `path_prefix` containing non-ASCII characters (for example `å`, `ä`, `ö`) now matches files; it used to match nothing

### Changed

- [Added two indexes on `files` and bumped the schema version to 27](../postgresql/migratedb.d/27_add_indexes_on_files_for_user_file_listing.sql): `(submission_user, submission_file_path COLLATE "C")` and `(submission_user, id)`
  - building them blocks writes to `files` (not reads); on a large table, create them beforehand with `CREATE INDEX CONCURRENTLY` under the same names, and the migration skips them
  - the api still runs against schema 23 and later; without the indexes it is just slower

## [4.0.2] - 2026-09-30

### Fixed

- bump crypt4gh to v1.15.2, which returns an error instead of panicking or over-allocating on a malformed header packet or a truncated data segment, and recover from crypt4gh panics in every service that parses user data, so a crafted or truncated file can no longer crash, crash-loop or OOM a service:
  - verify: a truncated file or malformed header now fails to the error queue instead of crashing the service
  - validator: a truncated file no longer crashes the orchestrator job preparation worker
  - ingest: a malformed header fails to the error queue; header buffering is bounded so a crafted length cannot exhaust memory
  - reencrypt: a malformed header is rejected and a panic in a gRPC handler no longer crashes the service
  - sync: a malformed stored header no longer crashes the service when reencrypting
  - api: header buffering of an inbox file is bounded

### Changed

- verify: an `error` file event is now written for every failed decrypting copy (for example a storage read error mid-stream), not only for a recovered panic, so the file no longer stays `archived` in `file_event_log` after being routed to the error queue

## [4.0.1] - 2026-09-24

### Fixed

- ingest, finalize: Large files no longer exceed `idle_in_transaction_session_timeout` and loop re-streaming; no storage I/O happens while a database transaction is open
  - ingest: register a file that is not known in the db (but present in the inbox) as "uploaded" in its own transaction before streaming, so a requeued message is retried
  - ingest: read the archived file size and write the "submitted" file event after the archive write
  - finalize: commit the backup in its own transaction before setting the accession ID
  - finalize: re-check the file status under the row lock so a cancel during the backup copy is not overwritten by "backed up" or "ready"
  - both: remove the freshly written archive/backup object when the database work fails before the commit is attempted

## [4.0.0] - 2026-09-21

### Added

- s3inbox: Allow forwarding of the [HeadObject action](https://docs.aws.amazon.com/AmazonS3/latest/API/API_HeadObject.html)
- api: add new API /dataset/{dataset_id} for getting state of a dataset
- api: add new endpoint /file/cancel for cancelling an ingested file.
- auth: `OIDC_ACRVALUES` for requiring an authentication context at OIDC login, e.g. two factor authentication.

### Changed

- finalize:
  - Migrate to Broker V2 package
  - Multiple completion messages may be published if finalize messages are consumed when file is already in ready
    - This is to address possible scenario where publish fails after commit during the setting of accession
  - Use db transactions to ensure correct state even if an error occurs.
- ingest:
  - Use db transactions during cancel and ingest actions and rollback if encounter error.
  - Requeue messages which could be expected to succeed on a retry.
  - Add a "error-queue-reason" header when sending messages to the error queue which can not be retried to record reason.
  - Update unit tests to use mocks of the db, and storage reader, writer instead of docker / temp directory.
    - Remove redundant unit tests which are covered by other tests, and remove unit tests which should be covered by integration tests.
  - Use log/slog for logging instead of logrus.
  - Wait for the handler that is running to finish on shutdown before closing the broker; a second signal skips the wait.
- Update remaining mocks to implement github.com/stretchr/testify/mock.Mock.
- database: add ErrUniqueViolation, ErrNotNullViolation, ErrForeignKeyViolation errors,
  - Add pq error code parsing for these in the Postgres implementation
- mapper: 
  - Update to use broker/v2 instead of broker (v1)
  - Add unit tests
- verify:
  - Update to use broker/v2 instead of broker (v1)
  - Add unit tests
- rotatekey:
  - Update to use broker/v2 instead of broker (v1)
  - Update unit tests to use mocks instead of docker 
  - Use transaction for write actions during message handling incase error for rollback
  - Remove dependency on config(v1) package, add required rotatekey related configuration to be registrated to config/v2
    - Changed
      - C4GH_ROTATEPUBKEYPATH -> TARGET_PUBLIC_KEY
      - GRPC_HOST + GRPC_PORT -> REENCRYPT_TARGET
      - GRPC_CACERT -> REENCRYPT_CA_CERT
      - GRPC_CLIENTCERT -> REENCRYPT_CLIENT_CERT
      - GRPC_CLIENTKEY -> REENCRYPT_CLIENT_KEY
      - GRPC_TIMEOUT -> REENCRYPT_TIMEOUT, also now a time.Duration instead of integer of seconds
      - BROKER_QUEUE -> SOURCE_QUEUE
      - BROKER_ROUTINGKEY -> ROUTING_KEY
      - BROKER_PREFETCHCOUNT -> BROKER_PREFETCH_COUNT
- intercept:
  - Update to use broker/v2 instead of broker (v1)
  - Refactor and add unit tests
  - Add configuration options for destination routing keys
- s3inbox:
  - Update to use broker/v2 instead of broker (v1)
  - Fix reuploads to publish the "remove" message before the "upload" messages, instead of after 
  - Update unit test to use mocks instead of docker containers
  - Add additional checks in detectS3RequestType, to reject additional s3 action not previously rejected but not supported
  - Remove dependency on config (v1) by moving required configuration registration to s3inbox/config
    - Env variable changes:
      - SERVER_JWTPUBKEYPATH -> SERVER_JWT_PUB_KEY_PATH
      - SERVER_JWTPUBKEYURL -> SERVER_JWT_PUB_KEY_URL
      - BROKER_ROUTING_KEY -> ROUTING_KEY
      - S3INBOX_CACERT -> S3INBOX_CA_CERT
- sync:
  - Update to use broker/v2 instead of broker (v1)
  - Add unit tests
  - Allow the remote configuration to be optional, and don't send http notifications if it is not configured
  - Do not hardcode the `/dataset` path when doing the http calls to the configured remote, instead rely on it being configured in the remote.url
- inbox project code:
  - **Breaking:** `storage.inbox.projectCode` and `storage.inbox.projectCodeDelimiter` are renamed to `inboxpath.project_code` and `inboxpath.project_delimiter`. A deployment that sets the old keys silently falls back to the stock inbox layout, so update the config before upgrading.
  - New `internal/inboxpath` package owns the layout: it registers both keys through `config/v2`, so they appear in `--help`, and carries `ResolveInboxPath`. Services call `inboxpath.Load()` once at startup to validate, then resolve paths without holding any config of their own.
  - `helper.ResolveInboxPath` and `helper.UnanonymizeFilepath` moved into that package, so `internal/config` no longer imports `internal/helper`. `helper.AnonymizeFilepath` stays where it is.
  - Only ingest, mapper and api validate the section now. finalize, verify and intercept never read it and no longer fail at startup on a malformed one.

### Fixed

- auth: report what the login provider refused. An OAuth 2 error redirect to `/oidc/login` carries an `error` instead of a `code`; the empty code was exchanged anyway and the user was told to clear their session cookies.
- Fixed downloading files by the `file_dataset.download_path` in the sda-download(v1) 
- broker/v2:
  - A handler that is already running when shutdown starts now gets `broker.shutdown_grace` (a duration, default `20s`) to finish and ack its message, instead of failing its publish with `context canceled`.
  - Cancel the consumer by its real tag on shutdown, without waiting for the server's reply; `Cancel("")` referred to a tag the client never registered, and waiting for the reply held the broker mutex while a slow or gone server never answered.
  - Do not start on a new delivery once shutdown has begun; the grace period is for the handler that was already running.
  - Do not reconnect after `Close()`, so a handler that outlives shutdown cannot publish a duplicate; `Close()` now takes the broker mutex.
  - `Alive()` makes one bounded reconnect attempt when the connection is down, so a service that only publishes recovers through its readiness probe instead of needing a restart; it answers within a few seconds and never waits behind another caller's dial.
  - `Publish` waits on a confirmation that belongs to that publish alone; on the shared `NotifyPublish` channel concurrent publishers, as in api, could get each other's ack or nack, and a confirmation nobody read within five seconds was dropped.
  - A reconnect attempt returns when its context is done even while the library is still in a handshake or channel open it cannot interrupt; the abandoned attempt closes what it opened.
  - The consumer tag is cut to fit AMQP's 255-byte limit for long queue names.
  - Reconnects are serialised on their own mutex and the dial no longer holds the broker state mutex, so `Close()` and `Alive()` are not blocked for the dial and handshake timeouts while a reconnect is in flight, two callers that both see a dead connection result in one dial, and the TCP dial and handshake follow the caller's context deadline.
  - `Close()` closes the connection with a deadline instead of closing each channel and waiting for the server's reply without one, so shutdown against a frozen server ends after a few seconds instead of the heartbeat timeout; a connection the server had already dropped is no longer reported as an error.
- s3 writer: don't panic or upload to an empty bucket name when every endpoint is full
- api: fix publishing to correct destination on POST /dataset/release/{datasetid}
- Populate slog log level from LOG_LEVEL configuration
- api: resolve the inbox path through the configured project-code layout again when deleting and downloading inbox files. The `gin` -> `net/http` rewrite in 3.1.75 reverted both call sites to the stock `UnanonymizeFilepath`, so on a deployment with `storage.inbox.projectCode` set they addressed a directory that does not exist: the download returned 500, and on an s3 inbox the delete reported success while leaving the file in place.

## [3.1.76] - 2026-07-15

### Added

- Added functionality to override the exposed download path for a file within a dataset
  - The file download path for a file in a dataset is set during the dataset creation(ie when a file is added to a dataset)
  - The download and download-v2 services will default to the submission file path if file download path is not set for a dataset
  - Updated [sda api swagger_v1.yml](cmd/api/swagger_v1.yml) DatasetCreate to allow caller to override the file download path in a dataset by the file accession
  - Updated [dataset-mapping schema](schemas/isolated/dataset-mapping.json) to allow propagation of the file download path per file accession
  - Added [new column to file_dataset table and bumped schema version to 25](../postgresql/migratedb.d/25_add_download_path_column_to_file_dataset.sql)

## [3.1.75] - 2026-07-08

### Added

- Standalone config package: `/cmd/api/config/config.go` to handle configuration for the `api` service 
- Shared mock packages `/mocks` that hold mock implementations of `database.go` and `broker.go` to be used for unit testing

### Changed

- `api.go` to use `v2/broker` package
- `api.go` to use `net/http` instead of `gin-gonic/gin` for routing
- `api_test.go` to make use of interfaces for `broker.go` and `database.go` to be able to run tests in isolation without docker instances of those services
- `api_test.go` to run table-driven test cases for each handler / endpoint

## [3.1.74] - 2026-06-22

### Changed

- Updated the sda-api `dataset/create` API to not reject requests if the requested files belong to different users.
- Updated [sda api swagger_v1.yml](cmd/api/swagger_v1.yml) to not specify user in the DatasetCreate as it is no longer needed.
- Updated sda-download to handle file downloads when a file exists in multiple datasets. Allows file download if user has a visa for at least one dataset the file is present in.

## [3.1.73] - 2026-06-16

### Added

- Configurable project-code inbox paths: `storage.inbox.projectCode` and
  `storage.inbox.projectCodeDelimiter` reconstruct the physical per-user inbox directory
  (`<projectCode><delimiter><username>/...`) from an anonymized submission path. Defaults are
  empty, so the stock inbox layout is unchanged.

### Fixed

- Ingest: a file first registered by the ingest service (the non-s3inbox `status ""` path) was
  written to the database but never archived. Restored reading the submission file path (not the
  broker correlation id) and the fall-through to archive after registration.

## [3.1.72] - 2026-05-29

### Fixed

- Fixed Unhandled error linter issues in sda/download

## [3.1.71] - 2026-05-25

- Started keeping a changelog after this version.
