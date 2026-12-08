package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kayiik/llm-provider-auth/tokenstore"
	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-core/extension"
	"github.com/kayiik/llmgw-core/oauthflow"

	"github.com/kayiik/llmgw-extension/internal/buildinfo"
	"github.com/kayiik/llmgw-extension/pkg/providers"
	"github.com/kayiik/llmgw-extension/pkg/server"
)

// fakeVertical records what the server hands it, so a test can check what
// reached a provider through core's public client.
type fakeVertical struct {
	credential  *core.Credential
	redirectURI string
	polledCode  string
	terminal    bool
	// timeouts are the timeouts the operations' contexts carried.
	timeouts []time.Duration
}

func (f *fakeVertical) Info() extension.ProviderInfo {
	return extension.ProviderInfo{
		ID: "fake", Name: "Fake", Surfaces: []core.ModelSurface{core.ModelSurfaceChatCompletions},
		HasOAuth: true, HasRefresh: true, Credential: extension.CredentialOAuth,
		OAuthMethods: []oauthflow.Method{oauthflow.MethodDevice, oauthflow.MethodManual},
	}
}

func (f *fakeVertical) NativeSurfaces(string) []core.ModelSurface {
	return []core.ModelSurface{core.ModelSurfaceChatCompletions}
}

func (f *fakeVertical) Invoke(ctx context.Context, request core.Request) (core.Response, error) {
	f.credential = request.Credential
	f.timeouts = append(f.timeouts, extension.TimeoutFrom(ctx))
	if request.Model == "missing" {
		return core.Response{}, &core.ProviderError{Message: "model missing is not served",
			Classification: core.ProviderErrorClassification{StatusCode: 404}}
	}
	return core.Response{
		Body: append([]byte(`{"model":"`+request.Model+`","body":`), append(request.Body, '}')...), ContentType: core.ContentTypeJSON,
		Losses: []core.Loss{{Path: "logprobs", Detail: "dropped"}},
	}, nil
}

// fakeStreamLosses are the losses of the fake vertical's streams, as a
// provider that translated the request knows them before the first frame.
var fakeStreamLosses = []core.Loss{
	{Path: "stream_options", Class: "dropped", Severity: "advisory", Detail: "fixture: not carried"},
	{Path: "n", Class: "unsupported", Severity: "material", Detail: "fixture: one choice only"},
}

func (f *fakeVertical) Stream(ctx context.Context, _ core.Request) (core.StreamIter, error) {
	f.timeouts = append(f.timeouts, extension.TimeoutFrom(ctx))
	return &frames{frames: []string{"data: one\n\n", "data: [DONE]\n\n"}, losses: fakeStreamLosses}, nil
}

func (f *fakeVertical) ListModels(_ context.Context, credential *core.Credential) ([]core.ModelInfo, error) {
	if credential == nil || credential.Token != "access" {
		return nil, &core.ProviderError{Message: "sign in first", Classification: core.ProviderErrorClassification{StatusCode: 401}}
	}
	return []core.ModelInfo{{ID: "model-a", Object: "model"}}, nil
}

func (f *fakeVertical) Refresh(_ context.Context, record tokenstore.Record) (tokenstore.Record, error) {
	if f.terminal {
		return tokenstore.Record{}, terminalError{}
	}
	record.AccessToken = "access-2"
	return record, nil
}

func (f *fakeVertical) OAuthDriver() oauthflow.Driver { return fakeDriver{vertical: f} }

type terminalError struct{}

func (terminalError) Error() string  { return "invalid_grant" }
func (terminalError) Terminal() bool { return true }

type fakeDriver struct{ vertical *fakeVertical }

func (d fakeDriver) Start(_ context.Context, request oauthflow.StartRequest) (oauthflow.Authorization, error) {
	d.vertical.redirectURI = request.RedirectURI
	return oauthflow.Authorization{UserCode: "CODE-1", Interval: 5 * time.Second, Secrets: oauthflow.Secrets{DeviceCode: "device-1"}}, nil
}

func (d fakeDriver) Poll(_ context.Context, flow oauthflow.Flow) (oauthflow.PollResult, error) {
	d.vertical.polledCode = flow.Secrets.DeviceCode
	return oauthflow.PollResult{Status: oauthflow.PollApproved, Record: tokenstore.Record{AccessToken: "access"}}, nil
}

func (d fakeDriver) Exchange(_ context.Context, _ oauthflow.Flow, code string) (tokenstore.Record, error) {
	return tokenstore.Record{AccessToken: "from-" + code}, nil
}

type frames struct {
	frames []string
	losses []core.Loss
}

