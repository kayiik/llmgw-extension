# llmgw-extension (Private Companion Sidecar)

Stateless, custody-free companion daemon for `llm-gateway`.

It encapsulates integrations that rely on client impersonation, undocumented upstream protocols, or non-standard token exchanges:

1. **OpenAI Codex** (`openai_codex`): ChatGPT backend API, device code flow, PKCE token exchange & rotation.
2. **Google Antigravity** (`google_antigravity`): Cloud Code Assist `v1internal` API, browser OAuth, project resolution.
3. **GitHub Copilot** (`github_copilot`): GitHub session token exchange, device flow, `vscode-chat` client emulation.
4. **Edge TTS** (`edge_tts`): Read-aloud websocket client, SSML generation, Sec-MS-GEC signing.
5. **OpenCode Zen Anonymous** (`opencode_zen_anonymous`): experimental anonymous transport reproducing a CLI-shaped request observed to succeed on free models. Upstream shape may drift and refusals surface as HTTP 403 `FreeTierError`. See [Zen access findings](pkg/providers/zen/ACCESS.md).
6. **Anthropic Setup Token** (`anthropic_setup_token`): accepts a supplied Claude Code setup token for native Messages requests. This adapter does not initiate browser OAuth or refresh tokens; public Anthropic API-key connections belong to the gateway.

---

## Architecture

- **Stateless:** The daemon does not persist caller/account credentials or configuration and has no SQLite database. Its source and binary include publicly distributed OAuth application metadata. The optional host GitHub login is described below.
- **HTTP + SSE API:** Uses port `18888`, binding to loopback by default for local binaries and `0.0.0.0` in the container. Requests require the shared secret when a nonempty `LLMGW_EXTENSION_SECRET` or `-secret` is configured, as in the examples below. A daemon bound to a non-loopback address refuses to start without one — set a secret, or bind loopback (`-host 127.0.0.1`); there is no opt-out. A loopback-only daemon without a secret still starts, with a warning, so local development does not need one.
- **Gateway Delegator:** `llm-gateway` delegates calls to the extension when configured.

---

## Antigravity sign-in

In the current working source, standard sign-in uses the distributed native-application OAuth profile from
[cortexkit/antigravity-auth](https://github.com/cortexkit/antigravity-auth/blob/a97f9055017f3c1546afbfe61a19d50b428be3d8/packages/core/src/constants.ts)
([MIT notice](pkg/providers/antigravity_oauth_profile.LICENSE)). No application
registration or client ID is required from the user. Runtime client flags/env
and non-empty per-start `client_id` / `client_secret` params override the defaults;
a different custom client ID does not inherit the bundled application's secret.

The existing `manual` OAuth API returns a browser authorization URL with PKCE.
The default callback is `http://localhost:51121/oauth-callback`. A browser caller
can handle the callback; on a headless host, open the URL in another browser and
copy the redirected localhost URL's code back to the caller for exchange (even
if that browser cannot reach a local listener). The caller owns browser launch,
callback capture/state validation and code submission. This is an authorization
code flow, not a device-authorization grant. `redirect_uri` params take precedence
over the request's redirect URI for custom clients.

These defaults include local implementation changes; the published artifacts
listed below are not evidence that they contain the same source.

### Antigravity allowance evidence (optional operation)

The internal best-effort parser/reader in `pkg/providers/antigravity_quota.go`
recognizes per-model `quotaInfo.remainingFraction` (dimensionless, 0–1) and
`resetTime` (RFC 3339) from the existing `fetchAvailableModels` response.
Evidence is scoped to the requested project/model and local observation time;
it is not a token balance, RPM cap, billing credit or admission decision. The
undocumented response shape is not a guaranteed upstream contract.

Absent, invalid or failed collection stays unknown; a measured zero remains
distinct from missing evidence. Valid fields survive malformed siblings. Rows
whose valid reset has already arrived are omitted; observation time alone does
not establish freshness, and no TTL is assumed when reset is unknown. The parser
can consume an already-fetched catalog; the optional reader uses the existing
control-plane request without discovery, refresh or retries.

Collection is not wired into catalog/inference, polling or routing.
`GET /extension/v1/google_antigravity/allowance` exposes the optional observation
operation using the normal daemon authorization and per-request credential headers.
It requires an existing access token and project metadata; it does not discover a
project or refresh tokens. The response is `status: observed|unknown` with qualified
model/project observations, local `observed_at`, optional `remaining_fraction` and
optional `reset_at`. Missing fields remain absent and measured zero survives.
Unsupported providers return 404; optional collection failures return unknown
without exposing raw provider errors. The Gateway decides how to store and display
this advisory evidence. No model catalog field, mandatory provider interface or
automatic admission policy is added.

