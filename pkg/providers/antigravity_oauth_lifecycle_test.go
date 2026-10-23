package providers_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-core/oauthflow"
	"github.com/kayiik/llmgw-extension/pkg/providers"
)

type antigravityOAuthTransport func(*http.Request) (*http.Response, error)

func (f antigravityOAuthTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The real vertical's exchange and two refreshes use the same grant identity.
// All HTTP is handled in memory, including account discovery; no Google call
// or installed account state is used.
func TestAntigravityVerticalOAuthLifecycle(t *testing.T) {
	const nativeID = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	for _, tc := range []struct {
		name, runtimeID, runtimeSecret                string
		params                                        map[string]string
		wantID, wantSecret, wantRedirect, wantProfile string
	}{
		{name: "bundled default", wantID: nativeID, wantRedirect: "http://localhost:51121/oauth-callback", wantProfile: providers.AntigravityOAuthProfileRuntimeSecret},
		{name: "runtime override", runtimeID: "fixture-runtime", runtimeSecret: "fixture-runtime-secret", wantID: "fixture-runtime", wantSecret: "fixture-runtime-secret", wantRedirect: "http://localhost:51121/oauth-callback", wantProfile: providers.AntigravityOAuthProfileRuntimeSecret},
		{name: "empty params retain runtime", runtimeID: "fixture-runtime", runtimeSecret: "fixture-runtime-secret", params: map[string]string{"client_id": "", "client_secret": "", "redirect_uri": ""}, wantID: "fixture-runtime", wantSecret: "fixture-runtime-secret", wantRedirect: "http://localhost:51121/oauth-callback", wantProfile: providers.AntigravityOAuthProfileRuntimeSecret},
		{name: "caller overrides runtime", runtimeID: "fixture-runtime", runtimeSecret: "fixture-runtime-secret", params: map[string]string{"client_id": "fixture-caller", "client_secret": "fixture-caller-secret", "redirect_uri": "http://localhost:12345/caller"}, wantID: "fixture-caller", wantSecret: "fixture-caller-secret", wantRedirect: "http://localhost:12345/caller", wantProfile: providers.AntigravityOAuthProfileConsumerManual},
		{name: "caller public does not inherit runtime secret", runtimeID: "fixture-runtime", runtimeSecret: "fixture-runtime-secret", params: map[string]string{"client_id": "fixture-public"}, wantID: "fixture-public", wantRedirect: "http://localhost:51121/oauth-callback", wantProfile: providers.AntigravityOAuthProfileConsumerManual},
		{name: "runtime public does not inherit bundled secret", runtimeID: "fixture-public", wantID: "fixture-public", wantRedirect: "http://localhost:51121/oauth-callback", wantProfile: providers.AntigravityOAuthProfilePublicPKCE},
		{name: "caller secret override", runtimeID: "fixture-runtime", runtimeSecret: "fixture-runtime-secret", params: map[string]string{"client_secret": "fixture-caller-secret"}, wantID: "fixture-runtime", wantSecret: "fixture-caller-secret", wantRedirect: "http://localhost:51121/oauth-callback", wantProfile: providers.AntigravityOAuthProfileConsumerManual},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var forms []url.Values
			client := &http.Client{Transport: antigravityOAuthTransport(func(r *http.Request) (*http.Response, error) {
				body := `{"paidTier":{"id":"fixture-tier"},"cloudaicompanionProject":"fixture-project"}`
				if r.URL.String() == "https://oauth2.googleapis.com/token" {
					if err := r.ParseForm(); err != nil {
						t.Fatal(err)
					}
					forms = append(forms, r.PostForm)
					body = `{"access_token":"fixture-access","refresh_token":"fixture-refresh","token_type":"Bearer","expires_in":3600}`
				} else if r.URL.Host != "daily-cloudcode-pa.googleapis.com" {
					t.Fatalf("unexpected fixture request host %q", r.URL.Host)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			vertical, err := providers.NewAntigravityVertical(tc.runtimeID, tc.runtimeSecret, client)
			if err != nil {
				t.Fatal(err)
			}
			driver := vertical.OAuthDriver()
			auth, err := driver.Start(context.Background(), oauthflow.StartRequest{Method: oauthflow.MethodManual, Params: tc.params})
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(auth.AuthorizationURL)
			if err != nil {
				t.Fatal(err)
			}
			if u.Query().Get("client_id") != tc.wantID || u.Query().Get("redirect_uri") != tc.wantRedirect || len(forms) != 0 {
				t.Fatal("authorization selected the wrong application/callback or made HTTP calls")
			}
			record, err := driver.(oauthflow.CodeDriver).Exchange(context.Background(), oauthflow.Flow{Secrets: auth.Secrets}, "fixture-code")
			if err != nil {
				t.Fatal(err)
			}
			if record.Metadata[core.CredentialMetadataOAuthProfile] != tc.wantProfile || record.Metadata[core.CredentialMetadataOAuthClientID] != tc.wantID {
				t.Fatal("exchange lost the selected grant identity")
			}
			for range 2 {
				record, err = vertical.Refresh(context.Background(), record)
				if err != nil {
					t.Fatal(err)
				}
			}
			if len(forms) != 3 {
				t.Fatalf("got %d token requests, want exchange and two refreshes", len(forms))
			}
			secret := tc.wantSecret
			if tc.name == "bundled default" {
				secret = auth.Secrets.DriverData["client_secret"]
				if secret != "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" {
					t.Fatal("bundled native-app metadata missing")
				}
			}
			for i, f := range forms {
				if f.Get("client_id") != tc.wantID || f.Get("client_secret") != secret {
					t.Fatal("token request changed client identity/authentication")
				}
				if i == 0 {
					if f.Get("grant_type") != "authorization_code" || f.Get("redirect_uri") != tc.wantRedirect || f.Get("code_verifier") != auth.Secrets.Verifier || f.Get("code") != "fixture-code" {
						t.Fatal("exchange lost callback or PKCE binding")
					}
				} else if f.Get("grant_type") != "refresh_token" || f.Get("refresh_token") != "fixture-refresh" {
					t.Fatal("incorrect refresh grant")
				}
			}
			if record.Metadata[core.CredentialMetadataOAuthProfile] != tc.wantProfile || record.Metadata[core.CredentialMetadataOAuthClientID] != tc.wantID || record.Metadata[core.CredentialMetadataOAuthRedirectURI] != tc.wantRedirect {
				t.Fatal("refresh lost grant metadata")
			}
		})
	}
}
