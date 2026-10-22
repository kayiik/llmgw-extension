package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	translate "github.com/kayiik/llm-translate"
	core "github.com/kayiik/llmgw-core"
)

func codexChatRequest(body string) core.Request {
	request := codexResponsesRequest(body)
	request.Surface = core.ModelSurfaceChatCompletions
	request.Model = "codex-alpha-2026-09"
	return request
}

func droppedChatField(path string, harmless bool) core.Loss {
	detail := "the Codex Responses transport does not carry this Chat field"
	if harmless {
		detail = "Codex already behaves as this value asks"
	}
	return core.Loss{Path: path, Class: translate.LossDropped, Severity: translate.LossAdvisory, Detail: detail}
}

// A Chat request the gateway's facade serves reaches Codex exactly as
// CodexProvider.Complete sends the payload the facade hands it: the fields
// the facade drops never arrive, and Codex reports them instead.
func TestCodexServesChatAsTheGatewayFacadeDoes(t *testing.T) {
	t.Parallel()
	events := readCodexFixture(t, "response-complete.sse")
	type captured struct {
		request *http.Request
		body    map[string]any
	}
	requests := make(chan captured, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		requests <- captured{request: r.Clone(context.Background()), body: body}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(events)
	}))
	defer server.Close()
	provider, err := NewCodex(CodexConfig{
		Instructions: "Follow the caller's request.", ClientVersion: fixtureCodexClientVersion,
		ResponsesURL: server.URL + "/responses", ModelsURL: server.URL + "/models", Client: server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	response, err := provider.Invoke(context.Background(), codexChatRequest(`{
		"model": "codex-alpha-2026-09", "stream": false,
		"messages": [{"role": "user", "content": "Use the tool"}],
		"tools": [{"type": "function", "function": {"name": "lookup", "description": "Lookup", "parameters": {"type": "object"}}}],
		"prompt_cache_key": "fixture-cache",
		"max_tokens": 64, "temperature": 0.2, "top_p": 0.9, "stop": ["END"], "stream_options": {"include_usage": true},
		"n": 1, "tool_choice": "auto", "parallel_tool_calls": true, "logprobs": false,
		"response_format": {"type": "text"}, "modalities": ["text"]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	request := <-requests
	assertCodexRequestFixture(t, request.request, request.body, "request-chat.json")
	var chat struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   any    `json:"content"`
				Reasoning string `json:"reasoning_content"`
				ToolCalls []any  `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			TotalTokens int `json:"total_tokens"`
		} `json:"usage"`
	}
	// Mixed output must retain its text alongside reasoning and the tool call.
	if err := json.Unmarshal(response.Body, &chat); err != nil || len(chat.Choices) != 1 || chat.Choices[0].Message.Content != "fixture answer" || chat.Choices[0].FinishReason != "tool_calls" ||
		chat.Choices[0].Message.Reasoning != "fixture reasoning" || len(chat.Choices[0].Message.ToolCalls) != 1 || chat.Usage.TotalTokens != 18 {
		t.Fatalf("chat response = %s", response.Body)
	}
	want := []core.Loss{
		droppedChatField("logprobs", true), droppedChatField("max_tokens", false), droppedChatField("modalities", true),
		droppedChatField("n", true), droppedChatField("response_format", true),
		droppedChatField("stop", false), droppedChatField("stream_options", false), droppedChatField("temperature", false),
		{Path: "tools.0.function.strict", Class: translate.LossRenamed, Severity: translate.LossAdvisory, Detail: "Chat non-strict default is made explicit as Responses strict:false"},
		droppedChatField("top_p", false),
	}
	if !reflect.DeepEqual(response.Losses, want) {
		t.Fatalf("losses = %+v\nwant %+v", response.Losses, want)
	}
}

// Codex takes a tool choice and whether tool calls run in parallel over
// Responses, as the official client sends them, so a Chat request carries
// whatever values it sets: a forced tool and no parallel calls included.
func TestCodexChatCarriesToolChoiceAndParallelToolCalls(t *testing.T) {
	t.Parallel()
	bodies := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, codexCompletedStream)
	}))
	defer server.Close()
	provider := newFixtureCodex(t, server)
	response, err := provider.Invoke(context.Background(), codexChatRequest(`{
		"messages": [{"role": "user", "content": "Use the tool"}],
		"tools": [{"type": "function", "function": {"name": "lookup", "parameters": {"type": "object"}}}],
		"tool_choice": {"type": "function", "function": {"name": "lookup"}}, "parallel_tool_calls": false
	}`))
	if err != nil {
		t.Fatal(err)
	}
	body := <-bodies
	if want := map[string]any{"type": "function", "name": "lookup"}; !reflect.DeepEqual(body["tool_choice"], want) || body["parallel_tool_calls"] != false {
		t.Fatalf("upstream tool_choice=%#v parallel_tool_calls=%#v, want the forced tool without parallel calls", body["tool_choice"], body["parallel_tool_calls"])
	}
	for _, loss := range response.Losses {
		if loss.Path == "tool_choice" || loss.Path == "parallel_tool_calls" {
			t.Fatalf("a carried field was reported lost: %+v", loss)
		}
	}

	_, err = provider.Invoke(context.Background(), codexChatRequest(`{"messages":[{"role":"user","content":"hi"}],"parallel_tool_calls":"no"}`))
	assertCodexFailure(t, err, core.ProviderErrorInvalidRequest, core.ProviderErrorClassification{})
}

