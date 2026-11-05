package providers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-core/translation"
	"github.com/kayiik/llmgw-extension/pkg/providers/zen"
)

func TestZenShapesKeyedChatAsTheGatewayDoes(t *testing.T) {
	t.Parallel()
	const completion = `{"id":"chatcmpl-keyed","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}]}`
	backend := &zenBackend{reply: func(w http.ResponseWriter, _ *http.Request, _ int) { _, _ = io.WriteString(w, completion) }}
	server := httptest.NewServer(backend)
	defer server.Close()
	provider := newTestZen(t, server, nil)
	identity := zen.InvocationIdentity{Project: "project-fixture", Session: "session-fixture", Request: "request-fixture", Client: "desktop", UserAgent: zen.AnonymousUserAgent}
	ctx := zen.WithInvocationIdentity(context.Background(), identity)
	body := `{"model":"big-pickle","temperature":0.2,"seed":7,"stop":"END","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}]}`

	response, err := provider.Invoke(ctx, chatRequest("big-pickle", body, &core.Credential{APIKey: " Bearer fixture-key "}))
	if err != nil {
		t.Fatal(err)
	}
	if string(response.Body) != completion || len(response.Losses) != 1 || response.Losses[0].Path != "seed" {
		t.Fatalf("response = %s, losses = %+v", response.Body, response.Losses)
	}
	calls := backend.take()
	const upstream = `{"messages":[{"content":[{"image_url":{"url":"data:image/png;base64,AA=="},"type":"image_url"}],"role":"user"}],"model":"big-pickle","stop":"END","stream":false,"temperature":0.2}`
	if len(calls) != 1 || calls[0].path != "/zen/v1/chat/completions" || calls[0].body != upstream {
		t.Fatalf("upstream = %+v", calls)
	}
	if calls[0].header.Get("Copilot-Vision-Request") != "true" {
		t.Fatalf("an image request lacks the gateway's vision header: %v", calls[0].header)
	}
	calls[0].header.Del("Copilot-Vision-Request")
	assertZenHeaders(t, calls[0].header, "Bearer fixture-key", "", identity)
}

// A Responses request an Adapter serves over Chat carries its output limit
// as _max_output_tokens, which the gateway sends as max_completion_tokens.
func TestZenSendsATranslatedOutputLimit(t *testing.T) {
	t.Parallel()
	const completion = `{"id":"chatcmpl-keyed","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}]}`
	backend := &zenBackend{reply: func(w http.ResponseWriter, _ *http.Request, _ int) { _, _ = io.WriteString(w, completion) }}
	server := httptest.NewServer(backend)
	defer server.Close()
	provider := newTestZen(t, server, nil)
	key := &core.Credential{APIKey: "fixture-key"}
	for body, want := range map[string]string{
		`{"messages":[{"role":"user","content":"Say hello"}],"_max_output_tokens":64,"temperature":0.2}`: `{"max_completion_tokens":64,"messages":[{"content":"Say hello","role":"user"}],"model":"big-pickle","stream":false,"temperature":0.2}`,
		`{"messages":[{"role":"user","content":"Say hello"}],"_max_output_tokens":64,"max_tokens":32}`:   `{"max_tokens":32,"messages":[{"content":"Say hello","role":"user"}],"model":"big-pickle","stream":false}`,
	} {
		if _, err := provider.Invoke(context.Background(), chatRequest("big-pickle", body, key)); err != nil {
			t.Fatal(err)
		}
		if calls := backend.take(); len(calls) != 1 || calls[0].body != want {
			t.Fatalf("%s: upstream = %+v", body, calls)
		}
	}
	adapter := translation.Adapter{Provider: provider}
	response, err := adapter.Invoke(context.Background(), responsesRequest("big-pickle", `{"input":"Say hello","max_output_tokens":64}`, key))
	if err != nil || !strings.Contains(string(response.Body), `"object":"response"`) {
		t.Fatalf("response = %s, err = %v", response.Body, err)
	}
	if calls := backend.take(); len(calls) != 1 || !strings.Contains(calls[0].body, `"max_completion_tokens":64`) || strings.Contains(calls[0].body, "_max_output_tokens") {
		t.Fatalf("translated upstream = %+v", calls)
	}
}

