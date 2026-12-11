// SPDX-License-Identifier: AGPL-3.0-only

package addressrange

import (
	"net/netip"
	"strconv"
	"strings"
)

type Range struct {
	Prefix netip.Prefix
	Name   string
}

var NonPublic = []Range{
	{netip.MustParsePrefix("0.0.0.0/8"), "unspecified"},
	{netip.MustParsePrefix("10.0.0.0/8"), "private"},
	{netip.MustParsePrefix("100.64.0.0/10"), "carrier-grade NAT"},
	{netip.MustParsePrefix("127.0.0.0/8"), "loopback"},
	{netip.MustParsePrefix("169.254.0.0/16"), "link-local"},
	{netip.MustParsePrefix("172.16.0.0/12"), "private"},
	{netip.MustParsePrefix("192.0.0.0/24"), "IETF protocol assignments"},
	{netip.MustParsePrefix("192.0.2.0/24"), "documentation"},
	{netip.MustParsePrefix("192.168.0.0/16"), "private"},
	{netip.MustParsePrefix("198.18.0.0/15"), "benchmarking"},
	{netip.MustParsePrefix("198.51.100.0/24"), "documentation"},
	{netip.MustParsePrefix("203.0.113.0/24"), "documentation"},
	{netip.MustParsePrefix("224.0.0.0/4"), "multicast"},
	{netip.MustParsePrefix("240.0.0.0/4"), "reserved"},
	{netip.MustParsePrefix("::/128"), "unspecified"},
	{netip.MustParsePrefix("::1/128"), "loopback"},
	{netip.MustParsePrefix("::/96"), "IPv4-compatible"},
	{netip.MustParsePrefix("::ffff:0:0/96"), "IPv4-mapped"},
	{netip.MustParsePrefix("100::/64"), "discard-only"},
	{netip.MustParsePrefix("2001::/32"), "Teredo"},
	{netip.MustParsePrefix("2001:db8::/32"), "documentation"},
	{netip.MustParsePrefix("2002::/16"), "6to4"},
	{netip.MustParsePrefix("fc00::/7"), "unique local"},
	{netip.MustParsePrefix("fe80::/10"), "link-local"},
	{netip.MustParsePrefix("fec0::/10"), "site-local"},
	{netip.MustParsePrefix("ff00::/8"), "multicast"},
}

var (
	NAT64         = Range{netip.MustParsePrefix("64:ff9b::/96"), "NAT64"}
	LocalUseNAT64 = Range{netip.MustParsePrefix("64:ff9b:1::/48"), "local-use NAT64"}

	LocalUseNAT64Translation = netip.MustParsePrefix("64:ff9b:1::/96")
)

func NAT64TranslationPrefixes() []netip.Prefix {
	return []netip.Prefix{NAT64.Prefix, LocalUseNAT64Translation}
}

// Refused reports the non-public range that contains addr, and is the only
// non-public-address policy for tenant-facing paths. Every path calls it:
// admission in internal/validation (validateExternalHost, for Backend,
// EndpointSlice and HTTPProxy upstreams) and the internal/controller gateway
// EndpointSlice refusal, domain verification, iroh DNS publication and
// backend-address report. A NAT64 address is judged by the IPv4 address it
// embeds. The Envoy upstream guard in internal/extensionserver embeds each IPv4
// range of NonPublic into NAT64TranslationPrefixes (embedIPv4) rather than
// adding a translation prefix whole, so a change here must change it too.
func Refused(addr netip.Addr) (Range, bool) {
	addr = addr.WithZone("")
	for _, p := range NAT64TranslationPrefixes() {
		if p.Contains(addr) {
			b := addr.As16()
			return nonPublicOf(netip.AddrFrom4([4]byte(b[12:])))
		}
	}
	if LocalUseNAT64.Prefix.Contains(addr) {
		return LocalUseNAT64, true
	}
	return nonPublicOf(addr)
}

// RefusedHost applies Refused to an address as a resource spells it. A trailing
// dot and a legacy IPv4 spelling are accepted, and a spelling that is not an
// address is not refused.
func RefusedHost(host string) (Range, bool) {
	name := strings.TrimSuffix(host, ".")
	addr, err := netip.ParseAddr(name)
	if err != nil {
		legacy, ok := ParseLegacyIPv4(name)
		if !ok {
			return Range{}, false
		}
		addr = legacy
	}
	return Refused(addr)
}

func nonPublicOf(addr netip.Addr) (Range, bool) {
	addr = addr.WithZone("")
	for _, r := range NonPublic {
		if r.Prefix.Contains(addr) {
			return r, true
		}
	}
	return Range{}, false
}

// ParseLegacyIPv4 parses an IPv4 address in a non-canonical spelling, such as
// 127.1, 2130706433 or 0177.0.0.1.
func ParseLegacyIPv4(name string) (netip.Addr, bool) {
	parts := strings.Split(name, ".")
	if len(parts) > 4 {
		return netip.Addr{}, false
	}

	values := make([]uint64, len(parts))
	for i, part := range parts {
		v, ok := parseLegacyIPv4Part(part)
		if !ok {
			return netip.Addr{}, false
		}
		values[i] = v
	}

	last := len(values) - 1
	for _, v := range values[:last] {
		if v > 0xff {
			return netip.Addr{}, false
		}
	}
	if values[last] >= 1<<(8*(4-last)) {
		return netip.Addr{}, false
	}

	var ip uint64
	for i, v := range values[:last] {
		ip |= v << (8 * (3 - i))
	}
	ip |= values[last]

	return netip.AddrFrom4([4]byte{byte(ip >> 24), byte(ip >> 16), byte(ip >> 8), byte(ip)}), true
}

func parseLegacyIPv4Part(part string) (uint64, bool) {
	if part == "" {
		return 0, false
	}
	digits, base := part, 10
	switch {
	case len(part) > 2 && (part[:2] == "0x" || part[:2] == "0X"):
		digits, base = part[2:], 16
	case len(part) > 1 && part[0] == '0':
		digits, base = part[1:], 8
	}
	v, err := strconv.ParseUint(digits, base, 32)
	if err != nil {
		return 0, false
	}
	return v, true
}
