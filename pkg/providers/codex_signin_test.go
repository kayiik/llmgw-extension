package providers

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-core/extension"
	"github.com/kayiik/llmgw-core/oauthflow"
	codexauth "github.com/kayiik/llmgw-extension/pkg/auth/codex"
	"github.com/kayiik/llmgw-extension/pkg/server"
)

var codexOwner = core.Caller{ID: "owner-1", Kind: core.CallerHuman}

// codexSignInRequest is one request the fake OpenAI endpoints received,
// with its JSON body or its form.
type codexSignInRequest struct {
	path, contentType string
	json              map[string]string
	form              url.Values
}

// codexSignInEndpoints fakes OpenAI's device and token endpoints. It
// returns the daemon's client configured to reach them, and the requests
// they received. Every grant is for account-fixture.
func codexSignInEndpoints(t *testing.T) (codexauth.Config, func() []codexSignInRequest) {
	t.Helper()
	var (
		mu       sync.Mutex
		received []codexSignInRequest
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		request := codexSignInRequest{path: r.URL.Path, contentType: r.Header.Get("Content-Type")}
		if request.contentType == "application/json" {
			_ = json.Unmarshal(raw, &request.json)
		} else {
			request.form, _ = url.ParseQuery(string(raw))
		}
		mu.Lock()
		received = append(received, request)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/usercode":
			_, _ = io.WriteString(w, `{"device_auth_id":"fixture-device","user_code":"FIXT-CODE","interval":5,"expires_in":900}`)
		case "/device-token":
			_, _ = io.WriteString(w, `{"authorization_code":"fixture-device-code","code_verifier":"fixture-device-verifier"}`)
		case "/oauth/token":
			claims, _ := json.Marshal(map[string]any{
				"email": "owner@example.test", "https://api.openai.com/auth": map[string]string{"chatgpt_account_id": "account-fixture"},
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "fixture-access", "refresh_token": "fixture-refresh", "token_type": "Bearer", "expires_in": 3600,
				"id_token": "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".fixture-signature",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	config := codexauth.Config{
		ClientID: "fixture-configured-client",
		Endpoints: codexauth.Endpoints{
			UserCodeURL:    upstream.URL + "/usercode",
			DeviceTokenURL: upstream.URL + "/device-token",
			OAuthTokenURL:  upstream.URL + "/oauth/token",
			RevokeURL:      upstream.URL + "/oauth/revoke",
		},
		HTTPClient: upstream.Client(),
	}
	requests := func() []codexSignInRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(received)
	}
	return config, requests
}

// codexSignInVertical is the Codex vertical as NewCodexVertical builds it,
// with its sign-in pointed at the fake OpenAI endpoints.
type codexSignInVertical struct {
	*CodexVertical
	upstream codexauth.Config
}

func (v codexSignInVertical) OAuthDriver() oauthflow.Driver {
	driver := v.CodexVertical.OAuthDriver().(*codexDriver)
	driver.auth.Endpoints, driver.auth.HTTPClient = v.upstream.Endpoints, v.upstream.HTTPClient
	return driver
}

// codexClock is the gateway's clock, which a test moves past a device
// flow's polling interval.
type codexClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *codexClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *codexClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// codexGateway signs owners in as the gateway does: oauthflow runs the
// flow, and the daemon's Codex driver, reached through core's extension
// client, talks to OpenAI.
type codexGateway struct {
	service     *oauthflow.Service
	flows       *oauthflow.MemoryFlowStore
	credentials *core.MemoryCredentialStore
	clock       *codexClock
}

func newCodexGateway(t *testing.T, upstream codexauth.Config) *codexGateway {
	t.Helper()
	vertical, err := NewCodexVertical(upstream.ClientID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	daemon := server.NewServer("fixture-secret")
	daemon.Register(codexSignInVertical{CodexVertical: vertical, upstream: upstream})
	listener := httptest.NewServer(daemon.Handler())
	t.Cleanup(listener.Close)
	client, err := extension.NewClient(extension.Config{BaseURL: listener.URL, Secret: "fixture-secret"})
	if err != nil {
		t.Fatal(err)
	}
	gateway := &codexGateway{credentials: core.NewMemoryCredentialStore(), clock: &codexClock{now: time.Now()}}
	gateway.flows = oauthflow.NewMemoryFlowStore(oauthflow.MemoryFlowStoreOptions{Now: gateway.clock.Now})
	gateway.service, err = oauthflow.New(oauthflow.Options{
		Store:       gateway.flows,
		Credentials: gateway.credentials,
		Drivers: func(instance string, _ oauthflow.Method) (oauthflow.Driver, error) {
			return client.OAuthDriver(instance), nil
		},
		CredentialKey: func(context.Context, oauthflow.Completion) (string, error) { return "codex-owner", nil },
		Now:           gateway.clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return gateway
}

// assertCodexAuthorizationURL checks what a browser or manual sign-in
// shows its owner: OpenAI's authorize endpoint with the flow's client,
// redirect URI and state and the S256 challenge of its verifier, each value
// escaped, and no other parameter.
func assertCodexAuthorizationURL(t *testing.T, raw string, secrets oauthflow.Secrets, clientID string) {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if endpoint := parsed.Scheme + "://" + parsed.Host + parsed.Path; endpoint != "https://auth.openai.com/oauth/authorize" {
		t.Fatalf("authorization endpoint = %q", endpoint)
	}
	digest := sha256.Sum256([]byte(secrets.Verifier))
	want := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {secrets.RedirectURI},
		"scope": {"openid profile email offline_access"}, "state": {secrets.State},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])}, "code_challenge_method": {"S256"},
	}
	if got := parsed.Query(); !reflect.DeepEqual(got, want) {
		t.Fatalf("authorization query = %v, want %v", got, want)
	}
	// The redirect URI's own query stays inside its value, and the verifier
	// itself never leaves the server.
	if !strings.Contains(parsed.RawQuery, "redirect_uri="+url.QueryEscape(secrets.RedirectURI)) || strings.Contains(raw, secrets.Verifier) {
		t.Fatalf("authorization URL = %s", raw)
	}
}

