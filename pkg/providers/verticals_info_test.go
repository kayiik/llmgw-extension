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
