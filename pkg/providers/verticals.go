package providers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/kayiik/llm-provider-auth/browseroauth"
	"github.com/kayiik/llm-provider-auth/tokenstore"
	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-core/extension"
	"github.com/kayiik/llmgw-core/oauthflow"
	antigravityauth "github.com/kayiik/llmgw-extension/pkg/auth/antigravity"
	codexauth "github.com/kayiik/llmgw-extension/pkg/auth/codex"
	copilotauth "github.com/kayiik/llmgw-extension/pkg/auth/copilot"
)

// CodexVertical serves OpenAI Codex
type CodexVertical struct {
	clientID string
	provider *Codex
	refresh  tokenstore.RefreshFunc
}

func NewCodexVertical(clientID, clientVersion string, client *http.Client) (*CodexVertical, error) {
	if strings.TrimSpace(clientID) == "" {
		clientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	}
	if strings.TrimSpace(clientVersion) == "" {
		clientVersion = CodexVerifiedClientVersion
	}
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	p, err := NewCodex(CodexConfig{
		Instructions:  "You are a coding assistant. Help the user safely and accurately.",
		ClientVersion: clientVersion,
		ResponsesURL:  strings.TrimRight(codexauth.ResponsesBaseURL, "/") + "/responses",
		ModelsURL:     codexauth.ModelsURL,
		Client:        client,
	})
	if err != nil {
		return nil, fmt.Errorf("init codex: %w", err)
	}
	refresh := NewCodexRefresh(codexauth.Config{
		ClientID:   clientID,
		HTTPClient: client,
	})
	return &CodexVertical{
		clientID: clientID,
		provider: p,
		refresh:  refresh,
	}, nil
}

func (v *CodexVertical) Info() extension.ProviderInfo {
	return extension.ProviderInfo{
		ID:           "openai_codex",
		Name:         "OpenAI Codex",
		Surfaces:     []core.ModelSurface{core.ModelSurfaceChatCompletions, core.ModelSurfaceResponses},
		HasOAuth:     true,
		HasRefresh:   true,
		Credential:   extension.CredentialOAuth,
		OAuthMethods: []oauthflow.Method{oauthflow.MethodDevice},
	}
}

func (v *CodexVertical) NativeSurfaces(model string) []core.ModelSurface {
	return v.provider.NativeSurfaces(model)
}

func (v *CodexVertical) Invoke(ctx context.Context, req core.Request) (core.Response, error) {
	return v.provider.Invoke(ctx, req)
}

func (v *CodexVertical) Stream(ctx context.Context, req core.Request) (core.StreamIter, error) {
	return v.provider.Stream(ctx, req)
}

func (v *CodexVertical) ListModels(ctx context.Context, cred *core.Credential) ([]core.ModelInfo, error) {
	models, err := v.provider.ListModels(ctx, cred)
	if err != nil {
		return nil, err
	}
	return withWirePreservation(models, v.provider, cred), nil
}

func (v *CodexVertical) Refresh(ctx context.Context, record tokenstore.Record) (tokenstore.Record, error) {
	return v.refresh(ctx, record)
}

func (v *CodexVertical) OAuthDriver() oauthflow.Driver {
	return &codexDriver{auth: codexauth.Config{ClientID: v.clientID}}
}

// codexDriver signs an owner in to Codex. auth names the daemon's own
// client; outside tests its endpoints and HTTP client are the defaults.
type codexDriver struct {
	auth codexauth.Config
}

// client returns the configuration of the OAuth client named, or of the
// daemon's own client when the name is blank.
func (d *codexDriver) client(name string) codexauth.Config {
	config := d.auth
	if name = strings.TrimSpace(name); name != "" {
		config.ClientID = name
	}
	config.ClientID = strings.TrimSpace(config.ClientID)
	return config
}

