// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	downstreamclient "go.datum.net/network-services-operator/internal/downstreamclient"
)

const policyOwnerTestNamespace = "default"

func policyOwnerTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, gatewayv1.Install(s))
	require.NoError(t, networkingv1alpha.AddToScheme(s))
	return s
}

func ownerTestGateway(name, uid string) *gatewayv1.Gateway {
	return &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: policyOwnerTestNamespace, Name: name, UID: types.UID(uid)}}
}

func ownerTestRoute(name, uid string) *gatewayv1.HTTPRoute {
	return &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: policyOwnerTestNamespace, Name: name, UID: types.UID(uid)}}
}

func ownerTestTPP(owners []metav1.OwnerReference, targets ...gatewayv1alpha2.LocalPolicyTargetReferenceWithSectionName) *networkingv1alpha.TrafficProtectionPolicy {
	return &networkingv1alpha.TrafficProtectionPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: policyOwnerTestNamespace, Name: "web", UID: "web-uid", OwnerReferences: owners},
		Spec: networkingv1alpha.TrafficProtectionPolicySpec{
			Mode:       networkingv1alpha.TrafficProtectionPolicyEnforce,
			TargetRefs: targets,
		},
	}
}

func ownerTestTarget(kind, name string) gatewayv1alpha2.LocalPolicyTargetReferenceWithSectionName {
	return gatewayv1alpha2.LocalPolicyTargetReferenceWithSectionName{
		LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{
			Group: gatewayv1.GroupName,
			Kind:  gatewayv1.Kind(kind),
			Name:  gatewayv1.ObjectName(name),
		},
	}
}

func ownerTestSecurityPolicy() *unstructured.Unstructured {
	obj := newUnstructuredForGVK(envoySecurityPolicyGVK)
	obj.SetNamespace(policyOwnerTestNamespace)
	obj.SetName("web")
	obj.SetUID("web-uid")
	obj.Object["spec"] = map[string]any{
		"targetRefs": []any{
			map[string]any{"group": gatewayv1.GroupName, "kind": KindGateway, "name": "web"},
		},
	}
	return obj
}

func ownerTestBasicAuthSecret(owners ...metav1.OwnerReference) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: policyOwnerTestNamespace, Name: "web-basic-auth", OwnerReferences: owners}}
}

func gatewayOwner(name, uid string) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: gatewayv1.GroupVersion.String(), Kind: KindGateway, Name: name, UID: types.UID(uid)}
}

func securityPolicyOwner(uid string) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: envoySecurityPolicyGVK.GroupVersion().String(), Kind: envoySecurityPolicyGVK.Kind, Name: "web", UID: types.UID(uid)}
}

func tryReconcilePolicyOwners(cl client.Client) (ctrl.Result, error) {
	r := &PolicyTargetOwnerReconciler{mgr: &fakeMockManager{cl: cl}}
	return r.Reconcile(context.Background(), NamespaceReconcileRequest{Namespace: policyOwnerTestNamespace, ClusterName: "test"})
}

func reconcilePolicyOwners(t *testing.T, cl client.Client) {
	t.Helper()
	_, err := tryReconcilePolicyOwners(cl)
	require.NoError(t, err)
}

func getTPPOwners(t *testing.T, cl client.Client, name string) []metav1.OwnerReference {
	t.Helper()
	var tpp networkingv1alpha.TrafficProtectionPolicy
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: policyOwnerTestNamespace, Name: name}, &tpp))
	return tpp.OwnerReferences
}

func getSecurityPolicyOwners(t *testing.T, cl client.Client, name string) []metav1.OwnerReference {
	t.Helper()
	obj := newUnstructuredForGVK(envoySecurityPolicyGVK)
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: policyOwnerTestNamespace, Name: name}, obj))
	return obj.GetOwnerReferences()
}

