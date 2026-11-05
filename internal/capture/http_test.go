package capture

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

type closeIdleTransport struct {
	closed bool
}

func (t *closeIdleTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("not called")
}

func (t *closeIdleTransport) CloseIdleConnections() {
	t.closed = true
}

func TestCaptureClientForwardsCloseIdleConnections(t *testing.T) {
	next := &closeIdleTransport{}
	recorder, err := New(t.TempDir(), []string{"fixture"})
	if err != nil {
		t.Fatal(err)
	}
	client := recorder.Client(&http.Client{Transport: next}, "fixture")
	client.CloseIdleConnections()
	if !next.closed {
		t.Fatal("capture transport did not close its wrapped transport's idle connections")
	}
}

func TestSelectedExtensionCallCapturesProviderWireWithoutSecretAndCapsAttempts(t *testing.T) {
	count := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count++
		if r.Header.Get("Authorization") != "Bearer synthetic-extension-access" {
			t.Error("outbound provider lost its real authorization header")
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	recorder, err := New(dir, []string{"capture-extension-one"})
	if err != nil {
		t.Fatal(err)
	}
	client := recorder.Client(server.Client(), "fixture_extension")
	request := func(id string) *http.Request {
		req, err := http.NewRequestWithContext(WithID(context.Background(), id), http.MethodPost, server.URL+"/v1/chat/completions", bytes.NewBufferString(`{"model":"fixture"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer synthetic-extension-access")
		req.Header.Set("Content-Type", "application/json")
		return req
	}
	for _, id := range []string{"ordinary", "capture-extension-one"} {
		response, err := client.Do(request(id))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || count != 2 {
		t.Fatalf("capture inventory=%d source attempts=%d err=%v", len(files), count, err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, files[0].Name()))
	var captured Record
	if err := json.Unmarshal(raw, &captured); err != nil {
		t.Fatal(err)
	}
	if captured.Provider != "fixture_extension" || captured.RequestID != "capture-extension-one" || captured.Status != 200 || !captured.Complete || len(captured.AuthForms) != 1 || captured.AuthForms[0] != "bearer" {
		t.Fatalf("wrong provider wire envelope: %+v", captured)
	}
	requestBody, _ := base64.StdEncoding.DecodeString(captured.RequestBodyBase64)
	if string(requestBody) != `{"model":"fixture"}` || bytes.Contains(raw, []byte("synthetic-extension-access")) {
		t.Fatal("capture altered the source body or logged credential material")
	}
	for attempt := 2; attempt <= 10; attempt++ {
		response, err := client.Do(request("capture-extension-one"))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	if _, err := client.Do(request("capture-extension-one")); err == nil || count != 11 {
		t.Fatalf("eleventh provider attempt was not blocked before source I/O: calls=%d err=%v", count, err)
	}
}

func TestCodexEventStreamWithoutContentTypeHasTerminalBeforeEOF(t *testing.T) {
	const stream = "event: response.output_text.delta\ndata: {\"delta\":\"CAPTURE_OK\"}\n\nevent: response.completed\ndata: {\"response\":{\"status\":\"completed\"}}\n\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, stream)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	dir := t.TempDir()
	recorder, err := New(dir, []string{"codex-terminal"})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(WithID(context.Background(), "codex-terminal"), "POST", server.URL+"/backend-api/codex/responses", nil)
	response, err := recorder.Client(server.Client(), "openai_codex").Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(stream))
	if _, err := io.ReadFull(response.Body, buf); err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("recorded files=%d err=%v", len(files), err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	var captured Record
	if err := json.Unmarshal(raw, &captured); err != nil {
		t.Fatal(err)
	}
	if !captured.Complete || captured.TransportEOF || captured.TerminalEvent != "response.completed" {
		t.Fatalf("Codex stream terminal not accepted without Content-Type: complete=%v eof=%v terminal=%q", captured.Complete, captured.TransportEOF, captured.TerminalEvent)
	}
}
