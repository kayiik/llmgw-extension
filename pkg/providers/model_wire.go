package providers

import core "github.com/kayiik/llmgw-core"

// withWirePreservation exposes the inner provider's declaration at listing
// time, not the upstream catalog's endpoint claims. This is advisory: Copilot
// can learn a different route after an attempt. Neither rows nor their maps
// are shared with an earlier listing or another credential.
func withWirePreservation(models []core.ModelInfo, provider core.Provider, credential *core.Credential) []core.ModelInfo {
	_, keyed := provider.(core.CredentialWirePreserver)
	_, plain := provider.(core.WirePreserver)
	if !keyed && !plain {
		return models
	}
	if models == nil {
		return nil
	}
	rows := make([]core.ModelInfo, len(models))
	for i, model := range models {
		rows[i] = model
		rows[i].WirePreservation = make(map[core.ModelSurface]core.SupportState, 3)
		for _, surface := range []core.ModelSurface{
			core.ModelSurfaceChatCompletions, core.ModelSurfaceResponses, core.ModelSurfaceMessages,
		} {
			state := core.SupportUnsupported
			if core.PreservesWireFor(provider, credential, model.ID, surface) {
				state = core.SupportSupported
			}
			rows[i].WirePreservation[surface] = state
		}
	}
	return rows
}