func TestPolicyTargetOwner_TrafficProtectionPolicy(t *testing.T) {
	proxyOwner := metav1.OwnerReference{APIVersion: networkingv1alpha.GroupVersion.String(), Kind: KindHTTPProxy, Name: "web", UID: "proxy-uid", Controller: ptr.To(true)}

	tests := []struct {
		name    string
		objects []client.Object
		policy  *networkingv1alpha.TrafficProtectionPolicy
		want    []metav1.OwnerReference
	}{
		{
			name:    "owned by the gateway it targets",
			objects: []client.Object{ownerTestGateway("web", "gw-uid")},
			policy:  ownerTestTPP(nil, ownerTestTarget(KindGateway, "web")),
			want:    []metav1.OwnerReference{gatewayOwner("web", "gw-uid")},
		},
		{
			name:    "owned by the route it targets",
			objects: []client.Object{ownerTestRoute("web", "route-uid")},
			policy:  ownerTestTPP(nil, ownerTestTarget(KindHTTPRoute, "web")),
			want: []metav1.OwnerReference{{
				APIVersion: gatewayv1.GroupVersion.String(), Kind: KindHTTPRoute, Name: "web", UID: "route-uid",
			}},
		},
		{
			name:   "left alone while its target does not exist",
			policy: ownerTestTPP(nil, ownerTestTarget(KindGateway, "web")),
			want:   nil,
		},
		{
			name:    "keeps its owner when a new target reuses the name",
			objects: []client.Object{ownerTestGateway("web", "new-gw-uid")},
			policy:  ownerTestTPP([]metav1.OwnerReference{gatewayOwner("web", "old-gw-uid")}, ownerTestTarget(KindGateway, "web")),
			want:    []metav1.OwnerReference{gatewayOwner("web", "old-gw-uid")},
		},
		{
			name:    "follows a change of target",
			objects: []client.Object{ownerTestGateway("old", "old-uid"), ownerTestGateway("new", "new-uid")},
			policy:  ownerTestTPP([]metav1.OwnerReference{gatewayOwner("old", "old-uid")}, ownerTestTarget(KindGateway, "new")),
			want:    []metav1.OwnerReference{gatewayOwner("new", "new-uid")},
		},
		{
			name:    "keeps owners it does not manage",
			objects: []client.Object{ownerTestGateway("web", "gw-uid")},
			policy:  ownerTestTPP([]metav1.OwnerReference{proxyOwner}, ownerTestTarget(KindGateway, "web")),
			want:    []metav1.OwnerReference{proxyOwner, gatewayOwner("web", "gw-uid")},
		},
		{
			name:    "owned by every gateway it targets",
			objects: []client.Object{ownerTestGateway("a", "a-uid"), ownerTestGateway("b", "b-uid")},
			policy:  ownerTestTPP(nil, ownerTestTarget(KindGateway, "a"), ownerTestTarget(KindGateway, "b")),
			want:    []metav1.OwnerReference{gatewayOwner("a", "a-uid"), gatewayOwner("b", "b-uid")},
		},
		{
			name:    "keeps the live target when one of two is deleted",
			objects: []client.Object{ownerTestGateway("b", "b-uid")},
			policy: ownerTestTPP([]metav1.OwnerReference{gatewayOwner("a", "a-uid"), gatewayOwner("b", "b-uid")},
				ownerTestTarget(KindGateway, "a"), ownerTestTarget(KindGateway, "b")),
			want: []metav1.OwnerReference{gatewayOwner("a", "a-uid"), gatewayOwner("b", "b-uid")},
		},
		{
			name: "not owned by a gateway being deleted",
			objects: []client.Object{func() client.Object {
				gw := ownerTestGateway("web", "gw-uid")
				gw.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				gw.Finalizers = []string{"test"}
				return gw
			}()},
			policy: ownerTestTPP(nil, ownerTestTarget(KindGateway, "web")),
			want:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cl := fake.NewClientBuilder().
				WithScheme(policyOwnerTestScheme(t)).
				WithObjects(append(tt.objects, tt.policy)...).
				Build()

			reconcilePolicyOwners(t, cl)

			got := getTPPOwners(t, cl, tt.policy.Name)
			assert.Equal(t, tt.want, got)

			var tpp networkingv1alpha.TrafficProtectionPolicy
			require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(tt.policy), &tpp))
			assert.Equal(t, tt.policy.Spec, tpp.Spec, "the policy spec must not change")
		})
	}
}

