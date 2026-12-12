package integration_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestStorageExampleFirstWrite(t *testing.T) {
	for _, test := range []struct {
		path, key, want string
	}{
		{"/storage/manage", "copy", "draft"},
		{"/storage/stream", "fromOffset", "line\nsecond line\n"},
	} {
		t.Run(test.path, func(t *testing.T) {
			pages := previewDirectory(t, "../../examples/js/storage")
			response := httptest.NewRecorder()
			pages.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://localhost"+test.path, nil))
			var body map[string]any
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil || body[test.key] != test.want {
				t.Fatalf("%s: %d %q", test.path, response.Code, response.Body.String())
			}
		})
	}
}

func TestWebSocketExamplesPreserveOrder(t *testing.T) {
	for _, test := range []struct {
		site, path string
		messages   int
		broadcast  bool
	}{
		{site: "websocket", path: "/ws", messages: 30},
		{site: "websocket-events", path: "/event?name=example", messages: 3, broadcast: true},
	} {
		t.Run(test.site, func(t *testing.T) {
			server := httptest.NewServer(previewDirectory(t, "../../examples/js/"+test.site))
			t.Cleanup(server.Close)

			dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
			url := "ws" + strings.TrimPrefix(server.URL, "http") + test.path
			conn, _, err := dialer.DialContext(t.Context(), url, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			deadline := time.Now().Add(8 * time.Second)
			if err = conn.SetWriteDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			if err = conn.SetReadDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= test.messages; i++ {
				if err = conn.WriteMessage(websocket.TextMessage, []byte(strconv.Itoa(i))); err != nil {
					t.Fatal(err)
				}
			}
			var last time.Time
			for i := 1; i <= test.messages; i++ {
				want := strconv.Itoa(i)
				if !test.broadcast {
					_, msg, err := conn.ReadMessage()
					if err != nil || string(msg) != "ECHO: "+want {
						t.Fatalf("echo %d arrived as %q: %v", i, msg, err)
					}
					continue
				}
				var message struct{ Name, Data string }
				if err = conn.ReadJSON(&message); err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				if message.Name != "example" || message.Data != want {
					t.Fatalf("broadcast %d arrived as %+v", i, message)
				}
				if !last.IsZero() && now.Sub(last) < 800*time.Millisecond {
					t.Fatalf("broadcast %d followed after %v", i, now.Sub(last))
				}
				last = now
			}
		})
	}
}