func (d *codexDriver) Start(ctx context.Context, req oauthflow.StartRequest) (oauthflow.Authorization, error) {
	// A gateway may name the client its operator configured. DriverData
	// keeps the chosen client, so the poll or the exchange redeems the
	// grant as the client it was issued to, and the credential refreshes as
	// that client too.
	config := d.client(req.Params["client_id"])
	if req.Method == oauthflow.MethodDevice {
		flow, err := config.StartDeviceFlow(ctx)
		if err != nil {
			return oauthflow.Authorization{}, err
		}
		return oauthflow.Authorization{
			UserCode:        flow.UserCode,
			VerificationURI: flow.VerificationURI,
			Interval:        time.Duration(flow.Interval) * time.Second,
			ExpiresIn:       time.Duration(flow.ExpiresIn) * time.Second,
			Secrets: oauthflow.Secrets{
				DeviceCode: flow.DeviceAuthID,
				DriverData: map[string]string{
					"user_code": flow.UserCode,
					"client_id": config.ClientID,
				},
			},
		}, nil
	}
	// oauthflow refuses a code authorization without a state and a
	// verifier, and the token endpoint redeems the code only with the
	// verifier whose challenge the authorization URL carried.
	redirectURI := codexRedirectURI(req.RedirectURI)
	authorization, err := codexBrowserClient(config).AuthorizationURL(redirectURI)
	if err != nil {
		return oauthflow.Authorization{}, err
	}
	return oauthflow.Authorization{
		AuthorizationURL: authorization.URL,
		ExpiresIn:        10 * time.Minute,
		Secrets: oauthflow.Secrets{
			Verifier:    authorization.CodeVerifier,
			State:       authorization.State,
			RedirectURI: redirectURI,
			DriverData:  map[string]string{"client_id": config.ClientID},
		},
	}, nil
}

func (d *codexDriver) Poll(ctx context.Context, flow oauthflow.Flow) (oauthflow.PollResult, error) {
	userCode := flow.Secrets.DriverData["user_code"]
	config := d.client(flow.Secrets.DriverData["client_id"])
	clientID := config.ClientID
	status, tokens, err := config.PollAndExchange(ctx, codexauth.DeviceFlow{
		DeviceAuthID: flow.Secrets.DeviceCode,
		UserCode:     userCode,
		ClientID:     clientID,
	})
	if err != nil {
		return oauthflow.PollResult{Status: oauthflow.PollStatus(status)}, err
	}
	var pollStatus oauthflow.PollStatus
	switch status {
	case "authorized":
		pollStatus = oauthflow.PollApproved
	case "pending":
		pollStatus = oauthflow.PollPending
	case "slow_down":
		pollStatus = oauthflow.PollSlowDown
	case "expired":
		pollStatus = oauthflow.PollExpired
	default:
		pollStatus = oauthflow.PollDenied
	}
	var record tokenstore.Record
	if pollStatus == oauthflow.PollApproved {
		record = tokenstore.Record{
			AccessToken:  tokens.AccessToken,
			RefreshToken: tokens.RefreshToken,
			IDToken:      tokens.IDToken,
			TokenType:    tokens.TokenType,
			Expiry:       time.Unix(tokens.ExpiresAt, 0),
			AccountID:    tokens.AccountID,
			Metadata: map[string]string{
				core.CredentialMetadataAccountLabel:  tokens.AccountLabel,
				core.CredentialMetadataOAuthProfile:  "device_client_id",
				core.CredentialMetadataOAuthClientID: clientID,
			},
		}
	}
	return oauthflow.PollResult{
		Status: pollStatus,
		Record: record,
	}, nil
}