func TestPolicyTargetOwner_AdoptsTargetCreatedLater(t *testing.T) {
	policy := ownerTestTPP(nil, ownerTestTarget(KindGateway, "web"))
	cl := fake.NewClientBuilder().
		WithScheme(policyOwnerTestScheme(t)).
		WithObjects(policy).
		Build()

	reconcilePolicyOwners(t, cl)
	assert.Empty(t, getTPPOwners(t, cl, "web"))

	require.NoError(t, cl.Create(context.Background(), ownerTestGateway("web", "gw-uid")))
	reconcilePolicyOwners(t, cl)
	assert.Equal(t, []metav1.OwnerReference{gatewayOwner("web", "gw-uid")}, getTPPOwners(t, cl, "web"))
}

func TestPolicyTargetOwner_SecurityPolicyOwnedByItsGateway(t *testing.T) {
	cl := fake.NewClientBuilder().
		WithScheme(policyOwnerTestScheme(t)).
		WithObjects(ownerTestGateway("web", "gw-uid"), ownerTestSecurityPolicy()).
		Build()

	reconcilePolicyOwners(t, cl)

	assert.Equal(t, []metav1.OwnerReference{gatewayOwner("web", "gw-uid")}, getSecurityPolicyOwners(t, cl, "web"))
}

func TestPolicyTargetOwner_BasicAuthSecret(t *testing.T) {
	tests := []struct {
		name   string
		owners []metav1.OwnerReference
		want   []metav1.OwnerReference
		writes int
	}{
		{
			name:   "loses the owner of its policy",
			owners: []metav1.OwnerReference{securityPolicyOwner("web-uid")},
			want:   nil,
			writes: 1,
		},
		{
			name:   "loses the owner of an earlier policy of the same name",
			owners: []metav1.OwnerReference{securityPolicyOwner("earlier-web-uid")},
			want:   nil,
			writes: 1,
		},
		{
			name:   "keeps its other owners",
			owners: []metav1.OwnerReference{otherWriterOwner, securityPolicyOwner("web-uid")},
			want:   []metav1.OwnerReference{otherWriterOwner},
			writes: 1,
		},
		{
			name:   "is not written when no policy owns it",
			owners: []metav1.OwnerReference{otherWriterOwner},
			want:   []metav1.OwnerReference{otherWriterOwner},
			writes: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := fake.NewClientBuilder().
				WithScheme(policyOwnerTestScheme(t)).
				WithObjects(ownerTestSecurityPolicy(), ownerTestBasicAuthSecret(tt.owners...)).
				Build()
			writes := 0
			cl := interceptPolicyOwnerPatches(t, base, secretGVK, func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				writes++
				return c.Patch(ctx, obj, p, opts...)
			})

			reconcilePolicyOwners(t, cl)

			assert.Equal(t, tt.want, getOwners(t, cl, secretGVK, "web-basic-auth"))
			assert.Equal(t, tt.writes, writes)
		})
	}
}

func TestPolicyTargetOwner_BasicAuthSecretMissing(t *testing.T) {
	cl := fake.NewClientBuilder().
		WithScheme(policyOwnerTestScheme(t)).
		WithObjects(ownerTestSecurityPolicy()).
		Build()

	reconcilePolicyOwners(t, cl)

	err := cl.Get(context.Background(), client.ObjectKey{Namespace: policyOwnerTestNamespace, Name: "web-basic-auth"}, &corev1.Secret{})
	assert.True(t, apierrors.IsNotFound(err), "the Secret is not created")
}

func TestPolicyTargetOwner_BasicAuthSecretReadError(t *testing.T) {
	readFailed := apierrors.NewServiceUnavailable("the secret cannot be read")
	base := fake.NewClientBuilder().
		WithScheme(policyOwnerTestScheme(t)).
		WithObjects(ownerTestSecurityPolicy(), ownerTestBasicAuthSecret(securityPolicyOwner("web-uid"))).
		Build()
	cl := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return readFailed
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	result, err := tryReconcilePolicyOwners(cl)

	require.ErrorIs(t, err, readFailed, "a failed read stays a reconcile error")
	assert.Zero(t, result)
}