func (f *frames) Next() ([]byte, error) {
	if len(f.frames) == 0 {
		return nil, io.EOF
	}
	frame := f.frames[0]
	f.frames = f.frames[1:]
	return []byte(frame), nil
}

func (f *frames) Close() error { return nil }

func (f *frames) Losses() []core.Loss { return f.losses }

func TestServerSpeaksCoresExtensionProtocol(t *testing.T) {
	vertical := &fakeVertical{}
	daemon := server.NewServer("secret")
	daemon.Register(vertical)
	httpServer := httptest.NewServer(daemon.Handler())
	defer httpServer.Close()
	client, err := extension.NewClient(extension.Config{BaseURL: httpServer.URL, Secret: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	info, err := client.Info(ctx)
	if err != nil || info.Version != buildinfo.Version || len(info.Providers) != 1 || info.Providers[0].CredentialKind() != extension.CredentialOAuth ||
		len(info.Providers[0].OAuthMethods) != 2 {
		t.Fatalf("info = %+v, %v", info, err)
	}

	credential := &core.Credential{Token: "access", AccountID: "account-1", TokenType: "Bearer", Metadata: map[string]string{"project": "p"}}
	models, err := client.ListModels(ctx, "fake", credential)
	if err != nil || len(models) != 1 || models[0].ID != "model-a" {
		t.Fatalf("models = %+v, %v", models, err)
	}
	if _, err := client.ListModels(ctx, "fake", nil); core.ClassifyError(err).StatusCode != 401 {
		t.Fatalf("models without a credential = %v", err)
	}

	response, err := client.Invoke(ctx, "fake", core.Request{
		Surface: core.ModelSurfaceChatCompletions, Model: "m", Body: []byte(`{"x":1}`), ContentType: core.ContentTypeJSON, Credential: credential,
	})
	if err != nil || string(response.Body) != `{"model":"m","body":{"x":1}}` || len(response.Losses) != 1 {
		t.Fatalf("invoke = %s %+v, %v", response.Body, response.Losses, err)
	}
	if vertical.credential == nil || vertical.credential.Token != "access" || vertical.credential.AccountID != "account-1" ||
		vertical.credential.Metadata["project"] != "p" {
		t.Fatalf("credential that reached the provider = %v", vertical.credential)
	}
	_, err = client.Invoke(ctx, "fake", core.Request{Surface: core.ModelSurfaceChatCompletions, Model: "missing"})
	if !strings.Contains(err.Error(), "model missing is not served") || core.ClassifyError(err).StatusCode != 404 {
		t.Fatalf("invoke error = %v", err)
	}

	stream, err := client.Stream(ctx, "fake", core.Request{Surface: core.ModelSurfaceChatCompletions, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for {
		frame, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(frame))
	}
	_ = stream.Close()
	if strings.Join(got, "") != "data: one\n\ndata: [DONE]\n\n" {
		t.Fatalf("frames = %q", got)
	}
	// A stream's losses travel in its answer's headers, where the client
	// reads them as the stream opens.
	if losses := core.StreamLosses(stream); !slices.Equal(losses, fakeStreamLosses) {
		t.Fatalf("stream losses = %+v, want %+v", losses, fakeStreamLosses)
	}

	refreshed, err := client.Refresh(ctx, "fake", tokenstore.Record{AccessToken: "access", RefreshToken: "r"})
	if err != nil || refreshed.AccessToken != "access-2" || refreshed.RefreshToken != "r" {
		t.Fatalf("refresh = %v, %v", refreshed, err)
	}
	vertical.terminal = true
	if _, err := client.Refresh(ctx, "fake", tokenstore.Record{}); !tokenstore.IsTerminal(err) {
		t.Fatalf("terminal refresh = %v", err)
	}

	driver := client.OAuthDriver("fake")
	authorization, err := driver.Start(ctx, oauthflow.StartRequest{Method: oauthflow.MethodManual, RedirectURI: "https://product.example/callback"})
	if err != nil || authorization.UserCode != "CODE-1" || authorization.Interval != 5*time.Second {
		t.Fatalf("start = %+v, %v", authorization, err)
	}
	if vertical.redirectURI != "https://product.example/callback" {
		t.Fatalf("redirect URI that reached the driver = %q", vertical.redirectURI)
	}
	result, err := driver.Poll(ctx, oauthflow.Flow{Secrets: authorization.Secrets})
	if err != nil || result.Status != oauthflow.PollApproved || vertical.polledCode != "device-1" {
		t.Fatalf("poll = %+v, %v (device code %q)", result, err, vertical.polledCode)
	}
	record, err := driver.Exchange(ctx, oauthflow.Flow{}, "code-1")
	if err != nil || record.AccessToken != "from-code-1" {
		t.Fatalf("exchange = %v, %v", record, err)
	}
}

// The timeout a product gives an invoke or stream reaches the provider on
// the operation's context, where the provider applies it to its upstream.
func TestOperationsReachTheProviderWithTheProductsTimeout(t *testing.T) {
	vertical := &fakeVertical{}
	daemon := server.NewServer("secret")
	daemon.Register(vertical)
	httpServer := httptest.NewServer(daemon.Handler())
	defer httpServer.Close()
	client, err := extension.NewClient(extension.Config{BaseURL: httpServer.URL, Secret: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	request := core.Request{Surface: core.ModelSurfaceChatCompletions, Model: "m", Body: []byte(`{}`)}
	withTimeout := extension.WithTimeout(context.Background(), 42500*time.Millisecond)
	if _, err := client.Invoke(withTimeout, "fake", request); err != nil {
		t.Fatal(err)
	}
	stream, err := client.Stream(withTimeout, "fake", request)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := stream.Next(); err == nil; _, err = stream.Next() {
	}
	_ = stream.Close()
	if _, err := client.Invoke(context.Background(), "fake", request); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{42500 * time.Millisecond, 42500 * time.Millisecond, 0}; !slices.Equal(vertical.timeouts, want) {
		t.Fatalf("timeouts that reached the provider = %v, want %v", vertical.timeouts, want)
	}
}

// A request without the daemon's secret is refused before any route runs,
// with 401 and a JSON body, however close its header comes to the secret.
// The secret itself is accepted.
func TestServerRefusesAWrongSecret(t *testing.T) {
	daemon := server.NewServer("secret")
	daemon.Register(&fakeVertical{})
	httpServer := httptest.NewServer(daemon.Handler())
	defer httpServer.Close()
	client, err := extension.NewClient(extension.Config{BaseURL: httpServer.URL, Secret: "wrong"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Info(context.Background()); core.ClassifyError(err).StatusCode != 401 {
		t.Fatalf("wrong secret = %v", err)
	}

	info := func(authorization string) (*http.Response, string) {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, httpServer.URL+extension.PathPrefix+"info", nil)
		if err != nil {
			t.Fatal(err)
		}
		if authorization != "" {
			request.Header.Set("Authorization", authorization)
		}
		response, err := httpServer.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response, string(body)
	}
	for _, authorization := range []string{"", "Bearer wrong", "Bearer secre", "Bearer secrets", "Bearer", "secret", "Basic c2VjcmV0"} {
		response, body := info(authorization)
		if response.StatusCode != http.StatusUnauthorized || response.Header.Get("Content-Type") != core.ContentTypeJSON ||
			strings.TrimSpace(body) != `{"error":"unauthorized"}` || response.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%q: %d, Content-Type %q, WWW-Authenticate %q, %q; want 401 with {\"error\":\"unauthorized\"} in JSON",
				authorization, response.StatusCode, response.Header.Get("Content-Type"), response.Header.Get("WWW-Authenticate"), body)
		}
	}
	if response, body := info("Bearer secret"); response.StatusCode != http.StatusOK {
		t.Fatalf("the secret: %d %q", response.StatusCode, body)
	}
}

// Every refusal the daemon answers before a provider runs is a JSON body,
// labelled as JSON: an unknown provider or route, and a wrong method.
func TestServerRefusesInJSON(t *testing.T) {
	daemon := server.NewServer("")
	daemon.Register(&fakeVertical{})
	httpServer := httptest.NewServer(daemon.Handler())
	defer httpServer.Close()
	for _, refusal := range []struct {
		method, path string
		status       int
		body         string
	}{
		{http.MethodGet, "missing/models", http.StatusNotFound, `{"error":"provider not found"}`},
		{http.MethodPost, "info", http.StatusMethodNotAllowed, `{"error":"method not allowed"}`},
		{http.MethodGet, "fake/unknown", http.StatusNotFound, `{"error":"action not found"}`},
	} {
		request, err := http.NewRequest(refusal.method, httpServer.URL+extension.PathPrefix+refusal.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := httpServer.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != refusal.status || response.Header.Get("Content-Type") != core.ContentTypeJSON ||
			strings.TrimSpace(string(body)) != refusal.body {
			t.Errorf("%s %s: %d, Content-Type %q, %q; want %d with %s in JSON",
				refusal.method, refusal.path, response.StatusCode, response.Header.Get("Content-Type"), body, refusal.status, refusal.body)
		}
	}
}

// failingVertical fails every operation with err, or, when panics is set,
// panics with it as a provider with a bug would.
type failingVertical struct {
	err    error
	panics bool
}

func (f failingVertical) Info() extension.ProviderInfo {
	return extension.ProviderInfo{
		ID: "failing", Name: "Failing", Surfaces: []core.ModelSurface{core.ModelSurfaceChatCompletions},
		Credential: extension.CredentialNone,
	}
}

func (f failingVertical) NativeSurfaces(string) []core.ModelSurface {
	return []core.ModelSurface{core.ModelSurfaceChatCompletions}
}

func (f failingVertical) Invoke(context.Context, core.Request) (core.Response, error) {
	return core.Response{}, f.fail()
}

func (f failingVertical) Stream(context.Context, core.Request) (core.StreamIter, error) {
	return nil, f.fail()
}

func (f failingVertical) ListModels(context.Context, *core.Credential) ([]core.ModelInfo, error) {
	return nil, f.fail()
}

func (f failingVertical) fail() error {
	if f.panics {
		panic(f.err)
	}
	return f.err
}

// namedVertical is a failingVertical under its own id.
type namedVertical struct {
	failingVertical
	id string
}

func (v namedVertical) Info() extension.ProviderInfo {
	info := v.failingVertical.Info()
	info.ID, info.Name = v.id, v.id
	return info
}

// info lists the providers in the order of their ids, the same on every
// call, whatever order they were registered in.
func TestServerListsProvidersByID(t *testing.T) {
	registered := []string{"delta", "alpha", "foxtrot", "charlie", "echo", "bravo"}
	daemon := server.NewServer("")
	for _, id := range registered {
		daemon.Register(namedVertical{id: id})
	}
	httpServer := httptest.NewServer(daemon.Handler())
	defer httpServer.Close()
	client, err := extension.NewClient(extension.Config{BaseURL: httpServer.URL})
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Sorted(slices.Values(registered))
	for range 10 {
		info, err := client.Info(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var listed []string
		for _, provider := range info.Providers {
			listed = append(listed, provider.ID)
		}
		if !slices.Equal(listed, want) {
			t.Fatalf("providers = %v, want %v", listed, want)
		}
	}
}

// Every operation answers its failure with the status a gateway acts on: a
// refusal with a 4xx it takes as final, an upstream's error with the
// upstream's status and Retry-After, and the daemon's own failure with 500.
// The body is the protocol's ErrorResponse, from which core's client reads
// the reason as it always has.
func TestServerAnswersEachFailureWithItsStatus(t *testing.T) {
	refused := core.ProviderErrorClassification{FailoverEligible: true}
	failure := func(message string, class core.ProviderErrorClass, classification core.ProviderErrorClassification) failingVertical {
		return failingVertical{err: &core.ProviderError{Message: message, Class: class, Classification: classification}}
	}
	for name, test := range map[string]struct {
		vertical   failingVertical
		status     int
		retryAfter string
	}{
		"invalid body":       {failure("the request body is not a JSON object", core.ProviderErrorInvalidRequest, core.ProviderErrorClassification{}), 400, ""},
		"unsupported field":  {failure("Chat field n is not supported", core.ProviderErrorUnsupported, refused), 400, ""},
		"unserved surface":   {failingVertical{err: &core.SurfaceError{Surface: core.ModelSurfaceImages, Model: "model-a"}}, 400, ""},
		"missing credential": {failure("a credential with an access token is needed", core.ProviderErrorAuth, refused), 401, ""},
		"forbidden account":  {failure("the account may not use the provider", core.ProviderErrorForbidden, refused), 403, ""},
		"upstream refusal":   {failure("the upstream returned HTTP 400", core.ProviderErrorUpstream, core.ProviderErrorClassification{StatusCode: 400}), 400, ""},
		"upstream rate limit": {failure("the upstream returned HTTP 429", core.ProviderErrorRateLimited, core.ProviderErrorClassification{
			StatusCode: 429, Retryable: true, FailoverEligible: true, RetryAfter: 7 * time.Second,
		}), 429, "7"},
		"upstream unavailable": {failure("the upstream returned HTTP 503", core.ProviderErrorUpstream, core.ProviderErrorClassification{
			StatusCode: 503, Retryable: true, FailoverEligible: true, CircuitFailure: true, RetryAfter: 2500 * time.Millisecond,
		}), 503, "3"},
		"unusable answer": {failure("the upstream's answer is not JSON", core.ProviderErrorUpstream, core.ProviderErrorClassification{
			FailoverEligible: true, CircuitFailure: true,
		}), 502, ""},
		"unreachable upstream": {failure("the upstream could not be reached", core.ProviderErrorTransport, core.ProviderErrorClassification{
			Retryable: true, FailoverEligible: true, CircuitFailure: true,
		}), 502, ""},
		"success status":   {failure("the upstream's stream is invalid", core.ProviderErrorUpstream, core.ProviderErrorClassification{StatusCode: 200}), 502, ""},
		"configuration":    {failingVertical{err: core.NewConfigurationError("the upstream request could not be created", nil)}, 500, ""},
		"unexpected error": {failingVertical{err: errors.New("something unexpected")}, 500, ""},
		"panic":            {failingVertical{err: errors.New("fixture bug"), panics: true}, 500, ""},
	} {
		t.Run(name, func(t *testing.T) {
			daemon := server.NewServer("secret")
			daemon.Register(test.vertical)
			httpServer := httptest.NewServer(daemon.Handler())
			defer httpServer.Close()
			message := test.vertical.err.Error()
			if test.vertical.panics {
				// A panic's value is never repeated to the caller.
				message = "internal error"
			}

			for _, route := range []struct{ method, action string }{
				{http.MethodGet, "models"}, {http.MethodPost, "invoke"}, {http.MethodPost, "stream"},
			} {
				request, err := http.NewRequest(route.method, httpServer.URL+extension.PathPrefix+"failing/"+route.action, strings.NewReader(`{}`))
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Authorization", "Bearer secret")
				request.Header.Set("Content-Type", core.ContentTypeJSON)
				request.Header.Set(extension.HeaderSurface, string(core.ModelSurfaceChatCompletions))
				request.Header.Set(extension.HeaderModel, "model-a")
				response, err := httpServer.Client().Do(request)
				if err != nil {
					t.Fatalf("%s: %v", route.action, err)
				}
				var answer extension.ErrorResponse
				decodeErr := json.NewDecoder(response.Body).Decode(&answer)
				_ = response.Body.Close()
				if response.StatusCode != test.status || response.Header.Get("Retry-After") != test.retryAfter ||
					response.Header.Get("Content-Type") != core.ContentTypeJSON || decodeErr != nil ||
					answer.Error.Code != test.status || answer.Error.Message != message {
					t.Errorf("%s: %d with Retry-After %q, Content-Type %q, %+v (%v); want %d with Retry-After %q and %q",
						route.action, response.StatusCode, response.Header.Get("Retry-After"), response.Header.Get("Content-Type"),
						answer, decodeErr, test.status, test.retryAfter, message)
				}
			}

			client, err := extension.NewClient(extension.Config{BaseURL: httpServer.URL, Secret: "secret"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Invoke(context.Background(), "failing", core.Request{Surface: core.ModelSurfaceChatCompletions, Model: "model-a"})
			classification := core.ClassifyError(err)
			var answer *core.ProviderOperationError
			if classification.StatusCode != test.status || classification.Retryable != (test.status == 429 || test.status >= 500) ||
				!errors.As(err, &answer) || answer.Failure.RetryAfter != test.retryAfter || !strings.Contains(err.Error(), message) {
				t.Errorf("core's client: %v, classified %+v", err, classification)
			}
		})
	}
}

// brokenStreamVertical serves a stream whose first frame comes and whose
// next fails as its failingVertical fails: with its error, or with a panic.
type brokenStreamVertical struct{ failingVertical }

func (v brokenStreamVertical) Stream(context.Context, core.Request) (core.StreamIter, error) {
	return &brokenFrames{fail: v.fail}, nil
}

type brokenFrames struct {
	sent bool
	fail func() error
}

func (f *brokenFrames) Next() ([]byte, error) {
	if f.sent {
		return nil, f.fail()
	}
	f.sent = true
	return []byte("data: one\n\n"), nil
}

func (f *brokenFrames) Close() error { return nil }

// A stream that has begun cannot take back its status, so one whose provider
// fails or panics is cut off: the gateway reads the frames that came and
// then the stream breaking off, never an end that passes for a complete
// answer.
func TestServerCutsOffAStreamThatBreaks(t *testing.T) {
	for name, vertical := range map[string]brokenStreamVertical{
		"error": {failingVertical{err: errors.New("fixture: the upstream stream broke off")}},
		"panic": {failingVertical{err: errors.New("fixture bug"), panics: true}},
	} {
		t.Run(name, func(t *testing.T) {
			daemon := server.NewServer("")
			daemon.Register(vertical)
			httpServer := httptest.NewServer(daemon.Handler())
			defer httpServer.Close()
			client, err := extension.NewClient(extension.Config{BaseURL: httpServer.URL})
			if err != nil {
				t.Fatal(err)
			}
			stream, err := client.Stream(context.Background(), "failing", core.Request{Surface: core.ModelSurfaceChatCompletions, Model: "model-a"})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			if frame, err := stream.Next(); err != nil || string(frame) != "data: one\n\n" {
				t.Fatalf("first frame = %q, %v", frame, err)
			}
			if frame, err := stream.Next(); err == nil || errors.Is(err, io.EOF) {
				t.Fatalf("after the failure: %q, %v; want the stream broken off", frame, err)
			}

			// On the wire, the answer ends without the last chunk of its
			// chunked body, which any HTTP client reads as an unexpected EOF.
			request, err := http.NewRequest(http.MethodPost, httpServer.URL+extension.PathPrefix+"failing/stream", strings.NewReader(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set(extension.HeaderSurface, string(core.ModelSurfaceChatCompletions))
			request.Header.Set(extension.HeaderModel, "model-a")
			response, err := httpServer.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if response.StatusCode != http.StatusOK || string(body) != "data: one\n\n" || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("answer = %d %q, %v; want the first frame, then an unexpected EOF", response.StatusCode, body, err)
			}
		})
	}
}

// A handler that aborts with http.ErrAbortHandler before its answer began
// gets no answer made up for it: the connection drops, as net/http drops it.
func TestServerAnswersNoHandlerThatAborts(t *testing.T) {
	daemon := server.NewServer("")
	daemon.Register(failingVertical{err: http.ErrAbortHandler, panics: true})
	httpServer := httptest.NewServer(daemon.Handler())
	defer httpServer.Close()
	request, err := http.NewRequest(http.MethodPost, httpServer.URL+extension.PathPrefix+"failing/invoke", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if response, err := httpServer.Client().Do(request); err == nil {
		_ = response.Body.Close()
		t.Fatalf("an aborted handler was answered with %d", response.StatusCode)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// fixtureGhToken is the token fakeGh prints as the host's GitHub CLI login.
const fixtureGhToken = "fixture-gh-token"

// fakeGh leaves nothing on PATH but a gh that prints fixtureGhToken, so a
// test sees what the daemon does with a signed-in GitHub CLI on its host
// without ever running the real one. It reports whether the fake ran.
func fakeGh(t *testing.T) (ran func() bool) {
	t.Helper()
	dir := t.TempDir()
	mark := filepath.Join(dir, "ran")
	name, script := "gh", "#!/bin/sh\n: > '"+mark+"'\necho "+fixtureGhToken+"\n"
	if runtime.GOOS == "windows" {
		name, script = "gh.bat", "@echo off\r\ntype nul > \""+mark+"\"\r\necho "+fixtureGhToken+"\r\n"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return func() bool {
		_, err := os.Stat(mark)
		return err == nil
	}
}

// The verticals' own refusals reach a gateway as client errors, which it
// neither repeats nor counts against the provider. Each is refused before
// anything is sent: the verticals' HTTP client fails and counts any request.
// The host's GitHub CLI is signed in, and still a Copilot request without a
// credential is refused: the daemon lends no caller the host's login.
func TestServerAntigravityDefaultSignIn(t *testing.T) {
	var sent atomic.Int32
	offline := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		sent.Add(1)
		return nil, errors.New("fixture: no upstream")
	})}
	vertical, err := providers.NewAntigravityVertical("", "", offline)
	if err != nil {
		t.Fatal(err)
	}
	daemon := server.NewServer("")
	daemon.Register(vertical)
	host := httptest.NewServer(daemon.Handler())
	defer host.Close()
	client, err := extension.NewClient(extension.Config{BaseURL: host.URL})
	if err != nil {
		t.Fatal(err)
	}
	for name, redirect := range map[string]string{
		"headless manual callback": "",
		"browser caller callback":  "http://localhost:51121/oauth-callback",
	} {
		t.Run(name, func(t *testing.T) {
			auth, err := client.OAuthDriver("google_antigravity").Start(context.Background(), oauthflow.StartRequest{
				Method: oauthflow.MethodManual, RedirectURI: redirect,
			})
			if err != nil {
				t.Fatalf("default Antigravity login cannot start: %v", err)
			}
			u, err := url.Parse(auth.AuthorizationURL)
			if err != nil {
				t.Fatal(err)
			}
			q := u.Query()
			if u.Host != "accounts.google.com" || q.Get("client_id") != "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com" ||
				q.Get("redirect_uri") != "http://localhost:51121/oauth-callback" || q.Get("response_type") != "code" ||
				q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" ||
				q.Get("state") == "" || auth.Secrets.State != q.Get("state") || auth.Secrets.Verifier == "" ||
				q.Get("access_type") != "offline" || q.Get("prompt") != "consent" {
				t.Fatal("default authorization does not match the distributed native application profile")
			}
			if auth.Secrets.DeviceCode != "" || auth.UserCode != "" {
				t.Fatal("manual callback login must not pretend to be device authorization")
			}
		})
	}
	if sent.Load() != 0 {
		t.Fatal("authorization initiation made an upstream request")
	}
}

func TestServerAnswersTheVerticalsRefusalsWithClientErrors(t *testing.T) {
	ghRan := fakeGh(t)
	var sent atomic.Int32
	offline := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		sent.Add(1)
		return nil, errors.New("fixture: no upstream")
	})}
	daemon := server.NewServer("")
	codex, err := providers.NewCodexVertical("", "", offline)
	if err != nil {
		t.Fatal(err)
	}
	antigravity, err := providers.NewAntigravityVertical("fixture-client", "fixture-secret", offline)
	if err != nil {
		t.Fatal(err)
	}
	copilot, err := providers.NewCopilotVertical(offline)
	if err != nil {
		t.Fatal(err)
	}
	anthropic, err := providers.NewAnthropicSetupVertical(offline)
	if err != nil {
		t.Fatal(err)
	}
	edge, err := providers.NewEdgeTTSVertical(offline)
	if err != nil {
		t.Fatal(err)
	}
	for _, vertical := range []server.Vertical{codex, antigravity, copilot, anthropic, edge} {
		daemon.Register(vertical)
	}
	httpServer := httptest.NewServer(daemon.Handler())
	defer httpServer.Close()
	client, err := extension.NewClient(extension.Config{BaseURL: httpServer.URL})
	if err != nil {
		t.Fatal(err)
	}

	request := func(surface core.ModelSurface, body string, credential *core.Credential) core.Request {
		return core.Request{Surface: surface, Model: "fixture-model", Body: []byte(body), ContentType: core.ContentTypeJSON, Credential: credential}
	}
	hello := `{"messages":[{"role":"user","content":"hi"}]}`
	oauth := &core.Credential{Token: "fixture-access", TokenType: "Bearer"}
	apiKey := &core.Credential{APIKey: "fixture-key"}
	notJSON := request(core.ModelSurfaceChatCompletions, "hi", oauth)
	notJSON.ContentType = "text/plain"
	for name, test := range map[string]struct {
		provider string
		stream   bool
		request  core.Request
		status   int
	}{
		"Codex without a credential":         {"openai_codex", false, request(core.ModelSurfaceChatCompletions, hello, nil), 401},
		"Codex with an API key":              {"openai_codex", true, request(core.ModelSurfaceChatCompletions, hello, apiKey), 401},
		"Codex with a body that is not JSON": {"openai_codex", false, notJSON, 400},
		"Codex with a Chat field it refuses": {"openai_codex", false, request(core.ModelSurfaceChatCompletions, `{"messages":[],"n":2}`, oauth), 400},
		"Codex for a surface it lacks":       {"openai_codex", false, request(core.ModelSurfaceAudioSpeech, `{"input":"hi"}`, oauth), 400},
		"Antigravity without a credential":   {"google_antigravity", false, request(core.ModelSurfaceChatCompletions, hello, nil), 401},
		"Antigravity asked to stream":        {"google_antigravity", true, request(core.ModelSurfaceChatCompletions, hello, oauth), 400},
		"Copilot without a credential":       {"github_copilot", false, request(core.ModelSurfaceChatCompletions, hello, nil), 401},
		"Copilot with an API key":            {"github_copilot", false, request(core.ModelSurfaceChatCompletions, hello, apiKey), 401},
		"Anthropic with a malformed setup token": {"anthropic_setup_token", false, request(core.ModelSurfaceMessages, `{"messages":[]}`,
			&core.Credential{Token: "sk-ant-oat01-short", TokenType: core.TokenTypeAnthropicSetupToken}), 401},
		"Edge TTS with a token unsafe in a URL": {"edge_tts", false, request(core.ModelSurfaceAudioSpeech, `{"input":"hi"}`, &core.Credential{APIKey: "unsafe token"}), 401},
		"Edge TTS without input":                {"edge_tts", false, request(core.ModelSurfaceAudioSpeech, `{"voice":"alloy"}`, nil), 400},
		"an unknown provider":                   {"fixture_missing", false, request(core.ModelSurfaceChatCompletions, hello, oauth), 404},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			if test.stream {
				_, err = client.Stream(context.Background(), test.provider, test.request)
			} else {
				_, err = client.Invoke(context.Background(), test.provider, test.request)
			}
			if classification := core.ClassifyError(err); classification.StatusCode != test.status || classification.Retryable {
				t.Fatalf("%v: classified %+v, want a final %d", err, classification, test.status)
			}
		})
	}
	if count := sent.Load(); count != 0 {
		t.Fatalf("%d requests reached an upstream", count)
	}
	if ghRan() {
		t.Fatal("the daemon ran gh for a request")
	}
}

// An operator who turns the gh CLI on lends the host's GitHub login to a
// Copilot request without a credential: the daemon exchanges that login's
// token for a Copilot session.
func TestServerServesCopilotWithTheHostsGitHubLoginWhenAsked(t *testing.T) {
	ghRan := fakeGh(t)
	var exchanged atomic.Value
	recorder := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		exchanged.Store(request.Header.Get("Authorization"))
		return nil, errors.New("fixture: no upstream")
	})}
	copilot, err := providers.NewCopilotVertical(recorder, providers.WithCopilotGhCLI(true))
	if err != nil {
		t.Fatal(err)
	}
	daemon := server.NewServer("")
	daemon.Register(copilot)
	httpServer := httptest.NewServer(daemon.Handler())
	defer httpServer.Close()
	client, err := extension.NewClient(extension.Config{BaseURL: httpServer.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Invoke(context.Background(), "github_copilot", core.Request{
		Surface: core.ModelSurfaceChatCompletions, Model: "fixture-model",
		Body: []byte(`{"messages":[{"role":"user","content":"hi"}]}`), ContentType: core.ContentTypeJSON,
	})
	if authorization, _ := exchanged.Load().(string); !ghRan() || authorization != "token "+fixtureGhToken {
		t.Fatalf("gh ran: %t, session exchange authorized with %q (invoke: %v); want the gh CLI's token", ghRan(), authorization, err)
	}
}

// Inbound bodies are capped before a provider runs: an invoke or stream
// body past 64 MiB, and a refresh or OAuth body past 1 MiB, are refused
// with 413 and a JSON body. A refresh body just under its cap still reaches
// the provider.
func TestServerRefusesOversizedBodies(t *testing.T) {
	daemon := server.NewServer("")
	daemon.Register(&fakeVertical{})
	httpServer := httptest.NewServer(daemon.Handler())
	defer httpServer.Close()
	post := func(t *testing.T, path string, body []byte) (int, string) {
		t.Helper()
		request, err := http.NewRequest(http.MethodPost, httpServer.URL+extension.PathPrefix+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", core.ContentTypeJSON)
		request.Header.Set(extension.HeaderSurface, string(core.ModelSurfaceChatCompletions))
		request.Header.Set(extension.HeaderModel, "m")
		response, err := httpServer.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		answer, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, strings.TrimSpace(string(answer))
	}
	for _, path := range []string{"fake/invoke", "fake/stream"} {
		if status, body := post(t, path, make([]byte, (64<<20)+1)); status != http.StatusRequestEntityTooLarge ||
			body != `{"error":"request body too large"}` {
			t.Errorf("%s with a 64 MiB+1 body: %d %q; want 413 with {\"error\":\"request body too large\"}", path, status, body)
		}
	}
	for _, path := range []string{"fake/refresh", "fake/oauth/start", "fake/oauth/poll", "fake/oauth/exchange"} {
		// Valid JSON past the cap: the decoder must read the whole value,
		// so the cap — not a syntax error — is what refuses it. (A body
		// that is malformed first is refused with 400 instead, as before.)
		oversized := append([]byte(`{"padding":"`), bytes.Repeat([]byte("x"), (1<<20)+1)...)
		oversized = append(oversized, []byte(`"}`)...)
		if status, body := post(t, path, oversized); status != http.StatusRequestEntityTooLarge ||
			body != `{"error":"request body too large"}` {
			t.Errorf("%s with a 1 MiB+1 body: %d %q; want 413 with {\"error\":\"request body too large\"}", path, status, body)
		}
	}
	// A refresh body just under the cap still reaches the provider: the
	// record comes back renewed.
	refresh := []byte(`{"record":{"access_token":"access"}}`)
	refresh = append(refresh, bytes.Repeat([]byte(" "), (1<<20)-1-len(refresh))...)
	if status, body := post(t, "fake/refresh", refresh); status != http.StatusOK || !strings.Contains(body, `"access-2"`) {
		t.Errorf("refresh just under 1 MiB: %d %q; want 200 with the renewed record", status, body)
	}
}
