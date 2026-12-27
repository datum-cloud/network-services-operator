// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
)

type stalePrerequisiteFixture struct {
	ctx        context.Context
	project    client.Client
	hub        client.Client
	reconciler *NetworkLoadBalancerCellIntentReconciler
	parent     *networkingv1alpha.NetworkLoadBalancer
	network    *networkingv1alpha.Network
}

func newServingFixture(t *testing.T) *stalePrerequisiteFixture {
	t.Helper()
	ctx := context.Background()
	route := testLoadBalancerRoute("storefront", time.Unix(10, 0))
	route.UID = types.UID("route-1")
	parent := testRouteLoadBalancer()
	parent.UID = types.UID("parent-1")
	parent.Generation = 5
	parent.Status.Endpoints = []networkingv1alpha.NetworkLoadBalancerEndpointStatus{allocatedCellIntentEndpoint("2001:db8::1", parent.Generation)}
	network := readyIntentNetwork()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test", UID: types.UID("project-ns")}}
	project := fake.NewClientBuilder().WithScheme(networkServiceTestScheme(t)).
		WithObjects(namespace, route, parent, network, testRouteNetworkService(), testRouteMember("member", true, "fd00::1/128")).
		WithStatusSubresource(route, parent, network).Build()
	hub := fake.NewClientBuilder().WithScheme(project.Scheme()).
		WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns-project-ns"}}).Build()
	f := &stalePrerequisiteFixture{
		ctx: ctx, project: project, hub: hub, parent: parent, network: network,
		reconciler: &NetworkLoadBalancerCellIntentReconciler{HubCluster: &fakeCluster{cl: hub}},
	}
	f.reconcile(t)
	intents := f.intents(t)
	require.Len(t, intents, 1)
	require.Equal(t, networkingv1alpha.NetworkLoadBalancerCellIntentValidate, intents[0].Spec.State)
	require.NotEmpty(t, intents[0].Spec.Backends)
	return f
}

func (f *stalePrerequisiteFixture) reconcile(t *testing.T) {
	t.Helper()
	_, err := f.reconciler.reconcileParentIntents(f.ctx, "project", f.project, client.ObjectKeyFromObject(f.parent))
	require.NoError(t, err)
}

func (f *stalePrerequisiteFixture) intents(t *testing.T) []networkingv1alpha.NetworkLoadBalancerCellIntent {
	t.Helper()
	var list networkingv1alpha.NetworkLoadBalancerCellIntentList
	require.NoError(t, f.hub.List(f.ctx, &list))
	return list.Items
}

func requireStillServing(t *testing.T, want, got []networkingv1alpha.NetworkLoadBalancerCellIntent) {
	t.Helper()
	require.Len(t, got, 1)
	require.Equal(t, want[0].Name, got[0].Name)
	require.Equal(t, networkingv1alpha.NetworkLoadBalancerCellIntentValidate, got[0].Spec.State)
	require.Equal(t, want[0].Spec.Backends, got[0].Spec.Backends)
}

func TestCellIntentKeepsServingIntentWhenLoadBalancerEditOutrunsAllocation(t *testing.T) {
	f := newServingFixture(t)
	before := f.intents(t)

	require.NoError(t, f.project.Get(f.ctx, client.ObjectKeyFromObject(f.parent), f.parent))
	f.parent.Generation = 6
	require.NoError(t, f.project.Update(f.ctx, f.parent))
	f.reconcile(t)

	requireStillServing(t, before, f.intents(t))
}

func TestCellIntentKeepsServingIntentWhenNetworkEditOutrunsReady(t *testing.T) {
	f := newServingFixture(t)
	before := f.intents(t)

	require.NoError(t, f.project.Get(f.ctx, client.ObjectKeyFromObject(f.network), f.network))
	f.network.Generation = 2
	require.NoError(t, f.project.Update(f.ctx, f.network))
	f.reconcile(t)

	requireStillServing(t, before, f.intents(t))
}

func TestCellIntentWithdrawsAddressRemovedFromSpecWhilePrerequisiteIsStale(t *testing.T) {
	f := newServingFixture(t)

	require.NoError(t, f.project.Get(f.ctx, client.ObjectKeyFromObject(f.parent), f.parent))
	f.parent.Generation = 6
	f.parent.Spec.Exposure.Addresses = nil
	f.parent.Spec.Listeners[0].AddressRefs = nil
	require.NoError(t, f.project.Update(f.ctx, f.parent))
	f.reconcile(t)

	got := f.intents(t)
	require.Len(t, got, 1)
	require.Equal(t, networkingv1alpha.NetworkLoadBalancerCellIntentWithdrawn, got[0].Spec.State)
	require.Empty(t, got[0].Spec.Backends)
}

