package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-core/extension"
	"github.com/kayiik/llmgw-extension/pkg/providers"
	"github.com/kayiik/llmgw-extension/pkg/server"
)

func TestAntigravityAllowanceHandler(t *testing.T) {
	reset := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		credential string
		failure    bool
		wantRows   int
	}{
		{name: "observed zero", status: 200, credential: "complete", wantRows: 1,
			body: fmt.Sprintf(`{"models":{"fixture-model":{"quotaInfo":{"remainingFraction":0,"resetTime":%q}}," ":{"quotaInfo":{"remainingFraction":1}}},"private":"upstream-private"}`, reset.Format(time.RFC3339))},
		{name: "fraction only", status: 200, credential: "complete", wantRows: 1,
			body: `{"models":{"fixture-model":{"quotaInfo":{"remainingFraction":0.25,"resetTime":"bad"}}}}`},
		{name: "reset only", status: 200, credential: "complete", wantRows: 1,
			body: fmt.Sprintf(`{"models":{"fixture-model":{"quotaInfo":{"remainingFraction":"bad","resetTime":%q}}}}`, reset.Format(time.RFC3339))},
		{name: "absent", status: 200, credential: "complete", body: `{"models":{"fixture-model":{}}}`},
		{name: "malformed", status: 200, credential: "complete", body: `{"models":`},
		{name: "invalid fraction", status: 200, credential: "complete", body: `{"models":{"fixture-model":{"quotaInfo":{"remainingFraction":1.5}}}}`},
		{name: "stale reset", status: 200, credential: "complete", body: `{"models":{"fixture-model":{"quotaInfo":{"remainingFraction":0,"resetTime":"2000-01-01T00:00:00Z"}}}}`},
		{name: "forbidden", status: 403, credential: "complete", body: `{"error":"upstream-private"}`},
		{name: "failed fetch", credential: "complete", failure: true},
		{name: "no credential"},
		{name: "no project", credential: "no-project"},
		{name: "no token", credential: "no-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			var controlCalls atomic.Int32
			control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				controlCalls.Add(1)
				if r.Header.Get("Authorization") != "Bearer fixture-access" || r.Header.Get(extension.HeaderCredentialMetadata) != "" {
					t.Error("control-plane credential did not stay scoped to its intended bearer")
				}
				body, _ := io.ReadAll(r.Body)
				if r.URL.Path == "/v1internal:fetchAvailableModels" {
					if r.Method != http.MethodPost || string(body) != `{"project":"fixture-project"}` {
						t.Errorf("unexpected catalog request: %s %s", r.Method, body)
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"fixture completion\"}]},\"finishReason\":\"STOP\"}]}}\n\n")
			}))
			defer control.Close()
			local, _ := url.Parse(control.URL)
			localTransport := http.DefaultTransport.(*http.Transport).Clone()
			defer localTransport.CloseIdleConnections()
			client := &http.Client{Timeout: 5 * time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				paths = append(paths, r.URL.Path)
				if r.URL.Path != "/v1internal:fetchAvailableModels" && r.URL.Path != "/v1internal:streamGenerateContent" {
					return nil, errors.New("unexpected discovery or refresh request refused by fixture")
				}
				if tc.failure && r.URL.Path == "/v1internal:fetchAvailableModels" {
					return nil, errors.New("synthetic offline failure upstream-private")
				}
				// Every provider request is redirected before any network transport
				// runs; only this test's loopback control plane receives the bearer.
				clone := r.Clone(r.Context())
				u := *r.URL
				u.Scheme, u.Host = local.Scheme, local.Host
				clone.URL, clone.Host = &u, local.Host
				return localTransport.RoundTrip(clone)
			})}
			vertical, err := providers.NewAntigravityVertical("", "", client)
			if err != nil {
				t.Fatal(err)
			}
			daemon := server.NewServer("fixture-daemon-secret")
			daemon.Register(vertical)
			handler := daemon.Handler()
			credential := &core.Credential{Token: "fixture-access", Metadata: map[string]string{
				core.CredentialMetadataProjectID: "fixture-project", "private": "credential-private",
			}}
			var supplied *core.Credential
			switch tc.credential {
			case "complete":
				supplied = credential
			case "no-project":
				supplied = &core.Credential{Token: "fixture-access"}
			case "no-token":
				supplied = &core.Credential{Metadata: credential.Metadata}
			}
			request := httptest.NewRequest(http.MethodGet, "/extension/v1/google_antigravity/allowance", nil)
			request.Header.Set("Authorization", "Bearer fixture-daemon-secret")
			extension.SetCredentialHeaders(request.Header, supplied)
			before := time.Now()
			answer := httptest.NewRecorder()
			handler.ServeHTTP(answer, request)
			if answer.Code != http.StatusOK || answer.Header().Get("Content-Type") != core.ContentTypeJSON {
				t.Fatalf("allowance response: %d %s", answer.Code, answer.Body.String())
			}
			for _, secret := range []string{"fixture-access", "fixture-daemon-secret", "credential-private", "upstream-private"} {
				if strings.Contains(answer.Body.String(), secret) {
					t.Fatal("allowance output exposed a secret or unrelated raw field")
				}
			}
			var result extension.AllowanceResponse
			if err := json.Unmarshal(answer.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			wantStatus := "unknown"
			if tc.wantRows > 0 {
				wantStatus = "observed"
			}
			if result.Status != wantStatus || len(result.Observations) != tc.wantRows {
				t.Fatalf("allowance = %+v", result)
			}
			if tc.wantRows > 0 {
				row := result.Observations[0]
				if row.ProjectID != "fixture-project" || row.ModelID != "fixture-model" || row.ObservedAt.Before(before) || row.ObservedAt.After(time.Now()) {
					t.Fatalf("unqualified identity/receipt time: %+v", row)
				}
				if tc.name == "observed zero" && (row.RemainingFraction == nil || *row.RemainingFraction != 0 || !strings.Contains(answer.Body.String(), `"remaining_fraction":0`) || row.ResetAt == nil || !row.ResetAt.Equal(reset)) {
					t.Fatalf("zero/reset lost on wire: %s", answer.Body.String())
				}
				if tc.name == "fraction only" && (row.RemainingFraction == nil || *row.RemainingFraction != 0.25 || row.ResetAt != nil) {
					t.Fatalf("invalid reset affected fraction: %+v", row)
				}
				if tc.name == "reset only" && (row.RemainingFraction != nil || row.ResetAt == nil || strings.Contains(answer.Body.String(), "remaining_fraction")) {
					t.Fatalf("missing fraction became zero: %+v", row)
				}
			}
			var wantPaths []string
			if tc.credential == "complete" {
				wantPaths = append(wantPaths, "/v1internal:fetchAvailableModels")
			}
			if !reflect.DeepEqual(paths, wantPaths) {
				t.Fatalf("extra discovery/catalog/refresh request: %v", paths)
			}
			// Optional collection (including a failed one) never gates or adds a
			// catalog call to the ordinary inference handler.
			invoke := httptest.NewRequest(http.MethodPost, "/extension/v1/google_antigravity/invoke", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
			invoke.Header.Set("Authorization", "Bearer fixture-daemon-secret")
			invoke.Header.Set("Content-Type", core.ContentTypeJSON)
			invoke.Header.Set(extension.HeaderSurface, string(core.ModelSurfaceChatCompletions))
			invoke.Header.Set(extension.HeaderModel, "fixture-model")
			extension.SetCredentialHeaders(invoke.Header, credential)
			completion := httptest.NewRecorder()
			handler.ServeHTTP(completion, invoke)
			wantPaths = append(wantPaths, "/v1internal:streamGenerateContent")
			wantControlCalls := len(wantPaths)
			if tc.failure {
				wantControlCalls--
			}
			if completion.Code != 200 || !strings.Contains(completion.Body.String(), "fixture completion") || !reflect.DeepEqual(paths, wantPaths) || int(controlCalls.Load()) != wantControlCalls {
				t.Fatalf("inference changed: code=%d body=%s paths=%v calls=%d", completion.Code, completion.Body.String(), paths, controlCalls.Load())
			}
		})
	}
}

