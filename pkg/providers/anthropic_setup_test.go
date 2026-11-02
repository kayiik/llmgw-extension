package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-extension/pkg/auth/anthropic"
)

// A setup token's non-streaming completion is assembled from these native
// Messages events. The tool's integer argument must survive the next turn.
const anthropicToolStream = "data: " + `{"type":"message_start","message":{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-fixture","content":[],"vendor_metadata":{"sequence":9007199254740993},"usage":{"input_tokens":9,"cache_read_input_tokens":3}}}` + "\n\n" +
	"data: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
	"data: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Looking up the record."}}` + "\n\n" +
	"data: " + `{"type":"content_block_stop","index":0}` + "\n\n" +
	"data: " + `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tool_fixture","name":"lookup","input":{}}}` + "\n\n" +
	"data: " + `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"record_id\":9007199254740993}"}}` + "\n\n" +
	"data: " + `{"type":"content_block_stop","index":1}` + "\n\n" +
	"data: " + `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":7}}` + "\n\n" +
	"data: " + `{"type":"message_stop"}` + "\n\n"

type anthropicRoundTrip func(*http.Request) (*http.Response, error)

func (f anthropicRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestAnthropicSetupInvokePreservesToolArgumentsAndUsage(t *testing.T) {
	t.Parallel()
	client := &http.Client{Transport: anthropicRoundTrip(func(request *http.Request) (*http.Response, error) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if request.URL.Path != "/v1/messages" || string(body["stream"]) != "true" || string(body["model"]) != `"claude-fixture"` {
			t.Fatalf("setup-token request path/model/stream = %s/%s/%s", request.URL.Path, body["model"], body["stream"])
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {core.ContentTypeEventStream}}, Body: io.NopCloser(strings.NewReader(anthropicToolStream))}, nil
	})}
	vertical, err := NewAnthropicSetupVertical(client)
	if err != nil {
		t.Fatal(err)
	}
	response, err := vertical.Invoke(context.Background(), core.Request{
		Surface: core.ModelSurfaceMessages, Model: "claude-fixture", ContentType: core.ContentTypeJSON,
		Body:       []byte(`{"messages":[{"role":"user","content":"Look up this record"}],"max_tokens":100}`),
		Credential: &core.Credential{Token: anthropic.SetupTokenPrefix + strings.Repeat("x", 80)},
	})
	if err != nil {
		t.Fatal(err)
	}
	var message struct {
		ID         string `json:"id"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type  string                     `json:"type"`
			ID    string                     `json:"id"`
			Name  string                     `json:"name"`
			Text  string                     `json:"text"`
			Input map[string]json.RawMessage `json:"input"`
		} `json:"content"`
		Usage    map[string]int             `json:"usage"`
		Metadata map[string]json.RawMessage `json:"vendor_metadata"`
	}
	if err := json.Unmarshal(response.Body, &message); err != nil {
		t.Fatal(err)
	}
	if response.ContentType != core.ContentTypeJSON || message.ID != "msg_fixture" || message.StopReason != "tool_use" || len(message.Content) != 2 {
		t.Fatalf("assembled message = %s (%s)", response.Body, response.ContentType)
	}
	text, tool := message.Content[0], message.Content[1]
	if text.Type != "text" || text.Text != "Looking up the record." || tool.Type != "tool_use" || tool.ID != "tool_fixture" || tool.Name != "lookup" {
		t.Fatalf("content/correlation changed: %s", response.Body)
	}
	if got := string(tool.Input["record_id"]); got != "9007199254740993" {
		t.Errorf("tool record_id = %s, want 9007199254740993 unchanged for the tool-result turn", got)
	}
	if got := string(message.Metadata["sequence"]); got != "9007199254740993" {
		t.Errorf("optional metadata sequence = %s, want 9007199254740993 unchanged", got)
	}
	if message.Usage["input_tokens"] != 9 || message.Usage["cache_read_input_tokens"] != 3 || message.Usage["output_tokens"] != 7 {
		t.Errorf("merged usage = %v", message.Usage)
	}
}

func TestAnthropicSetupAssemblyRejectsIncompleteAndMalformedStreams(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		body string
	}{
		{"missing terminal", strings.TrimSuffix(anthropicToolStream, "data: {\"type\":\"message_stop\"}\n\n")},
		{"continued after terminal", anthropicToolStream + "data: {\"type\":\"ping\"}\n\n"},
		{"two JSON values in an event", strings.Replace(anthropicToolStream, `{"type":"message_stop"}`, `{"type":"message_stop"} {}`, 1)},
		{"two JSON values in tool input", strings.Replace(anthropicToolStream, `9007199254740993}"`, `9007199254740993} {}"`, 1)},
		{"invalid JSON tool input", strings.Replace(anthropicToolStream, `9007199254740993}"`, `not-json}"`, 1)},
		{"provider error", strings.Replace(anthropicToolStream, `{"type":"message_stop"}`, `{"type":"error","error":{"type":"overloaded_error","message":"fixture failure"}}`, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.body == anthropicToolStream {
				t.Fatal("invalid fixture did not change the original stream")
			}
			if body, err := readAnthropicStreamedMessage(context.Background(), strings.NewReader(test.body)); err == nil {
				t.Fatalf("unusable stream assembled a successful message: %s", body)
			}
		})
	}
}

func TestAnthropicSetupVerticalDoesNotMutateCallerCredential(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"invoke", "stream", "catalog"} {
		t.Run(operation, func(t *testing.T) {
			credential := &core.Credential{Token: anthropic.SetupTokenPrefix + strings.Repeat("x", 80)}
			calls := 0
			client := &http.Client{Transport: anthropicRoundTrip(func(request *http.Request) (*http.Response, error) {
				calls++
				if request.Header.Get("Authorization") != "Bearer "+credential.Token || request.Header.Get("x-api-key") != "" || !strings.Contains(request.Header.Get("anthropic-beta"), anthropic.OAuthBeta) {
					t.Fatal("supplied setup token did not use bearer authentication and the beta marker")
				}
				body, contentType := anthropicToolStream, core.ContentTypeEventStream
				if operation == "catalog" {
					body, contentType = `{"data":[]}`, core.ContentTypeJSON
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			vertical, err := NewAnthropicSetupVertical(client)
			if err != nil {
				t.Fatal(err)
			}
			vertical.provider.catalogClient = client
			request := core.Request{Surface: core.ModelSurfaceMessages, Model: "claude-fixture", ContentType: core.ContentTypeJSON, Body: []byte(`{"messages":[],"max_tokens":100}`), Credential: credential}
			switch operation {
			case "invoke":
				_, err = vertical.Invoke(context.Background(), request)
			case "stream":
				var stream core.StreamIter
				stream, err = vertical.Stream(context.Background(), request)
				if err == nil {
					defer stream.Close()
					var actual bytes.Buffer
					for {
						chunk, nextErr := stream.Next()
						if nextErr == io.EOF {
							break
						}
						if nextErr != nil {
							t.Fatal(nextErr)
						}
						actual.Write(chunk)
					}
					if actual.String() != anthropicToolStream {
						t.Error("native Messages records were rewritten")
					}
				}
			case "catalog":
				_, err = vertical.ListModels(context.Background(), credential)
			}
			if err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Errorf("upstream calls = %d, want exactly the requested operation", calls)
			}
			if credential.TokenType != "" {
				t.Errorf("caller credential kind changed to %q", credential.TokenType)
			}
			info := vertical.Info()
			if info.HasOAuth || info.HasRefresh || len(info.OAuthMethods) != 0 {
				t.Errorf("setup-token adapter advertises browser/refresh authentication: %+v", info)
			}
		})
	}
}

func TestAnthropicSetupNativeStreamKeepsUnknownEventsAndDetectsTruncation(t *testing.T) {
	t.Parallel()
	for _, complete := range []bool{true, false} {
		name := "complete"
		if !complete {
			name = "truncated"
		}
		t.Run(name, func(t *testing.T) {
			body := ": upstream extension\r\nevent: vendor.notice\r\ndata: {\"type\":\"vendor_notice\",\"sequence\":9007199254740993}\r\n\r\n" + anthropicToolStream
			if !complete {
				body = strings.TrimSuffix(body, "data: {\"type\":\"message_stop\"}\n\n")
			}
			client := &http.Client{Transport: anthropicRoundTrip(func(request *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {core.ContentTypeEventStream}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			vertical, err := NewAnthropicSetupVertical(client)
			if err != nil {
				t.Fatal(err)
			}
			stream, err := vertical.Stream(context.Background(), core.Request{
				Surface: core.ModelSurfaceMessages, Model: "unlisted-native-model", ContentType: core.ContentTypeJSON,
				Body:       []byte(`{"messages":[],"max_tokens":100}`),
				Credential: &core.Credential{Token: anthropic.SetupTokenPrefix + strings.Repeat("x", 80)},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			var actual bytes.Buffer
			for {
				chunk, nextErr := stream.Next()
				if nextErr != nil {
					if complete && nextErr != io.EOF || !complete && nextErr == io.EOF {
						t.Fatalf("complete=%t: final error = %v", complete, nextErr)
					}
					break
				}
				actual.Write(chunk)
			}
			if actual.String() != body {
				t.Error("native event name, attributes or framing changed")
			}
		})
	}
}
