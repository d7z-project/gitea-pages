package httpserver

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuiltInErrorPage(t *testing.T) {
	file := filepath.Join(t.TempDir(), "error.html")
	if err := os.WriteFile(file, []byte("<h1>partial</h1>{{.MissingField}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, path string }{
		{"no custom template", ""},
		{"execution failure", file},
	} {
		t.Run(test.name, func(t *testing.T) {
			page, err := LoadErrorPage(test.path)
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			r := WithErrorPage(httptest.NewRequest(http.MethodGet, "https://pages.example.net/api", nil), page)
			Error(w, r, "Bad Gateway", http.StatusBadGateway)
			body := w.Body.String()
			if w.Code != http.StatusBadGateway || !strings.Contains(body, "<h1>502 Bad Gateway</h1>") || strings.Contains(body, "partial") {
				t.Fatalf("built-in response %d %q", w.Code, body)
			}
		})
	}
}
