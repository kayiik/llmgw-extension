# Changelog

Operator-facing changes to llmgw-extension. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Release artifacts, image digests and published notes remain on the
[releases page](https://github.com/kayiik/llmgw-extension/releases).

## [Unreleased]

### Changed

- The documented version pins track the latest family releases:
  extension 0.0.10, `llm-gateway` 0.0.17, `llmgw-core` 0.0.9,
  `llm-translate` 0.0.10, `llm-provider-auth` 0.0.3. The extension
  now builds on `llmgw-core` v0.0.9.

## [0.0.10] - 2026-12-11

### Added

- A request body must now arrive within a minute of its headers, for
  invoke, stream, refresh and OAuth calls alike. A caller that stalls or
  trickles its body past that is cut off and answered as a failed or
  invalid body, instead of holding its connection and handler indefinitely
  under the size caps alone. The deadline is cleared once the body is in,
  so a stream that runs longer is not cut.

### Changed

- The documented version pins are current again after the family
  release round: extension 0.0.10, `llm-gateway` 0.0.16, `llmgw-core`
  0.0.8, `llm-translate` 0.0.10, `llm-provider-auth` 0.0.3. The
  extension now builds on `llmgw-core` v0.0.8 and
  `llm-provider-auth` v0.0.3.

### Fixed

- The release pipeline is resumable: a probe job that can see draft
  releases decides new-release versus resume, an existing version
  image is reused when its labels prove it is this release's image,
  and publication stages or reuses the draft by release id, binds the
  tag in the publish call, and uses the curated CHANGELOG section as
  the notes. Previously any failure after the image push wedged the
  release on its own immutable image tag. CI now builds the container
  image and smokes it, and runs semantic workflow-wiring checks
  (including Dockerfile builder versus `go.mod` pin consistency, the
  v0.0.9 failure) with self-tests against the pre-fix shapes. The pin
  lag check reads the latest published release and fails closed in
  CI. No operator action; the daemon itself is unchanged.

## [0.0.9] - 2026-12-11

### Fixed

- CI runs on pushes to `main` again: the push trigger was removed in
  `6a99162`, so merges to `main` had no CI run until it was restored
  alongside the pull-request trigger (#22). No operator action.

- The OpenCode Zen catalog client no longer shares the process-wide
  default HTTP transport, and it resolves the ambient proxy fresh on
  every request instead of once per process: the standard library
  caches the proxy environment after its first use, so a daemon
  started while the proxy was mid-restart kept a stale proxy for its
  whole lifetime while fresh processes read the current environment
  and succeeded — the verified mechanism behind the one wedged catalog
  fetch that only a restart cleared. A failed catalog fetch now also
  reports which stage stalled — resolving the host, connecting, the
  TLS handshake, or waiting for response headers — with the proxy it
  used and how long it ran, so the next wedged fetch reads as client,
  proxy, or upstream instead of only a 10-second timeout. The catalog
  client itself is unchanged in budget: 10 seconds overall, with a
  5-second dial, a 5-second TLS handshake, and an 8-second wait for
  response headers. No operator action (#20).
- Anonymous OpenCode Zen requests no longer fail outright on a host
  without direct egress: when the direct connection fails before any
  request byte is sent, the same anonymous-shaped request is retried
  once through the ambient proxy, still with the Bun TLS profile, and
  the two failures are reported together when both paths fail. A
  response of any kind is never retried. Anonymous inference now also
  fails promptly on a hung upstream instead of waiting out the
  gateway's 300-second extension default: the wait for an answer to
  begin, and between reads, is capped at 120 seconds for anonymous
  Zen only. Keyed requests are unchanged. A failed anonymous catalog
  read still publishes nothing: models are only listed from the
  anonymous catalog, never from the models.dev snapshot alone (#18).

### Changed

- A daemon bound to a non-loopback address now refuses to start without a
  shared secret (`-secret` or `LLMGW_EXTENSION_SECRET`); previously it
  only logged a warning and served any caller unauthenticated. A
  loopback-only daemon without a secret still starts, with a warning.
  There is no opt-out: set a secret, or bind loopback.
- Inbound request bodies are capped: invoke/stream at 64 MiB, refresh and
  OAuth JSON bodies at 1 MiB. Oversized bodies are refused with 413
  before any provider runs.
- The documented version pins are current again: extension 0.0.8,
  `llm-gateway` 0.0.11, `llmgw-core` 0.0.7, `llm-translate` 0.0.10,
  `llm-provider-auth` 0.0.2. The extension now runs on
  `llm-translate` v0.0.10; v0.0.9 was adopted in #17 but never
  recorded — the line above still said 0.0.7. The CI pin check
  (`scripts/check-pins.sh`, in the `definitions` job) now fails when
  a dependency pin lags the latest release, as well as when the pins
  in README.md, docker-compose.yml, and go.mod disagree or the
  extension pin lags the latest release.

### Dependencies

- `golang.org/x/net` v0.38.0 → v0.57.0, and indirect
  `golang.org/x/text` v0.40.0, `golang.org/x/crypto` v0.36.0 →
  v0.54.0, `golang.org/x/sys` v0.31.0 → v0.47.0 (#20).
- Go 1.27.5 (go directive, from 1.27.4) and `golang.org/x/net`
  v0.57.0 → v0.64.0, with `golang.org/x/crypto` v0.60.0,
  `golang.org/x/sys` v0.50.0 and `golang.org/x/text` v0.44.0 (#22):
  fixes the reachable vulnerabilities `govulncheck` reported under
  Go 1.27.4 / x/net v0.57.0 (GO-2026-7038, GO-2026-7049,
  GO-2026-7051, GO-2026-7052).

## [0.0.8] - 2026-12-07

### Fixed

- Cleared the govulncheck failures: brotli 1.0.6 → 1.2.7,
  klauspost/compress 1.17.4 → 1.20.2, gorilla/websocket →
  1.5.4-0.20240701034025-d67f41855da4, Go 1.27.3 → 1.27.4, plus indirect
  `golang.org/x/net` v0.38.0.

### Changed

- `llm-translate` v0.0.6 → v0.0.7, and Dependabot minor/patch bumps.
