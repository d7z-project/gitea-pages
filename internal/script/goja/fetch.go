package goja

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	nurl "net/url"
	"slices"
	"sync"
	"time"

	"github.com/dop251/goja"
)

type (
	lookupNetIPFunc func(context.Context, string, string) ([]netip.Addr, error)
	dialContextFunc func(context.Context, string, string) (net.Conn, error)
)

var (
	errFetchDisabled                 = errors.New("fetch is disabled")
	errFetchAborted                  = errors.New("fetch aborted")
	errFetchResponseBodyExceedsLimit = errors.New("fetch response body exceeds limit")
	errFetchTargetIPNotAllowed       = errors.New("fetch target ip is not allowed")
)

func newFetchTransport(cfg FetchConfig) *http.Transport {
	base, _ := http.DefaultTransport.(*http.Transport)
	transport := base.Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 10 * time.Second
	transport.MaxConnsPerHost = 32
	dial := transport.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	transport.DialContext = restrictedDialContext(cfg, net.DefaultResolver.LookupNetIP, dial)
	return transport
}

var (
	cgnat        = netip.MustParsePrefix("100.64.0.0/10")
	reservedIPv4 = netip.MustParsePrefix("240.0.0.0/4")
)

func restrictedDialContext(cfg FetchConfig, lookup lookupNetIPFunc, dial dialContextFunc) dialContextFunc {
	if !cfg.BlockPrivateNetwork {
		return dial
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := lookup(ctx, "ip", host)
		if err != nil {
			return nil, err
		}

		var lastDialErr error
		hasAllowed := false
		for _, ip := range ips {
			ip = ip.Unmap()
			if !ip.IsGlobalUnicast() || ip.IsPrivate() || cgnat.Contains(ip) || reservedIPv4.Contains(ip) {
				continue
			}
			hasAllowed = true
			target := net.JoinHostPort(ip.String(), port)
			conn, err := dial(ctx, network, target)
			if err == nil {
				return conn, nil
			}
			lastDialErr = err
		}
		if !hasAllowed {
			return nil, errFetchTargetIPNotAllowed
		}
		return nil, lastDialErr
	}
}

func (s *Service) installFetch(vm *goja.Runtime) error {
	cfg := s.host.Fetch
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: newFetchTransport(cfg),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			return validateFetchTarget(req.URL.String(), cfg)
		},
	}
	context.AfterFunc(s.ctx, client.CloseIdleConnections)
	return vm.Set("fetch", func(resource, init goja.Value) *goja.Promise {
		scope := s.runtime.current
		if scope == nil || scope.Err() != nil {
			return rejectedPromise(vm, errRuntimeClosing)
		}
		ctx := scope.Context
		if !cfg.Enabled || !s.active.Load() {
			return rejectedPromise(vm, errFetchDisabled)
		}

		requestState, err := requestStateFromInput(vm, resource, init)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		if requestState.abort != nil && requestState.abort.Aborted() {
			return rejectedPromise(vm, errFetchAborted)
		}
		if err := validateFetchTarget(requestState.url, cfg); err != nil {
			return rejectedPromise(vm, err)
		}
		return asyncValuePromise(vm, s.loop, s.runtime, func() (*http.Response, error) {
			var body io.Reader
			if len(requestState.body.data) > 0 {
				body = bytes.NewReader(requestState.body.data)
			}
			req, err := http.NewRequestWithContext(ctx, requestState.method, requestState.url, body)
			if err != nil {
				return nil, err
			}
			req.Header = requestState.headers
			var release func()
			if signal := requestState.abort; signal != nil {
				reqCtx, cancel := context.WithCancel(ctx)
				stop := context.AfterFunc(signal.ctx, cancel)
				release = func() { stop(); cancel() }
				req = req.WithContext(reqCtx)
			}
			resp, err := client.Do(req)
			if err != nil {
				if release != nil {
					release()
				}
				if requestState.abort != nil && requestState.abort.Aborted() {
					return nil, errFetchAborted
				}
				return nil, err
			}
			// Detach completed fetches from long-lived activation scopes.
			closeBody := sync.OnceValue(resp.Body.Close)
			stopClose := context.AfterFunc(req.Context(), func() { _ = closeBody() })
			resp.Body = &fetchBody{
				Reader: resp.Body, limit: cfg.MaxResponseBodyBytes,
				close: func() error {
					stopClose()
					if release != nil {
						release()
					}
					return closeBody()
				},
			}
			if cfg.MaxResponseBodyBytes > 0 && resp.ContentLength > cfg.MaxResponseBodyBytes {
				_ = resp.Body.Close()
				return nil, errFetchResponseBodyExceedsLimit
			}

			return resp, nil
		}, func(vm *goja.Runtime, resp *http.Response) (goja.Value, error) {
			return newResponseObject(vm, s.loop, s.runtime, &webResponseState{
				owner:   scope,
				status:  resp.StatusCode,
				headers: resp.Header.Clone(),
				body:    webBody{stream: resp.Body},
			}), nil
		})
	})
}

type fetchBody struct {
	io.Reader
	limit, read int64
	close       func() error
}

func (b *fetchBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read += int64(n)
	if b.limit > 0 && b.read > b.limit {
		return 0, errFetchResponseBodyExceedsLimit
	}
	return n, err
}

func (b *fetchBody) Close() error { return b.close() }

func validateFetchTarget(rawURL string, cfg FetchConfig) error {
	parsed, err := nurl.Parse(rawURL)
	if err != nil {
		return err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errors.New("fetch scheme is not allowed")
	}
	host := parsed.Hostname()
	if host == "" {
		return errors.New("missing fetch host")
	}
	if len(cfg.AllowedHosts) > 0 && !slices.Contains(cfg.AllowedHosts, host) {
		return errors.New("fetch target host is not allowed")
	}
	return nil
}
