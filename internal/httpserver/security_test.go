package httpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSiteOriginPolicy(t *testing.T) {
	const origin = "https://client.example.net"
	policy := DefaultPageSecurity()
	policy.CORS.Origins = []string{origin}
	for _, tc := range []struct {
		origin      string
		credentials bool
		status      int
	}{
		{origin, true, http.StatusNoContent},
		{origin, false, http.StatusNoContent},
		{"https://other.example.net", false, http.StatusForbidden},
	} {
		policy.CORS.Credentials = tc.credentials
		policy.Cookies.AllowCrossOrigin = tc.credentials
		r := httptest.NewRequest(http.MethodOptions, "https://site.example.net/", nil)
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Access-Control-Request-Method", "POST")
		r.Header.Set("Access-Control-Request-Headers", "Content-Type")
		w := httptest.NewRecorder()
		if _, ok := ApplySecurity(w, r, policy); ok || w.Code != tc.status {
			t.Fatalf("preflight %s: %d", tc.origin, w.Code)
		}
		if w.Code == http.StatusForbidden {
			continue
		}
		if h := w.Header(); h.Get("Access-Control-Allow-Origin") != origin || (h.Get("Access-Control-Allow-Credentials") == "true") != tc.credentials {
			t.Fatalf("preflight headers: %v", h)
		}
		r.Method = http.MethodPost
		r.Header.Set("Cookie", "session=abc")
		w = httptest.NewRecorder()
		writer, ok := ApplySecurity(w, r, policy)
		if !ok {
			t.Fatal("allowed origin rejected")
		}
		writer.Header().Set("Set-Cookie", "session=new")
		writer.WriteHeader(http.StatusNoContent)
		if (r.Header.Get("Cookie") != "") != tc.credentials || (w.Header().Get("Set-Cookie") != "") != tc.credentials {
			t.Fatalf("credentials=%t: %v %v", tc.credentials, r.Header, w.Header())
		}
	}
}
