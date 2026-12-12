// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package giteasync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/artifact"
)

// Client calls the authenticated Gitea Pages synchronization endpoints.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
}

// NewClient validates the Gitea base URL and disables redirects for internal API calls.
func NewClient(rawURL, token string) (*Client, error) {
	base, err := url.Parse(rawURL)
	if err != nil || base.Hostname() == "" || (base.Scheme != "https" && base.Scheme != "http") ||
		base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return nil, errors.New("expected an HTTP(S) base URL without credentials, query or fragment")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 15 * time.Second
	transport.DisableCompression = true
	return &Client{
		base:  base,
		token: token,
		http: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// RegisterInstance publishes the instance root address and returns its Gitea change time.
func (c *Client) RegisterInstance(ctx context.Context, root string) (RegisterResponse, error) {
	var out RegisterResponse
	err := c.doJSON(ctx, http.MethodPut, "/api/internal/pages/instance", registerRequest{RootURL: root}, &out)
	return out, err
}

// ListSites returns one stable page of full or incremental site state.
func (c *Client) ListSites(ctx context.Context, full bool, since, until, afterTime, afterRepo int64) (SitesResponse, error) {
	endpoint := "/api/internal/pages/sites"
	if !full {
		endpoint += "/updated"
	}
	q := url.Values{"limit": {"100"}}
	if !full {
		q.Set("since", strconv.FormatInt(since, 10))
	}
	if until > 0 {
		q.Set("until", strconv.FormatInt(until, 10))
	}
	if afterTime > 0 {
		q.Set("after_time", strconv.FormatInt(afterTime, 10))
		q.Set("after_repo_id", strconv.FormatInt(afterRepo, 10))
	}
	var out SitesResponse
	if err := c.doJSON(ctx, http.MethodGet, endpoint+"?"+q.Encode(), nil, &out); err != nil {
		return out, err
	}
	return out, nil
}

// DownloadContent verifies and writes the current compressed artifact.
func (c *Client) DownloadContent(ctx context.Context, repoID int64, digest string, maxBytes int64, dst io.Writer) error {
	if !artifact.ValidDigest(digest) || maxBytes <= 0 {
		return ErrInvalidContent
	}
	endpoint := path.Join("/api/internal/pages/sites", strconv.FormatInt(repoID, 10), "content", digest)
	req, err := c.request(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return readAPIError(resp)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return err
	}
	if n > maxBytes {
		return fmt.Errorf("%w: content archive exceeds %d bytes", ErrInvalidContent, maxBytes)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != digest {
		return fmt.Errorf("content digest mismatch: got %s", got)
	}
	return nil
}

// ReportResult submits the actual local deployment state.
func (c *Client) ReportResult(ctx context.Context, result DeploymentResult) error {
	return c.doJSON(ctx, http.MethodPost, "/api/internal/pages/results", result, nil)
}

func (c *Client) request(ctx context.Context, method, endpoint string, body any) (*http.Request, error) {
	parsed, err := url.ParseRequestURI(endpoint)
	if err != nil || parsed.Path == "" || parsed.Host != "" || parsed.Scheme != "" {
		return nil, fmt.Errorf("invalid internal endpoint %q", endpoint)
	}
	u := *c.base
	u.Path = path.Join(strings.TrimSuffix(c.base.Path, "/"), parsed.Path)
	u.RawQuery = parsed.RawQuery
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept-Encoding", "identity")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (c *Client) doJSON(ctx context.Context, method, endpoint string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := c.request(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil && resp.StatusCode != http.StatusNoContent || out != nil && resp.StatusCode != http.StatusOK {
		return readAPIError(resp)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(out)
}

func readAPIError(resp *http.Response) error {
	var v struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1*1024*1024)).Decode(&v)
	if v.Code == "" {
		v.Code = resp.Status
	}
	retry := time.Duration(0)
	if raw := resp.Header.Get("Retry-After"); raw != "" {
		if n, e := strconv.ParseInt(raw, 10, 32); e == nil && n > 0 {
			retry = time.Duration(n) * time.Second
		} else if when, e := http.ParseTime(raw); e == nil {
			retry = max(0, time.Until(when))
		}
	}
	return &APIError{Code: v.Code, Retry: retry}
}

var ErrInvalidContent = errors.New("invalid artifact content")

// IsCode reports whether an API response carries the given protocol code.
func IsCode(err error, code string) bool {
	var api *APIError
	return errors.As(err, &api) && api.Code == code
}
