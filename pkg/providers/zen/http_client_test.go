package zen

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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
	if selector.anonymousDirect == nil || selector.anonymousDirect.Proxy != nil {
		t.Fatal("anonymous Zen transport no longer starts direct to origin")
	}
	if selector.anonymousDirect != selector.anonymous {
		t.Fatal("anonymous Zen transport is not the direct transport")
	}
	if selector.newProxyTransport == nil {
		t.Fatal("anonymous Zen transport has no proxy fallback")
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

// testProxyFor resolves the ambient proxy to one fixed URL, or to none.
// http.ProxyFromEnvironment reads the environment once per process, so tests
// cannot reconfigure it with t.Setenv; the transport resolves the proxy
// through this field instead. The origin is a non-loopback test name;
// nothing in these tests dials it, because the direct transport is a stub.
func testProxyFor(t *testing.T, proxy string) func(*http.Request) (*url.URL, error) {
	t.Helper()
	return func(*http.Request) (*url.URL, error) {
		if proxy == "" {
			return nil, nil
		}
		return url.Parse(proxy)
	}
}

func anonRequest(t *testing.T, body string) *http.Request {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, "https://zen.example.test/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", AnonymousAuthorization)
	return request
}

func TestAnonymousTransportFallsBackToProxyWhenDirectFails(t *testing.T) {

	proxyHits := 0
	proxyBody := ""
	selector := &inferenceTransport{
		keyed:    http.DefaultTransport,
		proxyFor: testProxyFor(t, "http://proxy.example.test:8080"),
		anonymous: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return nil, &directEgressError{err: errors.New("dial tcp: connection refused")}
		}),
		proxyTransports: map[string]http.RoundTripper{},
	}
	selector.newProxyTransport = func(proxyURL *url.URL) http.RoundTripper {
		if proxyURL.Host != "proxy.example.test:8080" {
			t.Errorf("proxy URL = %s, want proxy.example.test:8080", proxyURL)
		}
		return roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			proxyHits++
			raw, _ := io.ReadAll(request.Body)
			proxyBody = string(raw)
			return &http.Response{
				StatusCode: http.StatusOK, Status: "200 OK", Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader(`{"data":[]}`)), Request: request,
			}, nil
		})
	}

	response, err := selector.RoundTrip(anonRequest(t, `{"model":"big-pickle"}`))
	if err != nil {
		t.Fatalf("fallback RoundTrip: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("fallback status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	if proxyHits != 1 {
		t.Fatalf("proxy transport hits = %d, want 1", proxyHits)
	}
	if proxyBody != `{"model":"big-pickle"}` {
		t.Fatalf("proxy request body = %q, want the original body", proxyBody)
	}
	// A second call reuses the cached fallback transport: the factory runs
	// once, the pooled transport twice.
	response, err = selector.RoundTrip(anonRequest(t, `{"model":"big-pickle"}`))
	if err != nil {
		t.Fatalf("second fallback RoundTrip: %v", err)
	}
	_ = response.Body.Close()
	if proxyHits != 2 {
		t.Fatalf("proxy transport hits = %d, want 2", proxyHits)
	}
}

func TestAnonymousTransportDoesNotFallBackAfterAResponse(t *testing.T) {

	selector := &inferenceTransport{
		keyed:    http.DefaultTransport,
		proxyFor: testProxyFor(t, "http://proxy.example.test:8080"),
		anonymous: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden, Status: "403 Forbidden", Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader(`{"error":{"type":"FreeTierError"}}`)), Request: request,
			}, nil
		}),
		proxyTransports: map[string]http.RoundTripper{},
	}
	selector.newProxyTransport = func(*url.URL) http.RoundTripper {
		t.Error("proxy transport was built after the origin answered")
		return roundTripperFunc(func(*http.Request) (*http.Response, error) {
			t.Error("proxy transport was used after the origin answered")
			return nil, errors.New("proxy must not be used")
		})
	}

	response, err := selector.RoundTrip(anonRequest(t, "{}"))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusForbidden)
	}
}

