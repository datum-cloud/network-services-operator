// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/config"
	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"
)

func TestEnsureDNSRecordSets_HostnameWithItsOwnZone(t *testing.T) {
	const (
		ns       = "test-ns"
		hostname = "agent.example.com"
	)

	testConfig := config.NetworkServicesOperator{
		Gateway: config.GatewayConfig{
			TargetDomain:         "gateways.test.local",
			EnableDNSIntegration: true,
		},
	}
	unverifiedOwnDomain := newUnverifiedDomain(ns, hostname)
	ownZoneOnOtherNameservers := newDNSZone(ns, "agent-example-com", hostname)
	ownZoneOnOtherNameservers.Status.Nameservers = []string{"ns1.elsewhere.test"}
	parent := []client.Object{newVerifiedDNSZoneDomain(ns, "example.com", true), newDNSZone(ns, "example-com", "example.com")}
	parentDomainOnly := []client.Object{newVerifiedDNSZoneDomain(ns, "example.com", true)}

	cases := []struct {
		name       string
		hostname   string
		objects    []client.Object
		wantZone   string
		wantName   string
		wantType   dnsv1alpha1.RRType
		wantReason string
	}{
		{
			name:       "own zone answers instead of the parent zone",
			hostname:   hostname,
			objects:    append([]client.Object{newVerifiedDNSZoneDomain(ns, hostname, false), newDNSZone(ns, "agent-example-com", hostname)}, parent...),
			wantZone:   "agent-example-com",
			wantName:   "@",
			wantType:   dnsv1alpha1.RRTypeALIAS,
			wantReason: networkingv1alpha.DNSRecordReasonCreated,
		},
		{
			name:       "own zone without a parent zone",
			hostname:   hostname,
			objects:    []client.Object{newVerifiedDNSZoneDomain(ns, hostname, false), newDNSZone(ns, "agent-example-com", hostname)},
			wantZone:   "agent-example-com",
			wantName:   "@",
			wantType:   dnsv1alpha1.RRTypeALIAS,
			wantReason: networkingv1alpha.DNSRecordReasonCreated,
		},
		{
			name:       "own domain without a zone uses the parent zone",
			hostname:   hostname,
			objects:    append([]client.Object{newVerifiedDNSZoneDomain(ns, hostname, false)}, parent...),
			wantZone:   "example-com",
			wantName:   "agent",
			wantType:   dnsv1alpha1.RRTypeALIAS,
			wantReason: networkingv1alpha.DNSRecordReasonCreated,
		},
		{
			name:       "own zone that is not delegated uses the parent zone",
			hostname:   hostname,
			objects:    append([]client.Object{newVerifiedDNSZoneDomain(ns, hostname, false), ownZoneOnOtherNameservers}, parent...),
			wantZone:   "example-com",
			wantName:   "agent",
			wantType:   dnsv1alpha1.RRTypeALIAS,
			wantReason: networkingv1alpha.DNSRecordReasonCreated,
		},
		{
			name:       "wildcard under a zone keeps its record in that zone",
			hostname:   "*." + hostname,
			objects:    append([]client.Object{newVerifiedDNSZoneDomain(ns, hostname, false), newDNSZone(ns, "agent-example-com", hostname)}, parent...),
			wantZone:   "agent-example-com",
			wantName:   "*",
			wantType:   dnsv1alpha1.RRTypeCNAME,
			wantReason: networkingv1alpha.DNSRecordReasonCreated,
		},
		{
			name:       "own unverified domain uses the parent zone",
			hostname:   hostname,
			objects:    append([]client.Object{unverifiedOwnDomain, newDNSZone(ns, "agent-example-com", hostname)}, parent...),
			wantZone:   "example-com",
			wantName:   "agent",
			wantType:   dnsv1alpha1.RRTypeALIAS,
			wantReason: networkingv1alpha.DNSRecordReasonCreated,
		},
		{
			name:       "own undelegated zone does not turn a hostname hosted elsewhere red",
			hostname:   hostname,
			objects:    append([]client.Object{newVerifiedDNSZoneDomain(ns, hostname, false), ownZoneOnOtherNameservers}, parentDomainOnly...),
			wantReason: networkingv1alpha.DNSRecordReasonNotApplicable,
		},
		{
			name:       "own unverified domain does not mask a parent hosted elsewhere",
			hostname:   hostname,
			objects:    append([]client.Object{unverifiedOwnDomain}, parentDomainOnly...),
			wantReason: networkingv1alpha.DNSRecordReasonNotApplicable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := log.IntoContext(context.Background(), zap.New())
			gw := newTestGatewayForDNS(ns, "my-gw")
			objects := []client.Object{gw}
			for _, o := range tc.objects {
				objects = append(objects, o.DeepCopyObject().(client.Object))
			}
			cl := buildFakeUpstreamClientForDNS(newDNSTestScheme(t), objects...)

			statuses, result, _ := newDNSReconciler(testConfig).ensureDNSRecordSets(ctx, cl, gw, []string{tc.hostname})
			require.NoError(t, result.Err)
			require.Len(t, statuses, 1)
			c := apimeta.FindStatusCondition(statuses[0].Conditions, networkingv1alpha.HostnameConditionDNSRecordProgrammed)
			require.NotNil(t, c)
			assert.Equal(t, tc.wantReason, c.Reason)

			var recordSets dnsv1alpha1.DNSRecordSetList
			require.NoError(t, cl.List(ctx, &recordSets, client.InNamespace(ns)))
			if tc.wantZone == "" {
				assert.Empty(t, recordSets.Items)
				return
			}
			require.Len(t, recordSets.Items, 1)
			spec := recordSets.Items[0].Spec
			require.Len(t, spec.Records, 1)
			assert.Equal(t, tc.wantZone, spec.DNSZoneRef.Name)
			assert.Equal(t, tc.wantName, spec.Records[0].Name)
			assert.Equal(t, tc.wantType, spec.RecordType)
		})
	}
}

