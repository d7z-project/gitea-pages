package script

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
)

func TestRestrictedDialContext(t *testing.T) {
	cfg := FetchConfig{BlockPrivateNetwork: true}
	first, second := netip.MustParseAddr("203.0.113.10"), netip.MustParseAddr("203.0.113.11")
	private := netip.MustParseAddr("10.0.0.5")
	dnsErr := errors.New("dns failed")
	for _, tc := range []struct {
		name               string
		ips                []netip.Addr
		lookupErr, wantErr error
		wantDials          []string
	}{
		{name: "public fallback", ips: []netip.Addr{private, first, second}, wantDials: []string{"203.0.113.10:443", "203.0.113.11:443"}},
		{name: "private addresses", ips: []netip.Addr{private, netip.MustParseAddr("127.0.0.1")}, wantErr: errFetchTargetIPNotAllowed},
		{name: "resolver failure", lookupErr: dnsErr, wantErr: dnsErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dials []string
			dial := restrictedDialContext(cfg, func(context.Context, string, string) ([]netip.Addr, error) {
				return tc.ips, tc.lookupErr
			}, func(_ context.Context, _, addr string) (net.Conn, error) {
				dials = append(dials, addr)
				if len(dials) == 1 {
					return nil, errors.New("first address unavailable")
				}
				return nil, nil
			})
			_, err := dial(t.Context(), "tcp", "example.test:443")
			if !errors.Is(err, tc.wantErr) || !slices.Equal(dials, tc.wantDials) {
				t.Fatalf("dialed %v, error %v", dials, err)
			}
		})
	}
}
