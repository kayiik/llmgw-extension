package zen

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
)

// AnonymousAuthorization is the legacy public bearer OpenCode uses for
// anonymous Zen requests. It is an admission sentinel, not a secret.
const AnonymousAuthorization = "Bearer public"

// directDialTimeout bounds one direct-egress dial for an anonymous request.
// Direct egress either works at once or is blocked where a proxy is
// required; waiting the standard 30 seconds before trying the ambient proxy
// would burn the caller's whole budget on a path that cannot work.
const directDialTimeout = 10 * time.Second

// inferenceTransport keeps keyed traffic on Go's standard transport and gives
// anonymous inference the TLS profile OpenCode's Bun runtime sends.
//
// Anonymous requests try direct egress first. When direct egress fails
// before any request byte is sent — a refused or timed-out dial, or a TLS
// handshake that never completes — the same anonymous-shaped request is
// retried once through the ambient proxy, still with the Bun TLS profile:
// Go's Transport never applies its Proxy to a request whose DialTLSContext
// is set, so the fallback transport performs the proxy CONNECT itself and
// runs the Bun handshake over the tunnel. A response of any kind, including
// a refusal, is never retried: only an establishment failure, marked with
// directEgressError, falls back, so a request the origin already answered
// is never sent twice.
type inferenceTransport struct {
	keyed     http.RoundTripper
	anonymous http.RoundTripper
	// anonymousDirect is the concrete direct transport anonymous requests
	// start on. Proxy fallback transports are cloned from it so the Bun
	// profile and timeouts stay identical on both paths.
	anonymousDirect  *http.Transport
	handshakeTimeout time.Duration
	// newProxyTransport builds the fallback transport for one ambient proxy
	// URL. Production code uses buildProxyTransport; tests replace it with
	// a stub to pin the fallback decision without a live proxy.
	newProxyTransport func(*url.URL) http.RoundTripper
	// proxyFor resolves the ambient proxy for a request. Production code
	// uses http.ProxyFromEnvironment, which reads the environment once per
	// process; tests replace it to pin the fallback decision.
	proxyFor func(*http.Request) (*url.URL, error)

	proxyMu         sync.Mutex
	proxyTransports map[string]http.RoundTripper
}

// directEgressError marks a failure to establish a direct anonymous
// connection: the dial or the TLS handshake failed, so no request byte was
// sent and a retry through the ambient proxy cannot duplicate the request.
type directEgressError struct{ err error }

func (e *directEgressError) Error() string { return e.err.Error() }
func (e *directEgressError) Unwrap() error { return e.err }

// NewHTTPClient returns an inference client whose anonymous requests go
// directly to their origin with OpenCode's Bun TLS profile, falling back to
// the ambient proxy when direct egress fails before the request is sent.
// Keyed requests keep Go's standard transport behavior, including its
// ambient proxy support.
func NewHTTPClient(timeout time.Duration) *http.Client {
	handshakeTimeout := 10 * time.Second
	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		handshakeTimeout = transport.TLSHandshakeTimeout
	}
	return newHTTPClient(timeout, handshakeTimeout)
}

func newHTTPClient(timeout, handshakeTimeout time.Duration) *http.Client {
	keyed := http.DefaultTransport
	base := standardHTTPTransport()
	if transport, ok := keyed.(*http.Transport); ok {
		keyed = transport.Clone()
		base = transport.Clone()
	} else if keyed == nil {
		keyed = base.Clone()
	}
	direct := newAnonymousTransport(base, handshakeTimeout)
	selector := &inferenceTransport{
		keyed:            keyed,
		anonymous:        direct,
		anonymousDirect:  direct,
		handshakeTimeout: handshakeTimeout,
		proxyTransports:  map[string]http.RoundTripper{},
	}
	selector.newProxyTransport = selector.buildProxyTransport
	selector.proxyFor = http.ProxyFromEnvironment
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: checkRedirect,
		Transport:     selector,
	}
}

func checkRedirect(request *http.Request, via []*http.Request) error {
	if len(via) == 0 || via[0].Header.Get("Authorization") != AnonymousAuthorization || sameOrigin(via[0].URL, request.URL) {
		return nil
	}
	return fmt.Errorf("anonymous OpenCode Zen redirect changed origin from %s to %s", via[0].URL.Host, request.URL.Host)
}

func sameOrigin(left, right *url.URL) bool {
	return strings.EqualFold(left.Scheme, right.Scheme) &&
		strings.EqualFold(left.Hostname(), right.Hostname()) &&
		effectivePort(left) == effectivePort(right)
}

