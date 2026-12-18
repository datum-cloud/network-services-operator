// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	downstreamclient "go.datum.net/network-services-operator/internal/downstreamclient"
)

const (
	policyTargetOwnerControllerName = "policy-target-owner"
	basicAuthSecretSuffix           = "-basic-auth"
)

var envoySecurityPolicyGVK = schema.GroupVersionKind{Group: groupEnvoyGateway, Version: versionV1Alpha1, Kind: "SecurityPolicy"}

type PolicyTargetOwnerReconciler struct {
	mgr mcmanager.Manager
}

type policyTargetKey struct {
	kind string
	name string
}

// +kubebuilder:rbac:groups=networking.datumapis.com,resources=trafficprotectionpolicies,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=gateway.envoyproxy.io,resources=securitypolicies,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways;httproutes,verbs=get;list;watch

func (r *PolicyTargetOwnerReconciler) Reconcile(ctx context.Context, req NamespaceReconcileRequest) (ctrl.Result, error) {
	logger := log.FromContext(ctx, "cluster", req.ClusterName, jsonKeyNamespace, req.Namespace)
	ctx = log.IntoContext(ctx, logger)

	cl, err := r.mgr.GetCluster(ctx, req.ClusterName)
	if err != nil {
		return ctrl.Result{}, err
	}
	err = setPolicyOwners(ctx, cl.GetClient(), req.Namespace)
	if apierrors.IsConflict(err) {
		logger.Info("resource changed while reconciling; requeueing", "error", err.Error())
		return ctrl.Result{RequeueAfter: conflictRequeueInterval}, nil
	}
	return ctrl.Result{}, err
}

func setPolicyOwners(ctx context.Context, c client.Client, namespace string) error {
	var ns corev1.Namespace
	if err := c.Get(ctx, client.ObjectKey{Name: namespace}, &ns); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to get namespace: %w", err)
	}
	if _, ok := ns.Labels[downstreamclient.UpstreamOwnerNamespaceLabel]; ok {
		return nil
	}

	targets, err := livePolicyTargets(ctx, c, namespace)
	if err != nil {
		return err
	}
	if err := ownTrafficProtectionPolicies(ctx, c, namespace, targets); err != nil {
		return err
	}
	securityPolicies, err := liveSecurityPolicies(ctx, c, namespace)
	if err != nil {
		return err
	}
	if err := ownSecurityPolicies(ctx, c, securityPolicies, targets); err != nil {
		return err
	}

	return ownBasicAuthSecrets(ctx, c, namespace, securityPolicies)
}

func ownTrafficProtectionPolicies(ctx context.Context, c client.Client, namespace string, targets map[policyTargetKey]types.UID) error {
	var trafficProtectionPolicies networkingv1alpha.TrafficProtectionPolicyList
	if err := c.List(ctx, &trafficProtectionPolicies, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("failed to list trafficprotectionpolicies: %w", err)
	}
	for i := range trafficProtectionPolicies.Items {
		policy := &trafficProtectionPolicies.Items[i]
		if !policy.DeletionTimestamp.IsZero() {
			continue
		}
		var refs []policyTargetKey
		for _, ref := range policy.Spec.TargetRefs {
			refs = appendPolicyTarget(refs, string(ref.Group), string(ref.Kind), string(ref.Name))
		}
		if err := patchOwnerReferences(ctx, c, policy, targetOwnerReferences(policy.OwnerReferences, refs, targets)); err != nil {
			return err
		}
	}
	return nil
}

func liveSecurityPolicies(ctx context.Context, c client.Client, namespace string) ([]*unstructured.Unstructured, error) {
	securityPolicies := &unstructured.UnstructuredList{}
	securityPolicies.SetGroupVersionKind(envoySecurityPolicyGVK.GroupVersion().WithKind(envoySecurityPolicyGVK.Kind + "List"))
	if err := c.List(ctx, securityPolicies, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("failed to list securitypolicies: %w", err)
	}
	live := make([]*unstructured.Unstructured, 0, len(securityPolicies.Items))
	for i := range securityPolicies.Items {
		if securityPolicies.Items[i].GetDeletionTimestamp().IsZero() {
			live = append(live, &securityPolicies.Items[i])
		}
	}
	return live, nil
}

