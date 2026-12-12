package httpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveRequestInfo(t *testing.T) {
	for _, test := range []struct {
		name, peer, trusted string
		headers             http.Header
		want                RequestInfo
	}{
		{
			name: "untrusted peer", peer: "198.51.100.20:1234", trusted: "127.0.0.1",
			headers: http.Header{"X-Forwarded-For": {"203.0.113.10"}, "X-Forwarded-Proto": {"https"}},
			want:    RequestInfo{ClientIP: "198.51.100.20", Scheme: "http", Host: "example.com"},
		},
		{
			name: "IPv4 chain", peer: "10.0.0.2:1234", trusted: "10.0.0.0/8",
			headers: http.Header{"X-Forwarded-For": {"198.51.100.10, 10.0.0.1"}, "X-Forwarded-Proto": {"https"}},
			want:    RequestInfo{ClientIP: "198.51.100.10", Scheme: "https", Host: "example.com"},
		},
		{
			name: "IPv6 chain", peer: "[2001:db8:1::2]:1234", trusted: "2001:db8:1::/48",
			headers: http.Header{"X-Forwarded-For": {"[2001:db8:feed::10]:4321, 2001:db8:1::1"}, "X-Forwarded-Proto": {"https"}},
			want:    RequestInfo{ClientIP: "2001:db8:feed::10", Scheme: "https", Host: "example.com"},
		},
		{
			name: "Forwarded header", peer: "[2001:db8:1::2]:1234", trusted: "2001:db8:1::/48",
			headers: http.Header{"Forwarded": {`for="[2001:db8:feed::10]";proto=https;host="pages.example", for="[2001:db8:1::1]"`}},
			want:    RequestInfo{ClientIP: "2001:db8:feed::10", Scheme: "https", Host: "pages.example"},
		},
		{
			name: "fallback to a complete forwarded chain", peer: "127.0.0.1:1234", trusted: "127.0.0.1/32",
			headers: http.Header{
				"Forwarded": {"proto=https"}, "X-Forwarded-For": {"198.51.100.10"},
				"X-Forwarded-Proto": {"http"}, "X-Forwarded-Host": {"proxy.example"},
			},
			want: RequestInfo{ClientIP: "198.51.100.10", Scheme: "http", Host: "proxy.example"},
		},
		{
			name: "mapped IPv6 peer and prefix", peer: "[::ffff:127.0.0.1]:1234", trusted: "::ffff:127.0.0.1/128",
			headers: http.Header{"X-Forwarded-For": {"203.0.113.10"}, "X-Forwarded-Proto": {"https"}},
			want:    RequestInfo{ClientIP: "203.0.113.10", Scheme: "https", Host: "example.com"},
		},
		{
			name: "mapped IPv6 peer and IPv4 prefix", peer: "[::ffff:127.0.0.1]:1234", trusted: "127.0.0.1/32",
			headers: http.Header{"Forwarded": {"for=203.0.113.10;proto=https"}},
			want:    RequestInfo{ClientIP: "203.0.113.10", Scheme: "https", Host: "example.com"},
		},
		{
			name: "invalid forwarding token falls back to real IP", peer: "127.0.0.1:1234", trusted: "127.0.0.1",
			headers: http.Header{"X-Forwarded-For": {"unknown"}, "X-Real-Ip": {"fe80::1%eth0"}},
			want:    RequestInfo{ClientIP: "fe80::1%eth0", Scheme: "http", Host: "example.com"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy, err := NewTrustedProxyPolicy([]string{test.trusted})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodGet, "http://example.com/test", nil)
			request.RemoteAddr = test.peer
			request.Header = test.headers
			assert.Equal(t, test.want, ResolveRequestInfo(request, policy))
		})
	}
}