func ownZoneTestConfig() config.NetworkServicesOperator {
	return config.NetworkServicesOperator{
		Gateway: config.GatewayConfig{
			TargetDomain:                "gateways.test.local",
			EnableDNSIntegration:        true,
			DNSAuthorityLossGracePeriod: &metav1.Duration{Duration: 48 * time.Hour},
		},
	}
}

func TestEnsureDNSRecordSets_RecordStaysInItsOwnZone(t *testing.T) {
	const (
		ns       = "test-ns"
		hostname = "agent.example.com"
		ownZone  = "agent-example-com"
	)

	cases := []struct {
		name       string
		disrupt    func(t *testing.T, ctx context.Context, cl client.Client)
		noParent   bool
		wantZone   string
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name: "zone loses readiness",
			disrupt: func(t *testing.T, ctx context.Context, cl client.Client) {
				var zone dnsv1alpha1.DNSZone
				require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: ns, Name: ownZone}, &zone))
				apimeta.SetStatusCondition(&zone.Status.Conditions, metav1.Condition{Type: "Programmed", Status: metav1.ConditionFalse, Reason: "Pending"})
				require.NoError(t, cl.Update(ctx, &zone))
			},
			wantZone:   ownZone,
			wantStatus: metav1.ConditionFalse,
			wantReason: networkingv1alpha.DNSRecordReasonZoneNotReady,
		},
		{
			name:     "zone loses readiness without a parent zone",
			noParent: true,
			disrupt: func(t *testing.T, ctx context.Context, cl client.Client) {
				var zone dnsv1alpha1.DNSZone
				require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: ns, Name: ownZone}, &zone))
				apimeta.SetStatusCondition(&zone.Status.Conditions, metav1.Condition{Type: "Programmed", Status: metav1.ConditionFalse, Reason: "Pending"})
				require.NoError(t, cl.Update(ctx, &zone))
			},
			wantZone:   ownZone,
			wantStatus: metav1.ConditionFalse,
			wantReason: networkingv1alpha.DNSRecordReasonZoneNotReady,
		},
		{
			name: "domain loses its nameservers",
			disrupt: func(t *testing.T, ctx context.Context, cl client.Client) {
				var domain networkingv1alpha.Domain
				require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: ns, Name: hostname}, &domain))
				domain.Status.Nameservers = []networkingv1alpha.Nameserver{{Hostname: "ns1.elsewhere.test"}}
				require.NoError(t, cl.Update(ctx, &domain))
			},
			wantZone:   ownZone,
			wantStatus: metav1.ConditionFalse,
			wantReason: networkingv1alpha.DNSRecordReasonDNSAuthorityMissing,
		},
		{
			name: "domain is deleted",
			disrupt: func(t *testing.T, ctx context.Context, cl client.Client) {
				require.NoError(t, cl.Delete(ctx, newVerifiedDNSZoneDomain(ns, hostname, false)))
			},
			wantZone:   ownZone,
			wantStatus: metav1.ConditionFalse,
			wantReason: networkingv1alpha.DNSRecordReasonDomainNotVerified,
		},
		{
			name: "zone is deleted",
			disrupt: func(t *testing.T, ctx context.Context, cl client.Client) {
				require.NoError(t, cl.Delete(ctx, newDNSZone(ns, ownZone, hostname)))
			},
			wantZone:   "example-com",
			wantStatus: metav1.ConditionTrue,
			wantReason: networkingv1alpha.DNSRecordReasonUpdated,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := log.IntoContext(context.Background(), zap.New())
			gw := newTestGatewayForDNS(ns, "my-gw")
			objects := []client.Object{gw, newVerifiedDNSZoneDomain(ns, hostname, false), newDNSZone(ns, ownZone, hostname)}
			if !tc.noParent {
				objects = append(objects, newVerifiedDNSZoneDomain(ns, "example.com", true), newDNSZone(ns, "example-com", "example.com"))
			}
			cl := buildFakeUpstreamClientForDNS(newDNSTestScheme(t), objects...)
			reconciler := newDNSReconciler(ownZoneTestConfig())

			_, result, _ := reconciler.ensureDNSRecordSets(ctx, cl, gw, []string{hostname})
			require.NoError(t, result.Err)
			key := client.ObjectKey{Namespace: ns, Name: dnsRecordSetName(gw.Name, hostname)}
			var before dnsv1alpha1.DNSRecordSet
			require.NoError(t, cl.Get(ctx, key, &before))
			require.Equal(t, ownZone, before.Spec.DNSZoneRef.Name)

			tc.disrupt(t, ctx, cl)
			statuses, result, _ := reconciler.ensureDNSRecordSets(ctx, cl, gw, []string{hostname})
			require.NoError(t, result.Err)

			var after dnsv1alpha1.DNSRecordSet
			require.NoError(t, cl.Get(ctx, key, &after))
			assert.Equal(t, tc.wantZone, after.Spec.DNSZoneRef.Name)
			require.Len(t, statuses, 1)
			c := apimeta.FindStatusCondition(statuses[0].Conditions, networkingv1alpha.HostnameConditionDNSRecordProgrammed)
			require.NotNil(t, c)
			assert.Equal(t, tc.wantStatus, c.Status)
			assert.Equal(t, tc.wantReason, c.Reason)
		})
	}
}