// zenMuseEvents is the gateway's Muse regression stream: reasoning and tool
// arguments the answer must not carry, then the answer.
const zenMuseEvents = "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"private reasoning\"}\n\n" +
	"data: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"{\\\"secret\\\":true}\"}\n\n" +
	"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Muse answer\"}\n\n" +
	"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_muse\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"muse-spark-fixture\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Muse answer\"}]}]}}\n\n"

func TestZenServesAnonymousMuseChatOverResponses(t *testing.T) {
	t.Parallel()
	backend := &zenBackend{reply: func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, zenMuseEvents)
	}}
	server := httptest.NewServer(backend)
	defer server.Close()
	provider := newTestZen(t, server, nil)
	body := `{"messages":[{"role":"user","content":"turn one"},{"role":"assistant","content":"turn two"},{"role":"user","content":"turn three"}],"max_tokens":2048}`

	response, err := provider.Invoke(context.Background(), chatRequest("muse-spark-fixture", body, nil))
	if err != nil {
		t.Fatal(err)
	}
	if text := string(response.Body); !strings.Contains(text, `"content":"Muse answer"`) || strings.Contains(text, "private reasoning") || strings.Contains(text, "secret") {
		t.Fatalf("response = %s", text)
	}
	calls := backend.take()
	if len(calls) != 1 || calls[0].path != "/zen/v1/responses" {
		t.Fatalf("upstream = %+v", calls)
	}
	assertZenHeaders(t, calls[0].header, "Bearer public", "application/json", freshIdentity)
	// The admission adds its read tool; translation must not invent any other
	// tool or a tool choice for this conversation.
	want := zenJSON(t, map[string]any{
		"input": []any{
			map[string]any{"content": "turn one", "role": "user"},
			map[string]any{"content": "turn two", "role": "assistant"},
			map[string]any{"content": "turn three", "role": "user"},
		},
		"instructions":      zenAnonymousEnvironmentContract,
		"max_output_tokens": 2048, "model": "muse-spark-fixture",
		"reasoning": map[string]any{"effort": "minimal"}, "stream": true,
		"tools": []any{zenReadResponsesTool()},
	})
	if calls[0].body != want {
		t.Fatalf("upstream body\n got %s\nwant %s", calls[0].body, want)
	}

	// A stream is converted from the same response, without the minimal
	// reasoning the gateway gives only a completion.
	stream, err := provider.Stream(context.Background(), chatRequest("muse-spark-fixture", body, nil))
	if err != nil {
		t.Fatal(err)
	}
	frames, err := readZenFrames(t, stream)
	if err != nil || !strings.Contains(frames, `"content":"Muse answer"`) || !strings.HasSuffix(frames, "data: [DONE]\n\n") {
		t.Fatalf("frames = %q, err = %v", frames, err)
	}
	if calls := backend.take(); len(calls) != 1 || calls[0].body != strings.Replace(want, `"reasoning":{"effort":"minimal"},`, "", 1) {
		t.Fatalf("stream upstream = %+v", calls)
	}
}

