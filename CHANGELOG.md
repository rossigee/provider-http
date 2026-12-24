# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.4.5] - 2026-12-25

### Fixed
- Request and DisposableRequest connectors return an error when `providerConfigRef` is missing instead of panicking on a nil dereference.
- Secret injection refuses a `secretRef.namespace` that differs from the owning resource's namespace.
- `Set-Cookie`, `Authorization`, `Proxy-Authorization`, and `WWW-Authenticate` are no longer written into managed-resource status.
- Leader election ID is `crossplane-leader-election-provider-http` (was the template leftover, which collided with other providers).
- Webhook TLS cert dir is taken from `WEBHOOK_TLS_CERT_DIR`.

### Changed
- Built with Go 1.27.5.
- Go module dependencies updated. `k8s.io/kube-openapi` remains pinned to the last `structured-merge-diff/v6`-compatible commit. `crossplane-runtime/v2` stays on the rossigee fork `v2.5.0-dev-5`.

## [1.4.3] - 2026-11-12

### Changed
- Built with Go 1.27.4 (previously 1.27.3).

### Breaking

- Request and DisposableRequest are now namespaced and served from
  `request.http.m.crossplane.io/v1beta1` and
  `disposablerequest.http.m.crossplane.io/v1beta1`. ProviderConfig is unchanged.
  Orphan existing Requests before removing the old CRDs, since deleting a
  Request sends a remote call. See
  [docs/migration-namespaced-requests.md](docs/migration-namespaced-requests.md).

## [1.4.1] - 2026-09-24

### Changed
- **Dependencies**: Refreshed Go, Crossplane, and provider dependencies for the v2.5.0 release baseline.
- **Release publishing**: Restricted publishing to exact SemVer tags at the current `origin/master`, built and published `linux_amd64` and `linux_arm64` xpkg files, aliased `latest`, verified equal digests and both architectures, and used GitHub token authentication without OIDC claims.
