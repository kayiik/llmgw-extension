# Changelog

Operator-facing changes to llmgw-extension. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Release artifacts, image digests and published notes remain on the
[releases page](https://github.com/kayiik/llmgw-extension/releases).

## [Unreleased]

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
  `llm-gateway` 0.0.11, `llmgw-core` 0.0.7, `llm-translate` 0.0.7,
  `llm-provider-auth` 0.0.2. A CI check (`scripts/check-pins.sh`, in the
  `definitions` job) now fails when the pins in README.md,
  docker-compose.yml, and go.mod disagree, or when the extension pin
  lags the latest release.

## [0.0.8] - 2026-12-07

### Fixed

- Cleared the govulncheck failures: brotli 1.0.6 → 1.2.7,
  klauspost/compress 1.17.4 → 1.20.2, gorilla/websocket →
  1.5.4-0.20240701034025-d67f41855da4, Go 1.27.3 → 1.27.4, plus indirect
  `golang.org/x/net` v0.38.0.

### Changed

- `llm-translate` v0.0.6 → v0.0.7, and Dependabot minor/patch bumps.