func TestZenServesKeyedChatOverResponsesAndRetriesARejectedSampling(t *testing.T) {
	t.Parallel()
	backend := &zenBackend{reply: func(w http.ResponseWriter, _ *http.Request, call int) {
		if call == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"Unsupported parameter: temperature"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"resp_keyed","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hi"}]}]}`)
	}}
	server := httptest.NewServer(backend)
	defer server.Close()
	row := core.ModelInfo{ID: "gpt-fixture", SupportedAPIs: []string{"/v1/responses"}}
	provider := newTestZen(t, server, func(model string) (core.ModelInfo, bool) { return row, model == row.ID })
	if got := provider.NativeSurfaces("gpt-fixture"); !reflect.DeepEqual(got, []core.ModelSurface{core.ModelSurfaceResponses, core.ModelSurfaceChatCompletions}) {
		t.Fatalf("surfaces = %v", got)
	}
	body := `{"messages":[{"role":"system","content":"Be brief"},{"role":"user","content":"Say hello"}],"max_tokens":64,"temperature":0.2}`
	response, err := provider.Invoke(context.Background(), chatRequest("gpt-fixture", body, &core.Credential{APIKey: "fixture-key"}))
	if err != nil || !strings.Contains(string(response.Body), `"content":"Hi"`) {
		t.Fatalf("response = %s, err = %v", response.Body, err)
	}
	calls := backend.take()
	const first = `{"input":[{"content":"Say hello","role":"user"}],"instructions":"Be brief","max_output_tokens":64,"model":"gpt-fixture","temperature":0.2}`
	if len(calls) != 2 || calls[0].body != first || calls[1].body != strings.Replace(first, `,"temperature":0.2`, "", 1) {
		t.Fatalf("upstream = %+v", calls)
	}
	requestID := calls[0].header.Get("X-Opencode-Request")
	if !strings.HasPrefix(requestID, "msg_") || calls[1].header.Get("X-Opencode-Request") != requestID {
		t.Fatalf("Responses retry request IDs = %q, %q; want one stable msg_* ID", requestID, calls[1].header.Get("X-Opencode-Request"))
	}
	sessionID := calls[0].header.Get("X-Opencode-Session")
	if !strings.HasPrefix(sessionID, "ses_") || calls[1].header.Get("X-Opencode-Session") != sessionID {
		t.Fatalf("Responses retry session IDs = %q, %q; want one stable ses_* ID", sessionID, calls[1].header.Get("X-Opencode-Session"))
	}
	if calls[0].header.Get("X-Opencode-Session-Id") != sessionID || calls[1].header.Get("X-Opencode-Session-Id") != sessionID {
		t.Fatalf("Responses retry session-id aliases do not match %q", sessionID)
	}
	for _, key := range []string{"X-Session-Affinity", "X-Session-Id"} {
		if calls[0].header.Get(key) != "" || calls[1].header.Get(key) != "" {
			t.Fatalf("obsolete %s was emitted across the Responses retry", key)
		}
	}
}

// zenSSE renders records as Zen streams them.
func zenSSE(records ...string) string {
	var stream strings.Builder
	for _, record := range records {
		stream.WriteString("data: " + record + "\n\n")
	}
	return stream.String()
}

// zenWeatherChat is a completion request that offers a tool.
const zenWeatherChat = `{"messages":[{"role":"user","content":"What is the weather in Paris?"}],` +
	`"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]}`

// assembleZenChat serves stream as Zen's answer to an anonymous completion,
// which Zen requests as a stream and assembles, and returns what Invoke
// returns.
func assembleZenChat(t *testing.T, stream string) (core.Response, error) {
	t.Helper()
	backend := &zenBackend{reply: func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}}
	server := httptest.NewServer(backend)
	t.Cleanup(server.Close)
	return newTestZen(t, server, nil).Invoke(context.Background(), chatRequest("big-pickle", zenWeatherChat, nil))
}