func TestPolicyTargetOwner_BasicAuthSecretOfPolicyBeingDeleted(t *testing.T) {
	policy := ownerTestSecurityPolicy()
	policy.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
	policy.SetFinalizers([]string{"test"})
	cl := fake.NewClientBuilder().
		WithScheme(policyOwnerTestScheme(t)).
		WithObjects(ownerTestGateway("web", "gw-uid"), policy, ownerTestBasicAuthSecret(securityPolicyOwner("web-uid"))).
		Build()

	reconcilePolicyOwners(t, cl)

	assert.Empty(t, getOwners(t, cl, secretGVK, "web-basic-auth"), "the Secret loses the owner of a policy being deleted")
	assert.Empty(t, getSecurityPolicyOwners(t, cl, "web"), "a policy being deleted gets no owner")
}

func TestPolicyTargetOwner_PolicyOutlivesOneOfTwoTargets(t *testing.T) {
	policy := ownerTestTPP(nil, ownerTestTarget(KindGateway, "a"), ownerTestTarget(KindGateway, "b"))
	gatewayA := ownerTestGateway("a", "a-uid")
	cl := fake.NewClientBuilder().
		WithScheme(policyOwnerTestScheme(t)).
		WithObjects(policy, gatewayA, ownerTestGateway("b", "b-uid")).
		Build()

	reconcilePolicyOwners(t, cl)
	want := []metav1.OwnerReference{gatewayOwner("a", "a-uid"), gatewayOwner("b", "b-uid")}
	assert.Equal(t, want, getTPPOwners(t, cl, "web"))

	require.NoError(t, cl.Delete(context.Background(), gatewayA))
	reconcilePolicyOwners(t, cl)

	owners := getTPPOwners(t, cl, "web")
	assert.Equal(t, want, owners, "the policy keeps an owner for the target that is still there")
	assert.Contains(t, owners, gatewayOwner("b", "b-uid"))
}

func TestPolicyTargetOwner_SkipsDownstreamNamespaces(t *testing.T) {
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   policyOwnerTestNamespace,
		Labels: map[string]string{downstreamclient.UpstreamOwnerNamespaceLabel: "tenant"},
	}}
	cl := fake.NewClientBuilder().
		WithScheme(policyOwnerTestScheme(t)).
		WithObjects(namespace, ownerTestGateway("web", "gw-uid"), ownerTestTPP(nil, ownerTestTarget(KindGateway, "web"))).
		Build()

	reconcilePolicyOwners(t, cl)

	assert.Empty(t, getTPPOwners(t, cl, "web"))
}

var otherWriterOwner = metav1.OwnerReference{APIVersion: networkingv1alpha.GroupVersion.String(), Kind: KindHTTPProxy, Name: "web", UID: "proxy-uid"}

type policyOwnerPatch func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error

func interceptPolicyOwnerPatches(t *testing.T, cl client.WithWatch, kind schema.GroupVersionKind, patch policyOwnerPatch) client.Client {
	t.Helper()
	return interceptor.NewClient(cl, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			got, err := apiutil.GVKForObject(obj, c.Scheme())
			require.NoError(t, err)
			if got != kind {
				return c.Patch(ctx, obj, p, opts...)
			}
			return patch(ctx, c, obj, p, opts...)
		},
	})
}

func addOtherWriterOwner(t *testing.T, ctx context.Context, c client.Client, kind schema.GroupVersionKind, key client.ObjectKey) {
	t.Helper()
	current := newUnstructuredForGVK(kind)
	require.NoError(t, c.Get(ctx, key, current))
	current.SetOwnerReferences(append(current.GetOwnerReferences(), otherWriterOwner))
	require.NoError(t, c.Update(ctx, current))
}

func getOwners(t *testing.T, cl client.Client, kind schema.GroupVersionKind, name string) []metav1.OwnerReference {
	t.Helper()
	obj := newUnstructuredForGVK(kind)
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: policyOwnerTestNamespace, Name: name}, obj))
	return obj.GetOwnerReferences()
}

