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
	"strings"
	"sync/atomic"
	"testing"

	core "github.com/kayiik/llmgw-core"
)

// The fixture is sanitized Gateway-observed native Responses data frames from a
// real synthetic-prompt call, not a complete upstream HTTP exchange. Request
// setup below is synthetic, not a recording of the provider-side request.
func TestCodexRecordedNativeStream(t *testing.T) {
	recorded, err := os.ReadFile("testdata/recorded_codex_responses.sse")
	if err != nil {
		t.Fatal(err)
	}
	// Git may check out the fixture with CRLF on Windows. Compare the SSE
	// adapter's canonical LF frames, independent of the checkout setting.
	recorded = bytes.ReplaceAll(recorded, []byte("\r\n"), []byte("\n"))
	terminal := bytes.LastIndex(recorded, []byte("event: response.completed\n"))
	if terminal < 0 {
		t.Fatal("recording has no completed event")
	}
	for _, tc := range []struct {
		name    string
		body    []byte
		missing bool
	}{
		{name: "completed", body: recorded},
		{name: "missing_terminal", body: recorded[:terminal], missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/responses" ||
					payload["model"] != "fixture-codex-model" || payload["stream"] != true || payload["store"] != false {
					t.Errorf("unexpected native request: %s %s %+v", r.Method, r.URL.Path, payload)
				}
				if r.Header.Get("Authorization") != "Bearer caller-token" {
					t.Error("synthetic credential was not carried")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write(tc.body)
			}))
			defer server.Close()
			// Reject any destination except this loopback server, including discovery.
			client := server.Client()
			transport := client.Transport
			client.Transport = codexRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != server.URL+"/responses" {
					return nil, errors.New("non-fixture upstream refused")
				}
				return transport.RoundTrip(r)
			})
			provider, err := NewCodex(CodexConfig{
				Instructions: "Reply with exactly OK.", ClientVersion: fixtureCodexClientVersion,
				ResponsesURL: server.URL + "/responses", ModelsURL: server.URL + "/models", Client: client,
			})
			if err != nil {
				t.Fatal(err)
			}
			request := codexResponsesRequest(`{"input":"Reply with exactly OK."}`)
			request.Model = "fixture-codex-model"
			stream, err := provider.Stream(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			var replay bytes.Buffer
			var text strings.Builder
			var completed, frames int
			for {
				frame, nextErr := stream.Next()
				if nextErr != nil {
					if tc.missing {
						var invocation *InvocationError
						if errors.Is(nextErr, io.EOF) || !errors.As(nextErr, &invocation) || invocation.Cause == nil ||
							!strings.Contains(invocation.Cause.Error(), "without a terminal response event") {
							t.Fatalf("missing terminal must fail, got %v", nextErr)
						}
						assertCodexFailure(t, nextErr, core.ProviderErrorUpstream, core.ProviderErrorClassification{FailoverEligible: true, CircuitFailure: true})
					} else if !errors.Is(nextErr, io.EOF) {
						t.Fatal(nextErr)
					}
					break
				}
				replay.Write(frame)
				var event struct {
					Type           string          `json:"type"`
					SequenceNumber int             `json:"sequence_number"`
					ItemID         string          `json:"item_id"`
					ResponseID     string          `json:"response_id"`
					Delta          string          `json:"delta"`
					Response       json.RawMessage `json:"response"`
					Item           struct {
						ID string `json:"id"`
					} `json:"item"`
				}
				data := bytes.SplitN(frame, []byte("data: "), 2)
				if len(data) != 2 || json.Unmarshal(bytes.TrimSpace(data[1]), &event) != nil {
					t.Fatalf("invalid replay event %q", frame)
				}
				if event.SequenceNumber != frames {
					t.Fatalf("sequence = %d, want %d", event.SequenceNumber, frames)
				}
				frames++
				if event.ItemID != "" && event.ItemID != "msg_recorded_1" ||
					event.Item.ID != "" && event.Item.ID != "msg_recorded_1" ||
					event.ResponseID != "" && event.ResponseID != "resp_recorded" {
					t.Fatalf("lost item/response correlation: %+v", event)
				}
				text.WriteString(event.Delta)
				if len(event.Response) > 0 {
					var response map[string]any
					if err := json.Unmarshal(event.Response, &response); err != nil {
						t.Fatal(err)
					}
					if response["id"] != "resp_recorded" {
						t.Fatalf("response ID = %v", response["id"])
					}
					if event.Type == "response.completed" {
						completed++
						if response["status"] != "completed" {
							t.Fatalf("terminal status = %v", response["status"])
						}
						usage := response["usage"].(map[string]any)
						if usage["input_tokens"] != float64(33) || usage["output_tokens"] != float64(5) || usage["total_tokens"] != float64(38) {
							t.Fatalf("source usage changed: %+v", usage)
						}
						output := response["output"].([]any)[0].(map[string]any)
						content := output["content"].([]any)[0].(map[string]any)
						items := usage["attribution"].(map[string]any)["items"].(map[string]any)
						if output["id"] != "msg_recorded_1" || content["text"] != "OK" || len(items) != 2 ||
							items["msg_recorded_1"] == nil || items["msg_recorded_2"] == nil {
							t.Fatal("terminal output/usage attribution lost correlation")
						}
					} else if response["usage"] != nil {
						t.Fatal("usage was invented before the terminal event")
					}
				}
			}
			wantFrames, wantCompleted := 10, 1
			if tc.missing {
				wantFrames, wantCompleted = 9, 0
			}
			if frames != wantFrames || completed != wantCompleted || text.String() != "OK" || calls.Load() != 1 {
				t.Fatalf("frames=%d terminal=%d text=%q calls=%d", frames, completed, text.String(), calls.Load())
			}
			if !bytes.Equal(replay.Bytes(), tc.body) {
				t.Fatal("native adapter changed recorded frame bytes")
			}
			if !tc.missing {
				if _, err := stream.Next(); !errors.Is(err, io.EOF) {
					t.Fatalf("terminal repeated instead of EOF: %v", err)
				}
			}
		})
	}
}
