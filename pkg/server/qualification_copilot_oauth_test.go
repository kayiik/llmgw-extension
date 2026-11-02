package server_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kayiik/llmgw-core/extension"
	"github.com/kayiik/llmgw-core/oauthflow"
	"github.com/kayiik/llmgw-extension/pkg/providers"
	"github.com/kayiik/llmgw-extension/pkg/server"
)

type qualificationOAuthTransport func(*http.Request) (*http.Response, error)

func (f qualificationOAuthTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// GitHub supplies no expiry for its OAuth grant. Exercise the real provider,
// daemon JSON encoder and Core client decoder, rather than fabricating the
// record at the consumer. This locks down the shape Gateway must accept; it
// does not exercise Gateway's durable store, which belongs to another module.
func TestQualificationCopilotOAuthNoExpiryWireContract(t *testing.T) {
	const token = "synthetic-copilot-qualification-token"
	upstreamCalls := 0
	vertical, err := providers.NewCopilotVertical(&http.Client{
		Transport: qualificationOAuthTransport(func(r *http.Request) (*http.Response, error) {
			upstreamCalls++
			if r.Method != http.MethodPost || r.URL.String() != "https://github.com/login/oauth/access_token" {
				return nil, fmt.Errorf("unexpected synthetic upstream request")
			}
			if err := r.ParseForm(); err != nil {
				return nil, err
			}
			if r.Form.Get("device_code") != "synthetic-device-code" ||
				r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" {
				return nil, fmt.Errorf("unexpected synthetic device grant")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"` + token + `","token_type":"bearer","scope":"read:user"}`)),
				Request:    r,
			}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if vertical.Info().CredentialKind() != extension.CredentialOAuth {
		t.Fatal("Copilot must advertise an OAuth connection, not a pasted API key")
	}
	daemon := server.NewServer("synthetic-daemon-secret")
	daemon.Register(vertical)
	daemonCalls := 0
	client, err := extension.NewClient(extension.Config{
		BaseURL: "http://synthetic-daemon.invalid", Secret: "synthetic-daemon-secret",
		HTTPClient: &http.Client{Transport: qualificationOAuthTransport(func(r *http.Request) (*http.Response, error) {
			daemonCalls++
			if r.URL.Path != "/extension/v1/github_copilot/oauth/poll" {
				return nil, fmt.Errorf("unexpected synthetic daemon route")
			}
			recorder := httptest.NewRecorder()
			daemon.Handler().ServeHTTP(recorder, r)
			return recorder.Result(), nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.OAuthDriver("github_copilot").Poll(context.Background(), oauthflow.Flow{
		Method:  oauthflow.MethodDevice,
		Secrets: oauthflow.Secrets{DeviceCode: "synthetic-device-code"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != oauthflow.PollApproved || result.Record.AccessToken != token || result.Record.TokenType != "Bearer" {
		t.Fatal("approved OAuth grant did not survive the daemon/client boundary")
	}
	if !result.Record.Expiry.IsZero() {
		t.Fatal("a non-expiring GitHub OAuth grant acquired a fabricated expiry")
	}
	if result.Record.RefreshToken != "" || result.Record.IDToken != "" || result.Record.AccountID != "" || len(result.Record.Metadata) != 0 {
		t.Fatal("a minimal GitHub grant acquired unrelated credential fields")
	}
	if upstreamCalls != 1 || daemonCalls != 1 {
		t.Fatalf("calls: upstream=%d daemon=%d; want exactly one each", upstreamCalls, daemonCalls)
	}
	// A zero time is the tokenstore contract, not Unix epoch. Gateway's
	// storeOAuthConnection currently calls Unix unconditionally, before its
	// account-state validator rejects a negative token_expires_at.
	t.Logf("approved non-expiring grant: Expiry.IsZero=%t; unconditional Expiry.Unix=%d", result.Record.Expiry.IsZero(), result.Record.Expiry.Unix())
}
