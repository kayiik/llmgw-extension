# Changelog

## 0.0.1 — 2026-10-09

- Serves the `llmgw-core/extension` protocol with shared-secret authentication.
- Provides OpenAI Codex, Google Antigravity, GitHub Copilot, Edge TTS,
  OpenCode Zen Anonymous, and Anthropic Setup Token integrations.
- Applies gateway-supplied provider timeouts to invoke and stream requests,
  serves Codex Responses requests, and keeps GitHub Copilot device sign-in
  polling pending until GitHub answers conclusively.
- Publishes version-identifiable native binaries, SPDX SBOMs, checksums, and
  a Linux amd64/arm64 container image for the current release line.