func (d *codexDriver) Exchange(ctx context.Context, flow oauthflow.Flow, code string) (tokenstore.Record, error) {
	config := d.client(flow.Secrets.DriverData["client_id"])
	// The token endpoint redeems the code only with the redirect URI its
	// authorization named, which Start kept with the verifier.
	tokens, err := codexBrowserClient(config).Exchange(ctx, code, flow.Secrets.Verifier, codexRedirectURI(flow.Secrets.RedirectURI))
	if err != nil {
		return tokenstore.Record{}, err
	}
	// Read the account from the ID token alone, as codexBrowserRefresh
	// does, so a refresh finds the account this sign-in recorded.
	accountID, label := codexIDTokenIdentity(tokens.IDToken)
	return tokenstore.Record{
		AccessToken:  tokens.AccessToken,
		RefreshToken: tokens.RefreshToken,
		IDToken:      tokens.IDToken,
		TokenType:    tokens.TokenType,
		Expiry:       tokens.ExpiresAt,
		AccountID:    accountID,
		Metadata: map[string]string{
			core.CredentialMetadataAccountLabel:  label,
			core.CredentialMetadataOAuthProfile:  CodexOAuthProfileBrowser,
			core.CredentialMetadataOAuthClientID: config.ClientID,
		},
	}, nil
}

const (
	// codexAuthorizeURL is where a browser or manual sign-in sends the
	// owner.
	codexAuthorizeURL = "https://auth.openai.com/oauth/authorize"
	// codexLoopbackRedirectURI is the callback registered for the default
	// Codex client. Nothing in the daemon serves it: the owner pastes back
	// the URL the browser lands on, as a manual sign-in.
	codexLoopbackRedirectURI = "http://localhost:1455/auth/callback"
)

// codexRedirectURI is the redirect URI of a browser or manual sign-in: the
// one its start named, or else the default client's loopback callback.
func codexRedirectURI(named string) string {
	if named = strings.TrimSpace(named); named != "" {
		return named
	}
	return codexLoopbackRedirectURI
}

// codexBrowserClient is the public PKCE client of a browser login. Start
// authorizes as it, Exchange redeems the code as it and codexBrowserRefresh
// refreshes as it, so each request names the client the grant belongs to.
func codexBrowserClient(config codexauth.Config) browseroauth.Config {
	tokenURL := strings.TrimSpace(config.Endpoints.OAuthTokenURL)
	if tokenURL == "" {
		tokenURL = codexauth.OAuthTokenURL
	}
	return browseroauth.Config{
		AuthorizeURL:   codexAuthorizeURL,
		TokenURL:       tokenURL,
		ClientID:       strings.TrimSpace(config.ClientID),
		ClientAuthMode: browseroauth.ClientAuthModePublicPKCE,
		Scopes:         []string{"openid", "profile", "email", "offline_access"},
		HTTPClient:     config.HTTPClient,
	}
}

// AntigravityVertical serves Google Antigravity
type AntigravityVertical struct {
	clientID     string
	clientSecret string
	provider     *Antigravity
	refresh      tokenstore.RefreshFunc
	client       *http.Client
}

func NewAntigravityVertical(clientID, clientSecret string, client *http.Client) (*AntigravityVertical, error) {
	if strings.TrimSpace(clientID) == "" {
		clientID = antigravityDefaultClientID
		if clientSecret == "" {
			clientSecret = antigravityDefaultClientSecret
		}
	}
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	p, err := NewAntigravity(AntigravityConfig{
		Client: client,
	})
	if err != nil {
		return nil, fmt.Errorf("init antigravity: %w", err)
	}
	authCfg := antigravityauth.Config{
		ClientID:       clientID,
		ClientSecret:   clientSecret,
		ClientAuthMode: antigravityauth.ClientAuthModeClientSecretPost,
		HTTPClient:     client,
	}
	if clientSecret == "" {
		authCfg.ClientAuthMode = antigravityauth.ClientAuthModePublicPKCE
	}
	refresh := NewAntigravityRefresh(authCfg)
	return &AntigravityVertical{
		clientID:     clientID,
		clientSecret: clientSecret,
		provider:     p,
		refresh:      refresh,
		client:       client,
	}, nil
}