func ownSecurityPolicies(ctx context.Context, c client.Client, policies []*unstructured.Unstructured, targets map[policyTargetKey]types.UID) error {
	for _, policy := range policies {
		if err := patchOwnerReferences(ctx, c, policy, targetOwnerReferences(policy.GetOwnerReferences(), securityPolicyTargets(policy), targets)); err != nil {
			return err
		}
	}
	return nil
}

func livePolicyTargets(ctx context.Context, c client.Client, namespace string) (map[policyTargetKey]types.UID, error) {
	targets := make(map[policyTargetKey]types.UID)

	var gateways gatewayv1.GatewayList
	if err := c.List(ctx, &gateways, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("failed to list gateways: %w", err)
	}
	for i := range gateways.Items {
		if gateways.Items[i].DeletionTimestamp.IsZero() {
			targets[policyTargetKey{kind: KindGateway, name: gateways.Items[i].Name}] = gateways.Items[i].UID
		}
	}

	var routes gatewayv1.HTTPRouteList
	if err := c.List(ctx, &routes, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("failed to list httproutes: %w", err)
	}
	for i := range routes.Items {
		if routes.Items[i].DeletionTimestamp.IsZero() {
			targets[policyTargetKey{kind: KindHTTPRoute, name: routes.Items[i].Name}] = routes.Items[i].UID
		}
	}

	return targets, nil
}

func appendPolicyTarget(refs []policyTargetKey, group, kind, name string) []policyTargetKey {
	if group != gatewayv1.GroupName || (kind != KindGateway && kind != KindHTTPRoute) || name == "" {
		return refs
	}
	return append(refs, policyTargetKey{kind: kind, name: name})
}

func securityPolicyTargets(policy *unstructured.Unstructured) []policyTargetKey {
	spec, _ := policy.Object["spec"].(map[string]any)
	var refs []policyTargetKey
	add := func(ref map[string]any) {
		group, _ := ref["group"].(string)
		kind, _ := ref["kind"].(string)
		name, _ := ref[jsonKeyName].(string)
		refs = appendPolicyTarget(refs, group, kind, name)
	}
	if ref := mapField(spec, "targetRef"); ref != nil {
		add(ref)
	}
	items, _ := spec["targetRefs"].([]any)
	for _, item := range items {
		if ref, ok := item.(map[string]any); ok {
			add(ref)
		}
	}
	return refs
}

func policyTargetForOwner(owner metav1.OwnerReference) (policyTargetKey, bool) {
	gv, err := schema.ParseGroupVersion(owner.APIVersion)
	if err != nil || gv.Group != gatewayv1.GroupName || (owner.Kind != KindGateway && owner.Kind != KindHTTPRoute) {
		return policyTargetKey{}, false
	}
	return policyTargetKey{kind: owner.Kind, name: owner.Name}, true
}

func targetOwnerReferences(existing []metav1.OwnerReference, refs []policyTargetKey, targets map[policyTargetKey]types.UID) []metav1.OwnerReference {
	wanted := sets.New(refs...)
	held := sets.New[policyTargetKey]()

	owners := make([]metav1.OwnerReference, 0, len(existing)+len(refs))
	for _, owner := range existing {
		if key, ok := policyTargetForOwner(owner); ok {
			if !wanted.Has(key) {
				continue
			}
			held.Insert(key)
		}
		owners = append(owners, owner)
	}

	for _, ref := range refs {
		if held.Has(ref) {
			continue
		}
		uid, ok := targets[ref]
		if !ok {
			continue
		}
		held.Insert(ref)
		owners = append(owners, metav1.OwnerReference{
			APIVersion: gatewayv1.GroupVersion.String(),
			Kind:       ref.kind,
			Name:       ref.name,
			UID:        uid,
		})
	}

	return owners
}

func basicAuthUsersSecret(policy *unstructured.Unstructured) (string, bool) {
	spec, _ := policy.Object["spec"].(map[string]any)
	users := mapField(mapField(spec, "basicAuth"), "users")
	name, _ := users[jsonKeyName].(string)
	if name != policy.GetName()+basicAuthSecretSuffix {
		return "", false
	}
	if namespace, _ := users[jsonKeyNamespace].(string); namespace != "" && namespace != policy.GetNamespace() {
		return "", false
	}
	return name, true
}