func TestCellIntentFirstPublishWaitsForCurrentPrerequisite(t *testing.T) {
	f := newServingFixture(t)
	for _, intent := range f.intents(t) {
		require.NoError(t, f.hub.Delete(f.ctx, &intent))
	}
	require.Empty(t, f.intents(t))

	require.NoError(t, f.project.Get(f.ctx, client.ObjectKeyFromObject(f.parent), f.parent))
	f.parent.Generation = 6
	require.NoError(t, f.project.Update(f.ctx, f.parent))
	f.reconcile(t)

	require.Empty(t, f.intents(t))
}

func TestCellIntentWithdrawsWhenNetworkIsCurrentlyNotReady(t *testing.T) {
	f := newServingFixture(t)

	require.NoError(t, f.project.Get(f.ctx, client.ObjectKeyFromObject(f.network), f.network))
	f.network.Status.Conditions[0].Status = metav1.ConditionFalse
	require.NoError(t, f.project.Status().Update(f.ctx, f.network))
	f.reconcile(t)

	got := f.intents(t)
	require.Len(t, got, 1)
	require.Equal(t, networkingv1alpha.NetworkLoadBalancerCellIntentWithdrawn, got[0].Spec.State)
	require.Empty(t, got[0].Spec.Backends)
}

func TestCellIntentWithdrawsHeldIntentThatConflictsWithCurrentOne(t *testing.T) {
	f := newServingFixture(t)

	require.NoError(t, f.project.Get(f.ctx, client.ObjectKeyFromObject(f.parent), f.parent))
	f.parent.Generation = 6
	require.NoError(t, f.project.Update(f.ctx, f.parent))
	f.parent.Status.Endpoints = append(f.parent.Status.Endpoints, allocatedCellIntentEndpoint("2001:db8::2", 6))
	require.NoError(t, f.project.Status().Update(f.ctx, f.parent))
	f.reconcile(t)

	got := f.intents(t)
	require.Len(t, got, 2)
	for _, intent := range got {
		require.Equal(t, networkingv1alpha.NetworkLoadBalancerCellIntentWithdrawn, intent.Spec.State)
		require.Empty(t, intent.Spec.Backends)
	}
}

func TestCellIntentWithdrawsHeldIntentWhenNetworkRefChanges(t *testing.T) {
	f := newServingFixture(t)
	other := readyIntentNetwork()
	other.Name = "other"
	require.NoError(t, f.project.Create(f.ctx, other))
	var member networkingv1alpha.NetworkInterface
	require.NoError(t, f.project.Get(f.ctx, client.ObjectKey{Namespace: "test", Name: "member"}, &member))
	member.Spec.Network.Name = "other"
	require.NoError(t, f.project.Update(f.ctx, &member))

	require.NoError(t, f.project.Get(f.ctx, client.ObjectKeyFromObject(f.parent), f.parent))
	f.parent.Generation = 6
	f.parent.Spec.NetworkRef.Name = "other"
	require.NoError(t, f.project.Update(f.ctx, f.parent))
	f.reconcile(t)

	got := f.intents(t)
	require.Len(t, got, 1)
	require.Equal(t, networkingv1alpha.NetworkLoadBalancerCellIntentWithdrawn, got[0].Spec.State)
	require.Empty(t, got[0].Spec.Backends)
}

func TestCellIntentWithdrawsOldVIPWhenReplacedWhileStale(t *testing.T) {
	f := newServingFixture(t)

	require.NoError(t, f.project.Get(f.ctx, client.ObjectKeyFromObject(f.parent), f.parent))
	f.parent.Generation = 6
	require.NoError(t, f.project.Update(f.ctx, f.parent))
	f.parent.Status.Endpoints = []networkingv1alpha.NetworkLoadBalancerEndpointStatus{allocatedCellIntentEndpoint("2001:db8::2", 5)}
	require.NoError(t, f.project.Status().Update(f.ctx, f.parent))
	f.reconcile(t)

	got := f.intents(t)
	require.Len(t, got, 1)
	require.Equal(t, "2001:db8::1", got[0].Spec.VIP)
	require.Equal(t, networkingv1alpha.NetworkLoadBalancerCellIntentWithdrawn, got[0].Spec.State)
}