// Info advertises Chat Completions alone. Antigravity.Invoke refuses every
// other surface, and no route reaches its GenerateImages, so a product that
// routed image requests here would only have them refused.
func (v *AntigravityVertical) Info() extension.ProviderInfo {
	return extension.ProviderInfo{
		ID:           "google_antigravity",
		Name:         "Google Antigravity",
		Surfaces:     []core.ModelSurface{core.ModelSurfaceChatCompletions},
		HasOAuth:     true,
		HasRefresh:   true,
		Credential:   extension.CredentialOAuth,
		OAuthMethods: []oauthflow.Method{oauthflow.MethodManual},
	}
}

func (v *AntigravityVertical) NativeSurfaces(model string) []core.ModelSurface {
	return v.provider.NativeSurfaces(model)
}

func (v *AntigravityVertical) Invoke(ctx context.Context, req core.Request) (core.Response, error) {
	return v.provider.Invoke(ctx, req)
}

func (v *AntigravityVertical) Stream(ctx context.Context, req core.Request) (core.StreamIter, error) {
	return v.provider.Stream(ctx, req)
}

// ListModels lists Antigravity's rows narrowed to the Chat Completions the
// daemon serves; see antigravityChatRows.
func (v *AntigravityVertical) ListModels(ctx context.Context, cred *core.Credential) ([]core.ModelInfo, error) {
	models, err := v.provider.ListModels(ctx, cred)
	if err != nil {
		return nil, err
	}
	return antigravityChatRows(models), nil
}

// Allowance reports optional project/model observations, not token balances or
// admission decisions. Unlike model discovery, collection requires a project
// already attached to this credential and never discovers or refreshes one.
func (v *AntigravityVertical) Allowance(ctx context.Context, cred *core.Credential) (extension.AllowanceResponse, error) {
	result := extension.AllowanceResponse{Status: "unknown"}
	token, err := antigravityToken(cred)
	if err != nil {
		return result, nil
	}
	project := strings.TrimSpace(cred.Metadata[core.CredentialMetadataProjectID])
	for _, row := range v.provider.transport.readQuota(ctx, token, project) {
		result.Observations = append(result.Observations, extension.AllowanceObservation{
			ProjectID: row.ProjectID, ModelID: row.Model, ObservedAt: row.ObservedAt,
			RemainingFraction: row.RemainingFraction, ResetAt: row.ResetAt,
		})
	}
	if len(result.Observations) > 0 {
		result.Status = "observed"
	}
	return result, nil
}

func (v *AntigravityVertical) Refresh(ctx context.Context, record tokenstore.Record) (tokenstore.Record, error) {
	return v.refresh(ctx, record)
}

func (v *AntigravityVertical) OAuthDriver() oauthflow.Driver {
	return &antigravityDriver{clientID: v.clientID, clientSecret: v.clientSecret, client: v.client}
}

type antigravityDriver struct {
	clientID     string
	clientSecret string
	client       *http.Client
}

func (d *antigravityDriver) Start(ctx context.Context, req oauthflow.StartRequest) (oauthflow.Authorization, error) {
	clientID := d.clientID
	clientSecret := d.clientSecret
	if c, ok := req.Params["client_id"]; ok && c != "" {
		clientID = c
		if c != d.clientID {
			// A configured application's secret must never accompany another ID.
			clientSecret = ""
		}
	}
	if s, ok := req.Params["client_secret"]; ok && s != "" {
		clientSecret = s
	}
	redirectURI := req.RedirectURI
	if r, ok := req.Params["redirect_uri"]; ok && r != "" {
		redirectURI = r
	}
	if strings.TrimSpace(redirectURI) == "" {
		// Headless login uses the same callback: the owner copies the
		// redirected localhost URL/code from their browser for manual exchange.
		redirectURI = antigravityDefaultRedirectURI
	}
	authCfg := antigravityauth.Config{
		ClientID:       clientID,
		ClientSecret:   clientSecret,
		ClientAuthMode: antigravityauth.ClientAuthModeClientSecretPost,
		RedirectURI:    redirectURI,
	}
	if clientSecret == "" {
		authCfg.ClientAuthMode = antigravityauth.ClientAuthModePublicPKCE
	}
	auth, err := authCfg.AuthorizationURL()
	if err != nil {
		return oauthflow.Authorization{}, err
	}
	return oauthflow.Authorization{
		AuthorizationURL: auth.URL,
		ExpiresIn:        10 * time.Minute,
		Secrets: oauthflow.Secrets{
			Verifier:    auth.CodeVerifier,
			State:       auth.State,
			RedirectURI: redirectURI,
			DriverData: map[string]string{
				"client_id":     clientID,
				"client_secret": clientSecret,
			},
		},
	}, nil
}

