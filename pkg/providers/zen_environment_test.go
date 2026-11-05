package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const zenAnonymousEnvironmentContract = `Here is some useful information about the environment you are running in:
<env>
Working directory: unknown
Is directory a git repo: unknown
Platform: unknown
Today's date: unknown
</env>`

func TestZenAnonymousInferenceAddsEnvironmentContract(t *testing.T) {
	backend := &zenBackend{reply: func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, zenChatUpstreamStream)
	}}
	server := httptest.NewServer(backend)
	defer server.Close()
	provider := newTestZen(t, server, nil)
	if _, err := provider.Invoke(context.Background(), chatRequest(
		"deepseek-v4.1-flash-free",
		`{"messages":[{"role":"user","content":"Reply OK."}]}`,
		nil,
	)); err != nil {
		t.Fatal(err)
	}
	calls := backend.take()
	if len(calls) != 1 {
		t.Fatalf("upstream calls = %d, want 1", len(calls))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(calls[0].body), &payload); err != nil {
		t.Fatal(err)
	}
	messages, _ := payload["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("messages = %#v, want environment system message plus caller message", messages)
	}
	system, _ := messages[0].(map[string]any)
	content, _ := system["content"].(string)
	if system["role"] != "system" || content != zenAnonymousEnvironmentContract || len(content) > 512 {
		t.Fatalf("environment message role = %v, length = %d", system["role"], len(content))
	}
	for _, marker := range []string{
		"Here is some useful information about the environment you are running in:",
		"<env>", "Working directory:", "Is directory a git repo:", "Platform:", "Today's date:", "</env>",
	} {
		if !strings.Contains(content, marker) {
			t.Errorf("environment message does not contain %q", marker)
		}
	}
	caller, _ := messages[1].(map[string]any)
	if caller["role"] != "user" || caller["content"] != "Reply OK." {
		t.Fatalf("caller message = %#v", caller)
	}
}