func TestEnsureDNSRecordSets_HandMadeApexRecordInOwnZone(t *testing.T) {
	const (
		ns       = "test-ns"
		hostname = "agent.example.com"
		ownZone  = "agent-example-com"
	)
	gw := newTestGatewayForDNS(ns, "my-gw")
	canonical := newDNSReconciler(ownZoneTestConfig()).gatewayCanonicalHostname(gw)

	cases := []struct {
		name       string
		rrType     dnsv1alpha1.RRType
		record     dnsv1alpha1.RecordEntry
		wantOurs   bool
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name:       "A at the apex",
			rrType:     dnsv1alpha1.RRTypeA,
			record:     dnsv1alpha1.RecordEntry{Name: "@", A: &dnsv1alpha1.ARecordSpec{Content: "192.0.2.1"}},
			wantStatus: metav1.ConditionFalse,
			wantReason: networkingv1alpha.DNSRecordReasonConflict,
		},
		{
			name:       "AAAA under the full name",
			rrType:     dnsv1alpha1.RRTypeAAAA,
			record:     dnsv1alpha1.RecordEntry{Name: "Agent.example.com.", AAAA: &dnsv1alpha1.AAAARecordSpec{Content: "2001:db8::1"}},
			wantStatus: metav1.ConditionFalse,
			wantReason: networkingv1alpha.DNSRecordReasonConflict,
		},
		{
			name:       "ALIAS to somewhere else",
			rrType:     dnsv1alpha1.RRTypeALIAS,
			record:     dnsv1alpha1.RecordEntry{Name: "@", ALIAS: &dnsv1alpha1.ALIASRecordSpec{Content: "origin.elsewhere.test."}},
			wantStatus: metav1.ConditionFalse,
			wantReason: networkingv1alpha.DNSRecordReasonConflict,
		},
		{
			name:       "ALIAS to the gateway already works",
			rrType:     dnsv1alpha1.RRTypeALIAS,
			record:     dnsv1alpha1.RecordEntry{Name: "@", ALIAS: &dnsv1alpha1.ALIASRecordSpec{Content: canonical + "."}},
			wantStatus: metav1.ConditionTrue,
			wantReason: networkingv1alpha.DNSRecordReasonNotApplicable,
		},
		{
			name:       "A below the apex",
			rrType:     dnsv1alpha1.RRTypeA,
			record:     dnsv1alpha1.RecordEntry{Name: "www", A: &dnsv1alpha1.ARecordSpec{Content: "192.0.2.1"}},
			wantOurs:   true,
			wantStatus: metav1.ConditionTrue,
			wantReason: networkingv1alpha.DNSRecordReasonCreated,
		},
		{
			name:       "TXT at the apex",
			rrType:     dnsv1alpha1.RRTypeTXT,
			record:     dnsv1alpha1.RecordEntry{Name: "@", TXT: &dnsv1alpha1.TXTRecordSpec{Content: "hello"}},
			wantOurs:   true,
			wantStatus: metav1.ConditionTrue,
			wantReason: networkingv1alpha.DNSRecordReasonCreated,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := log.IntoContext(context.Background(), zap.New())
			handMade := &dnsv1alpha1.DNSRecordSet{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hand-made"},
				Spec: dnsv1alpha1.DNSRecordSetSpec{
					DNSZoneRef: corev1.LocalObjectReference{Name: ownZone},
					RecordType: tc.rrType,
					Records:    []dnsv1alpha1.RecordEntry{tc.record},
				},
			}
			cl := buildFakeUpstreamClientForDNS(newDNSTestScheme(t), gw.DeepCopy(), handMade,
				newVerifiedDNSZoneDomain(ns, hostname, false), newDNSZone(ns, ownZone, hostname),
				newVerifiedDNSZoneDomain(ns, "example.com", true), newDNSZone(ns, "example-com", "example.com"))

			statuses, result, recheck := newDNSReconciler(ownZoneTestConfig()).ensureDNSRecordSets(ctx, cl, gw, []string{hostname})
			require.NoError(t, result.Err)
			require.Len(t, statuses, 1)
			c := apimeta.FindStatusCondition(statuses[0].Conditions, networkingv1alpha.HostnameConditionDNSRecordProgrammed)
			require.NotNil(t, c)
			assert.Equal(t, tc.wantStatus, c.Status)
			assert.Equal(t, tc.wantReason, c.Reason)

			var kept dnsv1alpha1.DNSRecordSet
			require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(handMade), &kept))
			assert.Equal(t, handMade.Spec, kept.Spec)
			var ours dnsv1alpha1.DNSRecordSet
			err := cl.Get(ctx, client.ObjectKey{Namespace: ns, Name: dnsRecordSetName(gw.Name, hostname)}, &ours)
			if tc.wantOurs {
				require.NoError(t, err)
				assert.Zero(t, recheck)
				return
			}
			require.NoError(t, client.IgnoreNotFound(err))
			require.Error(t, err)
			assert.Contains(t, c.Message, "hand-made")
			if tc.wantReason == networkingv1alpha.DNSRecordReasonConflict {
				summary := dnsRecordsProgrammed(statuses, gw.Generation)
				require.NotNil(t, summary)
				assert.Contains(t, summary.Message, c.Message, "the summary is the only DNS status the proxy copies for a hostname without a record")
			}
			assert.Positive(t, recheck, "deleting the hand-made record triggers no watch, so the gateway must look again")
		})
	}
}