func effectivePort(value *url.URL) string {
	if port := value.Port(); port != "" {
		return port
	}
	switch strings.ToLower(value.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func (t *inferenceTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Header.Get("Authorization") != AnonymousAuthorization {
		return t.keyed.RoundTrip(request)
	}
	response, err := t.anonymous.RoundTrip(request)
	if err == nil || request.Context().Err() != nil {
		return response, err
	}
	var direct *directEgressError
	if !errors.As(err, &direct) {
		// The request reached the origin or failed after it was sent; a
		// second attempt could duplicate it, so the direct error stands.
		return response, err
	}
	proxyFor := t.proxyFor
	if proxyFor == nil {
		proxyFor = http.ProxyFromEnvironment
	}
	proxyURL, proxyErr := proxyFor(request)
	if proxyErr != nil || proxyURL == nil {
		return response, err
	}
	retry := request.Clone(request.Context())
	if request.GetBody != nil {
		body, bodyErr := request.GetBody()
		if bodyErr != nil {
			return response, err
		}
		retry.Body = body
	}
	fallback, fallbackErr := t.proxyTransportFor(proxyURL).RoundTrip(retry)
	if fallbackErr != nil {
		return nil, fmt.Errorf("anonymous OpenCode Zen request failed directly (%v) and via the ambient proxy (%w)", err, fallbackErr)
	}
	return fallback, nil
}

// proxyTransportFor returns the cached fallback transport for one ambient
// proxy URL, building it on first use. Fallback transports are pooled like
// the direct one, so a proxied host does not leak an idle connection per
// anonymous request.
func (t *inferenceTransport) proxyTransportFor(proxyURL *url.URL) http.RoundTripper {
	key := proxyURL.String()
	t.proxyMu.Lock()
	defer t.proxyMu.Unlock()
	if transport, ok := t.proxyTransports[key]; ok {
		return transport
	}
	transport := t.newProxyTransport(proxyURL)
	if t.proxyTransports == nil {
		t.proxyTransports = map[string]http.RoundTripper{}
	}
	t.proxyTransports[key] = transport
	return transport
}

// buildProxyTransport clones the direct anonymous transport and reroutes
// its TLS dial through the ambient proxy, keeping the Bun profile.
func (t *inferenceTransport) buildProxyTransport(proxyURL *url.URL) http.RoundTripper {
	return newAnonymousProxyTransport(t.anonymousDirect, t.handshakeTimeout, proxyURL)
}

func (t *inferenceTransport) CloseIdleConnections() {
	if closer, ok := t.keyed.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
	if closer, ok := t.anonymous.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
	t.proxyMu.Lock()
	defer t.proxyMu.Unlock()
	for _, transport := range t.proxyTransports {
		if closer, ok := transport.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
}

func standardHTTPTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

func newAnonymousTransport(transport *http.Transport, handshakeTimeout time.Duration) *http.Transport {
	transport.Proxy = nil
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	transport.TLSClientConfig = nil
	transport.TLSHandshakeTimeout = handshakeTimeout
	dialer := &net.Dialer{Timeout: directDialTimeout, KeepAlive: 30 * time.Second}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, &directEgressError{err: err}
		}
		return conn, nil
	}
	transport.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		raw, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, &directEgressError{err: err}
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			_ = raw.Close()
			return nil, &directEgressError{err: err}
		}
		connection, err := bunTLSHandshake(ctx, raw, host, handshakeTimeout)
		if err != nil {
			return nil, &directEgressError{err: err}
		}
		return connection, nil
	}
	return transport
}

// newAnonymousProxyTransport clones the direct anonymous transport and
// reroutes its TLS dial through proxyURL, keeping the Bun TLS profile. The
// clone keeps Proxy nil: Go's Transport never applies Proxy when a custom
// DialTLSContext is set, so the dial performs the proxy CONNECT itself.
func newAnonymousProxyTransport(transport *http.Transport, handshakeTimeout time.Duration, proxyURL *url.URL) *http.Transport {
	cloned := transport.Clone()
	cloned.Proxy = nil
	proxyDialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	cloned.DialContext = proxyDialer.DialContext
	cloned.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		tunnel, err := connectViaProxy(ctx, proxyURL, address, proxyDialer, handshakeTimeout)
		if err != nil {
			return nil, err
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			_ = tunnel.Close()
			return nil, err
		}
		connection, err := bunTLSHandshake(ctx, tunnel, host, handshakeTimeout)
		if err != nil {
			return nil, err
		}
		return connection, nil
	}
	return cloned
}

