package integration_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.d7z.net/gitea-pages/internal/app"
)

func TestServerErrorPageAndSiteResponses(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/unavailable" {
			panic(http.ErrAbortHandler)
		}
		http.Error(w, "upstream response", http.StatusBadGateway)
	}))
	t.Cleanup(upstream.Close)

	configDir := writeSiteFixture(t, map[string]string{
		"pages.yaml": `server:
  error_page: templates/error.html
data:
  directory: data
gitea:
  data_namespace: test
`,
		"templates/error.html": `<h1>{{.Status}} {{.Title}} from Pages</h1>{{if eq .Status 404}}<p>{{.Path}} {{.RequestID}}</p>{{end}}`,
	})
	cfg, err := app.LoadConfig(filepath.Join(configDir, "pages.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	pages, err := app.Open(cfg, app.Options{Preview: true, EphemeralScriptData: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pages.Close)

	source := writeSiteFixture(t, map[string]string{
		".pages.yaml":       mixedConfig + "      not_found: 404.html\n",
		"public/index.html": "index",
		"public/404.html":   "site 404",
		"app/main.js": fmt.Sprintf(`serve(request => {
  if (request.routePath === "/script") return http.error(502, "script response")
  if (request.routePath === "/ws") return upgradeWebSocket(request).response
  return http.proxy(request, %q)
})`, upstream.URL),
	})
	if err := pages.Preview(t.Context(), "org", "repo", source, false); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name, method, url, body string
		status                  int
		checkRequestID          bool
	}{
		{"global 404", http.MethodGet, "http://unknown.example.net/%3Cmissing%3E", "<h1>404 Not Found from Pages</h1><p>/&lt;missing&gt;", http.StatusNotFound, true},
		{"head 404", http.MethodHead, "http://unknown.example.net/missing", "", http.StatusNotFound, false},
		{"site 404", http.MethodGet, "http://org.pages.example.net/repo/missing", "site 404", http.StatusNotFound, false},
		{"static 405", http.MethodPost, "http://org.pages.example.net/repo/index.html", "<h1>405 Method Not Allowed from Pages</h1>", http.StatusMethodNotAllowed, false},
		{"proxy 502", http.MethodGet, "http://org.pages.example.net/repo/api/unavailable", "<h1>502 Bad Gateway from Pages</h1>", http.StatusBadGateway, false},
		{"upstream 502", http.MethodGet, "http://org.pages.example.net/repo/api/upstream", "upstream response\n", http.StatusBadGateway, false},
		{"script 502", http.MethodGet, "http://org.pages.example.net/repo/api/script", "script response", http.StatusBadGateway, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := serveRequest(pages, test.method, test.url)
			body := w.Body.String()
			if w.Code != test.status {
				t.Fatalf("status %d, want %d", w.Code, test.status)
			}
			if w.Result().Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("cacheable error: %v", w.Result().Header)
			}
			if strings.Contains(test.body, "<h1>") {
				if !strings.Contains(body, test.body) || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
					t.Fatalf("unexpected error page %q", body)
				}
			} else if body != test.body {
				t.Fatalf("body %q, want %q", body, test.body)
			}
			if test.checkRequestID {
				id := w.Header().Get("X-Request-ID")
				if id == "" || !strings.Contains(body, id) {
					t.Fatalf("request ID missing from error page %q", body)
				}
			}
			if test.method == http.MethodHead {
				length, err := strconv.Atoi(w.Header().Get("Content-Length"))
				if err != nil || length <= 0 {
					t.Fatalf("HEAD Content-Length %q", w.Header().Get("Content-Length"))
				}
			}
			if test.status == http.StatusMethodNotAllowed && w.Header().Get("Allow") != "GET, HEAD" {
				t.Fatalf("method response lost Allow: %v", w.Header())
			}
		})
	}

	t.Run("static range error", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "http://org.pages.example.net/repo/index.html", nil)
		r.Header.Set("Range", "bytes=50-")
		w := httptest.NewRecorder()
		pages.ServeHTTP(w, r)
		if w.Header().Get("ETag") != "" || w.Header().Get("Cache-Control") != "no-store" || w.Code != http.StatusRequestedRangeNotSatisfiable || w.Body.String() != "<h1>416 Requested Range Not Satisfiable from Pages</h1>" || w.Header().Get("Content-Range") != "bytes */5" {
			t.Fatalf("range response %d %v %q", w.Code, w.Header(), w.Body.String())
		}
	})

	t.Run("WebSocket handshake error", func(t *testing.T) {
		server := httptest.NewServer(pages)
		t.Cleanup(server.Close)
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/repo/api/ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Host = "org.pages.example.net"
		res, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusBadRequest || string(body) != "<h1>400 Bad Request from Pages</h1>" || res.Header.Get("Sec-WebSocket-Version") != "13" {
			t.Fatalf("handshake response %d %v %q", res.StatusCode, res.Header, body)
		}
	})
}
