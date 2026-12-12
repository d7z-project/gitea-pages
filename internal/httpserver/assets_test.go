package httpserver

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAssetCacheDuringAtomicReplacement(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "css"), 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	const policy = "public, max-age=60"
	request := func(key, value string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/css/theme.css", nil)
		if key != "" {
			r.Header.Set(key, value)
		}
		ServeAsset(w, r, root, "css/theme.css", policy)
		return w
	}
	const original, updated = "0123456789", "abcdef"
	replace := func(body string) {
		t.Helper()
		temp := filepath.Join(dir, "next")
		if err := os.WriteFile(temp, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1600000000+int64(len(body)), 0)
		if err := os.Chtimes(temp, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(temp, filepath.Join(dir, "css", "theme.css")); err != nil {
			t.Fatal(err)
		}
	}
	replace(original)
	first := request("", "")
	tag := first.Header().Get("ETag")
	modified := first.Header().Get("Last-Modified")
	if !strings.HasPrefix(tag, `W/"`) || modified == "" || !strings.HasPrefix(first.Header().Get("Content-Type"), "text/css") {
		t.Fatal(first.Header())
	}
	for key, val := range map[string]string{"If-None-Match": tag, "If-Modified-Since": modified} {
		w := request(key, val)
		if w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("ETag") != tag || w.Header().Get("Cache-Control") != policy {
			t.Fatalf("%s: %d %v", key, w.Code, w.Header())
		}
	}
	if w := request("If-Match", `"old"`); w.Code != 412 || w.Header().Get("ETag") != "" || w.Header().Get("Last-Modified") != "" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("precondition failure: %d %v", w.Code, w.Header())
	}
	if w := request("Range", "bytes=99-"); w.Code != 416 || w.Header().Get("Content-Range") != "bytes */10" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("range failure: %d %v", w.Code, w.Header())
	}
	replace(updated)
	second := request("If-None-Match", tag)
	newTag := second.Header().Get("ETag")
	if second.Code != 200 || second.Body.String() != updated || newTag == "" || newTag == tag {
		t.Fatalf("stale asset: %d %v %s", second.Code, second.Header(), second.Body.String())
	}
	versions := map[string]string{tag: original, newTag: updated}
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, header := range [][2]string{{"", ""}, {"Range", "bytes=1-3"}, {"If-None-Match", tag}} {
		wg.Go(func() {
			for range 60 {
				w := request(header[0], header[1])
				gotTag := w.Header().Get("ETag")
				want, ok := versions[gotTag]
				if !ok {
					t.Errorf("unknown version: %d %v", w.Code, w.Header())
					return
				}
				code := http.StatusOK
				switch {
				case header[0] == "Range":
					code, want = http.StatusPartialContent, want[1:4]
				case header[0] == "If-None-Match" && gotTag == tag:
					code, want = http.StatusNotModified, ""
				}
				if w.Code != code || w.Body.String() != want {
					t.Errorf("mixed response: %s %d %v %q", header[0], w.Code, w.Header(), w.Body.String())
					return
				}
			}
		})
	}
	for range 16 {
		replace(original)
		replace(updated)
	}
}
