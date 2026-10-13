package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kayiik/llmgw-core/oauthflow"
	copilotauth "github.com/kayiik/llmgw-extension/pkg/auth/copilot"
)

func copilotDriverFor(accessTokenURL string) *copilotDriver {
	return &copilotDriver{auth: copilotauth.New(copilotauth.Config{Endpoints: copilotauth.Endpoints{AccessTokenURL: accessTokenURL}})}
}

// A Copilot sign-in ends only as GitHub answers a device poll: an approval,
// a refusal or the flow's expiry. A poll that got no answer GitHub names is
// transient, so the flow stays pending and may be polled again.
func TestCopilotDevicePollEndsTheFlowOnlyAsGitHubAnswers(t *testing.T) {
	t.Parallel()
	flow := oauthflow.Flow{Secrets: oauthflow.Secrets{DeviceCode: "fixture-device"}}
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		want      oauthflow.PollStatus
		transient bool
	}{
		{"pending", http.StatusOK, `{"error":"authorization_pending"}`, oauthflow.PollPending, false},
		{"expired", http.StatusOK, `{"error":"expired_token"}`, oauthflow.PollExpired, false},
		{"denied", http.StatusOK, `{"error":"access_denied"}`, oauthflow.PollDenied, false},
		{"error page", http.StatusBadGateway, `<html>bad gateway</html>`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			result, err := copilotDriverFor(server.URL).Poll(context.Background(), flow)
			if (err != nil) != tc.transient || result.Status != tc.want {
				t.Fatalf("poll = %+v, %v; want status %q, transient %v", result, err, tc.want, tc.transient)
			}
		})
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	if result, err := copilotDriverFor(closed.URL).Poll(context.Background(), flow); err == nil {
		t.Fatalf("a poll that reached nobody = %+v, want a transient error", result)
	}
}

// The GitHub OAuth token a Copilot sign-in yields does not expire; the
// sessions it is exchanged for do, request by request. So the record has a
// zero Expiry, which is how a token store reads "no expiry": any other time,
// the Unix epoch included, would read as a token that expired long ago.
func TestCopilotDeviceSignInRecordsNoExpiry(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fixture-oauth","token_type":"bearer","scope":"read:user"}`))
	}))
	defer server.Close()
	result, err := copilotDriverFor(server.URL).Poll(context.Background(), oauthflow.Flow{Secrets: oauthflow.Secrets{DeviceCode: "fixture-device"}})
	if err != nil || result.Status != oauthflow.PollApproved || result.Record.AccessToken != "fixture-oauth" ||
		result.Record.TokenType != "Bearer" || !result.Record.Expiry.IsZero() {
		t.Fatalf("poll = %+v (expiry %s), %v; want an approved record without an expiry", result, result.Record.Expiry, err)
	}
}
