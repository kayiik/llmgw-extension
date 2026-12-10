package providers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	core "github.com/kayiik/llmgw-core"
)

// TestZenAnonymousInvokeFailsPromptlyOnAHungUpstream pins the anonymous
// wait cap: a hung upstream must fail with the wait error once the cap
// passes, not hold the invoke for the gateway's 300-second default.
func TestZenAnonymousInvokeFailsPromptlyOnAHungUpstream(t *testing.T) {
	previous := anonymousInferenceWait
	anonymousInferenceWait = 100 * time.Millisecond
	t.Cleanup(func() { anonymousInferenceWait = previous })

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() { close(release); server.Close() }()
	provider := newTestZen(t, server, nil)

	started := time.Now()
	_, err := provider.Invoke(context.Background(), chatRequest("big-pickle", `{"messages":[{"role":"user","content":"Reply with: ok"}]}`, nil))
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("invoke against a hung upstream unexpectedly succeeded")
	}
	var wait *upstreamWaitError
	if !errors.As(err, &wait) {
		t.Fatalf("err = %v, want the upstream wait error", err)
	}
	if !strings.Contains(wait.Error(), "did not begin within 100ms") {
		t.Fatalf("wait error = %q, want the 100ms cap named", wait.Error())
	}
	if elapsed > 10*time.Second {
		t.Fatalf("hung upstream took %s to fail, want the cap to cut it promptly", elapsed)
	}
}

// TestZenKeyedInvokeKeepsTheCallersTimeout proves the cap is anonymous-only:
// a keyed invoke against the same hung upstream is not cut at the anonymous
// cap; it waits until the caller's own context gives up.
func TestZenKeyedInvokeKeepsTheCallersTimeout(t *testing.T) {
	previous := anonymousInferenceWait
	anonymousInferenceWait = 100 * time.Millisecond
	t.Cleanup(func() { anonymousInferenceWait = previous })

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() { close(release); server.Close() }()
	provider := newTestZen(t, server, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := provider.Invoke(ctx, chatRequest("big-pickle", `{"messages":[{"role":"user","content":"Reply with: ok"}]}`, &core.Credential{APIKey: "fixture-key"}))
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("keyed invoke against a hung upstream unexpectedly succeeded")
	}
	var wait *upstreamWaitError
	if errors.As(err, &wait) {
		t.Fatalf("err = %v, want no anonymous wait error for a keyed invoke", err)
	}
	if elapsed < 400*time.Millisecond {
		t.Fatalf("keyed invoke failed after %s, want it to survive past the 100ms anonymous cap", elapsed)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("keyed invoke took %s to fail, want the caller's 600ms context to end it", elapsed)
	}
}
