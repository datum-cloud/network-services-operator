// SPDX-License-Identifier: AGPL-3.0-only

package addressrange

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRefusedCoversNonPublic(t *testing.T) {
	for _, r := range NonPublic {
		addrs := []netip.Addr{r.Prefix.Addr()}
		if r.Prefix.Bits() < r.Prefix.Addr().BitLen() {
			addrs = append(addrs, r.Prefix.Addr().Next())
		}
		for _, addr := range addrs {
			want, refused := Refused(addr)
			got, hostRefused := RefusedHost(addr.String())
			assert.True(t, refused, "%s must be refused", addr)
			assert.True(t, hostRefused, "%s must be refused by its host spelling", addr)
			assert.Equal(t, want, got, "%s must get one verdict from every entry point", addr)
		}
	}
}

func TestRefused(t *testing.T) {
	tests := []struct {
		addr string
		name string
	}{
		{"10.0.0.5", "private"},
		{"203.0.113.10", "documentation"},
		{"fe80::1%eth0", "link-local"},
		{"::ffff:127.0.0.1", "IPv4-mapped"},
		{"64:ff9b::a00:1", "private"},
		{"64:ff9b::7f00:1", "loopback"},
		{"64:ff9b::a9fe:a9fe", "link-local"},
		{"64:ff9b:1::c000:201", "documentation"},
		{"64:ff9b:1:1::1", "local-use NAT64"},
		{"8.8.8.8", ""},
		{"64:ff9b::808:808", ""},
		{"64:ff9b::101:101", ""},
		{"64:ff9b:1::808:808", ""},
		{"2606:4700::1", ""},
	}
	for _, tc := range tests {
		t.Run(tc.addr, func(t *testing.T) {
			addr := netip.MustParseAddr(tc.addr)
			r, ok := Refused(addr)
			assert.Equal(t, tc.name != "", ok)
			assert.Equal(t, tc.name, r.Name)

			hostRange, hostOK := RefusedHost(tc.addr)
			assert.Equal(t, ok, hostOK)
			assert.Equal(t, r, hostRange)
		})
	}
}

func TestRefusedHost(t *testing.T) {
	tests := []struct {
		host string
		name string
	}{
		{"127.1", "loopback"},
		{"2130706433", "loopback"},
		{"0x7f.0.0.1", "loopback"},
		{"10.0.0.1.", "private"},
		{"::ffff:10.0.0.1", "IPv4-mapped"},
		{"example.com", ""},
		{"", ""},
	}
	for _, tc := range tests {
		t.Run(tc.host, func(t *testing.T) {
			r, ok := RefusedHost(tc.host)
			assert.Equal(t, tc.name != "", ok)
			assert.Equal(t, tc.name, r.Name)
		})
	}
}