// connectViaProxy dials an HTTP proxy and opens a CONNECT tunnel to address.
// Only plain HTTP proxies are supported; anything else fails with a clear
// error instead of silently sending the tunnelled TLS handshake in the open.
func connectViaProxy(ctx context.Context, proxyURL *url.URL, address string, dialer *net.Dialer, handshakeTimeout time.Duration) (net.Conn, error) {
	if proxyURL == nil || !strings.EqualFold(proxyURL.Scheme, "http") {
		return nil, fmt.Errorf("ambient proxy %q is not a plain HTTP proxy", proxyURL)
	}
	proxyHost := proxyURL.Host
	if _, _, err := net.SplitHostPort(proxyHost); err != nil {
		proxyHost = net.JoinHostPort(proxyHost, "80")
	}
	conn, err := dialer.DialContext(ctx, "tcp", proxyHost)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(handshakeTimeout)
	if handshakeTimeout <= 0 {
		deadline = time.Now().Add(10 * time.Second)
	}
	if err := conn.SetDeadline(deadline); err != nil {
		_ = conn.Close()
		return nil, err
	}
	var request strings.Builder
	fmt.Fprintf(&request, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", address, address)
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		credentials := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + password))
		fmt.Fprintf(&request, "Proxy-Authorization: Basic %s\r\n", credentials)
	}
	request.WriteString("\r\n")
	if _, err := io.WriteString(conn, request.String()); err != nil {
		_ = conn.Close()
		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("ambient proxy refused CONNECT to %s: %s", address, response.Status)
	}
	// The CONNECT reader may already hold TLS bytes past the response
	// headers; replay them before the live connection or the handshake
	// loses its first bytes.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if reader.Buffered() == 0 {
		return conn, nil
	}
	return &bufferedConn{Conn: conn, reader: reader}, nil
}

// bufferedConn replays bytes a CONNECT reader already buffered before the
// live connection takes over.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// bunTLSHandshake runs the Bun ClientHello over an established connection
// and refuses anything that negotiates away from HTTP/1.1. The handshake is
// bounded by the handshake timeout and by the caller's context.
func bunTLSHandshake(ctx context.Context, raw net.Conn, host string, handshakeTimeout time.Duration) (net.Conn, error) {
	connection := utls.UClient(raw, &utls.Config{ServerName: host}, utls.HelloCustom)
	if err := connection.ApplyPreset(bunClientHelloSpec()); err != nil {
		_ = raw.Close()
		return nil, err
	}
	handshakeCtx := ctx
	cancel := func() {}
	if handshakeTimeout > 0 {
		handshakeCtx, cancel = context.WithTimeout(ctx, handshakeTimeout)
	}
	defer cancel()
	if err := connection.HandshakeContext(handshakeCtx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	if negotiated := connection.ConnectionState().NegotiatedProtocol; negotiated != "" && negotiated != "http/1.1" {
		_ = connection.Close()
		return nil, fmt.Errorf("OpenCode Zen negotiated unsupported protocol %q", negotiated)
	}
	return connection, nil
}

// bunClientHelloSpec is the typed ClientHello emitted by OpenCode 1.19.4's
// Bun 1.4.4 runtime. OpenCode Zen currently distinguishes that transport from
// Go's stock TLS client even when the HTTP request is otherwise identical.
func bunClientHelloSpec() *utls.ClientHelloSpec {
	return &utls.ClientHelloSpec{
		CipherSuites: []uint16{
			4865, 4866, 4867, 49195, 49199, 49196, 49200, 52393, 52392,
			49161, 49171, 49162, 49172, 156, 157, 47, 53,
		},
		CompressionMethods: []uint8{0},
		Extensions: []utls.TLSExtension{
			&utls.SNIExtension{},
			&utls.ExtendedMasterSecretExtension{},
			&utls.RenegotiationInfoExtension{Renegotiation: utls.RenegotiateOnceAsClient},
			&utls.SupportedCurvesExtension{Curves: []utls.CurveID{4588, 29, 23, 24}},
			&utls.SupportedPointsExtension{SupportedPoints: []byte{0}},
			&utls.SessionTicketExtension{},
			&utls.ALPNExtension{AlpnProtocols: []string{"http/1.1"}},
			&utls.StatusRequestExtension{},
			&utls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []utls.SignatureScheme{
				1027, 2052, 1025, 1283, 2053, 1281, 2054, 1537, 2055, 1539, 513,
			}},
			&utls.SCTExtension{},
			&utls.KeyShareExtension{KeyShares: []utls.KeyShare{{Group: 4588}, {Group: 29}}},
			&utls.PSKKeyExchangeModesExtension{Modes: []uint8{1}},
			&utls.SupportedVersionsExtension{Versions: []uint16{772, 771}},
		},
	}
}
