// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"

	networkingv1alpha1 "go.datum.net/network-services-operator/api/v1alpha1"
	"go.datum.net/network-services-operator/internal/config"
	"go.datum.net/network-services-operator/internal/connectorbinding"
)

// Real iroh public key from iroh-base/src/key.rs SecretKey.public, chosen
// because it has a known z32 form we can pin against.
const (
	testEndpointHex = "f120d52e42bfcee750508baf28900acac85ad3f397ab4bb653b32be505c32d39"
	testEndpointZ32 = "6ropkm1nz98qqwnotqz1tryk3mrfiw9u16iwzp1usci6kbqdfwho"

	// multicluster-runtime cluster names start with "/" — set the test
	// vector that way so the label encoding is exercised.
	testClusterName        = "/test-project-staging"
	testClusterNameEncoded = "cluster-_test-project-staging"
	testConnectorUID       = "00000000-0000-0000-0000-000000000abc"

	testRelayURL = "https://relay.example.com"
	testDocIPv4  = "192.0.2.1"
	testDocIPv6  = "2001:db8::1"

	testPublicIPv4 = "1.1.1.1"
	testPublicIPv6 = "2606:4700:4700::1111"
)

func newReconciler() *IrohDNSReconciler {
	return &IrohDNSReconciler{
		Config: config.NetworkServicesOperator{
			Connector: config.ConnectorConfig{
				Iroh: config.IrohConnectorConfig{
					DNSEnabled:   true,
					RecordPrefix: "_iroh",
					RecordSuffix: "connectors",
					TTLSeconds:   30,
					DNSZoneRef: config.IrohDNSZoneRef{
						Namespace: "datum-dns",
						Name:      "datumconnect-net",
					},
				},
			},
		},
	}
}

func newConnector(pk *networkingv1alpha1.ConnectorConnectionDetailsPublicKey) *networkingv1alpha1.Connector {
	c := &networkingv1alpha1.Connector{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "edge-1",
			Namespace: "default",
			UID:       types.UID(testConnectorUID),
		},
		Spec: networkingv1alpha1.ConnectorSpec{
			ConnectorClassName: "datum-connect",
		},
	}
	if pk != nil {
		c.Status.ConnectionDetails = &networkingv1alpha1.ConnectorConnectionDetails{
			Type:      networkingv1alpha1.PublicKeyConnectorConnectionType,
			PublicKey: pk,
		}
	}
	return c
}

func txtContents(drs *dnsv1alpha1.DNSRecordSet) []string {
	contents := make([]string, 0, len(drs.Spec.Records))
	for _, rec := range drs.Spec.Records {
		contents = append(contents, rec.TXT.Content)
	}
	return contents
}

func TestBuildDesiredRecordSet_StatusGating(t *testing.T) {
	tests := []struct {
		name string
		pk   *networkingv1alpha1.ConnectorConnectionDetailsPublicKey
		want bool
	}{
		{name: "no connection details", pk: nil, want: false},
		{name: "no public key data — empty struct", pk: &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{}, want: false},
		{
			name: "id without relay or addresses",
			pk:   &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{Id: testEndpointHex},
			want: false,
		},
		{
			name: "id with relay only — publishes",
			pk: &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
				Id:        testEndpointHex,
				HomeRelay: testRelayURL,
			},
			want: true,
		},
		{
			name: "id with addresses only — publishes",
			pk: &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
				Id:        testEndpointHex,
				Addresses: []networkingv1alpha1.PublicKeyConnectorAddress{{Address: testPublicIPv4, Port: 8080}},
			},
			want: true,
		},
		{
			name: "id with private addresses only — does not publish",
			pk: &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
				Id:        testEndpointHex,
				Addresses: []networkingv1alpha1.PublicKeyConnectorAddress{{Address: "192.168.1.10", Port: 8080}},
			},
			want: false,
		},
		{
			name: "id with both — publishes",
			pk: &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
				Id:        testEndpointHex,
				HomeRelay: testRelayURL,
				Addresses: []networkingv1alpha1.PublicKeyConnectorAddress{{Address: testPublicIPv4, Port: 8080}},
			},
			want: true,
		},
	}

	r := newReconciler()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, ok, err := r.buildDesiredRecordSet(testClusterName, newConnector(tt.pk))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ok != tt.want {
				t.Fatalf("ok = %v, want %v", ok, tt.want)
			}
		})
	}
}