func TestAnonymousTransportDoesNotFallBackWithoutAProxy(t *testing.T) {
	cause := errors.New("dial tcp: connection refused")
	selector := &inferenceTransport{
		keyed:    http.DefaultTransport,
		proxyFor: testProxyFor(t, ""),
		anonymous: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return nil, &directEgressError{err: cause}
		}),
		proxyTransports: map[string]http.RoundTripper{},
	}
	selector.newProxyTransport = func(*url.URL) http.RoundTripper {
		t.Error("proxy transport was built with no ambient proxy configured")
		return roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("proxy must not be used")
		})
	}

	_, err := selector.RoundTrip(anonRequest(t, "{}"))
	if !errors.Is(err, cause) {
		t.Fatalf("err = %v, want the direct failure", err)
	}
}

func TestAnonymousTransportDoesNotFallBackOnOtherErrors(t *testing.T) {

	cause := errors.New("server closed idle connection")
	selector := &inferenceTransport{
		keyed:    http.DefaultTransport,
		proxyFor: testProxyFor(t, "http://proxy.example.test:8080"),
		anonymous: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return nil, cause
		}),
		proxyTransports: map[string]http.RoundTripper{},
	}
	selector.newProxyTransport = func(*url.URL) http.RoundTripper {
		t.Error("proxy transport was built for a failure after the request was sent")
		return roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("proxy must not be used")
		})
	}

	_, err := selector.RoundTrip(anonRequest(t, "{}"))
	if !errors.Is(err, cause) {
		t.Fatalf("err = %v, want the direct failure", err)
	}
}

func TestAnonymousTransportReportsBothFailures(t *testing.T) {

	proxyCause := errors.New("proxy dial failed")
	selector := &inferenceTransport{
		keyed:    http.DefaultTransport,
		proxyFor: testProxyFor(t, "http://proxy.example.test:8080"),
		anonymous: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return nil, &directEgressError{err: errors.New("dial tcp: connection refused")}
		}),
		proxyTransports: map[string]http.RoundTripper{},
	}
	selector.newProxyTransport = func(*url.URL) http.RoundTripper {
		return roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return nil, proxyCause
		})
	}

	_, err := selector.RoundTrip(anonRequest(t, "{}"))
	if err == nil || !strings.Contains(err.Error(), "connection refused") || !strings.Contains(err.Error(), "ambient proxy") {
		t.Fatalf("err = %v, want both failures named", err)
	}
	if !errors.Is(err, proxyCause) {
		t.Fatalf("err = %v, want the proxy failure unwrapped", err)
	}
}

func TestKeyedTransportNeverFallsBackToProxy(t *testing.T) {

	cause := errors.New("keyed dial failed")
	selector := &inferenceTransport{
		proxyFor: testProxyFor(t, "http://proxy.example.test:8080"),
		keyed: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return nil, cause
		}),
		anonymous: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("anonymous must not be used")
		}),
		proxyTransports: map[string]http.RoundTripper{},
	}
	selector.newProxyTransport = func(*url.URL) http.RoundTripper {
		t.Error("proxy transport was built for a keyed request")
		return roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("proxy must not be used")
		})
	}

	request, err := http.NewRequest(http.MethodGet, "https://zen.example.test/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer fixture-key")
	_, err = selector.RoundTrip(request)
	if !errors.Is(err, cause) {
		t.Fatalf("err = %v, want the keyed failure", err)
	}
}

func TestAnonymousTransportDoesNotFallBackWhenTheCallerGivesUp(t *testing.T) {

	selector := &inferenceTransport{
		keyed:    http.DefaultTransport,
		proxyFor: testProxyFor(t, "http://proxy.example.test:8080"),
		anonymous: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return nil, &directEgressError{err: context.DeadlineExceeded}
		}),
		proxyTransports: map[string]http.RoundTripper{},
	}
	selector.newProxyTransport = func(*url.URL) http.RoundTripper {
		t.Error("proxy transport was built after the caller gave up")
		return roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("proxy must not be used")
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := anonRequest(t, "{}").WithContext(ctx)
	_, err := selector.RoundTrip(request)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the direct failure", err)
	}
}

// connectProxy is a minimal CONNECT proxy for tests: it records the CONNECT
// target and authorization, dials the target, answers 200, and pipes bytes.
type connectProxy struct {
	t       *testing.T
	target  string
	auth    string
	dialed  chan string
	handler http.Handler
}

