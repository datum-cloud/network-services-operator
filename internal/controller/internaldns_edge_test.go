package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	cloudv1alpha1 "go.datum.net/galactic/api/cloud/v1alpha1"
	networkv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"
	edgev1alpha1 "go.datum.net/galactic/api/v1alpha1"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/config"
)

func TestInternalDNSEdgeConsumerLifecycle(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{networkingv1alpha.AddToScheme, cloudv1alpha1.AddToScheme, networkv1alpha1.AddToScheme, edgev1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	nc := testNetworkContext("context", "context-uid")
	nc.Annotations = testDNSIntent(time.Time{})
	iface, attachment, vpc := consumerPath("workload", nc.Name, "differently-named-vpc", "vpc-uid", "fabric-id")
	if err := controllerutil.SetControllerReference(nc, vpc, scheme); err != nil {
		t.Fatal(err)
	}
	service := func(name, namespace, provider, vpcName, vpcUID string, caps ...string) *edgev1alpha1.EdgeService {
		return &edgev1alpha1.EdgeService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(name + "-uid")}, Spec: edgev1alpha1.EdgeServiceSpec{
			ProviderRef: edgev1alpha1.EdgeProviderReference{Name: provider}, VPCRef: edgev1alpha1.EdgeVPCReference{Name: vpcName, UID: vpcUID}, Capabilities: caps,
		}}
	}
	gateway := service("gateway", nc.Namespace, "masque", vpc.Name, string(vpc.UID), "PacketAccess")
	cell := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nc, vpc, gateway,
		service("wrong-provider", nc.Namespace, "other", vpc.Name, string(vpc.UID), "PacketAccess"),
		service("wrong-namespace", "other", "masque", vpc.Name, string(vpc.UID), "PacketAccess"),
		service("wrong-vpc", nc.Namespace, "masque", "other", string(vpc.UID), "PacketAccess"),
		service("old-vpc", nc.Namespace, "masque", vpc.Name, "old", "PacketAccess"),
		service("listener", nc.Namespace, "masque", vpc.Name, string(vpc.UID), "PublicListener", "PacketAccess"),
		service("socket", nc.Namespace, "masque", vpc.Name, string(vpc.UID), "SocketAccess")).Build()
	hub := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc.DeepCopy()).Build()
	reconciler := InternalDNSCellReconciler{Location: config.LocationConfig{Name: "ord-1"}, localReader: noServingLocations{cell}, HubCluster: &fakeCluster{cl: hub}, Config: config.InternalDNSConfig{Frontend: "fd53::53", MASQUEProvider: "masque"}}
	check := func(expected ...networkv1alpha1.ServiceRouteEdgeServiceReference) {
		t.Helper()
		if _, err := reconciler.reconcile(ctx, cell, nc); err != nil {
			t.Fatal(err)
		}
		var policies networkv1alpha1.ServiceRoutePolicyList
		if err := cell.List(ctx, &policies); err != nil {
			t.Fatal(err)
		}
		if len(policies.Items) != 2 {
			t.Fatalf("got %d policies, want UDP and TCP", len(policies.Items))
		}
		protocols := map[networkv1alpha1.NetworkServiceProtocol]bool{}
		for _, policy := range policies.Items {
			spec := policy.Spec
			if !slices.Equal(expected, spec.EdgeServiceRefs) || len(spec.ProtocolPorts) != 1 || spec.ProtocolPorts[0].Port != 53 || spec.ConsumerVPCRef.UID != string(vpc.UID) || len(spec.AttachmentSelector.MatchLabels) != 1 || spec.AttachmentSelector.MatchLabels[internalDNSConsumerVPCLabel] != string(vpc.UID) || !spec.Authorization.Persistent {
				t.Fatalf("unexpected DNS policy: %+v", spec)
			}
			protocols[spec.ProtocolPorts[0].Protocol] = true
		}
		if !protocols[networkv1alpha1.NetworkServiceProtocolUDP] || !protocols[networkv1alpha1.NetworkServiceProtocolTCP] {
			t.Fatal(protocols)
		}
	}
	ref := networkv1alpha1.ServiceRouteEdgeServiceReference{Namespace: gateway.Namespace, Name: gateway.Name, UID: string(gateway.UID)}
	check(ref)
	if err := cell.Delete(ctx, gateway); err != nil {
		t.Fatal(err)
	}
	check()
	gateway.ResourceVersion = ""
	gateway.UID = "new-service-uid"
	if err := cell.Create(ctx, gateway); err != nil {
		t.Fatal(err)
	}
	ref.UID = string(gateway.UID)
	check(ref)
	if err := cell.Get(ctx, client.ObjectKeyFromObject(vpc), vpc); err != nil {
		t.Fatal(err)
	}
	vpc.OwnerReferences[0].UID = "old-context-uid"
	if err := cell.Update(ctx, vpc); err != nil {
		t.Fatal(err)
	}
	check()
	for _, obj := range []client.Object{iface, attachment} {
		if err := cell.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	check(ref)
	reconciler.Config.MASQUEProvider = ""
	check()
	reconciler.Config.MASQUEProvider = "masque"
	pruned := map[networkv1alpha1.NetworkServiceProtocol]bool{}
	oldSchema := interceptor.NewClient(cell, interceptor.Funcs{Update: func(ctx context.Context, delegate client.WithWatch, obj client.Object, options ...client.UpdateOption) error {
		if policy, ok := obj.(*networkv1alpha1.ServiceRoutePolicy); ok && len(policy.Spec.EdgeServiceRefs) > 0 {
			pruned[policy.Spec.ProtocolPorts[0].Protocol] = true
			policy.Spec.EdgeServiceRefs = nil
		}
		return delegate.Update(ctx, obj, options...)
	}})
	if _, err := reconciler.reconcile(ctx, oldSchema, nc); err == nil || !strings.Contains(err.Error(), "did not retain") || len(pruned) != 2 {
		t.Fatalf("pruned policies %v: want both protocols reconciled and no readiness; got %v", pruned, err)
	}
	if err := hub.Get(ctx, client.ObjectKeyFromObject(nc), nc); err != nil {
		t.Fatal(err)
	}
	for _, condition := range nc.Status.Conditions {
		if condition.Type == networkingv1alpha.NetworkContextDNSReady && condition.Status == metav1.ConditionTrue {
			t.Fatal("pruned references must not report DNS ready")
		}
	}
}