func isSecurityPolicyOwner(owner metav1.OwnerReference) bool {
	gv, err := schema.ParseGroupVersion(owner.APIVersion)
	return err == nil && gv.Group == envoySecurityPolicyGVK.Group && owner.Kind == envoySecurityPolicyGVK.Kind
}

func ownBasicAuthSecrets(ctx context.Context, c client.Client, namespace string, policies []*unstructured.Unstructured) error {
	byName := make(map[string]*unstructured.Unstructured, len(policies))
	users := make(map[string][]*unstructured.Unstructured)
	for _, policy := range policies {
		byName[policy.GetName()] = policy
		if secretName, ok := basicAuthUsersSecret(policy); ok {
			users[secretName] = append(users[secretName], policy)
		}
	}
	for _, list := range users {
		sort.Slice(list, func(i, j int) bool { return list[i].GetName() < list[j].GetName() })
	}

	secrets := &unstructured.UnstructuredList{}
	secrets.SetGroupVersionKind(secretGVK.GroupVersion().WithKind(secretGVK.Kind + "List"))
	if err := c.List(ctx, secrets, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("failed to list secrets: %w", err)
	}
	for i := range secrets.Items {
		secret := &secrets.Items[i]
		if !secret.GetDeletionTimestamp().IsZero() {
			continue
		}
		owners := basicAuthSecretOwnerReferences(secret.GetOwnerReferences(), users[secret.GetName()], byName)
		if err := patchOwnerReferences(ctx, c, secret, owners); err != nil {
			return err
		}
	}
	return nil
}

func basicAuthSecretOwnerReferences(existing []metav1.OwnerReference, users []*unstructured.Unstructured, policies map[string]*unstructured.Unstructured) []metav1.OwnerReference {
	using := sets.New[types.UID]()
	for _, policy := range users {
		using.Insert(policy.GetUID())
	}
	held := sets.New[types.UID]()

	owners := make([]metav1.OwnerReference, 0, len(existing)+len(users))
	for _, owner := range existing {
		if isSecurityPolicyOwner(owner) {
			if policy, ok := policies[owner.Name]; ok && policy.GetUID() == owner.UID && !using.Has(owner.UID) {
				continue
			}
			held.Insert(owner.UID)
		}
		owners = append(owners, owner)
	}

	for _, policy := range users {
		if held.Has(policy.GetUID()) {
			continue
		}
		owners = append(owners, metav1.OwnerReference{
			APIVersion: envoySecurityPolicyGVK.GroupVersion().String(),
			Kind:       envoySecurityPolicyGVK.Kind,
			Name:       policy.GetName(),
			UID:        policy.GetUID(),
		})
	}

	return owners
}

func patchOwnerReferences(ctx context.Context, c client.Client, obj client.Object, owners []metav1.OwnerReference) error {
	if equality.Semantic.DeepEqual(obj.GetOwnerReferences(), owners) {
		return nil
	}
	before, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("unexpected object type %T", obj)
	}
	obj.SetOwnerReferences(owners)
	if err := c.Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}), client.FieldOwner(fieldOwner(policyTargetOwnerControllerName))); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("failed to set owners of %s/%s: %w", obj.GetNamespace(), obj.GetName(), err))
	}
	log.FromContext(ctx).Info("set policy owners", jsonKeyName, obj.GetName(), "owners", len(owners))
	return nil
}

func (r *PolicyTargetOwnerReconciler) SetupWithManager(mgr mcmanager.Manager) error {
	r.mgr = mgr

	return mcbuilder.TypedControllerManagedBy[NamespaceReconcileRequest](mgr).
		Watches(&networkingv1alpha.TrafficProtectionPolicy{}, EnqueueRequestForObjectNamespace).
		Watches(newUnstructuredForGVK(envoySecurityPolicyGVK), EnqueueRequestForObjectNamespace).
		Watches(&gatewayv1.Gateway{}, EnqueueRequestForObjectNamespace).
		Watches(&gatewayv1.HTTPRoute{}, EnqueueRequestForObjectNamespace).
		Watches(newUnstructuredForGVK(secretGVK), EnqueueRequestForObjectNamespace).
		Named(policyTargetOwnerControllerName).
		Complete(r)
}
