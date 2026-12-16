package controller

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"
)

const (
	networkInterfaceClaimNetworkIndex = "networkInterfaceClaimNetworkIndex"

	// dnsZoneDomainNameIndex is the field index name for DNSZone.spec.domainName.
	dnsZoneDomainNameIndex = "spec.domainName"
)

func AddIndexers(ctx context.Context, mgr mcmanager.Manager) error {
	return errors.Join(
		addNetworkInterfaceClaimIndexers(ctx, mgr),
	)
}

func addNetworkInterfaceClaimIndexers(ctx context.Context, mgr mcmanager.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &networkingv1alpha.NetworkInterfaceClaim{}, networkInterfaceClaimNetworkIndex, networkInterfaceClaimNetworkIndexFunc); err != nil {
		return fmt.Errorf("failed to add network interface claim indexer %q: %w", networkInterfaceClaimNetworkIndex, err)
	}

	return nil
}

func networkInterfaceClaimNetworkIndexFunc(o client.Object) []string {
	claim, ok := o.(*networkingv1alpha.NetworkInterfaceClaim)
	if !ok || claim.Spec.Network.Name == "" {
		return nil
	}
	return []string{claim.Spec.Network.Name}
}

// TODO(jreese): I can't seem to get these indexers to function on the downstream
// cluster. From tracing the code, the indexers get invoked, but I still get
// an error that the index does not exist when trying to list resources.
func AddCertManagerIndexers(ctx context.Context, cl cluster.Cluster) error {
	return errors.Join(
		addCertManagerOrderIndexers(ctx, cl),
		addCertManagerChallengeIndexers(ctx, cl),
	)
}

const certManagerCertificateNameAnnotation = "cert-manager.io/certificate-name"

func addCertManagerOrderIndexers(ctx context.Context, cl cluster.Cluster) error {
	if err := cl.GetFieldIndexer().IndexField(ctx, newUnstructuredForGVK(certificateGVK), certManagerCertificateNameAnnotation, certManagerOrderCertificateNameIndexFunc); err != nil {
		return fmt.Errorf("failed to add cert-manager order certificate name indexer %q: %w", certManagerCertificateNameAnnotation, err)
	}

	return nil
}

func certManagerOrderCertificateNameIndexFunc(o client.Object) []string {
	annotations := o.GetAnnotations()
	if certName, ok := annotations[certManagerCertificateNameAnnotation]; ok {
		return []string{certName}
	}
	return nil
}

// Index Challenges by their owner name as `kind:name`
const certManagerChallengeOwnerIndex = "certManagerChallengeOwnerIndex"

func addCertManagerChallengeIndexers(ctx context.Context, cl cluster.Cluster) error {
	if err := cl.GetFieldIndexer().IndexField(ctx, newUnstructuredForGVK(challengeGVK), certManagerChallengeOwnerIndex, certManagerChallengeOwnerIndexFunc); err != nil {
		return fmt.Errorf("failed to add cert-manager challenge owner indexer %q: %w", certManagerChallengeOwnerIndex, err)
	}

	return nil
}

func certManagerChallengeOwnerIndexFunc(o client.Object) []string {
	owners := o.GetOwnerReferences()
	result := make([]string, 0, len(owners))
	for _, owner := range owners {
		result = append(result, ownerIndexValue(owner.Kind, owner.Name))
	}
	return result
}

func ownerIndexValue(kind, name string) string {
	return fmt.Sprintf("%s:%s", kind, name)
}

// AddDNSZoneDomainNameIndexer registers the DNSZone spec.domainName field
// indexer used by the Gateway DNS controller. The DNSZone CRD lives in the
// dns-operator project (dns.networking.miloapis.com/v1alpha1) and is only
// installed in environments where DNS integration is enabled, so callers
// must gate this on Gateway.EnableDNSIntegration to avoid a startup failure
// when the CRD is absent.
func AddDNSZoneDomainNameIndexer(ctx context.Context, mgr mcmanager.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &dnsv1alpha1.DNSZone{}, dnsZoneDomainNameIndex, func(o client.Object) []string {
		zone := o.(*dnsv1alpha1.DNSZone)
		if zone.Spec.DomainName == "" {
			return nil
		}
		return []string{zone.Spec.DomainName}
	}); err != nil {
		return fmt.Errorf("failed to add DNSZone domain name indexer %q: %w", dnsZoneDomainNameIndex, err)
	}

	return nil
}

const httpRouteEndpointSliceBackendIndex = "httpRouteEndpointSliceBackendIndex"

func addHTTPRouteIndexers(ctx context.Context, mgr mcmanager.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &gatewayv1.HTTPRoute{}, httpRouteEndpointSliceBackendIndex, httpRouteEndpointSliceBackendIndexFunc); err != nil {
		return fmt.Errorf("failed to add http route indexer %q: %w", httpRouteEndpointSliceBackendIndex, err)
	}

	return nil
}

func httpRouteEndpointSliceBackendIndexFunc(o client.Object) []string {
	route, ok := o.(*gatewayv1.HTTPRoute)
	if !ok {
		return nil
	}

	keys := sets.New[string]()
	for _, rule := range route.Spec.Rules {
		for _, backendRef := range rule.BackendRefs {
			if ptr.Deref(backendRef.Kind, "") != KindEndpointSlice {
				continue
			}
			namespace := string(ptr.Deref(backendRef.Namespace, gatewayv1.Namespace(route.Namespace)))
			keys.Insert(endpointSliceBackendIndexKey(namespace, string(backendRef.Name)))
		}
	}

	return sets.List(keys)
}

func endpointSliceBackendIndexKey(namespace, name string) string {
	return namespace + "/" + name
}

const irohDNSClaimedByUIDIndex = "dnsRecordSet.irohDNSClaimedByUID"

func addIrohDNSIndexers(ctx context.Context, cl cluster.Cluster) error {
	if err := cl.GetFieldIndexer().IndexField(ctx, &dnsv1alpha1.DNSRecordSet{}, irohDNSClaimedByUIDIndex, irohDNSClaimedByUIDIndexFunc); err != nil {
		return fmt.Errorf("failed to add iroh DNS record set indexer %q: %w", irohDNSClaimedByUIDIndex, err)
	}

	return nil
}

func irohDNSClaimedByUIDIndexFunc(o client.Object) []string {
	uid := o.GetLabels()[irohDNSClaimedByUIDLabel]
	if uid == "" {
		return nil
	}
	return []string{uid}
}
