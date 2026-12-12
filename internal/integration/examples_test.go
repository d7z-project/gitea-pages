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

func TestExamplesUnderRepositoryMount(t *testing.T) {
	pages := previewRepository(t, "demo", "../../examples/js/policies")
	redirect := serveRequest(pages, http.MethodGet, "/demo/actions/legacy")
	if redirect.Code != http.StatusFound || redirect.Header().Get("Location") != "/demo/actions/welcome" {
		t.Errorf("redirect: %d %v", redirect.Code, redirect.Header())
	}

	fetch := previewRepository(t, "demo", "../../examples/js/fetch")
	server := httptest.NewServer(fetch)
	defer server.Close()
	resp := serveRequest(fetch, http.MethodGet, server.URL+"/demo/inspect")
	var result struct {
		Status int
		Target string
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil || result.Status != http.StatusOK || result.Target != server.URL+"/demo/fixtures/assets/hello.txt" {
		t.Errorf("fetch: %+v, %v", result, err)
	}
}

func TestStorageExampleFirstWrite(t *testing.T) {
	for _, test := range []struct {
		path, key, want string
	}{
		{"/storage/manage", "copy", "draft"},
		{"/storage/stream", "fromOffset", "line\nsecond line\n"},
	} {
		t.Run(test.path, func(t *testing.T) {
			pages := previewDirectory(t, "../../examples/js/storage")
			response := serveRequest(pages, http.MethodGet, test.path)
			var body map[string]any
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil || body[test.key] != test.want {
				t.Fatalf("%s: %d %q", test.path, response.Code, response.Body.String())
			}
		})
	}
}

func TestFileManagerUploadAndListing(t *testing.T) {
	pages := previewDirectory(t, "../../examples/js/file-manager")
	const file = "notes/memo.txt"
	upload := httptest.NewRecorder()
	pages.ServeHTTP(upload, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/files/upload?path=notes&name=memo.txt", strings.NewReader("hello")))
	if upload.Code != http.StatusCreated {
		t.Fatalf("upload: %d %q", upload.Code, upload.Body.String())
	}
	list := serveRequest(pages, http.MethodGet, "/files/list?path=notes")
	var result struct {
		Items []struct {
			Name, Path, Type string
			Size             int
			ModTime          time.Time
		}
	}
	if err := json.Unmarshal(list.Body.Bytes(), &result); err != nil || len(result.Items) != 1 {
		t.Fatalf("listing: %v %q", err, list.Body.String())
	}
	entry := result.Items[0]
	if entry.Name != "memo.txt" || entry.Path != file || entry.Type != "file" || entry.Size != 5 || entry.ModTime.IsZero() {
		t.Fatalf("file metadata: %+v", entry)
	}
	download := serveRequest(pages, http.MethodGet, "/files/download?path="+file)
	if download.Code != http.StatusOK || download.Body.String() != "hello" {
		t.Fatalf("download: %d %q", download.Code, download.Body.String())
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
