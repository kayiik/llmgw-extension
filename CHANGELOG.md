# Changelog

## 0.0.3 — 2026-10-12

- Sends a model GitHub Copilot serves over Responses a Chat Completions
  request's `response_format` as its `text.format`, so that model also
  answers in the structure the request asks for. Gateways from `llm-gateway
  0.0.3` send the field for these models.
- Builds on `llmgw-core 0.0.2` and `llm-translate 0.0.2`, which carry
  `response_format` and `text.format` between Chat and Responses.

## 0.0.2 — 2026-10-12

- Sends GitHub Copilot a Chat Completions request's `response_format`, so a
  request for a JSON object or a JSON schema is answered in that structure
  instead of in free text. A model Copilot serves over Responses is still
  served without it, and the loss is reported. Gateways from `llm-gateway
  0.0.2` send the field; earlier ones refuse such a request.

## 0.0.1 — 2026-10-09

- Serves the `llmgw-core/extension` protocol with shared-secret authentication.
- Provides OpenAI Codex, Google Antigravity, GitHub Copilot, Edge TTS,
  OpenCode Zen Anonymous, and Anthropic Setup Token integrations.
- Applies gateway-supplied provider timeouts to invoke and stream requests,
  serves Codex Responses requests, and keeps GitHub Copilot device sign-in
  polling pending until GitHub answers conclusively.
- Publishes version-identifiable native binaries, SPDX SBOMs, checksums, and
  a Linux amd64/arm64 container image for the current release line.
