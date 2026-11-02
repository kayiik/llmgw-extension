package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	core "github.com/kayiik/llmgw-core"
)

func assertModelWire(t *testing.T, model core.ModelInfo, chat, responses core.SupportState) {
	t.Helper()
	want := map[core.ModelSurface]core.SupportState{
		core.ModelSurfaceChatCompletions: chat,
		core.ModelSurfaceResponses:       responses,
		core.ModelSurfaceMessages:        core.SupportUnsupported,
	}
	if !reflect.DeepEqual(model.WirePreservation, want) {
		t.Fatalf("%s preservation = %v, want %v", model.ID, model.WirePreservation, want)
	}
}

func TestCodexVerticalModelWirePreservation(t *testing.T) {
	t.Parallel()
	calls := 0
	client := &http.Client{Transport: codexRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodGet || !strings.Contains(r.URL.Path, "models") {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		body := `{"models":[{"slug":"` + id + `","supported_in_api":true,"visibility":"list"}]}`
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	vertical, err := NewCodexVertical("fixture-client", fixtureCodexClientVersion, client)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"model-a", "model-b"} {
		models, err := vertical.ListModels(context.Background(), &core.Credential{Token: token})
		if err != nil || len(models) != 1 {
			t.Fatalf("models = %+v, err = %v", models, err)
		}
		if models[0].ID != token {
			t.Fatalf("credential catalog leaked: %s", models[0].ID)
		}
		assertModelWire(t, models[0], core.SupportUnsupported, core.SupportSupported)
		encoded, err := json.Marshal(models[0])
		if err != nil || !strings.Contains(string(encoded), `"wire_preservation"`) {
			t.Fatalf("wire snapshot missing from JSON: %s, %v", encoded, err)
		}
	}
	if calls != 2 {
		t.Fatalf("catalog calls = %d, want 2", calls)
	}
}

func TestCopilotVerticalModelWirePreservation(t *testing.T) {
	t.Parallel()
	backend := newCopilotBackend(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/models" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[
			{"id":"chat","supported_endpoints":["/chat/completions"]},
			{"id":"responses","supported_endpoints":["/responses"]},
			{"id":"both","supported_endpoints":["/chat/completions","/responses"]},
			{"id":"messages","supported_endpoints":["/v1/messages"]}
		]}`)
	})
	provider := newFixtureCopilot(t, backend)
	vertical := &CopilotVertical{provider: provider}
	models, err := vertical.ListModels(context.Background(), copilotCredential("fixture-oauth"))
	if err != nil || len(models) != 4 {
		t.Fatalf("models = %+v, err = %v", models, err)
	}
	assertModelWire(t, models[0], core.SupportSupported, core.SupportUnsupported)
	assertModelWire(t, models[1], core.SupportUnsupported, core.SupportSupported)
	assertModelWire(t, models[2], core.SupportSupported, core.SupportSupported)
	assertModelWire(t, models[3], core.SupportSupported, core.SupportUnsupported)
	// A fallback may change the live declaration, never the earlier snapshot.
	provider.learnResponsesOnly("both")
	assertModelWire(t, models[2], core.SupportSupported, core.SupportSupported)
	later := withWirePreservation(models, provider, copilotCredential("fixture-oauth"))
	assertModelWire(t, later[2], core.SupportUnsupported, core.SupportSupported)
	assertModelWire(t, later[0], core.SupportSupported, core.SupportUnsupported)
	exchanges, calls := backend.take()
	if !reflect.DeepEqual(exchanges, []string{"fixture-oauth"}) || len(calls) != 1 {
		t.Fatalf("exchanges = %v, calls = %d", exchanges, len(calls))
	}
}

// Embedding only Provider deliberately supplies no preservation proof.
type modelWireUndeclared struct{ core.Provider }

func (modelWireUndeclared) NativeSurfaces(string) []core.ModelSurface {
	return []core.ModelSurface{core.ModelSurfaceChatCompletions, core.ModelSurfaceResponses}
}

type modelWireCredential struct{ modelWireUndeclared }

func (modelWireCredential) PreservesWire(string, core.ModelSurface) bool { return true }

func (modelWireCredential) PreservesWireFor(cred *core.Credential, model string, surface core.ModelSurface) bool {
	return cred != nil && cred.Token == model && surface == core.ModelSurfaceResponses
}

func TestModelWirePreservationCredentialAndRowIsolation(t *testing.T) {
	t.Parallel()
	rows := []core.ModelInfo{{ID: "a"}, {ID: "b"}}
	if got := withWirePreservation(rows, modelWireUndeclared{}, nil); got[0].WirePreservation != nil || got[1].WirePreservation != nil {
		t.Fatalf("endpoint support without preservation proof = %+v", got)
	}
	provider := modelWireCredential{}
	a := withWirePreservation(rows, provider, &core.Credential{Token: "a"})
	b := withWirePreservation(rows, provider, &core.Credential{Token: "b"})
	anonymous := withWirePreservation(rows, provider, nil)
	assertModelWire(t, a[0], core.SupportUnsupported, core.SupportSupported)
	assertModelWire(t, a[1], core.SupportUnsupported, core.SupportUnsupported)
	assertModelWire(t, b[0], core.SupportUnsupported, core.SupportUnsupported)
	assertModelWire(t, b[1], core.SupportUnsupported, core.SupportSupported)
	assertModelWire(t, anonymous[0], core.SupportUnsupported, core.SupportUnsupported)
	a[0].WirePreservation[core.ModelSurfaceResponses] = core.SupportUnknown
	assertModelWire(t, a[1], core.SupportUnsupported, core.SupportUnsupported)
	assertModelWire(t, b[1], core.SupportUnsupported, core.SupportSupported)
	if rows[0].WirePreservation != nil || rows[1].WirePreservation != nil {
		t.Fatal("original catalog rows were mutated")
	}
}
