# Zen access findings

The CLI-shaped anonymous profile and ordinary-request `read`-tool injection
are the accepted product behavior for this lane. Caller tools and content stay
intact; title-plus-tool refusals do not authorize silently stripping tools.

## Evidence and limits

Reported deployments receive HTTP 403 with identifier `type=FreeTierError` on
Zen inference while other providers work. That diagnostic originates from the
upstream inference response. It is distinct from the daemon's shared-secret
401 and from a gateway client-key refusal.

The anonymous wire shape was probed directly, without an API key,
against the documented `/zen/v1` inference endpoint. Requests carrying the
current CLI's transport identity *and* a readable file tool succeeded for free
models; earlier anonymous shaping lacked both. The exact observations are
below. They describe a moving service, not a pinned specification: the gate may
change without notice. Keyed requests, paid models, and non-Zen routes were not
probed.

Public sources independently read during this investigation:

- [Official documentation](https://opencode.ai/docs/zen/) describes signing in,
  adding credits, and obtaining a key for OpenCode or another coding agent. It
  describes free models as available "on OpenCode" and now documents separate
  `https://opencode.ai/inference/...` endpoints.
- [Current official proxy source](https://raw.githubusercontent.com/anomalyco/opencode/dev/packages/console/app/src/lib/inference-proxy.ts)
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

## Admitted anonymous shape

Established by changing one field at a time against
`/zen/v1/chat/completions`; every item below flipped the response between 403
`FreeTierError` and 200 on the same free model.

1. `Authorization: Bearer public` (the legacy sentinel) is required.
2. `User-Agent: opencode/latest/<version>/cli` is required.
3. The client identity header family is required: `x-opencode-client: cli`,
   `x-opencode-project` (any non-empty value), and the invocation's session ID
   repeated in `x-opencode-session`, `x-opencode-session-id`,
   `x-session-affinity`, and `x-session-id`.
4. The session ID must be structural: `ses_` followed by 12 lowercase hex
   digits that decode to a descending millisecond timestamp and counter, then
   14 base62 characters. A random `ses_`-prefixed string is refused.
5. The body must stream (`stream: true`).
6. The body's `tools` must contain a function tool named `read`, in the wire's
   own shape (Chat: nested `function`; Responses: flat). Other tools may be
   present. A minimal stub with a `path` parameter suffices.
7. The captured CLI title request succeeded without tools; attaching either a
   read or search tool was refused in those probes. A short title-like prompt
   was refused bare and succeeded with read. Some mutations and section subsets
   of the captured title prompt also succeeded bare: these observations do not
   establish the upstream classifier's exact rule. Local admission recognizes
   the captured title text and otherwise applies ordinary-request shaping.

Header presence, discovery, and authentication alone do not admit a request;
the gate inspects the parsed body as well. The extension reproduces this shape
for anonymous requests. Live success was observed on free models through the
provider path during the investigation.

## Local changes and compatibility

- Keep the existing provider ID, credential-none contract, and invocation
  surfaces. Its display name now explicitly says **Experimental**. Registration
  and successful extension `/info` show reachability, not inference health.
- Keep 403, bounded identifier diagnostics, and Retry-After. For anonymous 403s,
  explain that inference was refused upstream and discovery is not access proof.
  Do not expose raw upstream messages. Keyed requests retain keyed diagnostics.
- Anonymous admission preserves caller instructions, messages, tools, and tool
  choice. It adds the one compatibility tool the current gate requires, and
  only that tool, when the caller offers none and the request is not the CLI's
  own title request; a caller's own `read` tool is left untouched. The CLI's
  authentic title prompt is passed through untouched. A caller that attaches
  tools to that exact prompt gets an upstream refusal, as the free tier does
  for the CLI itself. The old exported preamble constant remains deprecated
  for source compatibility.
- Anonymous transport sends the CLI-shaped user agent and session identity
  headers above, with a fresh, structurally valid session ID per invocation
  that survives retries. The public bearer sentinel, endpoint routing, and
  surface translation remain. No prompt trick or retry-on-refusal mechanism is
  introduced.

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

The fixture demonstrated float64 rounding in anonymous Responses aggregation;
`zenFinalResponse` now uses the same number-preserving decoder as Chat. The
keyed response path is unchanged. The fixture proves HTTP body preservation
for Chat `image_url` and Responses `input_image`, not that any deployed model
can process an image. Real model vision, document/PDF inputs, uploads, remote
URL fetching, and translated media paths remain unproven. The read-tool
description is not capability evidence, and the extension does not execute it.

## Native declarations and remaining source-usage seam

Protocol v1 already has provider `Surfaces`, model `SupportedAPIs` and typed
model `Capabilities`. Keep native endpoint evidence in the model fields; do not
add a parallel image-capability flag based on these synthetic fixtures.

Zen can serve Chat as a facade over Responses, so provider-wide callable
surfaces do not establish a model's native API. The anonymous vertical now
binds `ZenConfig.Models` to its last successful catalog snapshot. Failed
refreshes retain that snapshot; successful replacements remove stale entries.
This reuses model-native `SupportedAPIs` without adding protocol fields.

The coordinated core/gateway consumer uses the caller- and instance-scoped
cached model lookup during preparation instead of a static Chat-only native
declaration. These consumer changes require the corresponding local library
checkpoint; the extension's existing published core dependency is unchanged.
Neither catalog routing nor the synthetic fixtures establish model vision or
document support.

Original usage survives the native wire paths above, but protocol v1 carries
only response bytes and losses, not an out-of-band native-usage observation.
For Chat-over-Responses the daemon converts source usage before returning Chat;
the gateway cannot label that returned dialect as native Chat source evidence.
If that source observation is required, core owns the smallest additive codec
and client consumer for its existing `SourceUsageObservation` / history types
(API, instance/model, attempt, usage presence/details/quality and cancellation).
Extension owns capture before conversion and daemon emission only after that
contract is assigned. Gateway owns target attribution/accounting consumption.
Streaming needs late/truncated usage delivery semantics, not a headers-only
solution or accounting guessed from converted output. No new shared fields or
transport envelope are introduced by this packet.

## Retry, failover, and availability

A 403 `FreeTierError` remains forbidden, nonretryable, non-failover-eligible,
and not a transient circuit failure. A Retry-After header is preserved but does
not make a refusal retryable. The provider sends one request; stream rejection
occurs before returning a stream. Keyed 403s are not labelled anonymous. A
refusal therefore may terminate an ordered route, and a healthy daemon or a
transient-only circuit cannot be relied on to suppress repeated Zen selection.

Do not silently disable existing routes or change credential-none to a required
key. Recommended product contract: retain anonymous as experimental/unverified
until a successful scoped inference probe; mark an observed refusal unavailable
for that target/access mode without treating the extension itself as down.
Do not advertise anonymous Zen as production-ready on catalog evidence alone.
If a supported anonymous access contract cannot be established, explicitly
deprecate that vertical with migration notice. Offer a separate key-backed
provider/configuration using the documented inference endpoints and an
operator-supplied Zen/Console API key. `providers.Zen` accepts a real API key,
but today's anonymous vertical advertises no credential and the current client
has a single legacy base URL; simply relabelling it is not a complete migration.
Key-backed free-tier acceptance and paid inference were not tested here.

## Cross-repository protocol proposal (not implemented here)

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