func (d *antigravityDriver) Exchange(ctx context.Context, flow oauthflow.Flow, code string) (tokenstore.Record, error) {
	clientID := flow.Secrets.DriverData["client_id"]
	if clientID == "" {
		clientID = d.clientID
	}
	clientSecret, hasSecret := flow.Secrets.DriverData["client_secret"]
	if !hasSecret && clientID == d.clientID {
		clientSecret = d.clientSecret
	}
	authCfg := antigravityauth.Config{
		ClientID:       clientID,
		ClientSecret:   clientSecret,
		ClientAuthMode: antigravityauth.ClientAuthModeClientSecretPost,
		RedirectURI:    flow.Secrets.RedirectURI,
		HTTPClient:     d.client,
	}
	if clientSecret == "" {
		authCfg.ClientAuthMode = antigravityauth.ClientAuthModePublicPKCE
	}
	tokens, err := authCfg.Exchange(ctx, code, flow.Secrets.Verifier)
	if err != nil {
		return tokenstore.Record{}, err
	}
	account, _ := authCfg.DiscoverAccount(ctx, tokens.AccessToken)
	metadata := map[string]string{
		core.CredentialMetadataProjectID:        account.ProjectID,
		core.CredentialMetadataOAuthProfile:     AntigravityOAuthProfileRuntimeSecret,
		core.CredentialMetadataOAuthClientID:    clientID,
		core.CredentialMetadataOAuthRedirectURI: flow.Secrets.RedirectURI,
	}
	if clientID != d.clientID || clientSecret != d.clientSecret {
		metadata[core.CredentialMetadataOAuthProfile] = AntigravityOAuthProfileConsumerManual
		metadata[core.CredentialMetadataOAuthClientMode] = AntigravityOAuthClientConfidential
		metadata[core.CredentialMetadataOAuthClientSecret] = clientSecret
		if clientSecret == "" {
			metadata[core.CredentialMetadataOAuthClientMode] = AntigravityOAuthClientPublic
		}
	} else if clientSecret == "" {
		metadata[core.CredentialMetadataOAuthProfile] = AntigravityOAuthProfilePublicPKCE
	}
	return tokenstore.Record{
		AccessToken:  tokens.AccessToken,
		RefreshToken: tokens.RefreshToken,
		IDToken:      tokens.IDToken,
		TokenType:    tokens.TokenType,
		Expiry:       tokens.ExpiresAt,
		Metadata:     metadata,
	}, nil
}

// CopilotVertical serves GitHub Copilot
type CopilotVertical struct {
	auth     *copilotauth.Client
	provider *Copilot
}

// CopilotOption adjusts the vertical NewCopilotVertical builds.
type CopilotOption func(*copilotOptions)

type copilotOptions struct {
	ghCLI bool
}

// WithCopilotGhCLI lets the GitHub CLI login of the daemon's host, the token
// `gh auth token` prints, serve a Copilot request that carries no
// credential. With it, anyone who can reach the daemon acts as that GitHub
// user, so only an operator who means that turns it on.
func WithCopilotGhCLI(enabled bool) CopilotOption {
	return func(options *copilotOptions) { options.ghCLI = enabled }
}

