package providers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kayiik/llmgw-core/extension"
)

// upstream answers after begin, then writes chunks, one every pause.
func upstream(t *testing.T, begin time.Duration, chunks int, pause time.Duration) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wait := func(d time.Duration) bool {
			select {
			case <-time.After(d):
				return true
			case <-r.Context().Done():
				return false
			}
		}
		if !wait(begin) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for chunk := range chunks {
			if chunk > 0 && !wait(pause) {
				return
			}
			_, _ = io.WriteString(w, "data: chunk\n\n")
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func inference(t *testing.T, server *httptest.Server, timeout time.Duration) (string, error) {
	t.Helper()
	ctx := extension.WithTimeout(context.Background(), timeout)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The client's own Timeout bounds catalog and session requests; it
	// must not cut an inference answer that keeps arriving.
	client := server.Client()
	client.Timeout = 50 * time.Millisecond
	response, err := sendInference(client, request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return string(body), err
}

func TestAnInferenceAnswerThatKeepsArrivingIsNeverCut(t *testing.T) {
	body, err := inference(t, upstream(t, 0, 8, 30*time.Millisecond), 150*time.Millisecond)
	if err != nil || strings.Count(body, "data: chunk") != 8 {
		t.Fatalf("answer = %q, %v; want every chunk of an answer that ran past both timeouts", body, err)
	}
}

func TestAnInferenceAnswerMayTakeTheTimeoutToBegin(t *testing.T) {
	if _, err := inference(t, upstream(t, 100*time.Millisecond, 1, 0), 400*time.Millisecond); err != nil {
		t.Fatalf("an answer that began within the timeout failed: %v", err)
	}
	_, err := inference(t, upstream(t, 400*time.Millisecond, 1, 0), 100*time.Millisecond)
	var waited *upstreamWaitError
	if !errors.As(err, &waited) || waited.begun || !strings.Contains(err.Error(), "did not begin within 100ms") {
		t.Fatalf("an answer that did not begin within the timeout: err = %v", err)
	}
}

func TestAnInferenceAnswerThatPausesForTheTimeoutEnds(t *testing.T) {
	body, err := inference(t, upstream(t, 0, 2, 400*time.Millisecond), 100*time.Millisecond)
	var waited *upstreamWaitError
	if !errors.As(err, &waited) || !waited.begun || strings.Count(body, "data: chunk") != 1 {
		t.Fatalf("an answer that paused for the timeout: body %q, err = %v", body, err)
	}
}

func TestAnOperationWithoutATimeoutWaitsTheDefault(t *testing.T) {
	if got := upstreamTimeout(context.Background()); got != DefaultUpstreamTimeout {
		t.Fatalf("timeout without one = %v, want %v", got, DefaultUpstreamTimeout)
	}
	if got := upstreamTimeout(extension.WithTimeout(context.Background(), 7*time.Second)); got != 7*time.Second {
		t.Fatalf("timeout = %v, want the operation's", got)
	}
}
