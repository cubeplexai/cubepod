# CEP-0032: Declarative Local-to-mTLS Forwarders on `cubepod-egress` (`localForwards`)

- **Status**: `implemented`
- **Target Version**: `v0.8.3`
- **Authors**: CubePod Maintainers
- **Created**: 2026-12-07
- **Tracking Issue**: [#187](https://github.com/cubeplexai/cubepod/issues/187)

## Summary

Add a generic, declarative `localForwards` capability to `EgressConfig` (`PodTemplate.spec.egress.localForwards`) so `cubepod-egress` can forward loopback HTTP requests from inside the sandbox pod over the sandbox's existing per-pod mTLS identity (`certFile`, `keyFile`, `caFile`) to configured control-plane HTTPS endpoints.

This keeps control-plane-specific protocols (such as CubePlex Code Mode's `/api/v1/internal/context/dispatch` and `x-codemode-*` headers) completely outside CubePod.

## Motivation

Higher-level platforms running on CubePod sometimes need sandboxed scripts to invoke control-plane APIs authenticated by the pod's verified mTLS client certificate (`CN = <sandbox_id>`). Mounting the mTLS private key into the main sandbox container would break the zero-trust boundary (any sandbox process could forge requests or read the private key). Routing through `cubepod-egress` keeps the mTLS keypair isolated in the sidecar while exposing only a loopback HTTP listener to the sandbox.

Hardcoding CubePlex paths or headers in `cubepod-egress` would couple CubePod to a single consumer. A declarative `localForwards` list solves this cleanly as a platform primitive.

## Goals & Non-Goals

- **Goals**:
  - Declare `localForwards` on `PodTemplate.spec.egress` (`EgressConfig`).
  - Enforce loopback-only bind addresses (`127.0.0.1`, `::1`, `localhost`).
  - Enforce HTTPS-only upstream targets (`targetUrl` or `targetPath` resolved against `exchangeUrl`).
  - Cap request body size (`maxBodyBytes`, default `4 MiB`) and restrict forwarded headers (`forwardHeaders`, plus `Content-Type`).
  - Fail closed when mTLS credentials are missing or configuration is invalid.
- **Non-Goals**:
  - Hardcoding any control-plane route names, nonce headers, or payload schemas in CubePod.
  - Modifying `NetworkPolicySpec` or DNS/nftables filtering for loopback traffic.

## Design

### CRD / API (`api/v1alpha1`)

```go
type LocalForwardSpec struct {
	Listen         string   `json:"listen"`
	TargetPath     string   `json:"targetPath,omitempty"`
	TargetURL      string   `json:"targetUrl,omitempty"`
	MaxBodyBytes   int64    `json:"maxBodyBytes,omitempty"`
	ForwardHeaders []string `json:"forwardHeaders,omitempty"`
}
```

Added as `LocalForwards []LocalForwardSpec` (`json:"localForwards,omitempty"`) on `EgressConfig`.

### Controller (`pkg/controller/manifests.go`)

When `tpl.Egress.Enabled` and `len(tpl.Egress.LocalForwards) > 0`, the controller serializes `tpl.Egress.LocalForwards` as JSON into `CUBEPOD_EGRESS_LOCAL_FORWARDS` on the `cubepod-egress` sidecar container.

### Sidecar (`pkg/egress/local_forward.go`, `cmd/cubepod-egress/main.go`)

1. Parse `CUBEPOD_EGRESS_LOCAL_FORWARDS` (or `--local-forwards`).
2. Fail closed (`os.Exit(1)`) if any forwarder is configured without mTLS (`tlsConfig == nil`), with a non-loopback `listen` address, duplicate `listen`, invalid/non-HTTPS target, or both/neither of `targetPath` and `targetUrl`.
3. Start one `http.Server` per forwarder using a shared `*http.Client` configured with `tlsConfig` (client keypair + Vault CA).
4. Enforce `maxBodyBytes` (HTTP `413` on oversized bodies, `400` on invalid reads), filter headers to `forwardHeaders` + `Content-Type`, forward the request over mTLS, and return `502` on upstream transport failure.

## Security & Test Plan

- Loopback-only binding prevents off-pod access to the unauthenticated local HTTP port.
- mTLS private key stays exclusively in `cubepod-egress`.
- Unit tests in `pkg/egress/local_forward_test.go` and `pkg/controller/reconciler_test.go` cover validation, header filtering, body caps, mTLS forwarding, and controller env injection.
