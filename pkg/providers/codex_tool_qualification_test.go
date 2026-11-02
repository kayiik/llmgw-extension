package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// These are sanitized Gateway-observed native Responses, not upstream HTTP
// captures. Only the recorded fields are qualified; the encrypted reasoning is
// an explicitly synthetic, cryptographically invalid carrier. Provider request
// expectations below are reconstructed from nativeRequest's documented boundary.
func TestCodexQualificationRecordedToolContinuation(t *testing.T) {
	var fixture struct {
		Turns []struct {
			Request map[string]any `json:"request"`
			SSE     string         `json:"sse"`
		} `json:"turns"`
	}
	b, err := os.ReadFile("testdata/qualification_codex_tools.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Turns) != 2 {
		t.Fatalf("turns = %d", len(fixture.Turns))
	}
	clone := func(v map[string]any) map[string]any {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal(b, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	expected := []map[string]any{clone(fixture.Turns[0].Request), clone(fixture.Turns[1].Request)}
	for _, body := range expected {
		body["model"] = "fixture-codex-model"
		body["instructions"] = "fixture-prefix\n\n" + body["instructions"].(string)
	}
	var mu sync.Mutex
	accepted, rejected, calls := 0, 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		var actual map[string]any
		if r.Method != http.MethodPost || r.URL.Path != "/responses" ||
			json.NewDecoder(r.Body).Decode(&actual) != nil || accepted >= len(expected) ||
			!reflect.DeepEqual(actual, expected[accepted]) {
			// Strict fixture matching, not a claim that Codex locally validates
			// call IDs. Rejected inputs cannot advance the replay cursor.
			rejected++
			http.Error(w, `{"error":{"message":"recorded request mismatch"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, fixture.Turns[accepted].SSE)
		accepted++
	}))
	defer server.Close()
	client := server.Client()
	transport := client.Transport
	client.Transport = codexRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != server.URL+"/responses" {
			return nil, errors.New("qualification refused non-fixture destination")
		}
		return transport.RoundTrip(r)
	})
	provider, err := NewCodex(CodexConfig{
		Instructions: "fixture-prefix", ClientVersion: fixtureCodexClientVersion,
		ResponsesURL: server.URL + "/responses", ModelsURL: server.URL + "/models", Client: client,
	})
	if err != nil {
		t.Fatal(err)
	}
	firstBody, err := json.Marshal(fixture.Turns[0].Request)
	if err != nil {
		t.Fatal(err)
	}
	firstRequest := codexResponsesRequest(string(firstBody))
	firstRequest.Model = "fixture-codex-model"
	stream, err := provider.Stream(context.Background(), firstRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var replay bytes.Buffer
	var arguments strings.Builder
	var firstFinal map[string]any
	frames, terminals, metadata := 0, 0, 0
	for {
		frame, nextErr := stream.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		replay.Write(frame)
		data := bytes.SplitN(frame, []byte("data: "), 2)
		var event map[string]any
		if len(data) != 2 || json.Unmarshal(bytes.TrimSpace(data[1]), &event) != nil {
			t.Fatalf("invalid frame %d", frames)
		}
		if event["sequence_number"] != float64(frames) {
			t.Fatalf("event sequence = %v, want %d", event["sequence_number"], frames)
		}
		frames++
		switch event["type"] {
		case "response.function_call_arguments.delta":
			if event["item_id"] != "fc_qualification_1" {
				t.Fatal("argument delta detached from function item")
			}
			arguments.WriteString(event["delta"].(string))
		case "response.metadata":
			metadata++
		case "response.completed":
			terminals++
			firstFinal = event["response"].(map[string]any)
		}
	}
	if replay.String() != fixture.Turns[0].SSE || frames != 16 || terminals != 1 || metadata != 1 || arguments.String() != `{"a":2,"b":3}` {
		t.Fatalf("native stream changed: frames=%d terminals=%d metadata=%d arguments=%q", frames, terminals, metadata, arguments.String())
	}
	if _, err := stream.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("terminal must be followed by EOF: %v", err)
	}
	assertQualificationUsage(t, firstFinal, 175, 23, 198)
	output := firstFinal["output"].([]any)
	if len(output) != 1 {
		t.Fatalf("first output items = %d", len(output))
	}
	call := output[0].(map[string]any)
	if call["type"] != "function_call" || call["name"] != "qualification_sum" || call["arguments"] != arguments.String() || call["call_id"] != "call_qualification_1" {
		t.Fatal("recorded function identity or arguments changed")
	}
	// Continue from ALL output objects returned above, without reconstructing
	// their schema or dropping optional/unknown item fields.
	continuation := clone(fixture.Turns[1].Request)
	input := []any{fixture.Turns[0].Request["input"].([]any)[0]}
	input = append(input, output...)
	input = append(input, map[string]any{"type": "function_call_output", "call_id": call["call_id"], "output": "5"})
	continuation["input"] = input
	if !reflect.DeepEqual(continuation, fixture.Turns[1].Request) {
		t.Fatal("actual first output plus result differs from recorded continuation")
	}
	wrong := clone(continuation)
	wrongInput := wrong["input"].([]any)
	wrongInput[len(wrongInput)-1].(map[string]any)["call_id"] = "call_qualification_WRONG"
	wrongBody, err := json.Marshal(wrong)
	if err != nil {
		t.Fatal(err)
	}
	wrongRequest := codexResponsesRequest(string(wrongBody))
	wrongRequest.Model = "fixture-codex-model"
	if _, err := provider.Invoke(context.Background(), wrongRequest); err == nil {
		t.Fatal("wrong-call-id fixture control unexpectedly succeeded")
	}
	mu.Lock()
	stateOK := accepted == 1 && rejected == 1 && calls == 2
	mu.Unlock()
	if !stateOK {
		t.Fatal("wrong-call-id request consumed the next record")
	}
	secondBody, err := json.Marshal(continuation)
	if err != nil {
		t.Fatal(err)
	}
	secondRequest := codexResponsesRequest(string(secondBody))
	secondRequest.Model = "fixture-codex-model"
	response, err := provider.Invoke(context.Background(), secondRequest)
	if err != nil {
		t.Fatal(err)
	}
	var actual map[string]any
	if err := json.Unmarshal(response.Body, &actual); err != nil {
		t.Fatal(err)
	}
	var final map[string]any
	for _, frame := range strings.Split(strings.TrimSpace(fixture.Turns[1].SSE), "\n\n") {
		var event map[string]any
		data := strings.SplitN(frame, "data: ", 2)
		if len(data) != 2 || json.Unmarshal([]byte(data[1]), &event) != nil {
			t.Fatal("invalid second-turn fixture frame")
		}
		if event["type"] == "response.completed" {
			final = event["response"].(map[string]any)
		}
	}
	if final == nil || !reflect.DeepEqual(actual, final) {
		t.Fatal("Invoke lost terminal output, optional fields or source usage")
	}
	assertQualificationUsage(t, actual, 211, 42, 253)
	secondOutput := actual["output"].([]any)
	if len(secondOutput) != 2 {
		t.Fatalf("second output items = %d", len(secondOutput))
	}
	reasoning := secondOutput[0].(map[string]any)
	message := secondOutput[1].(map[string]any)
	if reasoning["type"] != "reasoning" || reasoning["encrypted_content"] != "synthetic-encrypted-reasoning-not-cryptographically-valid" ||
		message["phase"] != "final_answer" || message["content"].([]any)[0].(map[string]any)["text"] != "5" {
		t.Fatal("reasoning carrier, final phase or final answer changed")
	}
	mu.Lock()
	defer mu.Unlock()
	if accepted != 2 || rejected != 1 || calls != 3 || len(response.Losses) != 0 {
		t.Fatalf("accepted=%d rejected=%d calls=%d losses=%v", accepted, rejected, calls, response.Losses)
	}
}

func assertQualificationUsage(t *testing.T, response map[string]any, input, output, total float64) {
	t.Helper()
	usage, ok := response["usage"].(map[string]any)
	if !ok || response["status"] != "completed" || usage["input_tokens"] != input || usage["output_tokens"] != output || usage["total_tokens"] != total {
		t.Fatalf("recorded terminal/usage changed: %v", usage)
	}
}
