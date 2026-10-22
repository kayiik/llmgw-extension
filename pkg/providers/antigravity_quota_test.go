package providers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestAntigravityQuotaOptionalEvidence(t *testing.T) {
	t.Parallel()
	observed := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	raw := []byte(`{"models":{
		"z-full":{"quotaInfo":{"remainingFraction":1,"resetTime":"2026-10-23T14:00:00.123+02:00"}},
		"a-zero":{"quotaInfo":{"remainingFraction":0}},
		"b-reset-only":{"quotaInfo":{"resetTime":"2026-10-23T12:00:00Z"}},
		"c-partial":{"quotaInfo":{"remainingFraction":0.375}},
		"absent":{"displayName":"No quota"},
		"unknown":{"quotaInfo":{"tokens":42,"remainingPercent":50,"credits":100}},
		"null":{"quotaInfo":{"remainingFraction":null,"resetTime":null}},
		"":{"quotaInfo":{"remainingFraction":0}}
	}}`)
	rows := parseAntigravityQuota(raw, "fixture-project", observed)
	if len(rows) != 4 {
		t.Fatalf("evidence = %+v, want four observed rows", rows)
	}
	wantModels := []string{"a-zero", "b-reset-only", "c-partial", "z-full"}
	for i, row := range rows {
		if row.Model != wantModels[i] || row.ProjectID != "fixture-project" || !row.ObservedAt.Equal(observed) {
			t.Fatalf("row %d identity/time = %+v", i, row)
		}
	}
	if rows[0].RemainingFraction == nil || *rows[0].RemainingFraction != 0 || rows[0].ResetAt != nil {
		t.Fatalf("observed zero lost or reset invented: %+v", rows[0])
	}
	if rows[1].RemainingFraction != nil || rows[1].ResetAt == nil {
		t.Fatalf("reset-only evidence fabricated a fraction: %+v", rows[1])
	}
	if rows[2].RemainingFraction == nil || *rows[2].RemainingFraction != 0.375 || rows[2].ResetAt != nil {
		t.Fatalf("partial fraction changed: %+v", rows[2])
	}
	wantReset := time.Date(2026, 10, 23, 12, 0, 0, 123000000, time.UTC)
	if rows[3].RemainingFraction == nil || *rows[3].RemainingFraction != 1 || rows[3].ResetAt == nil || *rows[3].ResetAt != wantReset {
		t.Fatalf("full fraction/reset changed: %+v", rows[3])
	}
}