func TestPolicyTargetOwner_RequeuesOnConflictOnly(t *testing.T) {
	timedOut := apierrors.NewTimeoutError("request did not complete within requested timeout - context deadline exceeded", 0)
	tests := []struct {
		kind   schema.GroupVersionKind
		object string
		want   []metav1.OwnerReference
	}{
		{networkingv1alpha.GroupVersion.WithKind(KindTrafficProtectionPolicy), "web", []metav1.OwnerReference{otherWriterOwner, gatewayOwner("web", "gw-uid")}},
		{envoySecurityPolicyGVK, "web", []metav1.OwnerReference{otherWriterOwner, gatewayOwner("web", "gw-uid")}},
		{secretGVK, "web-basic-auth", []metav1.OwnerReference{otherWriterOwner}},
	}

	for _, tt := range tests {
		t.Run(tt.kind.Kind, func(t *testing.T) {
			saves := 0
			base := fake.NewClientBuilder().
				WithScheme(policyOwnerTestScheme(t)).
				WithObjects(
					ownerTestGateway("web", "gw-uid"),
					ownerTestTPP(nil, ownerTestTarget(KindGateway, "web")),
					ownerTestSecurityPolicy(),
					ownerTestBasicAuthSecret(securityPolicyOwner("web-uid")),
				).
				Build()
			cl := interceptPolicyOwnerPatches(t, base, tt.kind, func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				saves++
				switch saves {
				case 1:
					return timedOut
				case 2:
					addOtherWriterOwner(t, ctx, c, tt.kind, client.ObjectKeyFromObject(obj))
				}
				return c.Patch(ctx, obj, p, opts...)
			})

			result, err := tryReconcilePolicyOwners(cl)

			require.ErrorIs(t, err, timedOut, "a failed write stays a reconcile error")
			assert.Zero(t, result)

			result, err = tryReconcilePolicyOwners(cl)

			require.NoError(t, err, "a write race is not a reconcile error")
			assert.Equal(t, conflictRequeueInterval, result.RequeueAfter, "the race requeues after the fixed interval")

			result, err = tryReconcilePolicyOwners(cl)

			require.NoError(t, err)
			assert.Zero(t, result, "the next reconcile finishes")
			assert.Equal(t, tt.want, getOwners(t, cl, tt.kind, tt.object), "the other writer's owner stays")
		})
	}
}

func TestPolicyTargetOwner_RequeuesOnConflictFromAnAPIServer(t *testing.T) {
	base := startDownstreamEnv(t, append([]string{filepath.Join("..", "..", "config", "crd", "bases"), envoyGatewayCRDDir}, installedGatewayAPICRDPaths(t)...))
	ctx := context.Background()
	route := ownerTestRoute("web", "")
	require.NoError(t, base.Create(ctx, route))
	policy := ownerTestTPP(nil, ownerTestTarget(KindHTTPRoute, "web"))
	policy.Spec.RuleSets = []networkingv1alpha.TrafficProtectionPolicyRuleSet{{Type: networkingv1alpha.TrafficProtectionPolicyOWASPCoreRuleSet}}
	require.NoError(t, base.Create(ctx, policy))
	kind := networkingv1alpha.GroupVersion.WithKind(KindTrafficProtectionPolicy)
	raced := false
	cl := interceptPolicyOwnerPatches(t, base, kind, func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		if !raced {
			raced = true
			addOtherWriterOwner(t, ctx, c, kind, client.ObjectKeyFromObject(obj))
		}
		return c.Patch(ctx, obj, p, opts...)
	})

	result, err := tryReconcilePolicyOwners(cl)

	require.NoError(t, err, "the API server's Conflict is not a reconcile error")
	assert.Equal(t, conflictRequeueInterval, result.RequeueAfter, "the race requeues after the fixed interval")

	result, err = tryReconcilePolicyOwners(cl)

	require.NoError(t, err)
	assert.Zero(t, result, "the next reconcile finishes")
	routeOwner := metav1.OwnerReference{APIVersion: gatewayv1.GroupVersion.String(), Kind: KindHTTPRoute, Name: "web", UID: route.UID}
	assert.Equal(t, []metav1.OwnerReference{otherWriterOwner, routeOwner}, getOwners(t, base, kind, policy.Name), "the other writer's owner stays")
}
