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

package identifier

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net/netip"
	"strconv"
	"testing"
)

func inProxyBand(t *testing.T, base62 string) bool {
	t.Helper()
	raw, err := Base62ToHex(base62)
	if err != nil {
		t.Fatal(err)
	}
	value, err := strconv.ParseUint(raw, 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	return value >= ProxyAttachmentBandStart && value < MaxVPCAttachment
}

func TestWorkloadDerivationIsUnchanged(t *testing.T) {
	got, err := VPCAttachmentBase62For("tenant/nic-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("tenant/nic-1\x000"))
	value := binary.BigEndian.Uint64(sum[:8])%(MaxVPCAttachment-1) + 1
	hex, err := Hex(value, MaxVPCAttachment)
	if err != nil {
		t.Fatal(err)
	}
	want, err := HexToBase62(hex)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("workload identifier = %q, want %q", got, want)
	}
}

func TestProxyIdentifiersStayInTheProxyBand(t *testing.T) {
	seen := map[string]struct{}{}
	for attempt := range int(ProxyAttachmentBandSize) {
		id, err := ProxyAttachmentBase62For("edge/proxy", attempt)
		if err != nil {
			t.Fatal(err)
		}
		if !inProxyBand(t, id) {
			t.Fatalf("proxy identifier %q is outside the band", id)
		}
		seen[id] = struct{}{}
	}
	if uint64(len(seen)) != ProxyAttachmentBandSize {
		t.Errorf("probing visited %d identifiers, want the whole band of %d", len(seen), ProxyAttachmentBandSize)
	}
}

func TestProxyGatewayAddressIsStableAndInsidePrefix(t *testing.T) {
	prefix := netip.MustParsePrefix("fd00:db8:1::/64")
	first, err := ProxyGatewayAddress(prefix, "vpc", "node", 0)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := ProxyGatewayAddress(prefix, "vpc", "node", 0)
	if first != again || !prefix.Contains(first) {
		t.Errorf("address %s unstable or outside %s", first, prefix)
	}
	if next, _ := ProxyGatewayAddress(prefix, "vpc", "node", 1); next == first {
		t.Errorf("attempts yield the same address")
	}
}

func TestAllocateProxyGatewayAddressSkipsCollisions(t *testing.T) {
	prefix := netip.MustParsePrefix("fd00:db8:1::/64")
	forced, _ := ProxyGatewayAddress(prefix, "vpc", "node", 0)
	got, err := AllocateProxyGatewayAddress(prefix, "vpc", "node", map[netip.Addr]struct{}{forced: {}}, 8)
	if err != nil {
		t.Fatal(err)
	}
	if got == forced {
		t.Errorf("allocated the colliding address %s", got)
	}
}

func TestAllocateProxyGatewayAddressInATinyPrefixNeverRepeats(t *testing.T) {
	prefix := netip.MustParsePrefix("fd00:db8:1::/126")
	taken := map[netip.Addr]struct{}{}
	for i := range 3 {
		addr, err := AllocateProxyGatewayAddress(prefix, "vpc", fmt.Sprintf("node-%d", i), taken, 256)
		if err != nil {
			t.Fatal(err)
		}
		if _, dup := taken[addr]; dup {
			t.Fatalf("address %s allocated twice", addr)
		}
		taken[addr] = struct{}{}
	}
}
