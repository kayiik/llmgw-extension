package providers

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
)

// The Zen catalog client no longer shares http.DefaultTransport with the
// rest of the daemon process: a wedged shared pool in the process could
// stall catalog fetches while a fresh client fetched the same URL fine,
// which is what the one observed wedged catalog fetch looked like. It
// keeps the ambient proxy behaviour of the default transport, and bounds
// every phase of a fetch so a stall is attributable instead of only
// timing out at the whole-client budget.
// zenProxyFunc resolves the ambient proxy fresh on every request.
// http.ProxyFromEnvironment reads the environment once per process and
// caches it, so a daemon started while the proxy was mid-restart keeps a
// stale proxy — or no proxy — for its whole lifetime while fresh processes
// read the current environment and succeed. That is the one verified
// mechanism that fits the wedged catalog fetch: the first extension
// process started just after the VM restart, its proxy environment was
// correct in the process, a fresh client fetched the same URL fine, and
// a restart fixed it instantly. Resolving per request removes the
// staleness; the matching itself is the standard proxy configuration,
// read fresh each time.
func zenProxyFunc(req *http.Request) (*url.URL, error) {
	return httpproxy.FromEnvironment().ProxyFunc()(req.URL)
}

func newZenCatalogClient() *http.Client {
	transport := &http.Transport{
		Proxy:                 zenProxyFunc,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 8 * time.Second,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
	}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		cloned.DialContext = transport.DialContext
		cloned.TLSHandshakeTimeout = transport.TLSHandshakeTimeout
		cloned.ResponseHeaderTimeout = transport.ResponseHeaderTimeout
		cloned.MaxIdleConnsPerHost = transport.MaxIdleConnsPerHost
		cloned.IdleConnTimeout = transport.IdleConnTimeout
		transport = cloned
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: transport}
}

// zenCatalogTrace records how far one catalog fetch got, so a failure can
// say whether the client, the proxy, or the upstream stalled — the
// distinction a bare 10-second timeout cannot make.
type zenCatalogTrace struct {
	dnsStarted, dnsDone, connectDone, tlsStarted, tlsDone, firstByte bool
}

// trace attaches the trace to ctx for one fetch.
func (trace *zenCatalogTrace) attach(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { trace.dnsStarted = true },
		DNSDone:  func(httptrace.DNSDoneInfo) { trace.dnsDone = true },
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				trace.connectDone = true
			}
		},
		TLSHandshakeStart: func() { trace.tlsStarted = true },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				trace.tlsDone = true
			}
		},
		GotFirstResponseByte: func() { trace.firstByte = true },
	})
}

// phase names the fetch stage that was pending when the fetch failed.
// A host that needed no DNS lookup — an IP literal — never starts one,
// so an unstarted lookup is not a stall.
func (trace *zenCatalogTrace) phase() string {
	switch {
	case trace.dnsStarted && !trace.dnsDone:
		return "resolving the catalog host"
	case !trace.connectDone:
		return "connecting to the catalog (dial or proxy CONNECT)"
	case trace.tlsStarted && !trace.tlsDone:
		return "TLS handshake with the catalog"
	case !trace.firstByte:
		return "waiting for the catalog's response headers"
	default:
		return "reading the catalog response"
	}
}

// zenCatalogDiagnostic is the cause a failed catalog fetch carries: the
// phase it stalled in, how long it ran, and the proxy it used (host only,
// never credentials), wrapped around the transport error itself. A
// failure that never got past connecting names the client or the proxy;
// one that connected and waited for headers names the upstream.
type zenCatalogDiagnostic struct {
	host, proxy, phase string
	elapsed            time.Duration
	cause              error
}

func (d *zenCatalogDiagnostic) Error() string {
	via := "direct"
	if d.proxy != "" {
		via = "via proxy " + d.proxy
	}
	return fmt.Sprintf("catalog fetch to %s failed after %s (%s, %s): %v", d.host, d.elapsed.Round(time.Millisecond), via, d.phase, d.cause)
}

func (d *zenCatalogDiagnostic) Unwrap() error { return d.cause }

// diagnose builds the diagnostic for a fetch of endpoint that failed
// with err after elapsed.
func (trace *zenCatalogTrace) diagnose(endpoint string, err error, elapsed time.Duration) error {
	host := endpoint
	if parsed, parseErr := url.Parse(endpoint); parseErr == nil && parsed.Host != "" {
		host = parsed.Host
	}
	proxy := zenCatalogProxyHost(endpoint)
	cause := err
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Timeout() {
		cause = fmt.Errorf("client timeout: %w", err)
	}
	return &zenCatalogDiagnostic{host: host, proxy: proxy, phase: trace.phase(), elapsed: elapsed, cause: cause}
}

// zenCatalogProxyHost reports the ambient proxy host for endpoint, for
// tests to pin without reaching the network. Host only: a proxy URL from
// the environment may carry credentials, which must never reach an error
// message.
func zenCatalogProxyHost(endpoint string) string {
	request, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return ""
	}
	// The same fresh resolution the catalog client uses, not the
	// stdlib's cached one, so the diagnostic names the proxy that was
	// actually used for this fetch.
	proxyURL, err := zenProxyFunc(request)
	if err != nil || proxyURL == nil {
		return ""
	}
	return strings.TrimSpace(proxyURL.Hostname())
}
