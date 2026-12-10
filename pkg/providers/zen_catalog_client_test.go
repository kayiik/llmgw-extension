package providers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The default catalog client runs on its own transport, never the
// process-shared default one: the wedged catalog fetch in battle test 4
// stalled at the 10-second client timeout in one extension process while
// a fresh client fetched the same URL in ~1 second, and a shared pool is
// the one difference a fresh process removes.
func TestZenCatalogClientHasItsOwnBoundedTransport(t *testing.T) {
	t.Parallel()
	provider, err := NewZen(ZenConfig{})
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := provider.catalogClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T, want *http.Transport", provider.catalogClient.Transport)
	}
	if transport == http.DefaultTransport {
		t.Fatal("catalog client shares http.DefaultTransport")
	}
	if provider.catalogClient.Timeout != 10*time.Second {
		t.Fatalf("client timeout = %v, want 10s", provider.catalogClient.Timeout)
	}
	if transport.TLSHandshakeTimeout != 5*time.Second {
		t.Fatalf("TLS handshake timeout = %v, want 5s", transport.TLSHandshakeTimeout)
	}
	if transport.ResponseHeaderTimeout != 8*time.Second {
		t.Fatalf("response header timeout = %v, want 8s", transport.ResponseHeaderTimeout)
	}
	if transport.MaxIdleConnsPerHost != 4 {
		t.Fatalf("max idle conns per host = %d, want 4", transport.MaxIdleConnsPerHost)
	}
}

// A catalog fetch that stalls after connecting says so: the diagnostic
// names the phase that was pending — waiting for response headers —
// instead of only reporting the client timeout, so the next wedged
// fetch reads as upstream rather than client or proxy.
func TestZenCatalogFetchDiagnosesAStalledUpstream(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(func() { close(release); stalled.Close() })
	provider := newZenCatalogTestProvider(t)
	_, err := provider.fetch(context.Background(), stalled.URL, http.Header{}, "metadata_")
	if err == nil {
		t.Fatal("fetch against a stalled upstream succeeded, want a transport failure")
	}
	var diagnostic *zenCatalogDiagnostic
	if !errors.As(err, &diagnostic) {
		t.Fatalf("err = %#v, want a catalog diagnostic in the chain", err)
	}
	if !strings.Contains(diagnostic.Error(), "waiting for the catalog's response headers") {
		t.Fatalf("diagnostic = %q, want the pending phase named", diagnostic.Error())
	}
	if !strings.Contains(diagnostic.Error(), "direct") {
		t.Fatalf("diagnostic = %q, want the proxy path named", diagnostic.Error())
	}
	if diagnostic.elapsed <= 0 {
		t.Fatalf("diagnostic elapsed = %v, want a positive duration", diagnostic.elapsed)
	}
}

// A catalog fetch to a dead listener is a dial failure, not a stall: the
// diagnostic names the connecting phase.
func TestZenCatalogFetchDiagnosesADeadListener(t *testing.T) {
	t.Parallel()
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	provider := newZenCatalogTestProvider(t)
	_, err := provider.fetch(context.Background(), deadURL, http.Header{}, "metadata_")
	if err == nil {
		t.Fatal("fetch against a dead listener succeeded, want a transport failure")
	}
	var diagnostic *zenCatalogDiagnostic
	if !errors.As(err, &diagnostic) {
		t.Fatalf("err = %#v, want a catalog diagnostic in the chain", err)
	}
	if !strings.Contains(diagnostic.Error(), "connecting to the catalog") {
		t.Fatalf("diagnostic = %q, want the connecting phase named", diagnostic.Error())
	}
}

// The proxy host in a diagnostic is a host, never credentials: a proxy
// URL carrying userinfo must not leak into an error message.
// The proxy is resolved fresh on every request, not once per process:
// the stdlib's ProxyFromEnvironment caches the environment after its
// first use, which is the verified mechanism behind the wedged catalog
// fetch — a daemon started while the proxy was mid-restart keeps a stale
// proxy for its whole lifetime.
func TestZenCatalogProxyIsResolvedFresh(t *testing.T) {
	// No t.Parallel: Setenv cannot run in a parallel test.
	t.Setenv("HTTPS_PROXY", "http://first.example:8080")
	t.Setenv("https_proxy", "http://first.example:8080")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	if got := zenCatalogProxyHost("https://models.dev/api.json"); got != "first.example" {
		t.Fatalf("proxy host = %q, want first.example", got)
	}
	t.Setenv("HTTPS_PROXY", "http://second.example:8080")
	t.Setenv("https_proxy", "http://second.example:8080")
	if got := zenCatalogProxyHost("https://models.dev/api.json"); got != "second.example" {
		t.Fatalf("proxy host after env change = %q, want second.example (stale cache)", got)
	}
}

func TestZenCatalogProxyHostStripsCredentials(t *testing.T) {
	// No t.Parallel: Setenv cannot run in a parallel test.
	t.Setenv("HTTPS_PROXY", "http://user:secret@proxy.example:8080")
	t.Setenv("https_proxy", "http://user:secret@proxy.example:8080")
	t.Setenv("HTTP_PROXY", "http://user:secret@proxy.example:8080")
	t.Setenv("http_proxy", "http://user:secret@proxy.example:8080")
	if got := zenCatalogProxyHost("https://models.dev/api.json"); got != "proxy.example" {
		t.Fatalf("proxy host = %q, want proxy.example", got)
	}
}

// newZenCatalogTestProvider builds a Zen provider whose catalog client is
// the dedicated transport with a short whole-client timeout, so a
// stalled-fetch test fails in milliseconds instead of 10 seconds.
func newZenCatalogTestProvider(t *testing.T) *Zen {
	t.Helper()
	client := newZenCatalogClient()
	client.Timeout = 300 * time.Millisecond
	provider, err := NewZen(ZenConfig{CatalogClient: client})
	if err != nil {
		t.Fatal(err)
	}
	return provider
}