func TestBuildDesiredRecordSet_RecordContents(t *testing.T) {
	r := newReconciler()
	conn := newConnector(&networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
		Id:        testEndpointHex,
		HomeRelay: testRelayURL,
		Addresses: []networkingv1alpha1.PublicKeyConnectorAddress{
			{Address: testPublicIPv4, Port: 8080},
			{Address: testPublicIPv6, Port: 9090},
		},
	})

	drs, ok, err := r.buildDesiredRecordSet(testClusterName, conn)
	if err != nil || !ok {
		t.Fatalf("buildDesiredRecordSet failed: ok=%v err=%v", ok, err)
	}

	// DNSRecordSet name is keyed by z32 endpoint id (one record per
	// endpoint, not per Connector UID) — see claim-based ownership design.
	wantName := "iroh-" + testEndpointZ32
	if drs.Name != wantName {
		t.Errorf("Name = %q, want %q", drs.Name, wantName)
	}
	if drs.Namespace != "datum-dns" {
		t.Errorf("Namespace = %q, want %q", drs.Namespace, "datum-dns")
	}
	if drs.Spec.RecordType != dnsv1alpha1.RRTypeTXT {
		t.Errorf("RecordType = %q, want %q", drs.Spec.RecordType, dnsv1alpha1.RRTypeTXT)
	}
	if drs.Spec.DNSZoneRef.Name != "datumconnect-net" {
		t.Errorf("DNSZoneRef.Name = %q, want %q", drs.Spec.DNSZoneRef.Name, "datumconnect-net")
	}

	wantRecordName := "_iroh." + testEndpointZ32 + ".connectors"
	// One TXT entry per attribute: relay + one addr per direct address.
	// iroh's parser SocketAddr::from_str(value) drops anything that isn't
	// exactly one socket address, so we cannot pack multiple addrs into
	// one space-separated value.
	if len(drs.Spec.Records) != 3 {
		t.Fatalf("Records count = %d, want 3 (relay + 2× addr)", len(drs.Spec.Records))
	}
	gotContents := txtContents(drs)
	wantContents := []string{
		"relay=https://relay.example.com",
		"addr=1.1.1.1:8080",
		"addr=[2606:4700:4700::1111]:9090",
	}
	for i := range gotContents {
		if gotContents[i] != wantContents[i] {
			t.Errorf("Records[%d].TXT.Content = %q, want %q", i, gotContents[i], wantContents[i])
		}
		if drs.Spec.Records[i].Name != wantRecordName {
			t.Errorf("Records[%d].Name = %q, want %q", i, drs.Spec.Records[i].Name, wantRecordName)
		}
		if drs.Spec.Records[i].TTL == nil || *drs.Spec.Records[i].TTL != 30 {
			t.Errorf("Records[%d].TTL = %v, want 30", i, drs.Spec.Records[i].TTL)
		}
	}

	// Labels track the claim and the owner Connector identity. The watch
	// on downstream DNSRecordSet uses these to enqueue the owner on changes.
	for k, v := range map[string]string{
		"app.kubernetes.io/managed-by": irohDNSManagedByLabelValue,
		irohDNSClaimedByUIDLabel:       testConnectorUID,
		irohDNSConnectorClusterLabel:   testClusterNameEncoded,
		irohDNSConnectorNamespaceLabel: conn.Namespace,
		irohDNSConnectorNameLabel:      conn.Name,
	} {
		if drs.Labels[k] != v {
			t.Errorf("label %q = %q, want %q", k, drs.Labels[k], v)
		}
	}
}

func TestEncodeDecodeIrohClusterLabel(t *testing.T) {
	// Modern (slash-less) cluster names round-trip exactly.
	for _, want := range []string{"", "test-project-staging", "zachs-project-z5pegw", "plain-no-slashes"} {
		t.Run("roundtrip/"+want, func(t *testing.T) {
			if got := decodeIrohClusterLabel(encodeIrohClusterLabel(want)); got != want {
				t.Errorf("round-trip mismatch: encode(%q) -> decode = %q", want, got)
			}
		})
	}

	// Labels written before #196 carried a leading slash; decode strips it so
	// they resolve to the slash-less name the provider now engages.
	for label, want := range map[string]string{
		"cluster-_test-project-staging": "test-project-staging",
		"cluster-_zachs-project-z5pegw": "zachs-project-z5pegw",
	} {
		t.Run("legacy/"+label, func(t *testing.T) {
			if got := decodeIrohClusterLabel(label); got != want {
				t.Errorf("decodeIrohClusterLabel(%q) = %q, want %q", label, got, want)
			}
		})
	}
}