type failingAllowanceVertical struct{ *fakeVertical }

func (f failingAllowanceVertical) Allowance(context.Context, *core.Credential) (extension.AllowanceResponse, error) {
	return extension.AllowanceResponse{Status: "observed"}, errors.New("credential-private")
}

func TestAllowanceHandlerBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, method, provider, secret string
		want                           int
	}{
		{"outer auth", http.MethodGet, "fake", "", 401},
		{"unsupported", http.MethodGet, "fake", "fixture-secret", 404},
		{"unknown provider", http.MethodGet, "missing", "fixture-secret", 404},
		{"wrong method", http.MethodPost, "fake", "fixture-secret", 405},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := server.NewServer("fixture-secret")
			daemon.Register(&fakeVertical{})
			request := httptest.NewRequest(tc.method, "/extension/v1/"+tc.provider+"/allowance", nil)
			request.Header.Set("Authorization", "Bearer "+tc.secret)
			answer := httptest.NewRecorder()
			daemon.Handler().ServeHTTP(answer, request)
			if answer.Code != tc.want {
				t.Fatalf("status = %d, want %d", answer.Code, tc.want)
			}
		})
	}
	// A future optional implementation error is still sanitized to unknown.
	daemon := server.NewServer("")
	daemon.Register(failingAllowanceVertical{&fakeVertical{}})
	answer := httptest.NewRecorder()
	daemon.Handler().ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/extension/v1/fake/allowance", nil))
	if answer.Code != 200 || strings.TrimSpace(answer.Body.String()) != `{"status":"unknown"}` {
		t.Fatalf("optional error leaked or failed request: %d %s", answer.Code, answer.Body.String())
	}
}