func TestCellIntentRefreshesBackendsOfHeldIntent(t *testing.T) {
	f := newServingFixture(t)
	var old networkingv1alpha.NetworkInterface
	require.NoError(t, f.project.Get(f.ctx, client.ObjectKey{Namespace: "test", Name: "member"}, &old))
	require.NoError(t, f.project.Delete(f.ctx, &old))
	require.NoError(t, f.project.Create(f.ctx, testRouteMember("replacement", true, "fd00::2/128")))

	require.NoError(t, f.project.Get(f.ctx, client.ObjectKeyFromObject(f.parent), f.parent))
	f.parent.Generation = 6
	require.NoError(t, f.project.Update(f.ctx, f.parent))
	f.reconcile(t)

	got := f.intents(t)
	require.Len(t, got, 1)
	require.Equal(t, networkingv1alpha.NetworkLoadBalancerCellIntentValidate, got[0].Spec.State)
	require.Len(t, got[0].Spec.Backends, 1)
	require.Equal(t, "source-replacement", got[0].Spec.Backends[0].SourceUID)
}

func (f *stalePrerequisiteFixture) configApplied(t *testing.T) *metav1.Condition {
	t.Helper()
	require.NoError(t, f.project.Get(f.ctx, client.ObjectKeyFromObject(f.parent), f.parent))
	return apimeta.FindStatusCondition(f.parent.Status.Conditions, networkingv1alpha.NetworkLoadBalancerConfigApplied)
}

func TestConfigAppliedReportsHeldAddressConfirmation(t *testing.T) {
	f := newServingFixture(t)
	require.Nil(t, f.configApplied(t))

	require.NoError(t, f.project.Get(f.ctx, client.ObjectKeyFromObject(f.parent), f.parent))
	f.parent.Generation = 6
	require.NoError(t, f.project.Update(f.ctx, f.parent))
	f.reconcile(t)

	got := f.configApplied(t)
	require.NotNil(t, got)
	require.Equal(t, metav1.ConditionFalse, got.Status)
	require.Equal(t, "AwaitingAddressAllocation", got.Reason)
	require.Equal(t, int64(6), got.ObservedGeneration)

	f.parent.Status.Endpoints = []networkingv1alpha.NetworkLoadBalancerEndpointStatus{allocatedCellIntentEndpoint("2001:db8::1", 6)}
	require.NoError(t, f.project.Status().Update(f.ctx, f.parent))
	f.reconcile(t)

	got = f.configApplied(t)
	require.NotNil(t, got)
	require.Equal(t, metav1.ConditionTrue, got.Status)
}

func TestConfigAppliedReportsHeldNetworkReady(t *testing.T) {
	f := newServingFixture(t)

	require.NoError(t, f.project.Get(f.ctx, client.ObjectKeyFromObject(f.network), f.network))
	f.network.Generation = 2
	require.NoError(t, f.project.Update(f.ctx, f.network))
	f.reconcile(t)

	got := f.configApplied(t)
	require.NotNil(t, got)
	require.Equal(t, metav1.ConditionFalse, got.Status)
	require.Equal(t, "AwaitingNetworkReady", got.Reason)
}

func TestKeepServingHeldIntentsRequiresSameAddressGroup(t *testing.T) {
	intent := func(uid, revision string) networkingv1alpha.NetworkLoadBalancerCellIntent {
		return networkingv1alpha.NetworkLoadBalancerCellIntent{
			ObjectMeta: metav1.ObjectMeta{Name: "intent"},
			Spec: networkingv1alpha.NetworkLoadBalancerCellIntentSpec{
				State:        networkingv1alpha.NetworkLoadBalancerCellIntentValidateAllocation,
				NetworkName:  "default",
				AddressGroup: &networkingv1alpha.NetworkLoadBalancerCellIntentAddressGroup{UID: uid, Revision: revision},
			},
		}
	}
	existing := []networkingv1alpha.NetworkLoadBalancerCellIntent{intent("group-1", "rev-1")}

	kept, _ := keepServingHeldIntents(nil, existing, []networkingv1alpha.NetworkLoadBalancerCellIntent{intent("group-1", "rev-1")})
	require.Len(t, kept, 1, "same group and revision is kept")

	for name, held := range map[string]networkingv1alpha.NetworkLoadBalancerCellIntent{
		"revision changed": intent("group-1", "rev-2"),
		"group replaced":   intent("group-2", "rev-1"),
	} {
		t.Run(name, func(t *testing.T) {
			got, count := keepServingHeldIntents(nil, existing, []networkingv1alpha.NetworkLoadBalancerCellIntent{held})
			require.Empty(t, got)
			require.Zero(t, count)
		})
	}
}