func TestAntigravityQuotaMalformedAndStaleEvidence(t *testing.T) {
	t.Parallel()
	observed := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	for name, raw := range map[string]string{
		"broken JSON": `{"models":`, "wrong root": `[]`, "null": `null`,
		"absent models": `{}`, "wrong models": `{"models":[]}`,
		"unsupported quota": `{"models":{"m":{"quotaInfo":[]}}}`,
		"wrong row":         `{"models":{"m":42}}`,
		"fraction string":   `{"models":{"m":{"quotaInfo":{"remainingFraction":"0"}}}}`,
		"fraction boolean":  `{"models":{"m":{"quotaInfo":{"remainingFraction":false}}}}`,
		"negative fraction": `{"models":{"m":{"quotaInfo":{"remainingFraction":-0.1}}}}`,
		"large fraction":    `{"models":{"m":{"quotaInfo":{"remainingFraction":1.01}}}}`,
		"overflow fraction": `{"models":{"m":{"quotaInfo":{"remainingFraction":1e999}}}}`,
		"underflow":         `{"models":{"m":{"quotaInfo":{"remainingFraction":1e-999}}}}`,
		"bad reset":         `{"models":{"m":{"quotaInfo":{"resetTime":"tomorrow"}}}}`,
		"numeric reset":     `{"models":{"m":{"quotaInfo":{"resetTime":1792670400}}}}`,
		"past reset":        `{"models":{"m":{"quotaInfo":{"remainingFraction":0,"resetTime":"2026-10-21T12:00:00Z"}}}}`,
		"reset now":         `{"models":{"m":{"quotaInfo":{"remainingFraction":0,"resetTime":"2026-10-22T12:00:00Z"}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if rows := parseAntigravityQuota([]byte(raw), "fixture-project", observed); len(rows) != 0 {
				t.Fatalf("unknown/stale evidence became %+v", rows)
			}
		})
	}
	raw := []byte(`{"models":{
		"bad":{"quotaInfo":false},
		"fraction":{"quotaInfo":{"remainingFraction":0.5,"resetTime":{}}},
		"reset":{"quotaInfo":{"remainingFraction":"bad","resetTime":"2026-10-23T12:00:00Z"}}
	}}`)
	rows := parseAntigravityQuota(raw, "fixture-project", observed)
	if len(rows) != 2 || rows[0].Model != "fraction" || rows[0].RemainingFraction == nil || *rows[0].RemainingFraction != 0.5 || rows[0].ResetAt != nil ||
		rows[1].Model != "reset" || rows[1].RemainingFraction != nil || rows[1].ResetAt == nil {
		t.Fatalf("malformed fields erased valid siblings or invented evidence: %+v", rows)
	}
	if len(parseAntigravityQuota(raw, "", observed)) != 0 || len(parseAntigravityQuota(raw, "fixture-project", time.Time{})) != 0 {
		t.Fatal("unscoped or undated evidence accepted")
	}
}

func TestAntigravityQuotaReaderBestEffort(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		err    error
		want   int
	}{
		{name: "present", status: 200, body: `{"models":{"m":{"quotaInfo":{"remainingFraction":0.5}}}}`, want: 1},
		{name: "absent", status: 200, body: `{"models":{"m":{}}}`},
		{name: "malformed", status: 200, body: `{`},
		{name: "unsupported", status: 404},
		{name: "permission denied", status: 403},
		{name: "expired token", status: 401},
		{name: "rate limited", status: 429},
		{name: "unavailable", status: 503},
		{name: "transport failure", err: errors.New("synthetic offline failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: codexRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				body, err := io.ReadAll(r.Body)
				if err != nil || r.Method != http.MethodPost || r.URL.Path != "/v1internal:fetchAvailableModels" || string(body) != `{"project":"fixture-project"}` || r.Header.Get("Authorization") != "Bearer fixture-access" {
					t.Fatalf("unexpected control-plane request: %s %s %s, err=%v", r.Method, r.URL.Path, body, err)
				}
				if tc.err != nil {
					return nil, tc.err
				}
				return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			transport := newAntigravityTransport(client, "https://antigravity.invalid")
			before := time.Now()
			rows := transport.readQuota(context.Background(), "fixture-access", "fixture-project")
			if calls != 1 || len(rows) != tc.want {
				t.Fatalf("calls=%d, evidence=%+v", calls, rows)
			}
			if len(rows) > 0 && (rows[0].ObservedAt.Before(before) || rows[0].ObservedAt.After(time.Now()) || rows[0].ProjectID != "fixture-project") {
				t.Fatalf("unqualified collection: %+v", rows[0])
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			for _, absent := range []struct {
				ctx            context.Context
				token, project string
			}{{ctx, "fixture-access", "fixture-project"}, {context.Background(), "", "fixture-project"}, {context.Background(), "fixture-access", " "}} {
				if rows := transport.readQuota(absent.ctx, absent.token, absent.project); len(rows) != 0 {
					t.Fatalf("unavailable collection = %+v", rows)
				}
			}
			if calls != 1 {
				t.Fatalf("unavailable collection sent extra requests: %d", calls)
			}
		})
	}
}

func TestAntigravityQuotaDoesNotGateCatalogOrInference(t *testing.T) {
	t.Parallel()
	var paths []string
	client := &http.Client{Transport: codexRoundTrip(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		status, body := http.StatusOK, antigravityFixtureStream
		if r.URL.Path == "/v1internal:fetchAvailableModels" {
			if len(paths) == 1 {
				status, body = http.StatusForbidden, `{"error":"synthetic denied"}`
			} else {
				body = `{"models":{"gemini-fixture":{"quotaInfo":{"remainingFraction":"bad","resetTime":[]}}}}`
			}
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	provider, err := NewAntigravity(AntigravityConfig{Client: client, BaseURL: "https://antigravity.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	if rows := provider.transport.readQuota(context.Background(), "fixture-access", "fixture-project"); len(rows) != 0 {
		t.Fatalf("failed collection = %+v", rows)
	}
	credential := fixtureAntigravityCredential("fixture-project")
	models, err := provider.ListModels(context.Background(), credential)
	if err != nil || len(models) != 1 || models[0].ID != "gemini-fixture" {
		t.Fatalf("malformed optional quota affected catalog: models=%+v, err=%v", models, err)
	}
	response, err := provider.Invoke(context.Background(), antigravityChatRequest(`{"messages":[{"role":"user","content":"hi"}]}`, credential))
	if err != nil || !strings.Contains(string(response.Body), "Hello from antigravity") {
		t.Fatalf("failed collection affected inference: body=%s, err=%v", response.Body, err)
	}
	if !reflect.DeepEqual(paths, []string{"/v1internal:fetchAvailableModels", "/v1internal:fetchAvailableModels", "/v1internal:streamGenerateContent"}) {
		t.Fatalf("unexpected discovery, collection, refresh or retry: %v", paths)
	}
}