// Codex takes structured output over Responses as text.format, which the
// official client sends for an output schema. A Chat request for a JSON
// schema or a JSON object reaches the backend as that text.format, sent and
// streamed alike, through both provider APIs, and the conversion reports
// the rename as advisory.
func TestCodexChatSendsResponseFormatAsTextFormat(t *testing.T) {
	t.Parallel()
	bodies := make(chan map[string]any, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, codexCompletedStream)
	}))
	defer server.Close()
	provider := newFixtureCodex(t, server)
	legacy := newFixtureCodexProvider(t, server, "Required instructions")
	renamed := []core.Loss{{Path: "response_format", Class: translate.LossRenamed, Severity: translate.LossAdvisory, Detail: "converted to text.format"}}
	for format, want := range map[string]map[string]any{
		`{"type":"json_schema","json_schema":{"name":"verdict","description":"The verdict.","strict":true,` +
			`"schema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}}}`: {
			"type": "json_schema", "name": "verdict", "description": "The verdict.", "strict": true,
			"schema": map[string]any{
				"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}},
				"required": []any{"ok"}, "additionalProperties": false,
			},
		},
		`{"type":"json_object"}`: {"type": "json_object"},
	} {
		body := `{"messages":[{"role":"user","content":"Reply in JSON."}],"response_format":` + format + `}`
		response, err := provider.Invoke(context.Background(), codexChatRequest(body))
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		stream, err := provider.Stream(context.Background(), codexChatRequest(body))
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		for {
			if _, err := stream.Next(); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("%s: %v", format, err)
			}
		}
		_ = stream.Close()
		var payload map[string]any
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Complete(context.Background(), "codex-alpha-2026-09", payload, nil); err != nil {
			t.Fatalf("%s: CodexProvider: %v", format, err)
		}
		for _, api := range []string{"sent", "streamed", "CodexProvider"} {
			sent := <-bodies
			if got := sent["text"]; !reflect.DeepEqual(got, map[string]any{"format": want}) {
				t.Fatalf("%s %s: upstream text = %#v, want the format %#v", api, format, got, want)
			}
			if _, leaked := sent["response_format"]; leaked {
				t.Fatalf("%s %s: response_format reached the Responses backend", api, format)
			}
		}
		if !reflect.DeepEqual(response.Losses, renamed) || !reflect.DeepEqual(core.StreamLosses(stream), renamed) {
			t.Fatalf("%s: losses = %+v and %+v, want %+v", format, response.Losses, core.StreamLosses(stream), renamed)
		}
	}
}

