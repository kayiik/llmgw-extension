package zen

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestNewHTTPClientKeepsAnonymousDirectAndKeyedStandard(t *testing.T) {
	client := NewHTTPClient(17 * time.Second)
	if client.Timeout != 17*time.Second {
		t.Fatalf("timeout = %s, want 17s", client.Timeout)
	}
	selector, ok := client.Transport.(*inferenceTransport)
	if !ok {
		t.Fatalf("transport = %T, want the Zen inference selector", client.Transport)
	}
	if selector.anonymous.Proxy != nil {
		t.Fatal("anonymous Zen transport accepts an ambient proxy")
	}
	keyed, ok := selector.keyed.(*http.Transport)
	if !ok {
		t.Fatalf("keyed transport = %T, want cloned *http.Transport", selector.keyed)
	}
	if keyed.Proxy == nil {
		t.Fatal("keyed Zen transport no longer has the standard Go proxy behavior")
	}
}

func TestNewHTTPClientPreservesNonStandardKeyedTransport(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })

	hits := 0
	http.DefaultTransport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		hits++
		if got := request.Header.Get("Authorization"); got != "Bearer fixture-key" {
			t.Errorf("keyed authorization = %q, want fixture key", got)
		}
		return &http.Response{
			StatusCode: http.StatusNoContent,
			Status:     "204 No Content",
			Header:     make(http.Header),
			Body:       http.NoBody,
			Request:    request,
		}, nil
	})

	client := NewHTTPClient(5 * time.Second)
	request, err := http.NewRequest(http.MethodGet, "https://keyed.example.test/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer fixture-key")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("keyed request through nonstandard default transport: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("keyed status = %d, want %d", response.StatusCode, http.StatusNoContent)
	}
	if hits != 1 {
		t.Fatalf("nonstandard keyed transport hits = %d, want 1", hits)
	}
}

func TestNewHTTPClientRejectsOnlyAnonymousCrossOriginRedirects(t *testing.T) {
	targetHits := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		targetHits++
		_, _ = io.WriteString(w, request.Header.Get("Authorization"))
	}))
	defer target.Close()

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/same-origin":
			http.Redirect(w, request, "/final", http.StatusFound)
		case "/cross-origin":
			http.Redirect(w, request, target.URL+"/final", http.StatusFound)
		default:
			_, _ = io.WriteString(w, "same origin")
		}
	}))
	defer redirect.Close()

	client := NewHTTPClient(5 * time.Second)
	request, _ := http.NewRequest(http.MethodGet, redirect.URL+"/same-origin", nil)
	request.Header.Set("Authorization", AnonymousAuthorization)
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("anonymous same-origin redirect: %v", err)
	}
	_ = response.Body.Close()

	request, _ = http.NewRequest(http.MethodGet, redirect.URL+"/cross-origin", nil)
	request.Header.Set("Authorization", AnonymousAuthorization)
	response, err = client.Do(request)
	if response != nil {
		_ = response.Body.Close()
	}
	if err == nil {
		t.Fatal("anonymous cross-origin redirect was followed")
	}
	if targetHits != 0 {
		t.Fatalf("anonymous cross-origin redirect reached its target %d times", targetHits)
	}

	request, _ = http.NewRequest(http.MethodGet, redirect.URL+"/cross-origin", nil)
	request.Header.Set("Authorization", "Bearer fixture-key")
	response, err = client.Do(request)
	if err != nil {
		t.Fatalf("keyed cross-origin redirect: %v", err)
	}
	_ = response.Body.Close()
	if targetHits != 1 {
		t.Fatalf("keyed cross-origin redirect reached its target %d times, want 1", targetHits)
	}
}

func TestNewHTTPClientEnforcesTLSHandshakeTimeout(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	release := make(chan struct{})
	accepted := make(chan error, 1)
	go func() {
		connection, err := listener.Accept()
		accepted <- err
		if err != nil {
			return
		}
		defer connection.Close()
		<-release
	}()
	defer close(release)

	client := newHTTPClient(time.Second, 40*time.Millisecond)
	request, err := http.NewRequest(http.MethodGet, "https://"+listener.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", AnonymousAuthorization)
	started := time.Now()
	_, err = client.Do(request)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("handshake error = %v, want context deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("TLS handshake timeout took %s, want less than 500ms", elapsed)
	}
	if err := <-accepted; err != nil {
		t.Fatal(err)
	}
}

func TestNewUsesProfiledHTTPClientByDefault(t *testing.T) {
	client, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	httpClient, ok := client.httpClient.(*http.Client)
	if !ok {
		t.Fatalf("default HTTP client = %T, want *http.Client", client.httpClient)
	}
	if _, ok := httpClient.Transport.(*inferenceTransport); !ok {
		t.Fatalf("default transport = %T, want the Zen inference selector", httpClient.Transport)
	}
}
