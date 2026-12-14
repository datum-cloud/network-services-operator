// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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

func ownerTestSecurityPolicy(name, gatewayName, usersSecret string) *unstructured.Unstructured {
	obj := newUnstructuredForGVK(envoySecurityPolicyGVK)
	obj.SetNamespace(policyOwnerTestNamespace)
	obj.SetName(name)
	obj.SetUID(types.UID(name + "-uid"))
	spec := map[string]any{
		"targetRefs": []any{
			map[string]any{"group": gatewayv1.GroupName, "kind": KindGateway, "name": gatewayName},
		},
	}
	if usersSecret != "" {
		spec["basicAuth"] = map[string]any{"users": map[string]any{"name": usersSecret}}
	}
	obj.Object["spec"] = spec
	return obj
}

func ownerTestSecret(name string, owners ...metav1.OwnerReference) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: policyOwnerTestNamespace, Name: name, OwnerReferences: owners}}
}

func gatewayOwner(name, uid string) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: gatewayv1.GroupVersion.String(), Kind: KindGateway, Name: name, UID: types.UID(uid)}
}

func securityPolicyOwner(name, uid string) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: envoySecurityPolicyGVK.GroupVersion().String(), Kind: envoySecurityPolicyGVK.Kind, Name: name, UID: types.UID(uid)}
}

func reconcilePolicyOwners(t *testing.T, cl client.Client) {
	t.Helper()
	r := &PolicyTargetOwnerReconciler{mgr: &fakeMockManager{cl: cl}}
	_, err := r.Reconcile(context.Background(), NamespaceReconcileRequest{Namespace: policyOwnerTestNamespace, ClusterName: "test"})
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

func getSecretOwners(t *testing.T, cl client.Client, name string) []metav1.OwnerReference {
	t.Helper()
	var secret corev1.Secret
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: policyOwnerTestNamespace, Name: name}, &secret))
	return secret.OwnerReferences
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

func TestPolicyTargetOwner_BasicAuth(t *testing.T) {
	newClient := func(t *testing.T, objects ...client.Object) client.Client {
		return fake.NewClientBuilder().WithScheme(policyOwnerTestScheme(t)).WithObjects(objects...).Build()
	}

	t.Run("security policy owned by its gateway and its secret owned by the policy", func(t *testing.T) {
		cl := newClient(t,
			ownerTestGateway("web", "gw-uid"),
			ownerTestSecurityPolicy("web", "web", "web-basic-auth"),
			ownerTestSecret("web-basic-auth"),
			ownerTestSecret("unrelated"),
		)

		reconcilePolicyOwners(t, cl)

		assert.Equal(t, []metav1.OwnerReference{gatewayOwner("web", "gw-uid")}, getSecurityPolicyOwners(t, cl, "web"))
		assert.Equal(t, []metav1.OwnerReference{securityPolicyOwner("web", "web-uid")}, getSecretOwners(t, cl, "web-basic-auth"))
		assert.Empty(t, getSecretOwners(t, cl, "unrelated"))
	})

	t.Run("secret survives a policy recreated under the same name", func(t *testing.T) {
		cl := newClient(t,
			ownerTestSecurityPolicy("web", "web", "web-basic-auth"),
			ownerTestSecret("web-basic-auth", securityPolicyOwner("web", "previous-web-uid")),
		)

		reconcilePolicyOwners(t, cl)

		assert.Contains(t, getSecretOwners(t, cl, "web-basic-auth"), securityPolicyOwner("web", "web-uid"), "the live policy using the secret must own it")
	})

	t.Run("secret of a deleted policy keeps its owner so it is collected", func(t *testing.T) {
		cl := newClient(t, ownerTestSecret("old-basic-auth", securityPolicyOwner("old", "old-uid")))

		reconcilePolicyOwners(t, cl)

		assert.Equal(t, []metav1.OwnerReference{securityPolicyOwner("old", "old-uid")}, getSecretOwners(t, cl, "old-basic-auth"))
	})

	t.Run("secret released by a policy that stops using it", func(t *testing.T) {
		cl := newClient(t,
			ownerTestSecurityPolicy("web", "web", ""),
			ownerTestSecret("web-basic-auth", securityPolicyOwner("web", "web-uid")),
		)

		reconcilePolicyOwners(t, cl)

		assert.Empty(t, getSecretOwners(t, cl, "web-basic-auth"))
	})

	t.Run("secret not named for the policy is not adopted", func(t *testing.T) {
		cl := newClient(t,
			ownerTestSecurityPolicy("a", "a", "shared-credentials"),
			ownerTestSecurityPolicy("b", "b", "a-basic-auth"),
			ownerTestSecret("shared-credentials"),
			ownerTestSecret("a-basic-auth"),
		)

		reconcilePolicyOwners(t, cl)

		assert.Empty(t, getSecretOwners(t, cl, "shared-credentials"))
		assert.Empty(t, getSecretOwners(t, cl, "a-basic-auth"))
	})

	t.Run("secret in another namespace is not adopted", func(t *testing.T) {
		policy := ownerTestSecurityPolicy("web", "web", "web-basic-auth")
		policy.Object["spec"].(map[string]any)["basicAuth"] = map[string]any{"users": map[string]any{"name": "web-basic-auth", "namespace": "other"}}
		cl := newClient(t, policy, ownerTestSecret("web-basic-auth"))

		reconcilePolicyOwners(t, cl)

		assert.Empty(t, getSecretOwners(t, cl, "web-basic-auth"))
	})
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
