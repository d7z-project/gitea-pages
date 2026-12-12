package script

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"time"
)

type FetchConfig struct {
	Enabled              bool
	MaxResponseBodyBytes int64
	AllowedHosts         []string
	BlockPrivateNetwork  bool
}

type (
	lookupNetIPFunc func(context.Context, string, string) ([]netip.Addr, error)
	dialContextFunc func(context.Context, string, string) (net.Conn, error)
)

var (
	errFetchDisabled                 = errors.New("fetch is disabled")
	errFetchAborted                  = fmt.Errorf("fetch aborted: %w", context.Canceled)
	errFetchResponseBodyExceedsLimit = fmt.Errorf("fetch response: %w", ErrLimit)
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

		lastDialErr := errFetchTargetIPNotAllowed
		for _, ip := range ips {
			ip = ip.Unmap()
			if !ip.IsGlobalUnicast() || ip.IsPrivate() || cgnat.Contains(ip) || reservedIPv4.Contains(ip) {
				continue
			}
			target := net.JoinHostPort(ip.String(), port)
			conn, err := dial(ctx, network, target)
			if err == nil {
				return conn, nil
			}
			lastDialErr = err
		}
		return nil, lastDialErr
	}
}

type FetchClient struct {
	cfg    FetchConfig
	client *http.Client
}

func (cfg FetchConfig) Client(ctx context.Context) *FetchClient {
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: newFetchTransport(cfg),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			return cfg.validateTarget(req.URL)
		},
	}
	context.AfterFunc(ctx, client.CloseIdleConnections)
	return &FetchClient{cfg, client}
}

func (f *FetchClient) Do(ctx, signal context.Context, method, target string, headers http.Header, data []byte) (*http.Response, error) {
	cfg := f.cfg
	if !cfg.Enabled {
		return nil, errFetchDisabled
	}
	if signal != nil && signal.Err() != nil {
		return nil, errFetchAborted
	}
	var body io.Reader
	if len(data) > 0 {
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := cfg.validateTarget(req.URL); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	req.Header = headers
	var release func()
	if signal != nil {
		reqCtx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(signal, cancel)
		release = func() { stop(); cancel() }
		req = req.WithContext(reqCtx)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		if release != nil {
			release()
		}
		if signal != nil && signal.Err() != nil {
			return nil, errFetchAborted
		}
		return nil, fmt.Errorf("%w: %w", ErrUpstream, err)
	}
	// Detach completed fetches from long-lived activation scopes.
	closeBody := sync.OnceValue(resp.Body.Close)
	stopClose := context.AfterFunc(req.Context(), func() { _ = closeBody() })
	resp.Body = &fetchBody{
		Reader: resp.Body, ctx: req.Context(), limit: cfg.MaxResponseBodyBytes,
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
}

type fetchBody struct {
	io.Reader
	ctx         context.Context
	limit, read int64
	close       func() error
}

func (b *fetchBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if b.ctx.Err() != nil {
		return 0, b.ctx.Err()
	}
	b.read += int64(n)
	if b.limit > 0 && b.read > b.limit {
		return 0, errFetchResponseBodyExceedsLimit
	}
	return n, err
}

func (b *fetchBody) Close() error { return b.close() }

func (cfg FetchConfig) validateTarget(parsed *url.URL) error {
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
