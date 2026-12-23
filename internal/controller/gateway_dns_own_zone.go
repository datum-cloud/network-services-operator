// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"
)

const ownZoneConflictRecheck = 5 * time.Minute

func ownZoneName(hostname string) string {
	if isWildcardHostname(hostname) || strings.Count(hostname, ".") < 2 {
		return ""
	}
	return hostname
}

func (r *GatewayReconciler) ownZoneHoldingRecord(ctx context.Context, upstreamClient client.Client, key client.ObjectKey, hostname string) (*dnsv1alpha1.DNSZone, error) {
	rs, err := ownRecordSet(ctx, upstreamClient, key)
	if rs == nil || err != nil {
		return nil, err
	}
	var zone dnsv1alpha1.DNSZone
	if err := upstreamClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: rs.Spec.DNSZoneRef.Name}, &zone); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !zone.DeletionTimestamp.IsZero() || !strings.EqualFold(zone.Spec.DomainName, hostname) {
		return nil, nil
	}
	return &zone, nil
}

func ownZoneHeldCondition(ctx context.Context, upstreamClient client.Client, domains []networkingv1alpha.Domain, hostname string, zone *dnsv1alpha1.DNSZone) (metav1.Condition, error) {
	cond := metav1.Condition{
		Type:   networkingv1alpha.HostnameConditionDNSRecordProgrammed,
		Status: metav1.ConditionFalse,
	}
	domain, found := findDomainByName(domains, hostname)
	switch {
	case !found:
		cond.Reason = networkingv1alpha.DNSRecordReasonDomainNotVerified
		cond.Message = fmt.Sprintf("No Domain found for %q", hostname)
	case !apimeta.IsStatusConditionTrue(domain.Status.Conditions, networkingv1alpha.DomainConditionVerified):
		reason, err := unverifiedDomainReason(ctx, upstreamClient, &domain)
		if err != nil {
			return cond, err
		}
		cond.Reason = reason
		cond.Message = fmt.Sprintf("Domain %q ownership has not been verified", domain.Name)
	default:
		cond.Reason = authorityReason(&domain, zone)
		cond.Message = authorityMissingMessage(&domain, zone)
	}
	cond.Message += fmt.Sprintf("; the existing record stays in DNSZone %q", zone.Name)
	return cond, nil
}

func apexRecordCondition(ctx context.Context, upstreamClient client.Client, zone *dnsv1alpha1.DNSZone, recordSetName, hostname, canonicalHostname string) (*metav1.Condition, error) {
	var recordSets dnsv1alpha1.DNSRecordSetList
	if err := upstreamClient.List(ctx, &recordSets, client.InNamespace(zone.Namespace)); err != nil {
		return nil, fmt.Errorf("failed listing DNSRecordSets in DNSZone %q: %w", zone.Name, err)
	}

	var routed *metav1.Condition
	for i := range recordSets.Items {
		rs := &recordSets.Items[i]
		if rs.Name == recordSetName || rs.Labels[labelManagedBy] == labelManagedByValue ||
			!rs.DeletionTimestamp.IsZero() || rs.Spec.DNSZoneRef.Name != zone.Name {
			continue
		}
		switch rs.Spec.RecordType {
		case dnsv1alpha1.RRTypeA, dnsv1alpha1.RRTypeAAAA, dnsv1alpha1.RRTypeALIAS, dnsv1alpha1.RRTypeCNAME:
		default:
			continue
		}
		for _, record := range rs.Spec.Records {
			if relativeOwnerName(record.Name, hostname) != "@" && record.Name != "@" {
				continue
			}
			if record.ALIAS != nil && strings.EqualFold(strings.TrimSuffix(record.ALIAS.Content, "."), strings.TrimSuffix(canonicalHostname, ".")) {
				routed = &metav1.Condition{
					Type:    networkingv1alpha.HostnameConditionDNSRecordProgrammed,
					Status:  metav1.ConditionTrue,
					Reason:  networkingv1alpha.DNSRecordReasonNotApplicable,
					Message: fmt.Sprintf("Existing DNSRecordSet %q already points hostname %q at the gateway", rs.Name, hostname),
				}
				continue
			}
			return &metav1.Condition{
				Type:   networkingv1alpha.HostnameConditionDNSRecordProgrammed,
				Status: metav1.ConditionFalse,
				Reason: networkingv1alpha.DNSRecordReasonConflict,
				Message: fmt.Sprintf("Existing %s DNSRecordSet %q already answers for hostname %q and is left as it is; delete it to let Datum write the record, or replace it with an ALIAS to %q",
					rs.Spec.RecordType, rs.Name, hostname, canonicalHostname),
			}, nil
		}
	}
	return routed, nil
}

func conflictDetails(hostnameStatuses []networkingv1alpha.HostnameStatus) string {
	var details strings.Builder
	for _, hs := range hostnameStatuses {
		if c := neededDNSRecord(hs); c != nil && c.Status != metav1.ConditionTrue && c.Reason == networkingv1alpha.DNSRecordReasonConflict {
			details.WriteString("; ")
			details.WriteString(c.Message)
		}
	}
	return details.String()
}
