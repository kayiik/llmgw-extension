# llmgw-extension (Private Companion Sidecar)

Stateless, custody-free companion daemon for `llm-gateway`.

It encapsulates integrations that rely on client impersonation, undocumented upstream protocols, or non-standard token exchanges:

1. **OpenAI Codex** (`openai_codex`): ChatGPT backend API, device code flow, PKCE token exchange & rotation.
2. **Google Antigravity** (`google_antigravity`): Cloud Code Assist `v1internal` API, browser OAuth, project resolution.
3. **GitHub Copilot** (`github_copilot`): GitHub session token exchange, device flow, `vscode-chat` client emulation.
4. **Edge TTS** (`edge_tts`): Read-aloud websocket client, SSML generation, Sec-MS-GEC signing.
5. **OpenCode Zen Anonymous** (`opencode_zen_anonymous`): experimental anonymous transport reproducing the CLI-shaped request the free tier admits. Upstream shape may drift and refusals surface as HTTP 403 `FreeTierError`. See [Zen access findings](pkg/providers/zen/ACCESS.md).
6. **Anthropic Setup Token** (`anthropic_setup_token`): Claude Code subscription OAuth bearer tokens.

---

## Architecture

- **Stateless:** Extension holds zero secrets on disk, zero SQLite databases, and zero persisted configuration.
- **Loopback API:** Exposes HTTP + SSE on port `18888` protected by a shared secret (`LLMGW_EXTENSION_SECRET`).
- **Gateway Delegator:** `llm-gateway` delegates calls to the extension when configured.

---

## Releases

The extension follows semantic versioning. Release tags use `vMAJOR.MINOR.PATCH`;
container tags omit the leading `v`.

- Native binaries and checksums: the repository's GitHub Releases page.
- Container: `ghcr.io/kayiik/llmgw-extension:0.0.4`.
- Runtime identity: `llmgw-extension version`.

The repository and container are private. Authenticate with GitHub before
downloading either one.

### Compatibility for 0.0.4

- `llm-gateway 0.0.1` or later; the gateway forwards the Codex OAuth client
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
- `llmgw-core 0.0.3`
- `llm-provider-auth 0.0.1`
- `llm-translate 0.0.2`

See [CHANGELOG.md](CHANGELOG.md) for the release contents.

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
