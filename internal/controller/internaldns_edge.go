package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cloudv1alpha1 "go.datum.net/galactic/api/cloud/v1alpha1"
	networkv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"
	edgev1alpha1 "go.datum.net/galactic/api/v1alpha1"
	"go.datum.net/galactic/pkg/serviceplan"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
)

func ownedDNSVPC(ctx context.Context, reader client.Reader, nc *networkingv1alpha.NetworkContext) (*cloudv1alpha1.VPC, error) {
	if nc.Namespace == "" || nc.UID == "" || !nc.DeletionTimestamp.IsZero() {
		return nil, errNoConsumerInterfaces
	}
	var candidates cloudv1alpha1.VPCList
	if err := reader.List(ctx, &candidates, client.InNamespace(nc.Namespace)); err != nil {
		return nil, err
	}
	var owned *cloudv1alpha1.VPC
	for index := range candidates.Items {
		candidate := &candidates.Items[index]
		owner := metav1.GetControllerOf(candidate)
		if owner == nil || owner.APIVersion != networkingv1alpha.GroupVersion.String() || owner.Kind != "NetworkContext" || owner.Name != nc.Name || owner.UID != nc.UID || !candidate.DeletionTimestamp.IsZero() {
			continue
		}
		if owned != nil || candidate.UID == "" || candidate.Status.VPC == "" {
			return nil, fmt.Errorf("network context %s has no unambiguous live VPC identity", client.ObjectKeyFromObject(nc))
		}
		owned = candidate
	}
	if owned == nil {
		return nil, errNoConsumerInterfaces
	}
	return owned, nil
}

func dnsEdgeConsumers(ctx context.Context, reader client.Reader, provider string, vpc *cloudv1alpha1.VPC) (serviceplan.EdgeInputs, []networkv1alpha1.ServiceRouteEdgeServiceReference, error) {
	var inputs serviceplan.EdgeInputs
	var refs []networkv1alpha1.ServiceRouteEdgeServiceReference
	if provider == "" || vpc == nil || vpc.Namespace == "" || vpc.Name == "" || vpc.UID == "" || vpc.Status.VPC == "" || !vpc.DeletionTimestamp.IsZero() {
		return inputs, nil, nil
	}
	var services edgev1alpha1.EdgeServiceList
	if err := reader.List(ctx, &services, client.InNamespace(vpc.Namespace)); err != nil {
		return inputs, nil, fmt.Errorf("list MASQUE EdgeServices: %w", err)
	}
	for index := range services.Items {
		service := &services.Items[index]
		if service.Namespace != vpc.Namespace || service.Name == "" || service.UID == "" || !service.DeletionTimestamp.IsZero() ||
			service.Spec.ProviderRef.Name != provider || service.Spec.VPCRef.Name != vpc.Name || service.Spec.VPCRef.UID != string(vpc.UID) ||
			!slices.Contains(service.Spec.Capabilities, "PacketAccess") || slices.Contains(service.Spec.Capabilities, "PublicListener") {
			continue
		}
		inputs.Services = append(inputs.Services, *service)
		refs = append(refs, networkv1alpha1.ServiceRouteEdgeServiceReference{Namespace: service.Namespace, Name: service.Name, UID: string(service.UID)})
	}
	if len(refs) == 0 {
		return inputs, nil, nil
	}
	if len(refs) > 64 {
		return serviceplan.EdgeInputs{}, nil, fmt.Errorf("VPC %s exceeds the service route policy limit of 64 edge consumers", client.ObjectKeyFromObject(vpc))
	}
	slices.SortFunc(refs, func(left, right networkv1alpha1.ServiceRouteEdgeServiceReference) int {
		return strings.Compare(left.Name, right.Name)
	})
	var attachments edgev1alpha1.EdgeAttachmentList
	if err := reader.List(ctx, &attachments); err != nil {
		return serviceplan.EdgeInputs{}, nil, fmt.Errorf("list packet EdgeAttachments: %w", err)
	}
	inputs.Attachments = attachments.Items
	return inputs, refs, nil
}

func withdrawDNSEdgeRefs(ctx context.Context, writer client.Client, nc *networkingv1alpha.NetworkContext) error {
	if nc.UID == "" || nc.Namespace == "" {
		return nil
	}
	var policies networkv1alpha1.ServiceRoutePolicyList
	if err := writer.List(ctx, &policies, client.InNamespace(nc.Namespace), client.MatchingLabels{internalDNSRouteContextLabel: string(nc.UID)}); err != nil {
		return err
	}
	for index := range policies.Items {
		policy := &policies.Items[index]
		if len(policy.Spec.EdgeServiceRefs) == 0 || !metav1.IsControlledBy(policy, nc) {
			continue
		}
		patch := client.MergeFromWithOptions(policy.DeepCopy(), client.MergeFromWithOptimisticLock{})
		policy.Spec.EdgeServiceRefs = nil
		if err := writer.Patch(ctx, policy, patch); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func edgePathUnavailable(err error) metav1.Condition {
	return metav1.Condition{Type: networkingv1alpha.NetworkContextDNSReady, Status: metav1.ConditionUnknown,
		Reason: networkingv1alpha.NetworkContextDNSReadyReasonNetworkPathNotReady, Message: err.Error()}
}
