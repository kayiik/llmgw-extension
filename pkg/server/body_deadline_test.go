package server

import (
	"context"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kayiik/llm-provider-auth/tokenstore"
	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-core/extension"
)

// slowVertical streams frames with a pause before each, so a stream
// outlives the shortened body deadline several times over.
type slowVertical struct{ pause time.Duration }

func (v slowVertical) Info() extension.ProviderInfo {
	return extension.ProviderInfo{ID: "fake", Name: "Fake"}
}

func (v slowVertical) NativeSurfaces(string) []core.ModelSurface { return nil }

func (v slowVertical) Invoke(_ context.Context, _ core.Request) (core.Response, error) {
	return core.Response{Body: []byte(`{}`), ContentType: core.ContentTypeJSON}, nil
}

func (v slowVertical) Stream(_ context.Context, _ core.Request) (core.StreamIter, error) {
	return &slowFrames{pause: v.pause, left: 4}, nil
}

func (v slowVertical) Refresh(_ context.Context, record tokenstore.Record) (tokenstore.Record, error) {
	return record, nil
}

func (v slowVertical) ListModels(_ context.Context, _ *core.Credential) ([]core.ModelInfo, error) {
	return nil, nil
}

type slowFrames struct {
	pause time.Duration
	left  int
}

func (f *slowFrames) Next() ([]byte, error) {
	if f.left < 0 {
		return nil, io.EOF
	}
	if f.left == 0 {
		f.left--
		return []byte("data: [DONE]\n\n"), nil
	}
	f.left--
	time.Sleep(f.pause)
	return []byte("data: chunk\n\n"), nil
}

func (f *slowFrames) Close() error { return nil }

// bodyDeadlineDaemon serves the daemon handler with a short body read
// deadline on a real socket: a ResponseRecorder has no connection deadline
// to observe.
func bodyDeadlineDaemon(t *testing.T) string {
	t.Helper()
	daemon := NewServer("")
	daemon.bodyReadTimeout = 250 * time.Millisecond
	daemon.Register(slowVertical{pause: 250 * time.Millisecond})
	server := httptest.NewServer(daemon.Handler())
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

func rawExchange(t *testing.T, addr, head string) (string, time.Duration) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	started := time.Now()
	if _, err := io.WriteString(conn, head); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	answer, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("reading answer: %v (got %q)", err, answer)
	}
	return string(answer), time.Since(started)
}

// A caller that sends headers and then trickles its invoke body forever
// would hold the handler and the connection without bound: the size cap
// never trips on a body that never arrives. The read deadline ends the
// read and the daemon answers instead of waiting.
func TestSlowInvokeBodyIsCutByTheReadDeadline(t *testing.T) {
	answer, elapsed := rawExchange(t, bodyDeadlineDaemon(t),
		"POST /extension/v1/fake/invoke HTTP/1.1\r\nHost: daemon.test\r\nContent-Length: 100\r\nConnection: close\r\n\r\n{\"model\":")
	if !strings.Contains(answer, "400") || !strings.Contains(answer, "failed to read body") {
		t.Fatalf("answer %q", answer)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("slow body held the handler for %s", elapsed)
	}
}

// The same bound covers the small control bodies: a refresh body that
// stalls is cut and answered as an invalid request.
func TestSlowControlBodyIsCutByTheReadDeadline(t *testing.T) {
	answer, elapsed := rawExchange(t, bodyDeadlineDaemon(t),
		"POST /extension/v1/fake/refresh HTTP/1.1\r\nHost: daemon.test\r\nContent-Length: 100\r\nConnection: close\r\n\r\n{\"record\":")
	if !strings.Contains(answer, "400") {
		t.Fatalf("answer %q", answer)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("slow body held the handler for %s", elapsed)
	}
}

// The deadline bounds the body's arrival, not the answer: once the body
// is in, a stream may outlive it several times over.
func TestStreamAfterTheBodyArrivesIsNotCutByTheReadDeadline(t *testing.T) {
	answer, _ := rawExchange(t, bodyDeadlineDaemon(t),
		"POST /extension/v1/fake/stream HTTP/1.1\r\nHost: daemon.test\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
	if strings.Count(answer, "data: chunk") != 4 || !strings.Contains(answer, "data: [DONE]") {
		t.Fatalf("stream cut short: %q", answer)
	}
}
