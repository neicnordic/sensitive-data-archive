# Changelog - sda-svc Helm Chart

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- `global.oidc.audiences`: the JWT audiences (`aud`) that api, s3inbox and download v2 accept; it defaults to `global.oidc.id` and `global.auth.jwtAudience`, and rendering fails when neither `global.oidc.audiences` nor `global.oidc.id` is set
- `global.auth.jwtAudience`: the audience that auth sets on the tokens it resigns, defaulting to `global.oidc.id`

### Changed
- api, s3inbox and download v2 reject tokens whose `aud` does not contain one of `global.oidc.audiences`, so tokens issued for other OIDC clients no longer work; tokens resigned by auth before the upgrade carry no `aud`, so users must log in again
  - with `global.vaultSecrets`, add `auth.allowed_audiences` to the api and s3inbox configuration, `jwt.allowed_audiences` to the download v2 configuration and `auth.jwt.audience` to the auth configuration yourself
- `global.downloadV2.audit.required` defaults to `true`, so download v2 writes audit events unless it is set to `false`; with `global.environment: production`, `false` stops the service from starting
  - `helm upgrade --reuse-values` keeps the old default (`false`) for releases installed from 5.1.0 or earlier; set `global.downloadV2.audit.required: true` explicitly or upgrade with `--reset-then-reuse-values`

### Removed
- `global.downloadV2.auth.allowOpaque`: download v2 no longer accepts opaque (non-JWT) access tokens

## [5.1.0] - 2026-11-03

### Added
- Add observability configuration options
  - `global.observability` Observability related variable configuration
    - Propagate `global.observability.env` values as environment variables to the applications, see https://opentelemetry.io/docs/specs/otel/configuration/sdk-environment-variables/ for available environment variables.
    - Add container and service ports if prometheus metrics exporter configured
  - Add `.Values.global.networkPolicy.prometheusNamespace` and `.Values.global.networkPolicy.prometheusPodLabelMatch` to configure which namespaces && pods are allowed to call prometheus ports on application if enabled
  - Add `global.observability.serviceMonitor` configurations to allow enabling prometheus service monitors to be deployed for the applications
    - Requires the [prometheus operators](https://github.com/prometheus-operator/prometheus-operator) CRDs to exist in the cluster prior to the helm install/upgrade
    - Requires `.Values.global.observability.env.OTEL_METRICS_EXPORTER` to be configured to "prometheus"
  - Add `.Values.global.networkPolicy.otlpNamespace`, and `.Values.global.networkPolicy.otlpPodLabelMatch` to configure where applications are allowed to export otlp traces to if network policy creation and otlp trace exporting is enabled
    - Note, the created network policy only allows the default OTLP ports: 4317, and 4318, if other custom ports are used, another network policy needs to be applied to allow these ports

### Fixed
- Fixed spec.selector.matchLabels on the [mapper-deploy.yaml](templates/mapper-deploy.yaml) to follow same naming convention as all other, which is immutable so an existing deployment will require manual deletion of the mapper deployment before upgrade

### Changed
- Bump default sda app version -> v4.1.0

## [5.0.1] - 2026-09-24

### Fixed
- Populate backup storage in ingest if backupArchive storage configuration configured

### Changed
- Bump default sda app version -> v4.0.1

## [5.0.0] - 2026-09-21

### Added

- `global.oidc.acrValues` to require an authentication context at OIDC
  login, e.g. `https://refeds.org/profile/mfa` to enforce login with a
  second factor.
- Add global.sync.enabled to control if the sync service is to be enabled and deployed instead of relying on that global.sync.remote.host is set

### Changed

- Bump default sda app version -> v4.0.0
- Populate broker_v2 config for finalize
- Populate broker_v2 config for mapper
- Populate broker_v2 config for verify
- Populate broker_v2 config for rotatekey
- Populate broker_v2 config for intercept
- Populate broker_v2 config for s3inbox
- Populate broker_v2 config for sync
- Update global.sync.remote configuration to specify url instead of host and port, and for remote configuration to be optional

## [4.0.0] - 2026-08-26

### Changed

- Replace flat scalar storage keys with nested `s3:` and `posix:` lists
  on `global.archive`, `global.backupArchive`, `global.inbox`, and
  `global.sync.destination`, unlocking multi-endpoint storage
  configurations.
- Move quota fields (`maxBuckets`, `maxObjects`, `maxSize`) into each
  list entry. `locationBrokerCacheTTL` stays at backend level but is
  now rendered at config-file root (fixes pre-existing bug where the
  service silently ignored the value).
- Move POSIX k8s volume backing into each posix list entry under a
  `volume:` block. Pod volumes renamed: `archive` → `archive-0`,
  `backup` → `backup-archive-0` (note lowercase), `inbox` → `inbox-0`.
- DOA (legacy Java service) reads index 0 of the new lists.

### Added

- Multi-endpoint storage support for S3 and POSIX backends.
- POSIX `sync-dest-0` volume for sync destinations.
- DOA multi-endpoint fail-fast guard: `doa.enabled: true` with more
  than one archive endpoint fails at render time.

### Removed

- `storageType` selector. Rendering is driven by list presence.

See `MIGRATION-4.0.md` for upgrade instructions and examples.

Closes #2387.

## [3.4.4] - 2026-07-22

### Changed

- Update api secret template to populate expected configs as per sda v3.1.75 using broker/v2, etc
- Bump default sda appVersion -> v3.1.76

## [3.4.3] - 2026-05-29

### Changed

- Bump default appVersion -> v3.1.72

## [3.4.2] - 2026-05-25
- Started keeping a changelog after this version.