// The gateway refuses these rather than drop them; so does Codex, before
// anything is sent. Another target may serve them. A response_format is
// among them when the conversion cannot send it as text.format: one that is
// not an object, is of another type, lacks the json_schema object its type
// needs, or has a member neither API defines.
func TestCodexChatRefusesWhatTheGatewayRefuses(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer server.Close()
	provider := newFixtureCodex(t, server)
	unsupported := core.ProviderErrorClassification{FailoverEligible: true}
	for _, tc := range []struct{ field, value string }{
		{"response_format", `"json_object"`},
		{"response_format", `{"type":"grammar","grammar":"root ::= \"yes\""}`},
		{"response_format", `{"type":"json_schema"}`},
		{"response_format", `{"type":"json_object","schema":{"type":"object"}}`},
		{"response_format", `{"type":"json_schema","json_schema":{"name":"verdict","schema":{"type":"object"},"examples":[]}}`},
		{"n", `2`}, {"logprobs", `true`}, {"top_logprobs", `3`},
		{"modalities", `["text","audio"]`}, {"audio", `{"voice":"fixture"}`}, {"prediction", `{"type":"content"}`},
		{"tools", `[{"type":"computer"}]`},
	} {
		request := codexChatRequest(`{"messages":[{"role":"user","content":"hi"}],"` + tc.field + `":` + tc.value + `}`)
		_, err := provider.Invoke(context.Background(), request)
		assertCodexFailure(t, err, core.ProviderErrorUnsupported, unsupported)
		if tc.field != "tools" && !strings.Contains(err.Error(), tc.field) {
			t.Fatalf("%s %s: error %q does not name the field", tc.field, tc.value, err)
		}
		_, err = provider.Stream(context.Background(), request)
		assertCodexFailure(t, err, core.ProviderErrorUnsupported, unsupported)
	}
	_, err := provider.Invoke(context.Background(), codexChatRequest(`{"model":"codex-alpha-2026-09"}`))
	assertCodexFailure(t, err, core.ProviderErrorInvalidRequest, core.ProviderErrorClassification{})
	if calls.Load() != 0 {
		t.Fatalf("upstream received %d requests Codex cannot serve", calls.Load())
	}
}

func TestCodexStreamsChatAndReportsItsLosses(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`data: {"type":"response.reasoning_summary_text.delta","delta":"thinking"}`,
			`data: {"type":"response.output_text.delta","delta":"answer"}`,
			`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`,
		}, "\n\n")+"\n\n")
	}))
	defer server.Close()
	stream, err := newFixtureCodex(t, server).Stream(context.Background(), codexChatRequest(
		`{"messages":[{"role":"user","content":"go"}],"stream":true,"max_tokens":8,"temperature":0.5}`))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	want := []core.Loss{droppedChatField("max_tokens", false), droppedChatField("temperature", false)}
	if losses := core.StreamLosses(stream); !reflect.DeepEqual(losses, want) {
		t.Fatalf("losses before the first frame = %+v, want %+v", losses, want)
	}
	var chunks strings.Builder
	for {
		frame, err := stream.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		chunks.Write(frame)
	}
	for _, expected := range []string{`"reasoning_content":"thinking"`, `"content":"answer"`, `"total_tokens":5`} {
		if !strings.Contains(chunks.String(), expected) {
			t.Fatalf("stream missing %s: %s", expected, chunks.String())
		}
	}
	if !strings.HasSuffix(chunks.String(), "data: [DONE]\n\n") {
		t.Fatalf("stream is not terminal Chat SSE: %q", chunks.String())
	}
}

// Codex serves a Gemini history as CodexProvider always has, and reports
// each signature it drops, as advisory.
func TestCodexChatServesThoughtSignatureHistories(t *testing.T) {
	t.Parallel()
	bodies := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- string(body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, codexCompletedStream)
	}))
	defer server.Close()
	response, err := newFixtureCodex(t, server).Invoke(context.Background(), codexChatRequest(`{"messages":[
		{"role":"user","content":"look it up"},
		{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","thought_signature":"fixture-signature-c",
			"function":{"name":"lookup","arguments":"{}","thought_signature":"fixture-signature-b"},
			"extra_content":{"google":{"thought_signature":"fixture-signature-a"}}}]},
		{"role":"tool","tool_call_id":"call_1","content":"found"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if body := <-bodies; strings.Contains(body, "fixture-signature") || !strings.Contains(body, `"function_call"`) {
		t.Fatalf("upstream request = %s, want the tool call without its signatures", body)
	}
	signatures := 0
	for _, loss := range response.Losses {
		if loss.Severity != translate.LossAdvisory {
			t.Fatalf("loss %+v is not advisory", loss)
		}
		if strings.HasSuffix(loss.Path, ".thought_signature") && loss.Class == translate.LossDropped {
			signatures++
		}
	}
	if signatures != 3 {
		t.Fatalf("losses = %+v, want the three dropped signatures", response.Losses)
	}
}
