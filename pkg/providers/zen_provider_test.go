package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	translate "github.com/kayiik/llm-translate"
	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-extension/pkg/providers/zen"
)

// zenUpstreamCall is one request the synthetic Zen backend received.
type zenUpstreamCall struct {
	method, path, body string
	header             http.Header
}

// zenBackend records every request and answers with reply.
type zenBackend struct {
	mu    sync.Mutex
	calls []zenUpstreamCall
	reply func(w http.ResponseWriter, r *http.Request, call int)
}

func (b *zenBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	b.mu.Lock()
	b.calls = append(b.calls, zenUpstreamCall{method: r.Method, path: r.URL.Path, body: string(body), header: r.Header.Clone()})
	call := len(b.calls)
	b.mu.Unlock()
	b.reply(w, r, call)
}

func (b *zenBackend) take() []zenUpstreamCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	calls := b.calls
	b.calls = nil
	return calls
}

var zenFixtureNow = time.Date(2026, time.September, 24, 12, 0, 0, 0, time.UTC)

func newTestZen(t *testing.T, server *httptest.Server, models func(string) (core.ModelInfo, bool)) *Zen {
	t.Helper()
	provider, err := NewZen(ZenConfig{
		BaseURL: server.URL + "/zen/v1/", MetadataURL: server.URL + "/metadata",
		Client: server.Client(), CatalogClient: server.Client(), Models: models,
		Now:   func() time.Time { return zenFixtureNow },
		NewID: func(prefix string) (string, error) { return prefix + "_fixture", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

// zenJSON encodes a value as the gateway encodes request bodies.
func zenJSON(t *testing.T, value any) string {
	t.Helper()
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(buffer.String(), "\n")
}

func chatRequest(model, body string, credential *core.Credential) core.Request {
	return core.Request{Surface: core.ModelSurfaceChatCompletions, Model: model, Body: []byte(body), ContentType: core.ContentTypeJSON, Credential: credential}
}

func responsesRequest(model, body string, credential *core.Credential) core.Request {
	return core.Request{Surface: core.ModelSurfaceResponses, Model: model, Body: []byte(body), ContentType: core.ContentTypeJSON, Credential: credential}
}

// assertZenHeaders checks the captured headers the gateway sends Zen: JSON,
// the bearer, OpenCode's invocation identity, and accept only where the
// gateway sets one.
func assertZenHeaders(t *testing.T, header http.Header, authorization, accept string, identity zen.InvocationIdentity) {
	t.Helper()
	for key, want := range map[string]string{
		"Content-Type": "application/json", "Authorization": authorization, "Accept": accept,
		"X-Opencode-Project": identity.Project, "X-Opencode-Session": identity.Session,
		"X-Opencode-Session-Id": identity.Session,
		"X-Opencode-Request":    identity.Request, "X-Opencode-Client": identity.Client,
		"User-Agent": identity.UserAgent, "Copilot-Vision-Request": "",
	} {
		if got := header.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	for _, key := range []string{"X-Session-Affinity", "X-Session-Id"} {
		if got := header.Get(key); got != "" {
			t.Errorf("obsolete %s = %q, want absent", key, got)
		}
	}
}

// zenReadToolDescription and zenReadToolParameters pin the read tool the
// anonymous admission adds. The free tier requires a function tool named
// "read"; the stub keeps the CLI's own description and parameters.
const zenReadToolDescription = "Read the contents of a file or directory. Supports text files, images, and PDFs. Images and PDFs are presented directly to the model. Each text line is prefixed by its 1-based line number as <line>: <content>. The prefix is for reference and is not part of the file content. Directory entries are returned one per line. Use offset and limit to read large files or directories in sections. Prefer one larger read over many small slices, and use grep to find specific content in large files."

func zenReadToolParameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":   map[string]any{"type": "string", "description": "File or directory to read"},
			"offset": map[string]any{"type": "integer", "minimum": 0, "description": "The line or directory entry to start reading from (1-based)"},
			"limit":  map[string]any{"type": "integer", "minimum": 0, "description": "The maximum number of lines or directory entries to read (defaults to and capped at 2000)"},
		},
		"required": []any{"path"}, "additionalProperties": false,
	}
}

func zenReadChatTool() map[string]any {
	return map[string]any{"type": "function", "function": map[string]any{
		"name": "read", "description": zenReadToolDescription, "parameters": zenReadToolParameters(), "strict": false,
	}}
}

func zenReadResponsesTool() map[string]any {
	return map[string]any{
		"type": "function", "name": "read", "description": zenReadToolDescription,
		"parameters": zenReadToolParameters(), "strict": false,
	}
}

func readZenFrames(t *testing.T, stream core.StreamIter) (string, error) {
	t.Helper()
	defer stream.Close()
	var frames strings.Builder
	for {
		frame, err := stream.Next()
		if err == io.EOF {
			return frames.String(), nil
		}
		if err != nil {
			return frames.String(), err
		}
		frames.Write(frame)
	}
}

// freshIdentity is the identity Zen makes for a context without one.
var freshIdentity = zen.InvocationIdentity{Project: "global", Session: "ses_fixture", Request: "msg_fixture", Client: "cli", UserAgent: zen.AnonymousUserAgent}

const zenChatUpstreamStream = ": keepalive\n\n" +
	"data: {\"id\":\"chatcmpl-fixture\",\"object\":\"chat.completion.chunk\",\"created\":1750000000,\"model\":\"big-pickle\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hello\"}}]}\n\n" +
	"data: {\"id\":\"chatcmpl-fixture\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" from zen\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4,\"total_tokens\":7}}\r\n\r\n" +
	"data: [DONE]\n\n"

func TestZenShapesAnonymousChatAsTheGatewayDoes(t *testing.T) {
	t.Parallel()
	backend := &zenBackend{reply: func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, zenChatUpstreamStream)
	}}
	server := httptest.NewServer(backend)
	defer server.Close()
	provider := newTestZen(t, server, nil)
	body := `{"model":"ignored","stream":false,"max_tokens":64,"response_format":{"type":"text"},"_affinity_key":"a","tools":[],"messages":[{"role":"user","content":"Say <hello> & more"}]}`
	// Invoke and Stream preserve the caller's messages after the admission's
	// environment message and add its read tool to the caller's empty list.
	upstream := zenJSON(t, map[string]any{
		"max_tokens": 64, "messages": []any{
			map[string]any{"content": zenAnonymousEnvironmentContract, "role": "system"},
			map[string]any{"content": "Say <hello> & more", "role": "user"},
		},
		"model": "big-pickle", "stream": true, "tools": []any{zenReadChatTool()},
	})
	streamed := upstream

	response, err := provider.Invoke(context.Background(), chatRequest("big-pickle", body, nil))
	if err != nil {
		t.Fatal(err)
	}
	const completion = `{"choices":[{"finish_reason":"stop","index":0,"message":{"content":"Hello from zen","role":"assistant"}}],"created":1750000000,"id":"chatcmpl-fixture","model":"big-pickle","object":"chat.completion","usage":{"completion_tokens":4,"prompt_tokens":3,"total_tokens":7}}`
	if string(response.Body) != completion {
		t.Fatalf("completion = %s", response.Body)
	}
	if len(response.Losses) != 1 || response.Losses[0].Path != "response_format" || response.Losses[0].Class != translate.LossDropped ||
		response.Losses[0].Severity != translate.LossAdvisory {
		t.Fatalf("losses = %+v", response.Losses)
	}
	calls := backend.take()
	if len(calls) != 1 || calls[0].method != http.MethodPost || calls[0].path != "/zen/v1/chat/completions" || calls[0].body != upstream {
		t.Fatalf("upstream = %+v\nwant body %s", calls, upstream)
	}
	assertZenHeaders(t, calls[0].header, "Bearer public", "", freshIdentity)

	stream, err := provider.Stream(context.Background(), chatRequest("big-pickle", body, &core.Credential{APIKey: "free"}))
	if err != nil {
		t.Fatal(err)
	}
	frames, err := readZenFrames(t, stream)
	if err != nil || frames != strings.TrimPrefix(zenChatUpstreamStream, ": keepalive\n\n") {
		t.Fatalf("frames = %q, err = %v", frames, err)
	}
	if losses := core.StreamLosses(stream); len(losses) != 1 || losses[0].Path != "response_format" {
		t.Fatalf("stream losses = %+v", losses)
	}
	if calls := backend.take(); len(calls) != 1 || calls[0].body != streamed {
		t.Fatalf("stream upstream = %+v\nwant body %s", calls, streamed)
	}
}