## Releases

The extension follows semantic versioning. Release tags use `vMAJOR.MINOR.PATCH`;
container tags omit the leading `v`.

- Native binaries and checksums: the repository's GitHub Releases page.
- Container: `ghcr.io/kayiik/llmgw-extension:0.0.9`.
- Runtime identity: `llmgw-extension version`.

The repository and container are private. Authenticate with GitHub before
downloading either one.

### Compatibility for 0.0.9

- `llm-gateway 0.0.4` or later; the current matching release is `0.0.15`. The gateway forwards the Codex OAuth client
  its operator configures, sends Codex Responses requests natively, and sends
  each provider's timeout, which this release applies to the provider;
  without one, a provider's answer may take 300 seconds to begin and pause as
  long between two reads. From `llm-gateway 0.0.2` the gateway also sends
  GitHub Copilot a Chat Completions request's `response_format`, and from
  `llm-gateway 0.0.3` it does so for a model Copilot serves over Responses
  too. From `llm-gateway 0.0.4` the gateway adds this daemon as an extension,
  with its address and shared secret, instead of reading
  `LLMGW_EXTENSION_URL` and `LLMGW_EXTENSION_SECRET`; sends OpenAI Codex and
  Google Antigravity a `response_format` too, which this release sends as
  their structured output; and marks a daemon older than this release as
  needing an update
- `llmgw-core 0.0.8`
- `llm-provider-auth 0.0.3`
- `llm-translate 0.0.10`

See the repository's GitHub Releases page for release contents. The image and
dependency pins above describe the checked-in release examples, not a snapshot
of uncommitted working-source changes. Integration builds using local module
bindings must record those bindings separately; published pins alone do not
reproduce that source.

## Running with Docker (Both Gateway & Extension)

The included `docker-compose.yml` runs version-pinned gateway and extension
containers side-by-side on an internal bridge network:

```bash
# 1. Start both services. Keep the three values: the gateway refuses to start
#    with a different encryption key once it has stored a secret with it.
export LLMGW_EXTENSION_SECRET="$(openssl rand -hex 32)"
export LLMGW_API_KEY="$(openssl rand -hex 32)"
export LLMGW_CREDENTIAL_ENCRYPTION_KEY="$(openssl rand -base64 32)"
docker login ghcr.io
docker compose up -d

# 2. Wait for the gateway (port 8787)
curl http://localhost:8787/health

# 3. Add the daemon to the gateway as an extension
curl -fsS http://localhost:8787/admin/api/extensions \
  -H "Authorization: Bearer $LLMGW_API_KEY" \
  -H 'Content-Type: application/json' \
  -d "{\"name\":\"Compose daemon\",\"url\":\"http://extension:18888\",\"secret\":\"$LLMGW_EXTENSION_SECRET\"}"
```

Instead of step 3, you can sign in to the console at `http://localhost:8787`
with `LLMGW_API_KEY` and use **Providers → Extensions → Add extension**, with
the address `http://extension:18888` and the same secret.

The gateway reaches the extension at `http://extension:18888` inside the container network. Only the gateway's port `8787` is published to the host.

---

## Running as Local Binaries

### 1. Build and Run the Extension
```bash
go build -o llmgw-extension ./cmd/llmgw-extension
./llmgw-extension version
export LLMGW_EXTENSION_SECRET="$(openssl rand -hex 32)"
./llmgw-extension -port 18888
```

### 2. Add It to the Gateway
From `llm-gateway 0.0.4`, the gateway no longer reads `LLMGW_EXTENSION_URL` or
`LLMGW_EXTENSION_SECRET`. Add the daemon as an extension instead, in the
gateway's console under **Providers → Extensions → Add extension**, with the
address `http://127.0.0.1:18888` and the same secret, or with its admin API:

```bash
curl -fsS http://127.0.0.1:8787/admin/api/extensions \
  -H "Authorization: Bearer $LLMGW_API_KEY" \
  -H 'Content-Type: application/json' \
  -d "{\"name\":\"Local daemon\",\"url\":\"http://127.0.0.1:18888\",\"secret\":\"$LLMGW_EXTENSION_SECRET\"}"
```

The gateway stores the secret encrypted, so it needs
`LLMGW_CREDENTIAL_ENCRYPTION_KEY`. Earlier gateways read the two variables
above instead.

### GitHub Copilot and the Host's GitHub Login
A Copilot request that carries no credential is refused. With
`-copilot-gh-cli`, or `LLMGW_EXTENSION_COPILOT_GH_CLI=true`, the daemon answers
it with its host's GitHub CLI login (`gh auth token`) instead, so anyone who
can reach the daemon acts as that GitHub user. Turn it on only for a daemon
that you alone can reach.
