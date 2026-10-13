package providers

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/kayiik/llmgw-core/extension"
	"github.com/kayiik/llmgw-core/oauthflow"
)

func TestVerticalsReportTheCredentialTheyNeed(t *testing.T) {
	client := &http.Client{}
	type informer interface{ Info() extension.ProviderInfo }
	build := func(v informer, err error) informer {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, test := range []struct {
		vertical informer
		want     extension.CredentialKind
		methods  []oauthflow.Method
	}{
		{build(NewCodexVertical("client", "1.0.0", client)), extension.CredentialOAuth, []oauthflow.Method{oauthflow.MethodDevice}},
		{build(NewAntigravityVertical("client", "secret", client)), extension.CredentialOAuth, []oauthflow.Method{oauthflow.MethodManual}},
		{build(NewCopilotVertical(client)), extension.CredentialOAuth, []oauthflow.Method{oauthflow.MethodDevice}},
		{build(NewEdgeTTSVertical(client)), extension.CredentialNone, nil},
		{build(NewZenAnonVertical(client)), extension.CredentialNone, nil},
		{build(NewAnthropicSetupVertical(client)), extension.CredentialToken, nil},
	} {
		info := test.vertical.Info()
		if info.CredentialKind() != test.want || !slices.Equal(info.OAuthMethods, test.methods) || info.HasOAuth != (test.want == extension.CredentialOAuth) {
			t.Errorf("%s: credential %q, methods %v, has_oauth %t", info.ID, info.CredentialKind(), info.OAuthMethods, info.HasOAuth)
		}
		if len(info.Surfaces) == 0 {
			t.Errorf("%s lists no surfaces", info.ID)
		}
	}
}

// The Copilot vertical lends the GitHub CLI login of the daemon's host to no
// request unless its operator asks it to: with that login, anyone who can
// reach the daemon would act as the host's GitHub user. PATH holds no gh, so
// the test cannot run the host's own even if the default regressed.
func TestCopilotVerticalLeavesTheHostsGitHubLoginAloneByDefault(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for name, options := range map[string][]CopilotOption{
		"by default": nil, "when told not to": {WithCopilotGhCLI(false)},
	} {
		vertical, err := NewCopilotVertical(&http.Client{}, options...)
		if err != nil {
			t.Fatal(err)
		}
		if status := vertical.auth.AuthStatus(); status["use_gh_cli"] != false || status["active_source"] != nil {
			t.Fatalf("%s: auth status = %v, want the gh CLI unused and no token of the host's", name, status)
		}
	}
}

func TestAntigravityManualSignInDefaultsToTheConsumerCallback(t *testing.T) {
	vertical, err := NewAntigravityVertical("client", "secret", &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	authorization, err := vertical.OAuthDriver().Start(context.Background(), oauthflow.StartRequest{Method: oauthflow.MethodManual})
	if err != nil {
		t.Fatal(err)
	}
	if authorization.Secrets.RedirectURI != antigravityConsumerRedirectURI ||
		!strings.Contains(authorization.AuthorizationURL, "redirect_uri="+url.QueryEscape(antigravityConsumerRedirectURI)) {
		t.Fatalf("authorization = %s, redirect %q", authorization.AuthorizationURL, authorization.Secrets.RedirectURI)
	}
}
