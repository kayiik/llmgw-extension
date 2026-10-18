# Changelog

## Unreleased

- Marks anonymous OpenCode Zen as experimental and explains upstream inference
  refusals separately from catalog discovery or extension reachability. HTTP 403
  and safe identifier diagnostics remain intact; refusals remain terminal.
- Restores anonymous Zen inference by sending the request shape the free tier
  currently admits: CLI user agent, session identity headers with a structural
  descending session ID, streaming, and a `read` function tool. Admission
  preserves caller instructions, messages, tools, and tool choice; the read
  tool is added only when the caller offers none, and the CLI's own title
  request is sent unchanged. Anonymous access remains experimental and subject
  to upstream drift. See
  [Zen access findings](pkg/providers/zen/ACCESS.md) for the observed contract,
  limits, key-backed migration recommendations, and protocol follow-up.

## 0.0.4 — 2026-10-13

- Is added to `llm-gateway 0.0.4` as an extension, with its address and
  shared secret, in the gateway's console or admin API; that gateway no
  longer reads `LLMGW_EXTENSION_URL` and `LLMGW_EXTENSION_SECRET`, and marks
  a daemon older than this release as needing an update. The Compose example
  runs gateway 0.0.4, gives it the administrator key and encryption key that
  needs, and adds this daemon to it.
- Stops answering a GitHub Copilot request that carries no credential with
  the daemon host's GitHub CLI login (`gh auth token`). Such a request is now
  refused, so a caller who can reach the daemon no longer acts as that GitHub
  user. `-copilot-gh-cli`, or `LLMGW_EXTENSION_COPILOT_GH_CLI=true`, turns the
  fallback back on.
- Serves a GitHub Copilot model over Responses when Copilot refuses it over
  Chat Completions as `unsupported_api_for_model`, as it serves a model whose
  catalog row lists only Responses, and routes the model that way from then
  on. A daemon that has not listed the Copilot catalog since it started no
  longer fails Chat Completions, Messages and translated Responses requests
  for such a model until the catalog is synced.
- Sends OpenAI Codex a Chat Completions request's `response_format` asking for
  a JSON object or a JSON schema as the Responses `text.format`, so Codex
  answers in that structure instead of refusing the request.
- Sends Google Antigravity a `response_format` asking for JSON as Gemini's
  structured output, `responseMimeType` and the schema as `responseJsonSchema`,
  instead of answering without the structure.
- Lists only Chat Completions for Google Antigravity, which is all the daemon
  serves for it, instead of advertising image generation it refused.
- Cuts off a stream whose provider fails after the answer has begun, so the
  gateway reports it broken off instead of passing a truncated answer on as
  complete, and sends a stream's losses in its answer's headers, as an
  invoke's are sent.
- Records a GitHub Copilot sign-in without an expiry; it was stamped as
  expired in 1970.
- Gives a caller 10 seconds to send its request headers and closes connections
  left idle for two minutes, compares the shared secret in constant time,
  answers every refusal in JSON, lists its providers in a stable order, names
  the bound address in the warning it logs without a secret, and no longer
  prints secrets taken from the environment in `-h`.
- Builds on `llmgw-core 0.0.3`.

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