// NewCopilotVertical returns the Copilot vertical. Unless it is built
// WithCopilotGhCLI(true), it has no token of its own, so it refuses a
// request that carries no credential as it refuses an unusable one.
func NewCopilotVertical(client *http.Client, options ...CopilotOption) (*CopilotVertical, error) {
	var settings copilotOptions
	for _, option := range options {
		option(&settings)
	}
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	auth := copilotauth.New(copilotauth.Config{
		HTTPClient: client,
		UseGhCLI:   settings.ghCLI,
		AllowProxy: true,
	})
	provider, err := NewCopilot(CopilotConfig{
		Auth:                auth,
		IntegrationID:       "vscode-chat",
		EditorVersion:       "vscode/1.95.3",
		EditorPluginVersion: "llm-gateway/0.1",
		UserAgent:           "GithubCopilotChat/llm-gateway",
		Client:              client,
	})
	if err != nil {
		return nil, fmt.Errorf("init copilot: %w", err)
	}
	return &CopilotVertical{
		auth:     auth,
		provider: provider,
	}, nil
}

func (v *CopilotVertical) Info() extension.ProviderInfo {
	return extension.ProviderInfo{
		ID:           "github_copilot",
		Name:         "GitHub Copilot",
		Surfaces:     []core.ModelSurface{core.ModelSurfaceChatCompletions, core.ModelSurfaceResponses},
		HasOAuth:     true,
		HasRefresh:   false,
		Credential:   extension.CredentialOAuth,
		OAuthMethods: []oauthflow.Method{oauthflow.MethodDevice},
	}
}

func (v *CopilotVertical) NativeSurfaces(model string) []core.ModelSurface {
	return v.provider.NativeSurfaces(model)
}

func (v *CopilotVertical) Invoke(ctx context.Context, req core.Request) (core.Response, error) {
	if req.Surface == core.ModelSurfaceResponses {
		if _, known := v.provider.route(req.Model); !known {
			return v.provider.invokeResponses(ctx, req)
		}
	}
	return v.provider.Invoke(ctx, req)
}

func (v *CopilotVertical) Stream(ctx context.Context, req core.Request) (core.StreamIter, error) {
	if req.Surface == core.ModelSurfaceResponses {
		if _, known := v.provider.route(req.Model); !known {
			return v.provider.streamResponses(ctx, req)
		}
	}
	return v.provider.Stream(ctx, req)
}

func (v *CopilotVertical) ListModels(ctx context.Context, cred *core.Credential) ([]core.ModelInfo, error) {
	models, err := v.provider.ListModels(ctx, cred)
	if err != nil {
		return nil, err
	}
	return withWirePreservation(models, v.provider, cred), nil
}

func (v *CopilotVertical) OAuthDriver() oauthflow.Driver {
	return &copilotDriver{auth: v.auth}
}

type copilotDriver struct {
	auth *copilotauth.Client
}

func (d *copilotDriver) Start(ctx context.Context, req oauthflow.StartRequest) (oauthflow.Authorization, error) {
	device, err := d.auth.StartDeviceFlow()
	if err != nil {
		return oauthflow.Authorization{}, err
	}
	return oauthflow.Authorization{
		UserCode:        device.UserCode,
		VerificationURI: device.VerificationURI,
		Interval:        time.Duration(device.Interval) * time.Second,
		ExpiresIn:       time.Duration(device.ExpiresIn) * time.Second,
		Secrets: oauthflow.Secrets{
			DeviceCode: device.DeviceCode,
		},
	}, nil
}

