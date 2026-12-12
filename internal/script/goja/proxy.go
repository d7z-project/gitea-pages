package goja

import (
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"gopkg.d7z.net/gitea-pages/internal/httpserver"
)

// NewProxy uses the same destination policy as fetch.
func NewProxy(cfg FetchConfig) func(http.ResponseWriter, *http.Request, string) {
	transport := newFetchTransport(cfg)
	return func(w http.ResponseWriter, r *http.Request, target string) {
		u, err := url.Parse(target)
		if err != nil || !cfg.Enabled || validateFetchTarget(target, cfg) != nil || u.User != nil {
			httpserver.Error(w, r, "proxy destination rejected", http.StatusForbidden)
			return
		}
		proxy := httputil.ReverseProxy{
			Transport: transport, FlushInterval: -1,
			Rewrite: func(req *httputil.ProxyRequest) {
				req.Out.URL.Path = "/" + strings.TrimPrefix(r.Header.Get("X-Pages-Route"), "/")
				req.Out.URL.RawPath = ""
				req.SetURL(u)
				for _, key := range []string{"Authorization", "Cookie", "X-Pages-Route", "X-Pages-Mount"} {
					req.Out.Header.Del(key)
				}
				info := httpserver.RequestInfoFromRequest(r)
				req.Out.Header.Set("X-Forwarded-For", info.ClientIP)
				req.Out.Header.Set("X-Forwarded-Proto", info.Scheme)
				req.Out.Header.Set("X-Forwarded-Host", info.Host)
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				status := http.StatusBadGateway
				var timeout net.Error
				var tooLarge *http.MaxBytesError
				if errors.As(err, &timeout) && timeout.Timeout() {
					status = http.StatusGatewayTimeout
				}
				if errors.As(err, &tooLarge) {
					status = http.StatusRequestEntityTooLarge
				}
				httpserver.Error(w, r, http.StatusText(status), status)
			},
		}
		proxy.ServeHTTP(w, r)
	}
}