func TestBuildDesiredRecordSet_RelayOnlyOmitsAddrEntry(t *testing.T) {
	r := newReconciler()
	conn := newConnector(&networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
		Id:        testEndpointHex,
		HomeRelay: testRelayURL,
	})

	drs, _, err := r.buildDesiredRecordSet(testClusterName, conn)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(drs.Spec.Records) != 1 {
		t.Fatalf("Records count = %d, want 1 (relay only)", len(drs.Spec.Records))
	}
	if drs.Spec.Records[0].TXT.Content != "relay=https://relay.example.com" {
		t.Errorf("Content = %q", drs.Spec.Records[0].TXT.Content)
	}
}

func TestBuildDesiredRecordSet_PublishesOnlyPublicAddresses(t *testing.T) {
	tests := []struct {
		name      string
		relay     string
		addresses []networkingv1alpha1.PublicKeyConnectorAddress
		want      []string
	}{
		{
			name: "a private address beside a public one",
			addresses: []networkingv1alpha1.PublicKeyConnectorAddress{
				{Address: "192.168.1.10", Port: 7000},
				{Address: testPublicIPv4, Port: 7000},
			},
			want: []string{"addr=1.1.1.1:7000"},
		},
		{
			name:  "only private addresses, with a relay",
			relay: testRelayURL,
			addresses: []networkingv1alpha1.PublicKeyConnectorAddress{
				{Address: "10.0.0.5", Port: 7000},
				{Address: "100.64.0.1", Port: 7000},
				{Address: "fd12:3456::1", Port: 7000},
				{Address: "fe80::1", Port: 7000},
			},
			want: []string{"relay=https://relay.example.com"},
		},
		{
			name: "NAT64 addresses are judged as the gateway judges a backend",
			addresses: []networkingv1alpha1.PublicKeyConnectorAddress{
				{Address: "64:ff9b::a00:5", Port: 7000},
				{Address: "64:ff9b:1:2::1", Port: 7000},
				{Address: "64:ff9b::101:101", Port: 7000},
			},
			want: []string{"addr=[64:ff9b::101:101]:7000"},
		},
		{
			name: "a value that is not an IP address",
			addresses: []networkingv1alpha1.PublicKeyConnectorAddress{
				{Address: "not-an-ip", Port: 7000},
				{Address: testPublicIPv6, Port: 7000},
			},
			want: []string{"addr=[2606:4700:4700::1111]:7000"},
		},
	}

	r := newReconciler()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := newConnector(&networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
				Id:        testEndpointHex,
				HomeRelay: tt.relay,
				Addresses: tt.addresses,
			})

			drs, ok, err := r.buildDesiredRecordSet(testClusterName, conn)
			if err != nil || !ok {
				t.Fatalf("buildDesiredRecordSet failed: ok=%v err=%v", ok, err)
			}
			if got := txtContents(drs); !slices.Equal(got, tt.want) {
				t.Errorf("TXT contents = %q, want %q", got, tt.want)
			}
		})
	}
}

func (f *irohBindingFixture) report(t *testing.T, relay string, addresses ...networkingv1alpha1.PublicKeyConnectorAddress) {
	t.Helper()
	var c networkingv1alpha1.Connector
	require.NoError(t, f.upstream.Get(context.Background(), client.ObjectKeyFromObject(f.connector), &c))
	c.Status.ConnectionDetails.PublicKey.HomeRelay = relay
	c.Status.ConnectionDetails.PublicKey.Addresses = addresses
	require.NoError(t, f.upstream.Status().Update(context.Background(), &c))
}