func (d *copilotDriver) Poll(ctx context.Context, flow oauthflow.Flow) (oauthflow.PollResult, error) {
	res := d.auth.PollDeviceFlowTokenOnce(flow.Secrets.DeviceCode)
	var pollStatus oauthflow.PollStatus
	switch res.Status {
	case "authorized":
		pollStatus = oauthflow.PollApproved
	case "pending":
		pollStatus = oauthflow.PollPending
	case "slow_down":
		pollStatus = oauthflow.PollSlowDown
	case "expired":
		pollStatus = oauthflow.PollExpired
	case "denied":
		pollStatus = oauthflow.PollDenied
	default:
		// A poll that got no answer GitHub names is transient: the flow
		// stays pending and may be polled again.
		message := res.Error
		if message == "" {
			message = "the Copilot device poll failed"
		}
		return oauthflow.PollResult{}, errors.New(message)
	}
	var record tokenstore.Record
	if pollStatus == oauthflow.PollApproved {
		// GitHub's OAuth token does not expire; the Copilot sessions it is
		// exchanged for do, request by request. A zero Expiry is how a
		// token store reads no expiry, where any other time would read as
		// an expired token.
		record = tokenstore.Record{
			AccessToken: res.AccessToken,
			TokenType:   "Bearer",
		}
	}
	return oauthflow.PollResult{
		Status: pollStatus,
		Record: record,
	}, nil
}

// EdgeTTSVertical serves Edge TTS
type EdgeTTSVertical struct {
	provider *EdgeTTS
}