// assertCodexCredential checks the credential the gateway saved: the
// fixture account, bound to the profile and the client it signed in with,
// which its refreshes read.
func assertCodexCredential(t *testing.T, gateway *codexGateway, profile, clientID string) {
	t.Helper()
	record, err := gateway.credentials.Load(context.Background(), "codex-owner")
	if err != nil {
		t.Fatal(err)
	}
	wantMetadata := map[string]string{
		core.CredentialMetadataAccountLabel:  "owner@example.test",
		core.CredentialMetadataOAuthProfile:  profile,
		core.CredentialMetadataOAuthClientID: clientID,
	}
	if record.AccessToken != "fixture-access" || record.RefreshToken != "fixture-refresh" || record.TokenType != "Bearer" ||
		record.AccountID != "account-fixture" || !maps.Equal(record.Metadata, wantMetadata) ||
		record.Expiry.Before(time.Now().Add(59*time.Minute)) || record.Expiry.After(time.Now().Add(61*time.Minute)) {
		t.Fatalf("credential = %v %+v", record, record.Metadata)
	}
}

func TestCodexBrowserSignInCompletesAsTheGatewayRunsIt(t *testing.T) {
	t.Parallel()
	// The callback's own query shows that the redirect URI travels escaped,
	// as one value.
	const callback = "https://gateway.example.test/oauth/callback/openai_codex?connection=work&source=admin"
	for name, tc := range map[string]struct {
		method                   oauthflow.Method
		redirect                 string
		params                   map[string]string
		wantRedirect, wantClient string
	}{
		"manual with the daemon's client and callback": {
			oauthflow.MethodManual, "", nil, codexLoopbackRedirectURI, "fixture-configured-client",
		},
		"manual with a requested client": {
			oauthflow.MethodManual, callback, map[string]string{"client_id": " fixture-requested-client "}, callback, "fixture-requested-client",
		},
		"browser with a requested client": {
			oauthflow.MethodBrowser, callback, map[string]string{"client_id": "fixture-requested-client"}, callback, "fixture-requested-client",
		},
		"browser with a blank client request": {
			oauthflow.MethodBrowser, callback, map[string]string{"client_id": " "}, callback, "fixture-configured-client",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			upstream, received := codexSignInEndpoints(t)
			gateway := newCodexGateway(t, upstream)
			ctx := context.Background()

			// oauthflow refuses an authorization without a state and a
			// verifier, so a start that succeeds already carries both.
			view, err := gateway.service.Start(ctx, codexOwner, "openai_codex", tc.method,
				oauthflow.WithRedirectURI(tc.redirect), oauthflow.WithParams(tc.params))
			if err != nil {
				t.Fatalf("start: %v", err)
			}
			flow, err := gateway.flows.Get(ctx, codexOwner, view.ID)
			if err != nil {
				t.Fatal(err)
			}
			secrets := flow.Secrets
			if secrets.State == "" || secrets.Verifier == "" || secrets.RedirectURI != tc.wantRedirect || secrets.DriverData["client_id"] != tc.wantClient {
				t.Fatalf("flow keeps redirect %q, driver data %v, a state %t, a verifier %t",
					secrets.RedirectURI, secrets.DriverData, secrets.State != "", secrets.Verifier != "")
			}
			assertCodexAuthorizationURL(t, view.AuthorizationURL, secrets, tc.wantClient)
			if requests := received(); len(requests) != 0 {
				t.Fatalf("a code start reached OpenAI: %+v", requests)
			}

			input := oauthflow.CompleteInput{Code: "fixture-code", State: secrets.State}
			var done oauthflow.View
			if tc.method == oauthflow.MethodBrowser {
				// The provider's redirect finds the flow by its state, and
				// only where the flow says it returns.
				input.RedirectURI = tc.redirect
				done, err = gateway.service.Callback(ctx, input)
			} else {
				done, err = gateway.service.Complete(ctx, codexOwner, view.ID, input)
			}
			if err != nil || done.Status != oauthflow.StatusComplete || done.CredentialKey != "codex-owner" {
				t.Fatalf("completion = %+v, %v", done, err)
			}
			want := []codexSignInRequest{{
				path: "/oauth/token", contentType: "application/x-www-form-urlencoded",
				form: url.Values{
					"grant_type": {"authorization_code"}, "code": {"fixture-code"}, "code_verifier": {secrets.Verifier},
					"redirect_uri": {tc.wantRedirect}, "client_id": {tc.wantClient},
				},
			}}
			if got := received(); !reflect.DeepEqual(got, want) {
				t.Fatalf("token requests = %+v, want %+v", got, want)
			}
			assertCodexCredential(t, gateway, CodexOAuthProfileBrowser, tc.wantClient)
		})
	}
}

