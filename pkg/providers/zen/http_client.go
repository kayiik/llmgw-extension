package zen

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	utls "github.com/refraction-networking/utls"
)

// AnonymousAuthorization is the legacy public bearer OpenCode uses for
// anonymous Zen requests. It is an admission sentinel, not a secret.
const AnonymousAuthorization = "Bearer public"

// inferenceTransport keeps keyed traffic on Go's standard transport and gives
// anonymous inference the TLS profile OpenCode's Bun runtime sends.
type inferenceTransport struct {
	keyed     http.RoundTripper
	anonymous *http.Transport
}

// NewHTTPClient returns an inference client whose anonymous requests go
// directly to their origin with OpenCode's Bun TLS profile. Keyed requests keep
// Go's standard transport behavior, including its ambient proxy support.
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
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: checkRedirect,
		Transport: &inferenceTransport{
			keyed:     keyed,
			anonymous: newAnonymousTransport(base, handshakeTimeout),
		},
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
	if request.Header.Get("Authorization") == AnonymousAuthorization {
		return t.anonymous.RoundTrip(request)
	}
	return t.keyed.RoundTrip(request)
}

func (t *inferenceTransport) CloseIdleConnections() {
	if closer, ok := t.keyed.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
	t.anonymous.CloseIdleConnections()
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
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	transport.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		raw, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			_ = raw.Close()
			return nil, err
		}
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
	return transport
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
