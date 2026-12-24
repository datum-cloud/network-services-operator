/*
Copyright © 2026 Datum Technology, Inc. All rights reserved.

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/

// Package identifier allocates the VPC and VPC attachment identifiers the
// galactic data plane keys on. Identifiers are generated as hex and published
// as base62, which is what keeps a kernel interface name inside 15 characters.
package identifier

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"github.com/kenshaw/baseconv"
)

const (
	// MaxVPC is the largest VPC identifier: 48 bits, nine base62 characters.
	MaxVPC uint64 = 0xFFFFFFFFFFFF

	// MaxVPCAttachment is the largest attachment identifier: 16 bits, three
	// base62 characters.
	MaxVPCAttachment uint64 = 0xFFFF

	// ProxyAttachmentBandStart is the first attachment identifier proxies probe
	// from. Workload derivation is unchanged and can land here too.
	ProxyAttachmentBandStart uint64 = 0xFC00

	ProxyAttachmentBandSize = MaxVPCAttachment - ProxyAttachmentBandStart
)

// Hex renders value as a zero-padded hex string wide enough to hold max.
// Zero and max are reserved.
func Hex(value, max uint64) (string, error) {
	if value == 0 || value == max {
		return "", fmt.Errorf("%d is a reserved identifier value", value)
	}
	if value > max {
		return "", fmt.Errorf("%d exceeds the maximum identifier value %d", value, max)
	}
	return fmt.Sprintf("%0*x", len(strconv.FormatUint(max, 16)), value), nil
}

// HexToBase62 converts a hex identifier to the base62 form the CNI chain reads.
func HexToBase62(value string) (string, error) {
	return baseconv.Convert(strings.ToLower(value), baseconv.DigitsHex, baseconv.Digits62)
}

// VPCBase62 renders a VPC identifier in base62, with the reserved-value guards
// and the width that keeps a kernel interface name inside fifteen characters.
func VPCBase62(value uint64) (string, error) {
	hex, err := Hex(value, MaxVPC)
	if err != nil {
		return "", err
	}
	return HexToBase62(hex)
}

// VPCAttachmentBase62For derives an attachment identifier in base62 from seed.
// The same seed and attempt always yield the same identifier, and each attempt
// yields an independent candidate for probing past a collision.
func VPCAttachmentBase62For(seed string, attempt int) (string, error) {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d", seed, attempt))
	value := binary.BigEndian.Uint64(sum[:8])%(MaxVPCAttachment-1) + 1
	hex, err := Hex(value, MaxVPCAttachment)
	if err != nil {
		return "", err
	}
	return HexToBase62(hex)
}

// ProxyAttachmentBase62For derives a proxy attachment identifier in base62 from
// seed, inside the proxy band. Each attempt yields the next band value,
// wrapping, so probing visits the whole band.
func ProxyAttachmentBase62For(seed string, attempt int) (string, error) {
	sum := sha256.Sum256([]byte(seed))
	offset := (binary.BigEndian.Uint64(sum[:8]) + uint64(attempt)) % ProxyAttachmentBandSize
	hex, err := Hex(ProxyAttachmentBandStart+offset, MaxVPCAttachment)
	if err != nil {
		return "", err
	}
	return HexToBase62(hex)
}

// Base62ToHex converts a base62 identifier to lower-case hex.
func Base62ToHex(value string) (string, error) {
	return baseconv.Convert(value, baseconv.Digits62, baseconv.DigitsHex)
}

// ProxyGatewayAddress derives the candidate gateway address of the proxy on
// node in the VPC from prefix. The same inputs always yield the same address,
// and each attempt yields an independent candidate.
func ProxyGatewayAddress(prefix netip.Prefix, vpc, node string, attempt int) (netip.Addr, error) {
	if !prefix.IsValid() || !prefix.Addr().Is6() {
		return netip.Addr{}, fmt.Errorf("gateway prefix %q is not an IPv6 prefix", prefix)
	}
	hostBits := 128 - prefix.Bits()
	if hostBits < 2 {
		return netip.Addr{}, fmt.Errorf("gateway prefix %s leaves no room for host addresses", prefix)
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d", vpc, node, attempt))
	raw := prefix.Masked().Addr().As16()
	for bit := range hostBits {
		if (sum[bit/8]>>(bit%8))&1 == 1 {
			index := 127 - bit
			raw[index/8] |= 1 << (7 - index%8)
		}
	}
	address := netip.AddrFrom16(raw)
	if address == prefix.Masked().Addr() {
		raw[15] |= 1
		address = netip.AddrFrom16(raw)
	}
	return address, nil
}

// AllocateProxyGatewayAddress returns the first candidate for the proxy on node
// in the VPC that is not in taken.
func AllocateProxyGatewayAddress(
	prefix netip.Prefix, vpc, node string, taken map[netip.Addr]struct{}, maxAttempts int,
) (netip.Addr, error) {
	for attempt := range maxAttempts {
		candidate, err := ProxyGatewayAddress(prefix, vpc, node, attempt)
		if err != nil {
			return netip.Addr{}, err
		}
		if _, used := taken[candidate]; !used {
			return candidate, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("no unused gateway address in %s for VPC %s after %d attempts",
		prefix, vpc, maxAttempts)
}

var tenantIdentifierPattern = regexp.MustCompile(`^([A-Za-z0-9]{1,9})-([A-Za-z0-9]+)$`)

func ParseTenantIdentifier(id string) (vpc, vpcAttachment string, ok bool) {
	match := tenantIdentifierPattern.FindStringSubmatch(id)
	if match == nil {
		return "", "", false
	}
	return match[1], match[2], true
}