// zenToolCallStream is a tool call as Zen streams it: text, then one chunk
// with the call's id, type, name and most of its arguments, the rest of the
// arguments with the finish reason, usage, [DONE], and one record after it.
// Every delta names its speaker.
var zenToolCallStream = zenSSE(
	`{"id":"gen-fixture","object":"chat.completion.chunk","created":1750000000,"model":"big-pickle","choices":[{"index":0,"delta":{"role":"assistant","content":"Checking the weather.","name":"speaker-fixture"},"finish_reason":null}]}`,
	`{"id":"gen-fixture","object":"chat.completion.chunk","created":1750000000,"model":"big-pickle","choices":[{"index":0,"delta":{"role":"assistant","content":"","name":"speaker-fixture",`+
		`"tool_calls":[{"index":0,"id":"call_fixture","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\""}}]},"finish_reason":null}]}`,
	`{"id":"gen-fixture","object":"chat.completion.chunk","created":1750000000,"model":"big-pickle","choices":[{"index":0,"delta":{"role":"assistant","content":"","name":"speaker-fixture",`+
		`"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`,
	`{"id":"gen-fixture","object":"chat.completion.chunk","created":1750000000,"model":"big-pickle","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":9,"total_tokens":21}}`,
	`[DONE]`,
	`{"choices":[],"cost":"0"}`,
)

func TestZenAssembledChatKeepsAToolCallSplitAcrossChunks(t *testing.T) {
	t.Parallel()
	backend := &zenBackend{reply: func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, zenToolCallStream)
	}}
	server := httptest.NewServer(backend)
	defer server.Close()
	provider := newTestZen(t, server, nil)

	response, err := provider.Invoke(context.Background(), chatRequest("big-pickle", zenWeatherChat, nil))
	if err != nil {
		t.Fatal(err)
	}
	const completion = `{"choices":[{"finish_reason":"tool_calls","index":0,"message":{"content":"Checking the weather.","role":"assistant",` +
		`"tool_calls":[{"function":{"arguments":"{\"city\":\"Paris\"}","name":"get_weather"},"id":"call_fixture","type":"function"}]}}],` +
		`"created":1750000000,"id":"gen-fixture","model":"big-pickle","object":"chat.completion","usage":{"completion_tokens":9,"prompt_tokens":12,"total_tokens":21}}`
	if string(response.Body) != completion {
		t.Fatalf("completion\n got %s\nwant %s", response.Body, completion)
	}
	if calls := backend.take(); len(calls) != 1 || !strings.Contains(calls[0].body, `"stream":true`) {
		t.Fatalf("upstream = %+v", calls)
	}

	// A stream relays the same records unchanged.
	stream, err := provider.Stream(context.Background(), chatRequest("big-pickle", zenWeatherChat, nil))
	if err != nil {
		t.Fatal(err)
	}
	if frames, err := readZenFrames(t, stream); err != nil || frames != zenToolCallStream {
		t.Fatalf("frames = %q, err = %v", frames, err)
	}
}