func TestCodexDeviceSignInUsesTheRequestedClient(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		params     map[string]string
		wantClient string
	}{
		"the daemon's client":    {nil, "fixture-configured-client"},
		"a requested client":     {map[string]string{"client_id": " fixture-requested-client "}, "fixture-requested-client"},
		"a blank client request": {map[string]string{"client_id": "\t"}, "fixture-configured-client"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			upstream, received := codexSignInEndpoints(t)
			gateway := newCodexGateway(t, upstream)
			ctx := context.Background()

			view, err := gateway.service.Start(ctx, codexOwner, "openai_codex", oauthflow.MethodDevice, oauthflow.WithParams(tc.params))
			if err != nil || view.UserCode != "FIXT-CODE" || view.Interval != 5 {
				t.Fatalf("start = %+v, %v", view, err)
			}
			// The gateway polls no sooner than the interval.
			gateway.clock.Advance(time.Duration(view.Interval) * time.Second)
			done, err := gateway.service.Poll(ctx, codexOwner, view.ID)
			if err != nil || done.Status != oauthflow.StatusComplete || done.CredentialKey != "codex-owner" {
				t.Fatalf("poll = %+v, %v", done, err)
			}
			// The device code is requested and redeemed as the same client.
			got := received()
			if len(got) != 3 || got[0].path != "/usercode" || !maps.Equal(got[0].json, map[string]string{"client_id": tc.wantClient}) ||
				got[1].path != "/device-token" || got[2].path != "/oauth/token" || got[2].form.Get("client_id") != tc.wantClient {
				t.Fatalf("device requests = %+v", got)
			}
			assertCodexCredential(t, gateway, CodexOAuthProfileDevice, tc.wantClient)
		})
	}
}