func TestIrohDNSReconcile_PublishesOnlyPublicAddresses(t *testing.T) {
	ours := map[string]string{irohDNSClaimedByUIDLabel: testConnectorUID}
	tests := []struct {
		name        string
		held        map[string]string
		relay       string
		addresses   []networkingv1alpha1.PublicKeyConnectorAddress
		wantRecord  []string
		wantReason  string
		wantMessage string
	}{
		{
			name:  "a relay and a public address keep the record, without the private address",
			held:  ours,
			relay: testRelayURL,
			addresses: []networkingv1alpha1.PublicKeyConnectorAddress{
				{Address: "192.168.1.10", Port: 7000},
				{Address: testPublicIPv4, Port: 7000},
			},
			wantRecord:  []string{"relay=https://relay.example.com", "addr=1.1.1.1:7000"},
			wantReason:  connectorReasonIrohOwner,
			wantMessage: "Owns iroh DNS record.",
		},
		{
			name:        "a relay and only private addresses keep the record with the relay alone",
			held:        ours,
			relay:       testRelayURL,
			addresses:   []networkingv1alpha1.PublicKeyConnectorAddress{{Address: "10.0.0.5", Port: 7000}},
			wantRecord:  []string{"relay=https://relay.example.com"},
			wantReason:  connectorReasonIrohOwner,
			wantMessage: "Owns iroh DNS record.",
		},
		{
			name: "only the public address reaches the record",
			addresses: []networkingv1alpha1.PublicKeyConnectorAddress{
				{Address: "192.168.1.10", Port: 7000},
				{Address: "100.64.0.1", Port: 7000},
				{Address: "169.254.1.1", Port: 7000},
				{Address: "fe80::1", Port: 7000},
				{Address: "127.0.0.1", Port: 7000},
				{Address: testPublicIPv4, Port: 7000},
			},
			wantRecord:  []string{"addr=1.1.1.1:7000"},
			wantReason:  connectorReasonIrohOwner,
			wantMessage: "Owns iroh DNS record.",
		},
		{
			name: "no relay and only private addresses release the record it holds",
			held: ours,
			addresses: []networkingv1alpha1.PublicKeyConnectorAddress{
				{Address: "192.168.1.10", Port: 7000},
				{Address: "fe80::1", Port: 7000},
			},
			wantReason:  connectorReasonIrohNoPublicAddress,
			wantMessage: irohNoPublicAddressMessage,
		},
		{
			name:        "no relay and only private addresses leave a record another connector holds",
			held:        map[string]string{irohDNSClaimedByUIDLabel: holderUID},
			addresses:   []networkingv1alpha1.PublicKeyConnectorAddress{{Address: "192.168.1.10", Port: 7000}},
			wantRecord:  []string{"relay=https://held.example.com"},
			wantReason:  connectorReasonIrohNoPublicAddress,
			wantMessage: irohNoPublicAddressMessage,
		},
		{
			name:        "no relay and no address stay pending",
			held:        ours,
			wantReason:  connectorReasonIrohPending,
			wantMessage: irohPendingMessage,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newIrohBindingFixture(t, connectorbinding.Observe, "", tt.held)
			f.report(t, tt.relay, tt.addresses...)
			f.reconcile(t)

			drs, exists := f.record(t)
			if tt.wantRecord == nil {
				assert.False(t, exists, "the record must be released")
			} else {
				require.True(t, exists)
				assert.Equal(t, tt.wantRecord, txtContents(drs))
			}
			cond := f.published(t)
			assert.Equal(t, tt.wantReason, cond.Reason)
			assert.Equal(t, tt.wantMessage, cond.Message)
		})
	}
}

func TestIrohDNSReconcile_ReleasedRecordReturnsWithARelay(t *testing.T) {
	f := newIrohBindingFixture(t, connectorbinding.Observe, "", map[string]string{irohDNSClaimedByUIDLabel: testConnectorUID})
	private := networkingv1alpha1.PublicKeyConnectorAddress{Address: "192.168.1.10", Port: 7000}

	f.report(t, "", private)
	f.reconcile(t)
	_, exists := f.record(t)
	require.False(t, exists, "the record must be released")

	f.report(t, testRelayURL, private)
	f.reconcile(t)
	drs, exists := f.record(t)
	require.True(t, exists, "the record must return with the relay")
	assert.Equal(t, []string{"relay=https://relay.example.com"}, txtContents(drs))
	assert.Equal(t, connectorReasonIrohOwner, f.published(t).Reason)
}

func TestBuildDesiredRecordSet_EmptySuffixPutsRecordsUnderZoneRoot(t *testing.T) {
	r := newReconciler()
	r.Config.Connector.Iroh.RecordSuffix = ""
	conn := newConnector(&networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
		Id:        testEndpointHex,
		HomeRelay: testRelayURL,
	})

	drs, _, err := r.buildDesiredRecordSet(testClusterName, conn)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "_iroh." + testEndpointZ32
	if drs.Spec.Records[0].Name != want {
		t.Errorf("record name = %q, want %q (no trailing suffix)", drs.Spec.Records[0].Name, want)
	}
}

func TestBuildDesiredRecordSet_InvalidEndpointId(t *testing.T) {
	r := newReconciler()
	conn := newConnector(&networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
		Id:        "not-hex",
		HomeRelay: testRelayURL,
	})
	if _, _, err := r.buildDesiredRecordSet(testClusterName, conn); err == nil {
		t.Fatal("expected error for non-hex endpoint id, got nil")
	}
}