// The model reasons, sends a blank line and calls the tool: the call is the
// whole answer, so the content is null and the reasoning stays out of it.
func TestZenAssembledChatKeepsAToolCallWithoutText(t *testing.T) {
	t.Parallel()
	response, err := assembleZenChat(t, zenSSE(
		`{"id":"gen-tool","created":1750000000,"model":"big-pickle","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning":"The user asks about Paris.","name":"speaker-fixture"}}]}`,
		`{"id":"gen-tool","choices":[{"index":0,"delta":{"content":"\n","name":"speaker-fixture",`+
			`"tool_calls":[{"index":0,"id":"call_only","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`,
		`{"id":"gen-tool","choices":[{"index":0,"delta":{"name":"speaker-fixture","tool_calls":[{"index":0,"function":{"arguments":"{\"city\":\"Paris\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	))
	if err != nil {
		t.Fatal(err)
	}
	const completion = `{"choices":[{"finish_reason":"tool_calls","index":0,"message":{"content":null,"reasoning_content":"The user asks about Paris.","role":"assistant",` +
		`"tool_calls":[{"function":{"arguments":"{\"city\":\"Paris\"}","name":"get_weather"},"id":"call_only","type":"function"}]}}],` +
		`"created":1750000000,"id":"gen-tool","model":"big-pickle","object":"chat.completion"}`
	if string(response.Body) != completion {
		t.Fatalf("completion\n got %s\nwant %s", response.Body, completion)
	}
}

// Two calls start in one delta, the second listed first, and their arguments
// end in separate chunks: each fragment joins the call its index names, and
// the calls come in index order.
func TestZenAssembledChatKeepsParallelToolCalls(t *testing.T) {
	t.Parallel()
	response, err := assembleZenChat(t, zenSSE(
		`{"id":"gen-parallel","created":1750000000,"model":"big-pickle","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[`+
			`{"index":1,"id":"call_rome","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}},`+
			`{"index":0,"id":"call_paris","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`,
		`{"id":"gen-parallel","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}}]}`,
		`{"id":"gen-parallel","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"Rome\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	))
	if err != nil {
		t.Fatal(err)
	}
	const completion = `{"choices":[{"finish_reason":"tool_calls","index":0,"message":{"content":null,"role":"assistant","tool_calls":[` +
		`{"function":{"arguments":"{\"city\":\"Paris\"}","name":"get_weather"},"id":"call_paris","type":"function"},` +
		`{"function":{"arguments":"{\"city\":\"Rome\"}","name":"get_weather"},"id":"call_rome","type":"function"}]}}],` +
		`"created":1750000000,"id":"gen-parallel","model":"big-pickle","object":"chat.completion"}`
	if string(response.Body) != completion {
		t.Fatalf("completion\n got %s\nwant %s", response.Body, completion)
	}
}

// Without an index, a fragment joins the call its id names, or else the call
// before it, and arguments sent as an object are the whole arguments, their
// digits kept.
func TestZenAssembledChatKeysToolCallsWithoutAnIndex(t *testing.T) {
	t.Parallel()
	response, err := assembleZenChat(t, zenSSE(
		`{"id":"gen-unindexed","created":1750000000,"model":"big-pickle","choices":[{"index":0,"delta":{"role":"assistant",`+
			`"tool_calls":[{"id":"call_weather","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`,
		`{"id":"gen-unindexed","choices":[{"index":0,"delta":{"tool_calls":[{"function":{"arguments":"\"Pa"}}]}}]}`,
		`{"id":"gen-unindexed","choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_time","type":"function",`+
			`"function":{"name":"get_time","arguments":{"zone":"Europe/Paris","at":9007199254740993}}}]}}]}`,
		`{"id":"gen-unindexed","choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_weather","function":{"arguments":"ris\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	))
	if err != nil {
		t.Fatal(err)
	}
	const completion = `{"choices":[{"finish_reason":"tool_calls","index":0,"message":{"content":null,"role":"assistant","tool_calls":[` +
		`{"function":{"arguments":"{\"city\":\"Paris\"}","name":"get_weather"},"id":"call_weather","type":"function"},` +
		`{"function":{"arguments":"{\"at\":9007199254740993,\"zone\":\"Europe/Paris\"}","name":"get_time"},"id":"call_time","type":"function"}]}}],` +
		`"created":1750000000,"id":"gen-unindexed","model":"big-pickle","object":"chat.completion"}`
	if string(response.Body) != completion {
		t.Fatalf("completion\n got %s\nwant %s", response.Body, completion)
	}
}

func TestZenAssembledChatKeepsPlainText(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, stream, completion string }{
		// Text and usage are assembled as before.
		{"text", zenChatUpstreamStream,
			`{"choices":[{"finish_reason":"stop","index":0,"message":{"content":"Hello from zen","role":"assistant"}}],` +
				`"created":1750000000,"id":"chatcmpl-fixture","model":"big-pickle","object":"chat.completion","usage":{"completion_tokens":4,"prompt_tokens":3,"total_tokens":7}}`},
		// Without text, the reasoning answers, and without a finish reason
		// the completion finishes with "stop", as before.
		{"reasoning only", zenSSE(`{"id":"gen-reasoning","created":1750000000,"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Paris is sunny."}}]}`, `[DONE]`),
			`{"choices":[{"finish_reason":"stop","index":0,"message":{"content":"Paris is sunny.","reasoning_content":"Paris is sunny.","role":"assistant"}}],` +
				`"created":1750000000,"id":"gen-reasoning","model":"big-pickle","object":"chat.completion"}`},
		// The stream's own finish reason is kept.
		{"cut short", zenSSE(`{"id":"gen-length","created":1750000000,"model":"big-pickle","choices":[{"index":0,"delta":{"role":"assistant","content":"Paris is"},"finish_reason":"length"}]}`, `[DONE]`),
			`{"choices":[{"finish_reason":"length","index":0,"message":{"content":"Paris is","role":"assistant"}}],` +
				`"created":1750000000,"id":"gen-length","model":"big-pickle","object":"chat.completion"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			response, err := assembleZenChat(t, test.stream)
			if err != nil || string(response.Body) != test.completion {
				t.Fatalf("completion\n got %s, err = %v\nwant %s", response.Body, err, test.completion)
			}
		})
	}
}

func TestZenAssembledChatWithoutContentFails(t *testing.T) {
	t.Parallel()
	for name, stream := range map[string]string{
		"empty":        "",
		"only [DONE]":  zenSSE(`[DONE]`),
		"blank text":   zenSSE(`{"choices":[{"index":0,"delta":{"role":"assistant","content":" \n"},"finish_reason":"stop"}]}`, `[DONE]`),
		"no tool call": zenSSE(`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[]},"finish_reason":"tool_calls"}]}`, `[DONE]`),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := assembleZenChat(t, stream)
			var failure *core.ProviderError
			if !errors.As(err, &failure) || failure.Class != core.ProviderErrorUpstream ||
				failure.Message != "the OpenCode Zen stream produced no content" || !failure.Classification.Retryable {
				t.Fatalf("err = %#v", err)
			}
		})
	}
}

// Chat for a Responses-only model is served over Responses, whose terminal
// event holds the whole response, so its function calls reach the
// completion too.
func TestZenAnonymousChatOverResponsesKeepsToolCalls(t *testing.T) {
	t.Parallel()
	const item = `{"id":"fc_fixture","type":"function_call","status":"completed","call_id":"call_fixture","name":"get_weather","arguments":"{\"city\":\"Paris\"}"}`
	backend := &zenBackend{reply: func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, zenSSE(
			`{"type":"response.function_call_arguments.delta","item_id":"fc_fixture","output_index":0,"delta":"{\"city\":\"Paris\"}"}`,
			`{"type":"response.output_item.done","output_index":0,"item":`+item+`}`,
			`{"type":"response.completed","response":{"id":"resp_fixture","object":"response","status":"completed","model":"muse-spark-fixture","output":[`+item+`]}}`,
		))
	}}
	server := httptest.NewServer(backend)
	defer server.Close()
	response, err := newTestZen(t, server, nil).Invoke(context.Background(), chatRequest("muse-spark-fixture", zenWeatherChat, nil))
	if err != nil {
		t.Fatal(err)
	}
	var completion struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				ToolCalls []struct {
					ID       string            `json:"id"`
					Function map[string]string `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(response.Body, &completion); err != nil || len(completion.Choices) != 1 {
		t.Fatalf("completion = %s, err = %v", response.Body, err)
	}
	choice := completion.Choices[0]
	want := map[string]string{"name": "get_weather", "arguments": `{"city":"Paris"}`}
	if choice.FinishReason != "tool_calls" || len(choice.Message.ToolCalls) != 1 || choice.Message.ToolCalls[0].ID != "call_fixture" ||
		!reflect.DeepEqual(choice.Message.ToolCalls[0].Function, want) {
		t.Fatalf("completion = %s", response.Body)
	}
	if calls := backend.take(); len(calls) != 1 || calls[0].path != "/zen/v1/responses" {
		t.Fatalf("upstream = %+v", calls)
	}
}
