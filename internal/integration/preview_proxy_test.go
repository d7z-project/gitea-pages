package integration_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPreviewWebSocketThroughHTTPSProxy(t *testing.T) {
	const publicHost = "preview.example.net"
	for _, test := range []struct {
		name, origin string
		want         int
	}{
		{"forwarded HTTPS", "https://" + publicHost, http.StatusSwitchingProtocols},
		{"different origin", "https://other.example.net", http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			pages := previewDirectory(t, filepath.Join("..", "..", "examples", "js", "websocket-events"))
			server := httptest.NewServer(pages)
			t.Cleanup(server.Close)

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, response, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/event?name=preview", http.Header{
				"Host":              {publicHost},
				"Origin":            {test.origin},
				"X-Forwarded-Host":  {publicHost},
				"X-Forwarded-Proto": {"https"},
			})
			if conn != nil {
				defer conn.Close()
			}
			if response == nil {
				t.Fatalf("no handshake response: %v", err)
			}
			defer response.Body.Close()
			if response.StatusCode != test.want {
				t.Fatalf("handshake status %d, want %d: %v", response.StatusCode, test.want, err)
			}
		})
	}
}
