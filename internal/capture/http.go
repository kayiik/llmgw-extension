// Package capture records only explicitly named, authenticated qualification
// requests at the extension's provider-facing HTTP seam.
package capture

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const limit = 32 << 20
const ForwardHeader = "X-LLMGW-Capture-ID"

type contextKey struct{}

func WithID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, contextKey{}, id)
}

type Record struct {
	RequestID          string            `json:"request_id"`
	Provider           string            `json:"provider"`
	Host               string            `json:"host"`
	Method             string            `json:"method"`
	Path               string            `json:"path"`
	RequestHeaders     map[string]string `json:"request_headers"`
	ResponseHeaders    map[string]string `json:"response_headers,omitempty"`
	AuthForms          []string          `json:"auth_forms,omitempty"`
	RequestBodyBase64  string            `json:"request_body_base64,omitempty"`
	ResponseBodyBase64 string            `json:"response_body_base64,omitempty"`
	RequestBytes       int64             `json:"request_bytes"`
	ResponseBytes      int64             `json:"response_bytes"`
	RequestSHA256      string            `json:"request_sha256"`
	ResponseSHA256     string            `json:"response_sha256,omitempty"`
	RequestComplete    bool              `json:"request_complete"`
	TransportEOF       bool              `json:"transport_eof"`
	TerminalEvent      string            `json:"terminal_event,omitempty"`
	RequestTruncated   bool              `json:"request_truncated,omitempty"`
	ResponseTruncated  bool              `json:"response_truncated,omitempty"`
	Status             int               `json:"status"`
	Complete           bool              `json:"complete"`
	Failure            string            `json:"failure,omitempty"`
}

type Recorder struct {
	dir  string
	ids  map[string]bool
	mu   sync.Mutex
	used map[string]int
}

func New(dir string, ids []string) (*Recorder, error) {
	if dir == "" || len(ids) == 0 {
		return nil, errors.New("a private capture directory and request IDs are required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, errors.New("capture directory could not be prepared")
	}
	probe, err := os.CreateTemp(dir, ".capture-probe-*")
	if err != nil {
		return nil, errors.New("capture directory is not writable")
	}
	_ = probe.Close()
	_ = os.Remove(probe.Name())
	r := &Recorder{dir: dir, ids: map[string]bool{}, used: map[string]int{}}
	for _, id := range ids {
		if id == "" || strings.ContainsAny(id, "\r\n\t /\\") {
			return nil, errors.New("invalid capture request ID")
		}
		r.ids[id] = true
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, errors.New("capture evidence cannot be listed")
	}
	for _, file := range files {
		if strings.HasSuffix(file.Name(), ".tmp") {
			return nil, errors.New("unfinished capture requires operator reconciliation")
		}
		if !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil {
			return nil, errors.New("capture evidence cannot be read")
		}
		var entry Record
		if json.Unmarshal(data, &entry) != nil || entry.Provider == "" || entry.RequestID == "" {
			return nil, errors.New("capture evidence is invalid")
		}
		r.used[entry.Provider]++
	}
	return r, nil
}

var configured *Recorder

func ConfigureFromEnv() error {
	dir, raw := os.Getenv("LLMGW_CAPTURE_DIR"), os.Getenv("LLMGW_CAPTURE_REQUEST_IDS")
	if dir == "" && raw == "" {
		configured = nil
		return nil
	}
	r, err := New(dir, strings.Split(raw, ","))
	if err != nil {
		return err
	}
	configured = r
	return nil
}

func Wrap(client *http.Client, provider string) *http.Client {
	if configured == nil {
		return client
	}
	return configured.Client(client, provider)
}

func (r *Recorder) Client(client *http.Client, provider string) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	base := copy.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	copy.Transport = &transport{next: base, recorder: r, provider: provider}
	return &copy
}

