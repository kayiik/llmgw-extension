package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-core/extension"
	"github.com/kayiik/llmgw-extension/pkg/providers"
	"github.com/kayiik/llmgw-extension/pkg/server"
)

type zenFixtureVertical struct{ *providers.Zen }

const zenAnonymousEnvironmentContract = `Here is some useful information about the environment you are running in:
<env>
Working directory: unknown
Is directory a git repo: unknown
Platform: unknown
Today's date: unknown
</env>`

func (zenFixtureVertical) Info() extension.ProviderInfo {
	return extension.ProviderInfo{ID: "zen-fixture", Credential: extension.CredentialNone, Surfaces: []core.ModelSurface{core.ModelSurfaceChatCompletions}}
}

// Exercise the real Zen provider, daemon error envelope, and pinned core client.
// A healthy extension connection must not turn an upstream refusal into success,
// a retryable outage, or a lost diagnostic. This is not a live upstream probe.
func TestZenForbiddenSurvivesDaemonAndCoreClient(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"type":"FreeTierError","message":"private upstream text"}}`)
	}))
	defer upstream.Close()
	zen, err := providers.NewZen(providers.ZenConfig{BaseURL: upstream.URL, Client: upstream.Client()})
	if err != nil {
		t.Fatal(err)
	}
	daemon := server.NewServer("fixture-secret")
	daemon.Register(zenFixtureVertical{zen})
	host := httptest.NewServer(daemon.Handler())
	defer host.Close()
	client, err := extension.NewClient(extension.Config{BaseURL: host.URL, Secret: "fixture-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Info(context.Background()); err != nil {
		t.Fatalf("healthy extension info: %v", err)
	}
	request := core.Request{Surface: core.ModelSurfaceChatCompletions, Model: "fixture", ContentType: core.ContentTypeJSON, Body: []byte(`{"messages":[{"role":"user","content":"Hello"}]}`)}
	for _, stream := range []bool{false, true} {
		if stream {
			var iter core.StreamIter
			iter, err = client.Stream(context.Background(), "zen-fixture", request)
			if iter != nil {
				iter.Close()
				t.Fatal("refusal returned a stream")
			}
		} else {
			_, err = client.Invoke(context.Background(), "zen-fixture", request)
		}
		c := core.ClassifyError(err)
		if err == nil || c.StatusCode != 403 || c.Retryable || c.FailoverEligible || c.CircuitFailure {
			t.Fatalf("stream=%v: err=%v classification=%+v", stream, err, c)
		}
		if !strings.Contains(err.Error(), "type=FreeTierError") || !strings.Contains(err.Error(), "catalog discovery does not verify inference access") || strings.Contains(err.Error(), "private upstream text") {
			t.Fatalf("stream=%v: missing or unsafe diagnostic: %v", stream, err)
		}
	}
}

// This is a transport proof against a loopback fake, not evidence that a real
// Zen model accepts these media. Both endpoint shapes carry their original content
// arrays and caller tools through anonymous admission, the daemon and the SDK.
// Usage is original source JSON (including unknown details and exact integers),
// not reconstructed counts or a new source-accounting envelope.
func TestZenUsageAndMediaSurviveDaemonAndCoreClient(t *testing.T) {
	t.Parallel()
	const image = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
	for _, surface := range []core.ModelSurface{core.ModelSurfaceChatCompletions, core.ModelSurfaceResponses} {
		t.Run(string(surface), func(t *testing.T) {
			endpoint := "/chat/completions"
			contentKey := "messages"
			requestBody := `{"messages":[{"role":"user","content":[{"type":"text","text":"Describe <this> & preserve the parts"},{"type":"image_url","image_url":{"url":"` + image + `","detail":"low"}}]}],"tools":[{"type":"function","function":{"name":"read","description":"Caller-owned read","parameters":{"type":"object"}}},{"type":"function","function":{"name":"search","parameters":{"type":"object"}}}],"tool_choice":"none","stream_options":{"include_usage":true}}`
			usageJSON := `{"prompt_tokens":9007199254740993,"completion_tokens":7,"total_tokens":9007199254741000,"prompt_tokens_details":{"cached_tokens":0,"audio_tokens":null},"completion_tokens_details":{"reasoning_tokens":3},"provider_detail":{"exact":9223372036854775807,"status":"source"}}`
			if surface == core.ModelSurfaceResponses {
				endpoint, contentKey = "/responses", "input"
				requestBody = `{"input":[{"role":"user","content":[{"type":"input_text","text":"Describe <this> & preserve the parts"},{"type":"input_image","image_url":"` + image + `","detail":"low"}]}],"tools":[{"type":"function","name":"read","description":"Caller-owned read","parameters":{"type":"object"}},{"type":"function","name":"search","parameters":{"type":"object"}}],"tool_choice":"none"}`
				usageJSON = `{"input_tokens":9007199254740993,"output_tokens":7,"total_tokens":9007199254741000,"input_tokens_details":{"cached_tokens":0,"audio_tokens":null},"output_tokens_details":{"reasoning_tokens":3},"provider_detail":{"exact":9223372036854775807,"status":"source"}}`
			}
			original := zenFixtureJSON(t, requestBody)
			content := original[contentKey].([]any)[0].(map[string]any)
			parts := content["content"].([]any)
			if surface == core.ModelSurfaceChatCompletions {
				parts = append(parts,
					map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": "AQID", "format": "wav"}},
					map[string]any{"type": "file", "file": map[string]any{"filename": "fixture.pdf", "file_data": "data:application/pdf;base64,BAUG"}},
					map[string]any{"type": "file", "file": map[string]any{"filename": "fixture.mp4", "file_data": "data:video/mp4;base64,BwgJ"}},
				)
			} else {
				parts = append(parts,
					map[string]any{"type": "input_file", "filename": "fixture.pdf", "file_data": "data:application/pdf;base64,BAUG"},
					map[string]any{"type": "input_file", "filename": "fixture.mp4", "file_data": "data:video/mp4;base64,BwgJ"},
				)
			}
			content["content"] = parts
			encoded, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			requestBody = string(encoded)
			for _, withUsage := range []bool{true, false} {
				name := "usage-present"
				if !withUsage {
					name = "usage-absent"
				}
				t.Run(name, func(t *testing.T) {
					usageField := ""
					if withUsage {
						usageField = `,"usage":` + usageJSON
					}
					frames := "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"
					if withUsage {
						// A usage-only trailer must survive aggregation and forwarding.
						frames += "data: {\"choices\":[],\"usage\":" + usageJSON + "}\n\n"
					}
					frames += "data: [DONE]\n\n"
					if surface == core.ModelSurfaceResponses {
						frames = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"fixture\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}]" + usageField + "}}\n\n"
					}
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path != endpoint || r.Method != http.MethodPost {
							t.Errorf("upstream route: %s %s", r.Method, r.URL.Path)
						}
						if r.Header.Get("Authorization") != "Bearer public" {
							t.Error("fixture did not use anonymous admission")
						}
						raw, err := io.ReadAll(r.Body)
						if err != nil {
							t.Error(err)
							return
						}
						decoder := json.NewDecoder(strings.NewReader(string(raw)))
						decoder.UseNumber()
						var got map[string]any
						if err := decoder.Decode(&got); err != nil {
							t.Error(err)
							return
						}
						for _, field := range []string{contentKey, "tools", "tool_choice", "stream_options"} {
							want := original[field]
							if surface == core.ModelSurfaceChatCompletions && field == contentKey {
								want = append([]any{map[string]any{"role": "system", "content": zenAnonymousEnvironmentContract}}, original[field].([]any)...)
							}
							if !reflect.DeepEqual(got[field], want) {
								t.Errorf("upstream %s changed: got=%v want=%v", field, got[field], want)
							}
						}
						if surface == core.ModelSurfaceResponses && got["instructions"] != zenAnonymousEnvironmentContract {
							t.Errorf("upstream instructions: got=%v want=%v", got["instructions"], zenAnonymousEnvironmentContract)
						}
						if got["model"] != "fixture" || got["stream"] != true {
							t.Errorf("upstream model/stream: %v / %v", got["model"], got["stream"])
						}
						w.Header().Set("Content-Type", core.ContentTypeEventStream)
						_, _ = io.WriteString(w, frames)
					}))
					defer upstream.Close()
					provider, err := providers.NewZen(providers.ZenConfig{
						BaseURL: upstream.URL, Client: upstream.Client(),
						Models: func(model string) (core.ModelInfo, bool) {
							return core.ModelInfo{ID: model, Tags: []string{providers.ModelTagFree}, SupportedAPIs: []string{endpoint}}, true
						},
					})
					if err != nil {
						t.Fatal(err)
					}
					daemon := server.NewServer("fixture-secret")
					daemon.Register(zenFixtureVertical{provider})
					host := httptest.NewServer(daemon.Handler())
					defer host.Close()
					client, err := extension.NewClient(extension.Config{BaseURL: host.URL, Secret: "fixture-secret"})
					if err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					request := core.Request{Surface: surface, Model: "fixture", ContentType: core.ContentTypeJSON, Body: []byte(requestBody)}
					response, err := client.Invoke(ctx, "zen-fixture", request)
					if err != nil {
						t.Fatal(err)
					}
					result := zenFixtureJSON(t, string(response.Body))
					usage, present := result["usage"]
					if present != withUsage {
						t.Errorf("usage presence=%v, want %v", present, withUsage)
					} else if withUsage && !reflect.DeepEqual(usage, zenFixtureJSON(t, usageJSON)) {
						t.Errorf("aggregated usage changed: got=%v want=%s", usage, usageJSON)
					}
					stream, err := client.Stream(ctx, "zen-fixture", request)
					if err != nil {
						t.Fatal(err)
					}
					defer stream.Close()
					var forwarded strings.Builder
					for {
						chunk, err := stream.Next()
						if err == io.EOF {
							break
						}
						if err != nil {
							t.Fatal(err)
						}
						forwarded.Write(chunk)
					}
					if forwarded.String() != frames {
						t.Errorf("stream changed: got=%q want=%q", forwarded.String(), frames)
					}
				})
			}
		})
	}
}

func zenFixtureJSON(t *testing.T, raw string) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil {
		t.Fatal(err)
	}
	return value
}