// TestBuildDesiredRecordSet_TwoConnectorsSameKeyProduceSameName verifies the
// load-bearing claim-based property: two distinct Connectors that share an
// iroh keypair compute the same DNSRecordSet name. This is what lets the
// claim-based reconciler dedupe them.
func TestBuildDesiredRecordSet_TwoConnectorsSameKeyProduceSameName(t *testing.T) {
	r := newReconciler()
	pk := &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
		Id:        testEndpointHex,
		HomeRelay: testRelayURL,
	}

	a := newConnector(pk)
	a.UID = types.UID("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	a.Name = "edge-a"

	b := newConnector(pk)
	b.UID = types.UID("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
	b.Name = "edge-b"

	drsA, _, err := r.buildDesiredRecordSet("cluster-a", a)
	if err != nil {
		t.Fatalf("buildDesiredRecordSet(a): %v", err)
	}
	drsB, _, err := r.buildDesiredRecordSet("cluster-b", b)
	if err != nil {
		t.Fatalf("buildDesiredRecordSet(b): %v", err)
	}

	if drsA.Name != drsB.Name {
		t.Errorf("expected matching DNSRecordSet name, got A=%q B=%q", drsA.Name, drsB.Name)
	}
	// Each Connector still stamps its own claim and identity labels — the
	// reconciler uses these to detect "is this DNSRecordSet mine".
	if drsA.Labels[irohDNSClaimedByUIDLabel] == drsB.Labels[irohDNSClaimedByUIDLabel] {
		t.Errorf("expected distinct claim labels, got both = %q", drsA.Labels[irohDNSClaimedByUIDLabel])
	}
	if drsA.Labels[irohDNSConnectorClusterLabel] == drsB.Labels[irohDNSConnectorClusterLabel] {
		t.Errorf("expected distinct cluster labels, got both = %q", drsA.Labels[irohDNSConnectorClusterLabel])
	}
}

func TestSortIrohAddresses(t *testing.T) {
	tests := []struct {
		name  string
		addrs []networkingv1alpha1.PublicKeyConnectorAddress
		want  []networkingv1alpha1.PublicKeyConnectorAddress
	}{
		{name: "empty", addrs: nil, want: []networkingv1alpha1.PublicKeyConnectorAddress{}},
		{
			name:  "single ipv4",
			addrs: []networkingv1alpha1.PublicKeyConnectorAddress{{Address: testDocIPv4, Port: 8080}},
			want:  []networkingv1alpha1.PublicKeyConnectorAddress{{Address: testDocIPv4, Port: 8080}},
		},
		{
			name: "input order is normalized — agent may report in any order",
			addrs: []networkingv1alpha1.PublicKeyConnectorAddress{
				{Address: testDocIPv6, Port: 9090},
				{Address: testDocIPv4, Port: 8080},
			},
			want: []networkingv1alpha1.PublicKeyConnectorAddress{
				{Address: testDocIPv4, Port: 8080},
				{Address: testDocIPv6, Port: 9090},
			},
		},
		{
			name: "same address different ports — sorted by port",
			addrs: []networkingv1alpha1.PublicKeyConnectorAddress{
				{Address: testDocIPv4, Port: 9090},
				{Address: testDocIPv4, Port: 8080},
			},
			want: []networkingv1alpha1.PublicKeyConnectorAddress{
				{Address: testDocIPv4, Port: 8080},
				{Address: testDocIPv4, Port: 9090},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sortIrohAddresses(tt.addrs)
			if len(got) != len(tt.want) {
				t.Fatalf("len = %d, want %d", len(got), len(tt.want))
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("sortIrohAddresses[%d] = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// TestSortIrohAddresses_DoesNotMutateInput ensures we don't reorder the
// caller's slice — Connector.Status fields are shared with watchers and
// other reconciler passes.
func TestSortIrohAddresses_DoesNotMutateInput(t *testing.T) {
	original := []networkingv1alpha1.PublicKeyConnectorAddress{
		{Address: testDocIPv6, Port: 9090},
		{Address: testDocIPv4, Port: 8080},
	}
	want := []networkingv1alpha1.PublicKeyConnectorAddress{
		{Address: testDocIPv6, Port: 9090},
		{Address: testDocIPv4, Port: 8080},
	}
	_ = sortIrohAddresses(original)
	for i := range want {
		if original[i] != want[i] {
			t.Fatalf("input was mutated at index %d: got %+v, want %+v", i, original[i], want[i])
		}
	}
}
