// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/downstreamclient"
)

type authoritativeNLBClient struct {
	client.Client
	reader client.Reader
}

func (c authoritativeNLBClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, opts...)
}
func (c authoritativeNLBClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.reader.List(ctx, list, opts...)
}

func nlbAuthoritativeClient(c client.Client, reader client.Reader) client.Client {
	if reader == nil {
		return c
	}
	return authoritativeNLBClient{Client: c, reader: reader}
}

func parentRouteIntentFinalizer(parent string) string {
	sum := sha256.Sum256([]byte(parent))
	return fmt.Sprintf("networking.datumapis.com/nlb-parent-%x", sum[:8])
}

func (r *NetworkLoadBalancerCellIntentReconciler) reconcileParentIntents(ctx context.Context, project string, projectClient client.Client, key client.ObjectKey) (ctrl.Result, error) {
	hub := nlbAuthoritativeClient(r.HubCluster.GetClient(), r.HubCluster.GetAPIReader())
	var parent api.NetworkLoadBalancer
	err := projectClient.Get(ctx, key, &parent)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	present := err == nil
	var routes api.NetworkLoadBalancerRouteList
	if err := projectClient.List(ctx, &routes, client.InNamespace(key.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	var desired []api.NetworkLoadBalancerCellIntent
	var held []api.NetworkLoadBalancerCellIntent
	namespacePending := false
	if present && parent.DeletionTimestamp.IsZero() {
		strategy := downstreamclient.NewMappedNamespaceResourceStrategy(project, projectClient, hub)
		namespace, err := strategy.GetDownstreamNamespaceNameForUpstreamNamespace(ctx, key.Namespace)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		namespacePending = apierrors.IsNotFound(err)
		if err == nil {
			for i := range routes.Items {
				route := &routes.Items[i]
				if !route.DeletionTimestamp.IsZero() || !routeReferencesParent(route, key.Name) {
					continue
				}
				finalizer := parentRouteIntentFinalizer(key.Name)
				changed := controllerutil.AddFinalizer(route, finalizer)
				if route.Annotations[finalizer] != key.Name {
					if route.Annotations == nil {
						route.Annotations = map[string]string{}
					}
					route.Annotations[finalizer] = key.Name
					changed = true
				}
				if changed {
					if err := projectClient.Update(ctx, route); err != nil {
						return ctrl.Result{}, err
					}
				}
				wanted, heldIntents, err := buildNetworkLoadBalancerCellIntentSet(ctx, projectClient, project, namespace, route)
				if err != nil {
					return ctrl.Result{}, err
				}
				for _, intent := range wanted {
					if intent.Spec.Source.ParentUID == string(parent.UID) {
						desired = append(desired, intent)
					}
				}
				for _, intent := range heldIntents {
					if intent.Spec.Source.ParentUID == string(parent.UID) {
						held = append(held, intent)
					}
				}
			}
		}
	}
	retirementPending := false
	if present {
		retirementPending, err = r.publishAllocationAuthorities(ctx, projectClient, hub, project, &parent)
		if err != nil {
			return ctrl.Result{}, err
		}
	}
	pending, kept, err := reconcileParentHubIntents(ctx, hub, project, key, desired, held)
	if err != nil {
		return ctrl.Result{}, err
	}
	if present && parent.DeletionTimestamp.IsZero() {
		if err := reportConfigApplied(ctx, projectClient, &parent, kept); err != nil {
			return ctrl.Result{}, err
		}
	}
	current, err := parentPublishedIntents(ctx, hub, project, key)
	if err != nil {
		return ctrl.Result{}, err
	}
	if present {
		if err := acknowledgeRetiredAllocations(ctx, projectClient, &parent, current); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := releaseParentRouteFinalizers(ctx, projectClient, hub, project, key, routes.Items, current, !present || !parent.DeletionTimestamp.IsZero()); err != nil {
		return ctrl.Result{}, err
	}
	if pending || namespacePending || retirementPending {
		return ctrl.Result{RequeueAfter: nlbIntentRetry}, nil
	}
	return ctrl.Result{}, nil
}

func routeReferencesParent(route *api.NetworkLoadBalancerRoute, parent string) bool {
	return slices.ContainsFunc(route.Spec.ParentRefs, func(ref api.NetworkLoadBalancerRouteParentRef) bool {
		return ref.Name == parent && (ref.Namespace == "" || ref.Namespace == route.Namespace)
	})
}

func parentPublishedIntents(ctx context.Context, hub client.Client, project string, key client.ObjectKey) ([]api.NetworkLoadBalancerCellIntent, error) {
	var list api.NetworkLoadBalancerCellIntentList
	if err := hub.List(ctx, &list, client.MatchingLabels{
		downstreamclient.UpstreamOwnerClusterNameLabel: "cluster-" + strings.ReplaceAll(project, "/", "_"),
		downstreamclient.UpstreamOwnerNamespaceLabel:   key.Namespace,
	}); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list.Items, func(intent api.NetworkLoadBalancerCellIntent) bool {
		src := intent.Spec.Source
		return src.ProjectCluster != project || src.Namespace != key.Namespace || src.ParentName != key.Name
	}), nil
}

func reconcileParentHubIntents(ctx context.Context, hub client.Client, project string, key client.ObjectKey, desired, held []api.NetworkLoadBalancerCellIntent) (bool, int, error) {
	existing, err := parentPublishedIntents(ctx, hub, project, key)
	if err != nil {
		return false, 0, err
	}
	desired, kept := keepServingHeldIntents(desired, existing, held)
	wanted := make(map[string]api.NetworkLoadBalancerCellIntent, len(desired))
	for _, intent := range desired {
		wanted[intent.Name] = intent
	}
	pending := false
	for i := range existing {
		intent := &existing[i]
		if intent.Spec.Allocation != nil {
			continue
		}
		if _, keep := wanted[intent.Name]; keep {
			continue
		}
		if intentWithdrawalAcknowledged(intent) {
			if err := deleteAcknowledgedIntent(ctx, hub, intent); err != nil {
				return false, 0, err
			}
			continue
		}
		pending = true
		if intent.Spec.State == api.NetworkLoadBalancerCellIntentWithdrawn && len(intent.Spec.Backends) == 0 {
			continue
		}
		intent.Spec.State = api.NetworkLoadBalancerCellIntentWithdrawn
		intent.Spec.Backends = nil
		if err := hub.Update(ctx, intent); err != nil {
			return false, 0, err
		}
	}
	for _, want := range desired {
		current := &api.NetworkLoadBalancerCellIntent{ObjectMeta: metav1.ObjectMeta{Name: want.Name, Namespace: want.Namespace}}
		_, err := controllerutil.CreateOrUpdate(ctx, hub, current, func() error {
			if current.UID != "" && (current.Spec.Source.RouteUID != want.Spec.Source.RouteUID || current.Spec.Source.ParentUID != want.Spec.Source.ParentUID) {
				return fmt.Errorf("cell intent %s belongs to another source", current.Name)
			}
			current.Labels, _ = replaceOwnedLabels(current.Labels, want.Labels, platformLabelPrefixes, nil)
			current.Spec = want.Spec
			return nil
		})
		if err != nil {
			return false, 0, err
		}
	}
	return pending, kept, nil
}

// keepServingHeldIntents republishes held intents that are already serving on
// the hub with the same network and address group. The published spec stays,
// but the backends are the current ones. Kept intents join the conflict check
// with desired, so an overlapping pair is withdrawn together.
func keepServingHeldIntents(desired, existing, held []api.NetworkLoadBalancerCellIntent) ([]api.NetworkLoadBalancerCellIntent, int) {
	combined := slices.Clone(desired)
	kept := 0
	for _, h := range held {
		i := slices.IndexFunc(existing, func(e api.NetworkLoadBalancerCellIntent) bool { return e.Name == h.Name })
		if i < 0 || existing[i].Spec.Allocation != nil || !cellIntentRequestsServing(&existing[i]) || !cellIntentRequestsServing(&h) {
			continue
		}
		e, want := existing[i].Spec, h.Spec
		if e.NetworkName != want.NetworkName || e.VIPFamily != want.VIPFamily || (e.AddressGroup == nil) != (want.AddressGroup == nil) {
			continue
		}
		if e.AddressGroup != nil && (e.AddressGroup.UID != want.AddressGroup.UID || e.AddressGroup.Revision != want.AddressGroup.Revision) {
			continue
		}
		h.Spec = *e.DeepCopy()
		h.Spec.Backends = slices.Clone(want.Backends)
		combined = append(combined, h)
		kept++
	}
	withdrawConflictingCellIntents(combined)
	return combined, kept
}

func reportConfigApplied(ctx context.Context, cl client.Client, parent *api.NetworkLoadBalancer, kept int) error {
	existing := apimeta.FindStatusCondition(parent.Status.Conditions, api.NetworkLoadBalancerConfigApplied)
	if kept == 0 && existing == nil {
		return nil
	}
	before := parent.DeepCopy()
	if kept == 0 {
		setLoadBalancerCondition(&parent.Status.Conditions, parent.Generation, api.NetworkLoadBalancerConfigApplied,
			metav1.ConditionTrue, "Applied", "Serving intents match the current spec")
	} else {
		reason, message := "AwaitingAddressAllocation", "Serving the previous configuration until address allocation records the current generation"
		if !slices.ContainsFunc(parent.Status.Endpoints, func(e api.NetworkLoadBalancerEndpointStatus) bool {
			return slices.ContainsFunc(e.Addresses, func(a api.NetworkLoadBalancerAddressStatus) bool {
				c := apimeta.FindStatusCondition(a.Conditions, api.NetworkLoadBalancerAllocated)
				return c != nil && c.ObservedGeneration != parent.Generation
			})
		}) {
			reason, message = "AwaitingNetworkReady", "Serving the previous configuration until the Network records the current generation as Ready"
		}
		setLoadBalancerCondition(&parent.Status.Conditions, parent.Generation, api.NetworkLoadBalancerConfigApplied,
			metav1.ConditionFalse, reason, message)
	}
	if equality.Semantic.DeepEqual(before.Status, parent.Status) {
		return nil
	}
	return cl.Status().Patch(ctx, parent, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func acknowledgeRetiredAllocations(ctx context.Context, cl client.Client, parent *api.NetworkLoadBalancer, intents []api.NetworkLoadBalancerCellIntent) error {
	before := parent.DeepCopy()
	for i := range parent.Status.Endpoints {
		endpoint := &parent.Status.Endpoints[i]
		for j := range endpoint.Addresses {
			address := &endpoint.Addresses[j]
			if !address.Coordinated || !address.Retiring || !address.WithdrawalPending {
				continue
			}
			if !allocationRetirementConfirmed(parent, endpoint, address, intents) {
				continue
			}
			address.WithdrawalPending = false
			address.Announced = false
			for _, typ := range []string{api.NetworkLoadBalancerProgrammed, api.NetworkLoadBalancerAnnounced} {
				setLoadBalancerCondition(&address.Conditions, parent.Generation, typ, metav1.ConditionFalse, "Withdrawn", "The parent publisher confirmed every serving intent has withdrawn")
			}
		}
	}
	if equality.Semantic.DeepEqual(before.Status, parent.Status) {
		return nil
	}
	return cl.Status().Patch(ctx, parent, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func releaseParentRouteFinalizers(ctx context.Context, cl, hub client.Client, project string, key client.ObjectKey, routes []api.NetworkLoadBalancerRoute, intents []api.NetworkLoadBalancerCellIntent, parentGone bool) error {
	for i := range routes {
		route := &routes[i]
		if !parentGone && route.DeletionTimestamp.IsZero() && routeReferencesParent(route, key.Name) {
			continue
		}
		if slices.ContainsFunc(intents, func(intent api.NetworkLoadBalancerCellIntent) bool {
			return intent.Spec.Source.RouteUID == string(route.UID) && !intentWithdrawalAcknowledged(&intent)
		}) {
			continue
		}
		finalizer := parentRouteIntentFinalizer(key.Name)
		changed := controllerutil.RemoveFinalizer(route, finalizer)
		if _, exists := route.Annotations[finalizer]; exists {
			delete(route.Annotations, finalizer)
			changed = true
		}
		if !route.DeletionTimestamp.IsZero() && !slices.ContainsFunc(route.Finalizers, func(value string) bool { return strings.HasPrefix(value, "networking.datumapis.com/nlb-parent-") }) {
			var all api.NetworkLoadBalancerCellIntentList
			if err := hub.List(ctx, &all, client.MatchingLabels{nlbIntentRouteUIDLabel: string(route.UID)}); err != nil {
				return err
			}
			pending := slices.ContainsFunc(all.Items, func(intent api.NetworkLoadBalancerCellIntent) bool {
				return intent.Spec.Source.ProjectCluster == project && intent.Spec.Source.Namespace == key.Namespace && !intentWithdrawalAcknowledged(&intent)
			})
			if !pending {
				changed = controllerutil.RemoveFinalizer(route, nlbIntentFinalizer) || changed
			}
		}
		if changed {
			if err := cl.Update(ctx, route); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return err
			}
		}
	}
	return nil
}

func loadBalancersForIntentEvent(ctx context.Context, cl client.Client, obj client.Object) []ctrl.Request {
	var parents api.NetworkLoadBalancerList
	if err := cl.List(ctx, &parents, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	names := map[string]bool{}
	for _, parent := range parents.Items {
		names[parent.Name] = true
	}
	if route, ok := obj.(*api.NetworkLoadBalancerRoute); ok {
		for annotation, parent := range route.Annotations {
			if strings.HasPrefix(annotation, "networking.datumapis.com/nlb-parent-") && parent != "" {
				names[parent] = true
			}
		}
		for _, ref := range route.Spec.ParentRefs {
			if ref.Namespace == "" || ref.Namespace == route.Namespace {
				names[ref.Name] = true
			}
		}
	}
	out := make([]ctrl.Request, 0, len(names))
	for name := range names {
		out = append(out, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: obj.GetNamespace(), Name: name}})
	}
	return out
}
