package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-core/extension"
)

func TestZenAnonymousVerticalRoutesFromItsDiscoveredCatalog(t *testing.T) {
	t.Parallel()
	var refuseCatalog, chatOnly atomic.Bool
	backend := &zenBackend{reply: func(w http.ResponseWriter, r *http.Request, _ int) {
		switch r.URL.Path {
		case "/metadata":
			if refuseCatalog.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, zenMetadataFixture)
		case "/zen/v1/models":
			live := zenLiveFixture
			if chatOnly.Load() {
				live = `{"data":[{"id":"chat-fixture-free"}]}`
			}
			_, _ = io.WriteString(w, live)
		case "/zen/v1/chat/completions":
			w.Header().Set("Content-Type", core.ContentTypeEventStream)
			_, _ = io.WriteString(w, zenChatUpstreamStream)
		case "/zen/v1/responses":
			w.Header().Set("Content-Type", core.ContentTypeEventStream)
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"fixture\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}]}}\n\n")
		default:
			t.Errorf("unexpected upstream request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}}
	upstream := httptest.NewServer(backend)
	defer upstream.Close()
	vertical, err := NewZenAnonVertical(upstream.Client())
	if err != nil {
		t.Fatal(err)
	}
	// Redirect the actual public factory's endpoints, not its model callback.
	// Catalog requests also stay on loopback, with no real provider discovery.
	vertical.provider.baseURL = upstream.URL + "/zen/v1"
	vertical.provider.metadataURL = upstream.URL + "/metadata"
	vertical.provider.catalogClient = upstream.Client()
	ctx := context.Background()
	info := vertical.Info()
	if info.ID != "opencode_zen_anonymous" || info.Credential != extension.CredentialNone ||
		!slices.Equal(info.Surfaces, []core.ModelSurface{core.ModelSurfaceChatCompletions, core.ModelSurfaceResponses}) {
		t.Fatalf("provider declaration=%+v", info)
	}
	// Deliberately not muse-spark-*: native Responses must come from the row,
	// not the existing cold-catalog model-name fallback.
	const responseModel = "muse-fixture-free"
	if !slices.Equal(vertical.NativeSurfaces(responseModel), []core.ModelSurface{core.ModelSurfaceChatCompletions}) || len(backend.take()) != 0 {
		t.Fatal("cold lookup performed discovery or invented Responses support")
	}
	models, err := vertical.ListModels(ctx, nil)
	if err != nil || len(models) != 3 {
		t.Fatalf("catalog=%+v err=%v", models, err)
	}
	if calls := backend.take(); len(calls) != 2 || calls[0].path != "/metadata" || calls[1].path != "/zen/v1/models" {
		t.Fatalf("catalog calls=%+v", calls)
	}
	for _, row := range models {
		want := "/chat/completions"
		if row.ID == responseModel {
			want = "/responses"
		}
		if !slices.Equal(row.SupportedAPIs, []string{want}) || !slices.Contains(row.Tags, ModelTagFree) {
			t.Fatalf("model declaration=%+v", row)
		}
	}
	if !slices.Equal(vertical.NativeSurfaces("chat-fixture-free"), []core.ModelSurface{core.ModelSurfaceChatCompletions}) ||
		!slices.Equal(vertical.NativeSurfaces(responseModel), []core.ModelSurface{core.ModelSurfaceResponses, core.ModelSurfaceChatCompletions}) {
		t.Errorf("discovered surfaces: chat=%v responses=%v", vertical.NativeSurfaces("chat-fixture-free"), vertical.NativeSurfaces(responseModel))
	}
	// Catalog consumers may mutate their rows; routing owns an independent
	// snapshot of endpoint/free evidence, not the caller's returned slices.
	for i := range models {
		models[i].SupportedAPIs[0] = "/ignored"
		models[i].Tags[0] = "ignored"
	}
	for _, test := range []struct {
		name string
		req  core.Request
		path string
	}{
		{"chat-native", chatRequest("chat-fixture-free", `{"messages":[{"role":"user","content":"Hello"}]}`, nil), "/zen/v1/chat/completions"},
		{"responses-native", responsesRequest(responseModel, `{"input":"Hello"}`, nil), "/zen/v1/responses"},
		{"chat-facade-over-responses", chatRequest(responseModel, `{"messages":[{"role":"user","content":"Hello"}]}`, nil), "/zen/v1/responses"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response, err := vertical.Invoke(ctx, test.req)
			if err != nil {
				t.Fatalf("invoke=%s err=%v", response.Body, err)
			}
			var result struct{ Object string }
			wantObject := "chat.completion"
			if test.req.Surface == core.ModelSurfaceResponses {
				wantObject = "response"
			}
			if err := json.Unmarshal(response.Body, &result); err != nil || result.Object != wantObject {
				t.Errorf("invoke shape=%s err=%v want object=%s", response.Body, err, wantObject)
			}
			if calls := backend.take(); len(calls) != 1 || calls[0].path != test.path {
				t.Errorf("invoke calls=%+v want %s only", calls, test.path)
			}
			stream, err := vertical.Stream(ctx, test.req)
			if err != nil {
				t.Fatal(err)
			}
			if frames, err := readZenFrames(t, stream); err != nil || frames == "" {
				t.Fatalf("stream=%q err=%v", frames, err)
			}
			if calls := backend.take(); len(calls) != 1 || calls[0].path != test.path {
				t.Errorf("stream calls=%+v want %s only", calls, test.path)
			}
		})
	}
	if _, err := vertical.Invoke(ctx, responsesRequest("chat-fixture-free", `{"input":"Hello"}`, nil)); err == nil || len(backend.take()) != 0 {
		t.Fatal("Chat-only model invented native Responses or made an upstream request")
	}
	refuseCatalog.Store(true)
	if _, err := vertical.ListModels(ctx, nil); err == nil {
		t.Fatal("failed refresh succeeded")
	}
	if !slices.Contains(vertical.NativeSurfaces(responseModel), core.ModelSurfaceResponses) {
		t.Error("failed catalog refresh erased the last successful routing evidence")
	}
	refuseCatalog.Store(false)
	chatOnly.Store(true)
	if models, err := vertical.ListModels(ctx, nil); err != nil || len(models) != 1 {
		t.Fatalf("replacement catalog=%+v err=%v", models, err)
	}
	if slices.Contains(vertical.NativeSurfaces(responseModel), core.ModelSurfaceResponses) {
		t.Error("successful replacement retained a removed model's endpoint evidence")
	}
}