func NewEdgeTTSVertical(client *http.Client) (*EdgeTTSVertical, error) {
	timeout := 60 * time.Second
	dialer := func(ctx context.Context, url string, header http.Header, subprotocols []string) (WebSocketConn, *http.Response, error) {
		d := websocket.Dialer{
			Proxy:             http.ProxyFromEnvironment,
			HandshakeTimeout:  timeout,
			EnableCompression: true,
			Subprotocols:      subprotocols,
		}
		conn, resp, err := d.DialContext(ctx, url, header)
		if err != nil {
			return nil, resp, err
		}
		return &edgeTTSWebsocketConn{conn: conn}, resp, nil
	}
	provider, err := NewEdgeTTS(EdgeTTSConfig{
		Dial:         dialer,
		DefaultVoice: "en-US-ChristopherNeural",
		Client:       client,
		Timeout:      timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("init edgetts: %w", err)
	}
	return &EdgeTTSVertical{provider: provider}, nil
}

type edgeTTSWebsocketConn struct {
	conn *websocket.Conn
}

func (c *edgeTTSWebsocketConn) WriteText(ctx context.Context, data []byte) error {
	deadline, _ := ctx.Deadline()
	_ = c.conn.SetWriteDeadline(deadline)
	return c.conn.WriteMessage(websocket.TextMessage, data)
}

func (c *edgeTTSWebsocketConn) Read(ctx context.Context) (int, []byte, error) {
	deadline, _ := ctx.Deadline()
	_ = c.conn.SetReadDeadline(deadline)
	return c.conn.ReadMessage()
}

func (c *edgeTTSWebsocketConn) Close() error {
	return c.conn.Close()
}

func (v *EdgeTTSVertical) Info() extension.ProviderInfo {
	return extension.ProviderInfo{
		ID:         "edge_tts",
		Name:       "Edge TTS",
		Surfaces:   []core.ModelSurface{core.ModelSurfaceAudioSpeech},
		HasOAuth:   false,
		HasRefresh: false,
		Credential: extension.CredentialNone,
	}
}

func (v *EdgeTTSVertical) NativeSurfaces(model string) []core.ModelSurface {
	return v.provider.NativeSurfaces(model)
}

func (v *EdgeTTSVertical) Invoke(ctx context.Context, req core.Request) (core.Response, error) {
	return v.provider.Invoke(ctx, req)
}

func (v *EdgeTTSVertical) Stream(ctx context.Context, req core.Request) (core.StreamIter, error) {
	return v.provider.Stream(ctx, req)
}

func (v *EdgeTTSVertical) ListModels(ctx context.Context, cred *core.Credential) ([]core.ModelInfo, error) {
	return v.provider.ListModels(ctx, cred)
}

// ZenAnonVertical serves OpenCode Zen anonymously
type ZenAnonVertical struct {
	provider *zenAnonCatalogProvider
}

func NewZenAnonVertical(client *http.Client) (*ZenAnonVertical, error) {
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	provider, err := newZenAnonCatalogProvider(ZenConfig{
		ProviderID: "opencode-zen",
		Client:     client,
	})
	if err != nil {
		return nil, fmt.Errorf("init zenanon: %w", err)
	}
	return &ZenAnonVertical{provider: provider}, nil
}

func (v *ZenAnonVertical) Info() extension.ProviderInfo {
	return extension.ProviderInfo{
		ID:         "opencode_zen_anonymous",
		Name:       "OpenCode Zen (Anonymous, Experimental)",
		Surfaces:   []core.ModelSurface{core.ModelSurfaceChatCompletions, core.ModelSurfaceResponses},
		HasOAuth:   false,
		HasRefresh: false,
		Credential: extension.CredentialNone,
	}
}

func (v *ZenAnonVertical) NativeSurfaces(model string) []core.ModelSurface {
	return v.provider.NativeSurfaces(model)
}

func (v *ZenAnonVertical) Invoke(ctx context.Context, req core.Request) (core.Response, error) {
	if req.Credential == nil || req.Credential.Token == "" && req.Credential.APIKey == "" {
		req.Credential = &core.Credential{APIKey: "free"}
	}
	return v.provider.Invoke(ctx, req)
}

func (v *ZenAnonVertical) Stream(ctx context.Context, req core.Request) (core.StreamIter, error) {
	if req.Credential == nil || req.Credential.Token == "" && req.Credential.APIKey == "" {
		req.Credential = &core.Credential{APIKey: "free"}
	}
	return v.provider.Stream(ctx, req)
}

func (v *ZenAnonVertical) ListModels(ctx context.Context, cred *core.Credential) ([]core.ModelInfo, error) {
	if cred == nil || cred.Token == "" && cred.APIKey == "" {
		cred = &core.Credential{APIKey: "free"}
	}
	return v.provider.ListModels(ctx, cred)
}

// AnthropicSetupVertical serves Anthropic setup tokens
type AnthropicSetupVertical struct {
	provider *Anthropic
}

func NewAnthropicSetupVertical(client *http.Client) (*AnthropicSetupVertical, error) {
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	provider, err := NewAnthropic(AnthropicConfig{
		Client: client,
	})
	if err != nil {
		return nil, fmt.Errorf("init anthropicsetup: %w", err)
	}
	return &AnthropicSetupVertical{provider: provider}, nil
}

func (v *AnthropicSetupVertical) Info() extension.ProviderInfo {
	return extension.ProviderInfo{
		ID:         "anthropic_setup_token",
		Name:       "Anthropic (Setup Token)",
		Surfaces:   []core.ModelSurface{core.ModelSurfaceMessages},
		HasOAuth:   false,
		HasRefresh: false,
		Credential: extension.CredentialToken,
	}
}

func (v *AnthropicSetupVertical) NativeSurfaces(model string) []core.ModelSurface {
	return v.provider.NativeSurfaces(model)
}

func (v *AnthropicSetupVertical) Invoke(ctx context.Context, req core.Request) (core.Response, error) {
	req.Credential = anthropicSetupCredential(req.Credential)
	return v.provider.Invoke(ctx, req)
}

func (v *AnthropicSetupVertical) Stream(ctx context.Context, req core.Request) (core.StreamIter, error) {
	req.Credential = anthropicSetupCredential(req.Credential)
	return v.provider.Stream(ctx, req)
}

func (v *AnthropicSetupVertical) ListModels(ctx context.Context, cred *core.Credential) ([]core.ModelInfo, error) {
	return v.provider.ListModels(ctx, anthropicSetupCredential(cred))
}

// Default only this operation's copy: callers can reuse a credential across
// concurrent requests without the setup-token adapter writing to it.
func anthropicSetupCredential(credential *core.Credential) *core.Credential {
	if credential == nil || credential.TokenType != "" {
		return credential
	}
	copy := *credential
	copy.TokenType = core.TokenTypeAnthropicSetupToken
	return &copy
}
