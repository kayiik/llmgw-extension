package providers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	core "github.com/kayiik/llmgw-core"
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

// The daemon serves Antigravity's Chat Completions alone: Invoke refuses
// every other surface, and no route reaches Antigravity's image generation.
// A product routes what the info and the rows list, so the info lists Chat
// alone, and every row names only the Chat endpoint and marks image
// generation and transcription unsupported, whatever the rosters say. The
// rows are otherwise the ones Antigravity lists.
func TestAntigravityVerticalAdvertisesOnlyChatCompletions(t *testing.T) {
	t.Parallel()
	vertical, err := NewAntigravityVertical("client", "secret", &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	chat := []core.ModelSurface{core.ModelSurfaceChatCompletions}
	if surfaces := vertical.Info().Surfaces; !slices.Equal(surfaces, chat) {
		t.Errorf("surfaces = %v, want %v", surfaces, chat)
	}
	for _, surface := range vertical.Info().Surfaces {
		var refused *core.SurfaceError
		if _, err := vertical.Invoke(context.Background(), core.Request{Surface: surface, Model: "gemini-fixture"}); errors.As(err, &refused) {
			t.Errorf("Antigravity advertises %s and refuses it: %v", surface, err)
		}
	}

	list := func(catalog []byte) []core.ModelInfo {
		t.Helper()
		server, _ := recordingAntigravityServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(catalog) })
		vertical.provider = newFixtureAntigravity(t, server, nil)
		models, err := vertical.ListModels(context.Background(), fixtureAntigravityCredential("fixture-project"))
		if err != nil {
			t.Fatal(err)
		}
		return models
	}
	var want []map[string]any
	if err := json.Unmarshal(readAntigravityFixture(t, "antigravity", "catalog-current.golden.json"), &want); err != nil {
		t.Fatal(err)
	}
	for _, row := range want {
		row["supported_apis"] = []any{"/v1/chat/completions"}
		operations := row["capabilities"].(map[string]any)["operations"].(map[string]any)
		operations["image"], operations["audio_in"] = "unsupported", "unsupported"
	}
	got, _ := json.Marshal(list(readAntigravityFixture(t, "antigravity", "catalog-current.json")))
	wanted, _ := json.Marshal(want)
	assertSameJSON(t, got, wanted)

	models := list([]byte(`{"models":{"fixture-listener":{}},"imageGenerationModelIds":["fixture-listener"],"audioTranscriptionModelIds":["fixture-listener"]}`))
	if len(models) != 1 || !slices.Equal(models[0].SupportedAPIs, []string{"/v1/chat/completions"}) || models[0].Capabilities == nil ||
		models[0].Capabilities.Operations.Image != core.SupportUnsupported || models[0].Capabilities.Operations.AudioIn != core.SupportUnsupported ||
		models[0].Capabilities.Operations.Chat != core.SupportSupported {
		t.Fatalf("rows = %+v, want Chat alone", models)
	}
}