type transport struct {
	next     http.RoundTripper
	recorder *Recorder
	provider string
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	id, _ := req.Context().Value(contextKey{}).(string)
	if !t.recorder.ids[id] || strings.Contains(strings.ToLower(req.URL.Path), "/oauth") || strings.HasSuffix(strings.ToLower(req.URL.Path), "/token") {
		return t.next.RoundTrip(req)
	}
	t.recorder.mu.Lock()
	ordinal := t.recorder.used[t.provider] + 1
	if ordinal > 10 {
		t.recorder.mu.Unlock()
		return nil, errors.New("selected provider capture exceeded ten upstream attempts")
	}
	t.recorder.used[t.provider] = ordinal
	t.recorder.mu.Unlock()
	rec := Record{RequestID: id, Provider: t.provider, Host: req.URL.Hostname(), Method: req.Method, Path: req.URL.EscapedPath(), RequestHeaders: headers(req.Header), AuthForms: auth(req.Header)}
	name := hashName(id)[:16] + "-" + hashName(t.provider)[:12] + "-" + strconv.Itoa(ordinal) + ".json"
	temp := filepath.Join(t.recorder.dir, name+".tmp")
	reservation, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, errors.New("capture could not be reserved before upstream dispatch")
	}
	_, writeErr := reservation.Write([]byte("capture-in-progress"))
	syncErr := reservation.Sync()
	closeErr := reservation.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return nil, errors.New("capture could not be persisted before upstream dispatch")
	}
	var sent bytesReadCloser
	sent.body = req.Body
	if req.Body != nil && req.Body != http.NoBody {
		clone := req.Clone(req.Context())
		clone.Body = &sent
		req = clone
	}
	response, err := t.next.RoundTrip(req)
	finish := func(body snapshot, eof bool) {
		request := sent.snapshot()
		rec.RequestBytes, rec.RequestBodyBase64, rec.RequestSHA256, rec.RequestTruncated = request.bytes, request.base64, request.sha, request.truncated
		rec.RequestComplete = req.Body == nil || req.Body == http.NoBody || request.eof || (req.ContentLength >= 0 && request.bytes == req.ContentLength)
		rec.ResponseBytes, rec.ResponseBodyBase64, rec.ResponseSHA256, rec.ResponseTruncated = body.bytes, body.base64, body.sha, body.truncated
		rec.TransportEOF = eof
		// Some provider streams, including Codex, omit Content-Type. Their
		// event framing and terminal still prove completion when the client
		// closes immediately after the final event rather than reading EOF.
		decoded, _ := base64.StdEncoding.DecodeString(body.base64)
		sse := strings.HasPrefix(strings.ToLower(rec.ResponseHeaders["Content-Type"]), "text/event-stream") || bytes.HasPrefix(decoded, []byte("event:")) || bytes.HasPrefix(decoded, []byte("data:"))
		if sse {
			rec.TerminalEvent = terminal(body.base64)
			rec.Complete = rec.RequestComplete && !body.truncated && (rec.TerminalEvent == "done" || rec.TerminalEvent == "response.completed" || rec.TerminalEvent == "message_stop")
		} else {
			rec.Complete = rec.RequestComplete && eof && !body.truncated
		}
		if !rec.Complete && rec.Failure == "" {
			rec.Failure = "incomplete_response"
		}
		encoded, _ := json.Marshal(rec)
		if err := os.WriteFile(temp, append(encoded, '\n'), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "selected extension capture could not be saved")
			return
		}
		if err := os.Rename(temp, filepath.Join(t.recorder.dir, name)); err != nil {
			fmt.Fprintln(os.Stderr, "selected extension capture could not be finalized")
		}
	}
	if err != nil {
		rec.Failure = "transport_error"
		finish(snapshot{sha: hashName("")}, false)
		return nil, err
	}
	rec.Status = response.StatusCode
	rec.ResponseHeaders = headers(response.Header)
	if response.Body == nil || response.Body == http.NoBody {
		finish(snapshot{sha: hashName("")}, true)
		return response, nil
	}
	response.Body = &observedBody{body: bytesReadCloser{body: response.Body}, done: finish}
	return response, nil
}

func (t *transport) CloseIdleConnections() {
	if closer, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

type snapshot struct {
	bytes       int64
	base64, sha string
	truncated   bool
	eof         bool
}
type bytesReadCloser struct {
	mu    sync.Mutex
	body  io.ReadCloser
	saved bytes.Buffer
	hash  hash.Hash
	size  int64
	eof   bool
}

func (b *bytesReadCloser) Read(buf []byte) (int, error) {
	n, err := b.body.Read(buf)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == io.EOF {
		b.eof = true
	}
	if n > 0 {
		b.size += int64(n)
		if b.saved.Len() < limit {
			_, _ = b.saved.Write(buf[:min(n, limit-b.saved.Len())])
		}
		if b.hash == nil {
			b.hash = sha256.New()
		}
		_, _ = b.hash.Write(buf[:n])
	}
	return n, err
}
func (b *bytesReadCloser) Close() error { return b.body.Close() }
func (b *bytesReadCloser) snapshot() snapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.hash == nil {
		b.hash = sha256.New()
	}
	return snapshot{bytes: b.size, base64: base64.StdEncoding.EncodeToString(b.saved.Bytes()), sha: hex.EncodeToString(b.hash.Sum(nil)), truncated: b.size > limit, eof: b.eof}
}

type observedBody struct {
	body bytesReadCloser
	done func(snapshot, bool)
	once sync.Once
	eof  bool
}

func (b *observedBody) Read(buf []byte) (int, error) {
	n, err := b.body.Read(buf)
	if err == io.EOF {
		b.eof = true
		b.finalize()
	}
	return n, err
}
func (b *observedBody) Close() error { err := b.body.Close(); b.finalize(); return err }
func (b *observedBody) finalize()    { b.once.Do(func() { b.done(b.body.snapshot(), b.eof) }) }

func headers(h http.Header) map[string]string {
	out := map[string]string{}
	for _, key := range []string{"Content-Type", "Accept", "Anthropic-Version", "Retry-After"} {
		if v := h.Get(key); v != "" {
			out[key] = v
		}
	}
	return out
}
func auth(h http.Header) []string {
	var out []string
	if h.Get("Authorization") != "" {
		scheme, _, _ := strings.Cut(h.Get("Authorization"), " ")
		if strings.EqualFold(scheme, "Bearer") {
			out = append(out, "bearer")
		} else {
			out = append(out, "authorization")
		}
	}
	for _, key := range []string{"x-api-key", "api-key", "xi-api-key", "x-goog-api-key"} {
		if h.Get(key) != "" {
			out = append(out, key)
		}
	}
	return out
}
func hashName(raw string) string { b := sha256.Sum256([]byte(raw)); return hex.EncodeToString(b[:]) }
func terminal(encoded string) string {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return ""
	}
	result := ""
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if bytes.Equal(line, []byte("data: [DONE]")) {
			result = "done"
		}
		if bytes.HasPrefix(line, []byte("event:")) {
			value := strings.TrimSpace(string(bytes.TrimPrefix(line, []byte("event:"))))
			if value == "response.failed" || value == "error" {
				return value
			}
			if value == "response.completed" || value == "message_stop" {
				result = value
			}
		}
	}
	return result
}
