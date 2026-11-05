# OpenCode Zen anonymous provider

Package `providers/zen` contains the reusable, storage-neutral OpenCode Zen
anonymous admission and provider behavior.

**Status:** anonymous inference is experimental. The transport reproduces the
CLI request shape observed to succeed on free models; discovery alone is catalog
evidence, and upstream may drift back to HTTP 403 `FreeTierError`. See
[access findings and protocol follow-up](ACCESS.md).

## Public API

`providers.Zen`, the `core.Provider` for OpenCode Zen, is built on this
package; see the module README. The methods marked deprecated below are
superseded by it. Admission now preserves caller intent as described below.

- `New(Config) (*Client, error)` accepts injectable HTTP transport, endpoints,
  clock, ID source, response bound, capability TTL, and user agent.
- `Normalize(metadata, live, NormalizeOptions)` derives the catalog from the
  `models.dev` document and, when given, Zen's live `/models`, without
  fetching either. A `*DocumentError` names the document it cannot read.
- `(*Client).Discover(context.Context)` (deprecated) exposes the
  OpenCode-compatible `models.dev` snapshot: zero input cost, normal status
  filtering, and the model/provider npm surface as typed
  `core.ModelCapabilities`.
- `(*Client).DiscoverVerified(context.Context)` (deprecated) intersects that
  snapshot with the live Zen catalog and enforces strict all-zero pricing.
  Despite the legacy name, it does not verify inference access.
- `(*Client).Connect(context.Context, core.ProviderConnectRequest)` implements
   `core.ProviderConnector`, probes the first candidate on its native surface
   when the discovered catalog is nonempty, and returns standard catalog,
   probe, health, and exact-target evidence.
- `(*Client).CompleteNative(...)` (deprecated) sends an already
  surface-correct Chat or Responses payload with the required anonymous
  headers.
- `NativeSurface(core.ModelInfo)` reads the catalog-derived Chat versus
  Responses surface without model-name heuristics.
- `InvocationIdentity`, `WithInvocationIdentity`, and
  `ApplyInvocationHeaders` keep project/session/client identity stable across
  transport retries without coupling it to authentication.
- `ClassifyChat`, `ClassifyResponses`, `AdmitChat`, and `AdmitResponses` expose
  request classification and shallow payload copying. Admission preserves
  caller instructions, messages, tools, and tool choice on every turn. For
  ordinary requests that do not offer one, it adds a single `read` function tool
   in the wire's shape. Existing `read` tools are retained; malformed tools
   values are left unchanged for upstream validation. The title exemption
   recognizes only whole-string equality with the captured CLI instruction
   after trimming surrounding whitespace, in a Chat system/developer string or
   Responses instructions string. Prefixed, suffixed, mutated, and other
   title-like prompts receive ordinary shaping; the upstream classifier's exact
   rule is unknown.
  No title-generator preamble is injected. Nested values remain read-only
  shared values.

The package performs no persistence, scheduling, auditing, or wire translation.
Callers own catalog refresh policy and any evidence storage.

## Gateway migration

1. Serve OpenCode Zen with `providers.Zen`, which shapes transport fields and
   reads catalog candidates. Admission follows the observed free-tier gate but
   does not guarantee access; discovery is not inference.
2. Create one invocation identity at the API boundary with
   `NewInvocationIdentity`, carry it in context with `WithInvocationIdentity`,
   and every retry of the invocation reuses it.
3. Direct `providers.NewZen` callers can supply `ZenConfig.Models` as a lookup
   over catalog rows. The anonymous daemon vertical already binds this lookup
   to a detached, in-memory snapshot of its last successful anonymous
   `ListModels` result. Discovery is explicit; lookups perform no discovery.
   Failed refreshes retain the snapshot; successful refreshes replace it.
   External catalog persistence and freshness policy remain caller-owned.
   Model `SupportedAPIs` records native endpoint evidence; provider
   `NativeSurfaces` also includes a callable Chat facade over Responses and
   must not be treated as identical native evidence. Missing rows use the
   `muse-spark-` prefix fallback for Responses, and Chat otherwise.
4. Register the client directly as the `core.ProviderConnector` when standard
   discovery/probe/publication evidence is desired. The generic
   `ProviderOrchestrator` adapter is intentionally not used because its fixed
   probe payload is Chat-shaped and cannot probe Responses-native models
   losslessly.

Consumers that persist inference/admission evidence may need to invalidate it
when admission rules change. The daemon vertical's snapshot has no persisted
schema. A catalog refresh supplies discovery evidence, never inference success.
