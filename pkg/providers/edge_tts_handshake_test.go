package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The same-image upstream differential requires both browser headers. Exercise
// the production factory and real websocket upgrade against a loopback service;
// an ordinary HTTP 200 must never be accepted as a successful speech response.
func TestEdgeTTSFactoryRequiresBothBrowserHeadersToUpgrade(t *testing.T) {
	for _, missing := range []string{"", "Accept-Encoding", "Accept-Language"} {
		name := missing
		if name == "" {
			name = "both-present"
		}
		t.Run(name, func(t *testing.T) {
			seen := make(chan http.Header, 1)
			upgrader := websocket.Upgrader{
				Subprotocols: []string{"synthesize"},
				CheckOrigin:  func(*http.Request) bool { return true },
			}
			service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen <- r.Header.Clone()
				if r.Header.Get("Accept-Encoding") != "gzip, deflate, br" ||
					r.Header.Get("Accept-Language") != "en-US,en;q=0.9" {
					w.WriteHeader(http.StatusOK)
					return
				}
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("upgrade: %v", err)
					return
				}
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				for range 2 {
					if _, _, err := conn.ReadMessage(); err != nil {
						t.Errorf("speech frame: %v", err)
						return
					}
				}
				for _, frame := range []edgeTTSFrame{edgeTTSAudioFrame("FAKE-MP3"), edgeTTSTurnEnd()} {
					if err := conn.WriteMessage(frame.kind, frame.data); err != nil {
						t.Errorf("audio frame: %v", err)
						return
					}
				}
			}))
			defer service.Close()
			vertical, err := NewEdgeTTSVertical(service.Client())
			if err != nil {
				t.Fatal(err)
			}
			// Redirect the factory's real dialer before any request can leave
			// loopback, without replacing its proxy/compression/upgrade behavior.
			vertical.provider.base = strings.TrimPrefix(service.URL, "http://") + "/tts"
			vertical.provider.insecure = true
			if missing != "" {
				dial := vertical.provider.dial
				vertical.provider.dial = func(ctx context.Context, url string, header http.Header, protocols []string) (WebSocketConn, *http.Response, error) {
					header = header.Clone()
					header.Del(missing)
					return dial(ctx, url, header, protocols)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			response, err := vertical.Invoke(ctx, edgeTTSSpeechRequest("en-US-AriaNeural", `{"input":"Hello.","response_format":"mp3"}`))
			if missing == "" {
				if err != nil || string(response.Body) != "FAKE-MP3" || response.ContentType != "audio/mpeg" {
					t.Fatalf("both browser headers must permit upgrade and speech: body=%q, type=%q, err=%v", response.Body, response.ContentType, err)
				}
			} else if err == nil || err.Error() != "Edge TTS returned HTTP 200" || len(response.Body) != 0 {
				t.Fatalf("missing %s must reject HTTP 200: body=%q, err=%v", missing, response.Body, err)
			}
			select {
			case header := <-seen:
				if missing != "" && header.Get(missing) != "" {
					t.Fatalf("negative control still sent %s", missing)
				}
			default:
				t.Fatal("the factory did not reach the loopback handshake")
			}
		})
	}
}
