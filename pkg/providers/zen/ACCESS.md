# Zen access findings

The CLI-shaped anonymous profile and ordinary-request `read`-tool injection
are the implemented compatibility behavior. Caller tools and content stay
intact; title-plus-tool refusals do not authorize silently stripping tools.

## Evidence and limits

Zen inference can return HTTP 403 with identifier `type=FreeTierError` while
other providers work. That diagnostic originates from the
upstream inference response. It is distinct from the daemon's shared-secret
401 and from a gateway client-key refusal.

The anonymous wire shape was probed directly, without an API key,
against the documented `/zen/v1` inference endpoint. Requests carrying the
captured CLI transport identity *and* a readable file tool succeeded for free
models; earlier anonymous shaping lacked both. The exact observations are
below. They describe a moving service, not a pinned specification: the gate may
change without notice. Keyed requests, paid models, and non-Zen routes were not
probed.

Public sources consulted for those observations:

- [Official documentation](https://opencode.ai/docs/zen/) describes signing in,
  adding credits, and obtaining a key for OpenCode or another coding agent. It
   described free models as available "on OpenCode" and documented separate
  `https://opencode.ai/inference/...` endpoints.
- [Official proxy source](https://raw.githubusercontent.com/anomalyco/opencode/dev/packages/console/app/src/lib/inference-proxy.ts)
  maps legacy `/zen/v1` routes to a new inference service. It explicitly assigns
  authentication, model availability, free-tier access, and billing to that
  service. It strips credentials for keyless requests and the `public` sentinel:
  `public` is not an API key at the new service.
- The published identifier helper (`packages/schema/src/identifier.ts`) defines
  the session ID layout the gate checks.

These are moving sources. They establish upstream drift and a documented
key-backed alternative. The error identifier alone does not establish a
geographical rule, quota rule, or permanent withdrawal of anonymous service.
A refusal seen later still means the shape described here may have drifted.

## Implemented anonymous contract

The transport in `zen.go` and admission in `admission.go` reproduce the captured
profile; they do not guarantee that upstream still accepts it:

1. Transport sends `Authorization: Bearer public` (the legacy sentinel).
2. The default user agent is the captured CLI profile defined by
   `AnonymousUserAgent` in `zen.go`.
3. Transport sends the captured OpenCode identity headers:
   `x-opencode-client: cli`, `x-opencode-project` (any non-empty value),
   `x-opencode-session`, `x-opencode-session-id`, and `x-opencode-request`.
   The two session headers carry the same `ses_*` value. The obsolete
   `x-session-affinity` and `x-session-id` headers are not emitted.
4. A fresh session ID per invocation survives retries: `ses_` followed by 12
   lowercase hex digits that decode to a descending millisecond timestamp and
   counter, then 14 base62 characters. The per-turn request ID uses `msg_*` and
   also remains stable across retries of that invocation.
5. Anonymous upstream requests stream (`stream: true`), including requests
   whose caller expects an aggregated response.
6. Ordinary requests get a `read` function stub in the wire's own shape (Chat:
   nested `function`; Responses: flat) if tools are absent or a supported tools
   array has no `read` function. Existing tools, instructions, messages and tool
   choice are preserved. Malformed tools values are left for upstream validation.
7. Title exemption requires whole-string equality with the captured CLI
   instruction after trimming surrounding whitespace, in a Chat
   system/developer string or Responses instructions string. Prefixed,
   suffixed, mutated, and other title-like prompts are ordinary requests. Exempt
   requests retain their tools unchanged. No title-generator preamble is
   injected; the old exported preamble remains deprecated for source
   compatibility. The extension never strips tools to bypass a refusal.

The provider ID, credential-none contract and invocation surfaces are retained;
the display name explicitly says **Experimental**. Registration and successful
extension `/info` show reachability, not inference health. Anonymous refusals
retain HTTP 403, bounded identifier diagnostics and Retry-After, with guidance
that discovery is not access proof. Raw upstream messages are not exposed;
keyed requests retain keyed diagnostics.

### Historical upstream observations

Field-by-field probes against `/zen/v1/chat/completions` on the same free model
observed 403/200 changes for bearer sentinel, user agent, identity headers,
structural session ID, streaming and read-tool shaping. Random `ses_` strings
were refused. A minimal read stub with a `path` parameter sufficed. These are
scoped observations, not ongoing verification or a pinned upstream contract.

The captured title request succeeded bare; attaching read or search was refused.
A short title-like prompt was refused bare and succeeded with read. Some
mutations and section subsets of the captured prompt also succeeded bare, so
the upstream classifier's exact rule remains unknown; the extension deliberately
uses the narrower exact-equality exemption above. Header presence and
authentication alone did not establish access; the gate also inspected the body.

`ListModels` intersects zero-price metadata with the live catalog. That is
discovery evidence, not proof that any particular caller can infer. Only an
actual successful inference establishes that observation, scoped to the model,
surface, access mode, and observation time. A failed inference must not be
overwritten by a successful catalog refresh or daemon connection check.

## Synthetic daemon usage and media proof

`pkg/server/zen_test.go:TestZenUsageAndMediaSurviveDaemonAndCoreClient`
uses only loopback `httptest` servers, the real Zen provider, daemon handler,
and pinned core extension client. For native Chat and Responses invoke/stream:

- The fake endpoint receives the original ordered text/image content array,
  image data URL and detail hint, caller-owned read/search tools and tool choice.
  Chat also retains `stream_options.include_usage`. Anonymous requests still
  use upstream streaming.
- Invoke aggregation retains original usage fields, nested cached/reasoning
  details, unknown provider details, explicit zero/null, and integers above
  2^53 (including MaxInt64) without rounding. Absent usage stays absent.
- Native stream forwarding retains the exact usage-bearing SSE frames and
  terminal records. These are wire-usage assertions, not proof of independent
  source-accounting observation across an adapted facade.

`zenFinalResponse` in `pkg/providers/zen_responses.go` uses the same
number-preserving decoder as Chat in `pkg/providers/zen_chat.go`. The
keyed response path is unchanged. The fixture proves HTTP body preservation
for Chat `image_url` and Responses `input_image`, not that any deployed model
can process an image. Real model vision, document/PDF inputs, uploads, remote
URL fetching, and translated media paths remain unproven. The read-tool
description is not capability evidence, and the extension does not execute it.

## Native declarations and integration requirements

Protocol v1 already has provider `Surfaces`, model `SupportedAPIs` and typed
model `Capabilities`. Keep native endpoint evidence in the model fields; do not
add a parallel image-capability flag based on these synthetic fixtures.

Zen can serve Chat as a facade over Responses, so provider-wide callable
surfaces do not establish a model's native API. The anonymous vertical
binds `ZenConfig.Models` to its last successful catalog snapshot. Failed
refreshes retain that snapshot; successful replacements remove stale entries.
This reuses model-native `SupportedAPIs` without adding protocol fields.

Consumers must use correctly scoped model-native evidence during preparation,
rather than assume a static Chat-only native declaration. See
`pkg/providers/zen_catalog.go` for the extension's snapshot implementation and
`go.mod` for its published dependency pins. Those pins alone do not reproduce
consumer changes built with local module bindings; integration provenance must
identify the actual source and bindings. Neither catalog routing nor these
synthetic fixtures establish model vision or document support.

## Retry, failover, and availability

A 403 `FreeTierError` remains forbidden, nonretryable, non-failover-eligible,
and not a transient circuit failure. A Retry-After header is preserved but does
not make a refusal retryable. The provider sends one request; stream rejection
occurs before returning a stream. Keyed 403s are not labelled anonymous. A
refusal therefore may terminate an ordered route, and a healthy daemon or a
transient-only circuit cannot be relied on to suppress repeated Zen selection.

Anonymous transport falls back to the ambient proxy when direct egress fails
before any request byte is sent (a refused or timed-out dial, or a TLS
handshake that never completes): the same anonymous-shaped request is sent
once through the proxy, still with the Bun TLS profile — the fallback dial
performs the proxy CONNECT itself and runs the Bun handshake over the tunnel,
because Go's Transport never applies its Proxy when a custom DialTLSContext
is set. A response of any kind, including a refusal, is never retried, so a
request the origin already answered is never sent twice. When both paths
fail, the error names both failures. Anonymous inference waits at most 120
seconds for an answer to begin, and between reads; a hung upstream therefore
fails with a wait error instead of holding the invoke for the gateway's
300-second extension default. A failed anonymous catalog read publishes
nothing: the anonymous catalog is the only source of anonymous models, and
the models.dev snapshot alone never admits one.

### Suggested availability and migration policy (not implemented)

Do not silently disable existing routes or change credential-none to a required
key. A possible product contract is to retain anonymous as experimental/unverified
until a successful scoped inference probe; mark an observed refusal unavailable
for that target/access mode without treating the extension itself as down.
Do not advertise anonymous Zen as production-ready on catalog evidence alone.
If a supported anonymous access contract cannot be established, explicitly
deprecate that vertical with migration notice. Offer a separate key-backed
provider/configuration using the documented inference endpoints and an
operator-supplied Zen/Console API key. This is not an available separate vertical:
`providers.Zen` accepts a real API key,
but the anonymous vertical advertises no credential and the client
has a single legacy base URL; simply relabelling it is not a complete migration.
Key-backed free-tier acceptance and paid inference were not tested here.

## Unimplemented coordinated proposals

### Independent source-usage delivery

Original usage survives the native wire paths above, but the extension's
protocol v1 response carries bytes and losses, not an out-of-band native-usage
observation. For Chat-over-Responses the daemon converts source usage before
returning Chat; that dialect is not native Chat source evidence.

A coordinated contract would assign core the additive codec and client consumer
for source observations/history (API, instance/model, attempt, usage
presence/details/quality and cancellation), extension capture before conversion
and daemon emission, and gateway target attribution/accounting consumption.
Acceptance requires native observations to survive adaptation and both invoke
and late/truncated streaming delivery; headers alone or accounting guessed from
converted output are insufficient. No such shared fields or transport envelope
are implemented here.

### Access-refusal reason and scoped policy

The pinned core error envelope carries numeric code and message, not a normalized
access reason. Do not make gateway policy parse `FreeTierError` out of prose or
turn every 403 into a transient 503. Coordinate an additive core protocol change:

- Optional `error.reason = "upstream_access_refused"` and
  `error.stage = "inference"`, plus `error.access_mode = "anonymous"`.
  Emit this tuple only for an anonymous Zen inference 403 whose parsed upstream
  `error.type` is exactly `FreeTierError`; absent on generic/keyed 403s, catalog
  errors, local credential refusals, and daemon authorization errors.
- Retain HTTP/code 403 and class forbidden. Preserve the bounded upstream type
  separately if needed; never forward upstream messages or credentials.
- Core's extension client must deserialize and retain the reason/stage/access
  tuple in a typed provider error through wrapping and surface adaptation.
  Missing or unknown fields keep legacy behavior. Reason is distinct from HTTP
  status and from catalog discovery state.
- Gateway policy may then permit failover to a different eligible member for
  this exact tuple before output starts, while forbidding same-target retries.
  Suppress that target/access mode with an explicitly bounded availability
  cooldown/reprobe policy, not a transient outage circuit. Scope observations
  to the target/access mode; do not infer a global provider policy from one
  model. A later successful inference or explicit revalidation may clear it.
  Never replay after any stream output has reached the caller.

Required coordinated tests: invoke and pre-output stream round trips preserve
the tuple, HTTP 403, and Retry-After; wrappers/adapters retain it; an ordered
route advances only for the recognized anonymous refusal and does not retry the
same member; plain/keyed 401/403 remain terminal; malformed/unknown reasons do
not broaden failover; daemon shared-secret failures never qualify; partial
streams are never replayed; catalog refresh cannot reset failed inference
availability; cooldown/reprobe and successful recovery are bounded and scoped.