func newConnectProxy(t *testing.T, refuse bool) *connectProxy {
	t.Helper()
	proxy := &connectProxy{t: t, dialed: make(chan string, 1)}
	proxy.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "want CONNECT", http.StatusMethodNotAllowed)
			return
		}
		proxy.target = r.Host
		proxy.auth = r.Header.Get("Proxy-Authorization")
		if refuse {
			http.Error(w, "proxy refuses", http.StatusForbidden)
			return
		}
		target, err := net.Dial("tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			_ = target.Close()
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, buf, err := hijacker.Hijack()
		if err != nil {
			_ = target.Close()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		proxy.dialed <- r.Host
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\n\r\n")
		_ = buf.Flush()
		go func() { _, _ = io.Copy(target, conn); _ = target.Close(); _ = conn.Close() }()
		go func() { _, _ = io.Copy(conn, target); _ = target.Close(); _ = conn.Close() }()
	})
	return proxy
}

func TestConnectViaProxyOpensATunnel(t *testing.T) {
	// The tunnel target is a raw echo server: speak plain bytes over the
	// tunnel and expect them back unchanged.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()

	proxy := newConnectProxy(t, false)
	server := httptest.NewServer(proxy.handler)
	defer server.Close()
	proxyURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL.User = url.UserPassword("proxy-user", "proxy-pass")

	conn, err := connectViaProxy(context.Background(), proxyURL, listener.Addr().String(), &net.Dialer{Timeout: 5 * time.Second}, 5*time.Second)
	if err != nil {
		t.Fatalf("connectViaProxy: %v", err)
	}
	defer conn.Close()
	if proxy.target != listener.Addr().String() {
		t.Fatalf("CONNECT target = %q, want %q", proxy.target, listener.Addr().String())
	}
	if want := "Basic " + base64.StdEncoding.EncodeToString([]byte("proxy-user:proxy-pass")); proxy.auth != want {
		t.Fatalf("Proxy-Authorization = %q, want %q", proxy.auth, want)
	}
	select {
	case dialed := <-proxy.dialed:
		if dialed != listener.Addr().String() {
			t.Fatalf("proxy dialed %q, want %q", dialed, listener.Addr().String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy never dialed the tunnel target")
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatalf("write through tunnel: %v", err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("read through tunnel: %v", err)
	}
	if string(reply) != "ping" {
		t.Fatalf("tunnel reply = %q, want %q", reply, "ping")
	}
}

func TestConnectViaProxyReportsARefusal(t *testing.T) {
	proxy := newConnectProxy(t, true)
	server := httptest.NewServer(proxy.handler)
	defer server.Close()
	proxyURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = connectViaProxy(context.Background(), proxyURL, "127.0.0.1:1", &net.Dialer{Timeout: 5 * time.Second}, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "refused CONNECT") {
		t.Fatalf("err = %v, want a CONNECT refusal", err)
	}
}

func TestConnectViaProxyRejectsNonHTTPProxies(t *testing.T) {
	proxyURL := &url.URL{Scheme: "socks5", Host: "proxy.example.test:1080"}
	_, err := connectViaProxy(context.Background(), proxyURL, "127.0.0.1:1", &net.Dialer{Timeout: 5 * time.Second}, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "not a plain HTTP proxy") {
		t.Fatalf("err = %v, want a plain-HTTP-proxy refusal", err)
	}
}

func TestConnectViaProxyKeepsBufferedTunnelBytes(t *testing.T) {
	// A proxy that answers CONNECT and immediately sends bytes that belong
	// to the tunnelled stream: the reader must replay them, not drop them.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Read the CONNECT request, then answer 200 plus tunnel bytes in a
		// single write so the client's reader buffers the extra bytes.
		buffer := make([]byte, 4096)
		_, _ = conn.Read(buffer)
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\n\r\nTUNNELLED"))
		_, _ = io.Copy(conn, conn)
	}()
	proxyURL := &url.URL{Scheme: "http", Host: listener.Addr().String()}
	// Point the CONNECT at the same listener; the first connection is the
	// proxy channel, and the tunnel bytes arrive on it.
	conn, err := connectViaProxy(context.Background(), proxyURL, listener.Addr().String(), &net.Dialer{Timeout: 5 * time.Second}, 5*time.Second)
	if err != nil {
		t.Fatalf("connectViaProxy: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	reply := make([]byte, len("TUNNELLED"))
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("read through tunnel: %v", err)
	}
	if string(reply) != "TUNNELLED" {
		t.Fatalf("tunnel reply = %q, want %q", reply, "TUNNELLED")
	}
}
