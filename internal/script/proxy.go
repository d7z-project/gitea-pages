package script

import (
	"context"
	"errors"
	"net/http"
	"net/http/httputil"
	"net/url"

	"gopkg.d7z.net/gitea-pages/internal/httpserver"
)

// NewProxy uses the same destination policy as fetch.
func NewProxy(ctx context.Context, cfg FetchConfig) func(*Writer, *http.Request, string, http.Header) {
	transport := newFetchTransport(cfg)
	context.AfterFunc(ctx, transport.CloseIdleConnections)
	return func(w *Writer, r *http.Request, target string, overrides http.Header) {
		u, err := url.Parse(target)
		if err != nil || !cfg.Enabled || cfg.validateTarget(u) != nil || u.User != nil {
			httpserver.Error(w, r, "proxy destination rejected", http.StatusForbidden)
			return
		}
		buf, err := w.TransferBuffer()
		if err != nil {
			WriteError(w, r, err)
			return
		}
		info := httpserver.RequestInfoFromRequest(r)
		proxy := httputil.ReverseProxy{
			Transport: transport, FlushInterval: -1, BufferPool: proxyBuffer(buf),
			Rewrite: func(req *httputil.ProxyRequest) {
				req.Out.URL.Path = info.RoutePath
				req.Out.URL.RawPath = ""
				req.SetURL(u)
				req.Out.Header.Del("Authorization")
				req.Out.Header.Del("Cookie")
				req.Out.Header.Set("X-Forwarded-For", info.ClientIP)
				req.Out.Header.Set("X-Forwarded-Proto", info.Scheme)
				req.Out.Header.Set("X-Forwarded-Host", info.Host)
			},
			ModifyResponse: func(res *http.Response) error {
				// ReverseProxy clears the writer's headers after forwarding a 1xx.
				w.Header().Set("X-Request-ID", info.RequestID)
				if overrides.Get("Cache-Control") != "" || overrides.Get("Expires") != "" {
					res.Header.Del("Cache-Control")
					res.Header.Del("Expires")
				}
				for key, values := range overrides {
					switch key {
					case "Vary":
						res.Header[key] = append(res.Header[key], values...)
					case "Connection", "Content-Length", "Transfer-Encoding", "Upgrade", "Trailer", "Keep-Alive":
						// Transport framing belongs to ReverseProxy.
					default:
						res.Header[key] = values
					}
				}
				res.Header.Del("X-Request-ID")
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				w.Header().Set("X-Request-ID", info.RequestID)
				WriteError(w, r, errors.Join(ErrUpstream, err))
			},
		}
		proxy.ServeHTTP(w, r)
	}
}

type proxyBuffer []byte

func (b proxyBuffer) Get() []byte { return b }
func (proxyBuffer) Put([]byte)    {}
