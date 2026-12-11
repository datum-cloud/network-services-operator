// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	locationsv1alpha1 "go.miloapis.com/locations/api/v1alpha1"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/downstreamclient"
)

// ProjectClusterResolver hands back one project's control plane.
type ProjectClusterResolver interface {
	ClusterForProject(ctx context.Context, project string) (cluster.Cluster, error)
}

// NewProjectClusterResolver reaches project control planes through the clusters
// the multicluster manager already engages, so the hub controller needs no
// credentials of its own.
func NewProjectClusterResolver(mgr mcmanager.Manager) ProjectClusterResolver {
	return NewProjectDirectory(mgr)
}

type ProjectDirectory interface {
	ProjectClusterResolver
	ProjectDeleted(ctx context.Context, project string) (bool, error)
}

func NewProjectDirectory(mgr mcmanager.Manager) ProjectDirectory {
	return &managerProjectClusterResolver{mgr: mgr}
}

type managerProjectClusterResolver struct {
	mgr mcmanager.Manager
}

// projectReadiness is a provider that can tell whether a project still exists
// and is ready.
type projectReadiness interface {
	ProjectReady(ctx context.Context, project string) (bool, error)
}

// ClusterForProject answers multicluster.ErrClusterNotFound only for a project
// that is gone. The provider answers not found also for a project it has not
// registered yet, as after a restart; that one is an error to retry, because
// the callers release what a gone project held.
func (r *managerProjectClusterResolver) ClusterForProject(ctx context.Context, project string) (cluster.Cluster, error) {
	cl, err := r.mgr.GetCluster(ctx, multicluster.ClusterName(project))
	if err == nil {
		return cl, nil
	}
	readiness, ok := r.mgr.GetProvider().(projectReadiness)
	if !errors.Is(err, multicluster.ErrClusterNotFound) || !ok {
		return nil, err
	}
	ready, readErr := readiness.ProjectReady(ctx, project)
	switch {
	case readErr != nil:
		return nil, fmt.Errorf("failed checking whether project %q is gone: %w", project, readErr)
	case ready:
		return nil, fmt.Errorf("project %q is not registered yet", project)
	}
	return nil, err
}

type projectExistence interface {
	ProjectExists(ctx context.Context, project string) (bool, error)
}

func (r *managerProjectClusterResolver) ProjectDeleted(ctx context.Context, project string) (bool, error) {
	existence, ok := r.mgr.GetProvider().(projectExistence)
	if !ok {
		return false, nil
	}
	exists, err := existence.ProjectExists(ctx, project)
	if err != nil {
		return false, fmt.Errorf("failed checking whether project %q exists: %w", project, err)
	}
	return !exists, nil
}

// NetworkPresenceReconciler maintains one NetworkContext per (project, network,
// location) triple, for as long as any NetworkBinding declares the network is
// needed there.
//
// The hub decides a presence exists and the project control plane holds the
// object: declarations arrive on the hub, and the context lives beside the
// Network it is derived from, owned by it, where the reconciler that allocates
// the location's subnet already runs.
type NetworkPresenceReconciler struct {
	Projects ProjectClusterResolver

	// UnclaimedGracePeriod is how long a presence nothing declares any more is
	// kept before it is torn down. A location keeps the address space it was
	// given for this long after the last consumer goes, so a redeploy neither
	// loses the network there nor changes the prefix it is addressed from.
	//
	// Zero tears the presence down on the first observation that nothing
	// declares it.
	UnclaimedGracePeriod time.Duration

	// DefaultInternetEgressMode is projected for a network that has not been
	// stamped with an internet access mode yet.
	DefaultInternetEgressMode networkingv1alpha.NetworkInternetEgressMode

	// ResyncPeriod is how often a settled presence is looked at again. The
	// network, location and context it is derived from live in project control
	// planes this controller does not watch; the sync controller reports their
	// changes through an annotation on the bindings, and the resync bounds how
	// long a change takes to land if that write is ever missed.
	//
	// Zero disables the resync.
	ResyncPeriod time.Duration

	hub client.Client
}

// +kubebuilder:rbac:groups=networking.datumapis.com,resources=networkbindings,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=networkbindings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=networkcontexts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=networkinterfaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=networks,verbs=get;list;watch
// +kubebuilder:rbac:groups=locations.miloapis.com,resources=locations,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch

// Reconcile is keyed on the presence, not on the binding that triggered it: the
// request names the hub namespace and the deterministic NetworkContext name. A
// binding being deleted is what has to decide teardown, and a deleted object
// cannot be read for the pair it declared.
func (r *NetworkPresenceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Only hub namespaces are this controller's. Where the hub and the project
	// control planes are separate clusters this is every namespace it can see;
	// where one cluster plays both roles it is not, and serving a project-plane
	// binding would fight the controller that owns it and tear down a context
	// this controller never created.
	serves, err := isHubNamespace(ctx, r.hub, req.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !serves {
		return ctrl.Result{}, nil
	}

	holders, err := r.holders(ctx, req)
	if err != nil {
		return ctrl.Result{}, err
	}

	if len(holders) == 0 {
		return r.teardown(ctx, req)
	}

	logger.V(1).Info("reconciling network presence", "holders", len(holders))
	defer logger.V(1).Info("reconcile complete")

	refused, err := r.ensure(ctx, req, holders)
	if errors.Is(err, errNetworkDeleting) {
		return r.teardown(ctx, req)
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	// Nothing here watches a projected Location, a project namespace, a network
	// that does not exist yet, or the context in the project control plane, so a
	// refusal for a condition that later clears has no other way back.
	if refused {
		return ctrl.Result{RequeueAfter: refusedPresenceRetryInterval}, nil
	}
	return ctrl.Result{RequeueAfter: r.ResyncPeriod}, nil
}

const refusedPresenceRetryInterval = time.Minute

// errNetworkDeleting says the network a presence projects is being deleted, so
// the presence ends rather than being written, whatever still declares it.
var errNetworkDeleting = errors.New("the network is being deleted")

// holders lists the bindings declaring the presence this request names. The
// count is a list rather than a stored number, so it cannot drift.
func (r *NetworkPresenceReconciler) holders(ctx context.Context, req ctrl.Request) ([]networkingv1alpha.NetworkBinding, error) {
	var bindings networkingv1alpha.NetworkBindingList
	if err := r.hub.List(ctx, &bindings, client.InNamespace(req.Namespace)); err != nil {
		return nil, fmt.Errorf("failed listing network bindings: %w", err)
	}

	holders := make([]networkingv1alpha.NetworkBinding, 0, len(bindings.Items))
	for _, binding := range bindings.Items {
		if !binding.DeletionTimestamp.IsZero() {
			continue
		}
		if networkContextNameForBinding(&binding) == req.Name {
			holders = append(holders, binding)
		}
	}
	return holders, nil
}

// teardown removes a presence nothing declares any more. It targets the project
// control plane, which is where this controller writes: the hub carries a
// replicated copy under the same name and the same labels, and reaping that copy
// would take the network's rules away from every cell reading them.
//
// Nothing declaring the presence is not on its own enough to remove it. A
// workload being replaced stops declaring it for a few seconds, and the removal
// waits out that gap before it commits.
//
// A network being deleted ends every presence of it, declared or not. Its
// contexts are marked first, so each location gives up what it keeps for the
// network.
//
// Either way the context goes only once its location holds no interface of the
// network. Until then the location still reads it: an interface kept there stays
// addressed from its range, and a deleting network's mark still has a context to
// arrive on. The location's own hold on its copy stays as its guard.
func (r *NetworkPresenceReconciler) teardown(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	projectClient, networkContext, err := r.ownContext(ctx, req)
	if err != nil || networkContext == nil {
		return ctrl.Result{}, err
	}

	result, ends, err := r.ends(ctx, projectClient, networkContext)
	if err != nil || !ends {
		return result, err
	}

	held, err := r.heldAtLocation(ctx, req.Namespace, networkContext)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(held) > 0 {
		// The copies are watched, so the last one going brings this back.
		log.FromContext(ctx).Info("network presence ends once its location gives up the network's interfaces",
			"hub namespace", req.Namespace, "name", networkContext.Name, "interfaces", held)
		return r.waiting(0), nil
	}

	log.FromContext(ctx).Info("network presence ends, removing it",
		"hub namespace", req.Namespace, "namespace", networkContext.Namespace, "name", networkContext.Name)
	if err := projectClient.Delete(ctx, networkContext, client.Preconditions{UID: &networkContext.UID}); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{}, nil
}

// heldAtLocation names the interfaces of the network that the presence's
// location still holds, read from the copies its cell publishes to the hub. A
// copy being deleted is going with its interface, so it holds nothing.
func (r *NetworkPresenceReconciler) heldAtLocation(
	ctx context.Context,
	hubNamespace string,
	networkContext *networkingv1alpha.NetworkContext,
) ([]string, error) {
	var copies networkingv1alpha.NetworkInterfaceList
	if err := r.hub.List(ctx, &copies, client.InNamespace(hubNamespace), client.MatchingLabels{
		networkingv1alpha.NetworkInterfaceProjectionLabel: "true",
		networkingv1alpha.NetworkInterfaceLocationLabel:   networkContext.Spec.Location.Name,
	}); err != nil {
		return nil, fmt.Errorf("failed listing the interfaces location %q publishes: %w",
			networkContext.Spec.Location.Name, err)
	}

	var held []string
	for i := range copies.Items {
		copied := &copies.Items[i]
		if copied.Spec.Network.Name == networkContext.Spec.Network.Name && copied.DeletionTimestamp.IsZero() {
			held = append(held, copied.Name)
		}
	}
	return held, nil
}

// presenceOfInterfaceCopy maps an interface a cell published to the hub onto
// the presence of its network in that cell's location.
func presenceOfInterfaceCopy(_ context.Context, obj client.Object) []reconcile.Request {
	copied, ok := obj.(*networkingv1alpha.NetworkInterface)
	if !ok || !isProjection(copied) {
		return nil
	}
	location := copied.Labels[networkingv1alpha.NetworkInterfaceLocationLabel]
	if location == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{
		Namespace: copied.Namespace,
		Name:      networkContextName(copied.Spec.Network.Name, locationsv1alpha1.LocationReference{Name: location}),
	}}}
}

// presencesOfNetworkMirror maps the hub's mirror of a network onto the
// network's presences: the hub's copies of the network's contexts in the
// mirror's namespace.
func (r *NetworkPresenceReconciler) presencesOfNetworkMirror(ctx context.Context, obj client.Object) []reconcile.Request {
	var copies networkingv1alpha.NetworkContextList
	if err := r.hub.List(ctx, &copies, client.InNamespace(obj.GetNamespace()), client.MatchingLabels{
		networkingv1alpha.NetworkLabel: obj.GetName(),
	}); err != nil {
		log.FromContext(ctx).Error(err, "failed listing the presences of a network being deleted; each comes back at its resync",
			"namespace", obj.GetNamespace(), "network", obj.GetName())
		return nil
	}

	requests := make([]reconcile.Request, 0, len(copies.Items))
	for i := range copies.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&copies.Items[i])})
	}
	return requests
}

// networkMirrorGoing passes the events that say a network is being deleted.
// The replicator deletes the hub's mirror as soon as the network is deleted;
// a mirror that something holds with a finalizer says so with its first
// update. The rest of a mirror's life says nothing a presence reads here.
func networkMirrorGoing() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(e event.UpdateEvent) bool { return !e.ObjectNew.GetDeletionTimestamp().IsZero() },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// ownContext reads the context a presence left in its project when it is this
// controller's to end. A nil context means there is nothing to end.
func (r *NetworkPresenceReconciler) ownContext(
	ctx context.Context,
	req ctrl.Request,
) (client.Client, *networkingv1alpha.NetworkContext, error) {
	routing, err := resolveProjectRouting(ctx, r.hub, req.Namespace)
	if err != nil {
		var unresolvable *projectUnresolvable
		if errors.As(err, &unresolvable) {
			return nil, nil, nil
		}
		return nil, nil, err
	}

	projectCluster, err := r.Projects.ClusterForProject(ctx, routing.project)
	if err != nil {
		if errors.Is(err, multicluster.ErrClusterNotFound) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("failed reaching project %q: %w", routing.project, err)
	}
	projectClient := projectCluster.GetClient()

	var networkContext networkingv1alpha.NetworkContext
	key := client.ObjectKey{Namespace: routing.projectNamespace, Name: req.Name}
	if err := projectClient.Get(ctx, key, &networkContext); err != nil {
		return nil, nil, client.IgnoreNotFound(err)
	}
	if !networkContext.DeletionTimestamp.IsZero() {
		return nil, nil, nil
	}

	// Only a presence this controller wrote is this controller's to remove. It
	// stamps the network UID on everything it creates, so a context without one
	// was put here by something else — the binding controller that predates this
	// one, or a context an operator wrote by hand — and deleting it would take
	// away the object a location reads.
	if networkContext.Labels[networkingv1alpha.NetworkUIDLabel] == "" {
		return nil, nil, nil
	}
	return projectClient, &networkContext, nil
}

// ends reports whether a presence the hub no longer declares ends now. When it
// does not, the result says when to look at it again.
func (r *NetworkPresenceReconciler) ends(
	ctx context.Context,
	projectClient client.Client,
	networkContext *networkingv1alpha.NetworkContext,
) (ctrl.Result, bool, error) {
	deleting, err := networkDeleting(ctx, projectClient, networkContext)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if deleting {
		return ctrl.Result{}, true, markNetworkDeleting(ctx, projectClient, networkContext)
	}

	// The hub is not the only place a presence is declared. A binding written
	// straight into the project control plane resolves to the same context, and
	// the binding controller stamps the same network UID on it, so the label alone
	// cannot tell the two apart. Removing a context such a binding still uses
	// leaves it pointed at an object that cannot finish deleting while its
	// workloads hold addresses in it.
	declared, err := declaredInProject(ctx, projectClient, networkContext)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if declared {
		return r.waiting(0), false, r.reclaim(ctx, projectClient, networkContext)
	}

	remaining, err := r.grace(ctx, projectClient, networkContext)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if remaining > 0 {
		return r.waiting(remaining), false, nil
	}
	return ctrl.Result{}, true, nil
}

// waiting brings a presence that waits to end back after at most the resync.
// The network's deletion reaches such a presence through the hub's mirror of
// the network, and the resync covers an event that never arrives. A zero wait
// has no end of its own.
func (r *NetworkPresenceReconciler) waiting(wait time.Duration) ctrl.Result {
	if r.ResyncPeriod > 0 && (wait == 0 || wait > r.ResyncPeriod) {
		wait = r.ResyncPeriod
	}
	return ctrl.Result{RequeueAfter: wait}
}

// networkDeleting reports whether the network a context was made for is being
// deleted. Only the network itself says so, and only the one whose UID the
// context carries: a network that cannot be read is not evidence, a network
// re-created under the same name is another network, and what the mark sets in
// motion at the location cannot be taken back.
func networkDeleting(
	ctx context.Context,
	projectClient client.Client,
	networkContext *networkingv1alpha.NetworkContext,
) (bool, error) {
	var network networkingv1alpha.Network
	key := client.ObjectKey{Namespace: networkContext.Namespace, Name: networkContext.Spec.Network.Name}
	if err := projectClient.Get(ctx, key, &network); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	sameNetwork := networkContext.Labels[networkingv1alpha.NetworkUIDLabel] == string(network.UID)
	return sameNetwork && !network.DeletionTimestamp.IsZero(), nil
}

// markNetworkDeleting tells the location that the network is being deleted, so
// it gives up what it keeps for the network there.
func markNetworkDeleting(
	ctx context.Context,
	projectClient client.Client,
	networkContext *networkingv1alpha.NetworkContext,
) error {
	if networkContext.Spec.NetworkDeleting {
		return nil
	}

	patch := client.MergeFrom(networkContext.DeepCopy())
	networkContext.Spec.NetworkDeleting = true
	if err := projectClient.Patch(ctx, networkContext, patch); err != nil {
		return fmt.Errorf("failed marking network presence %q: %w", networkContext.Name, err)
	}
	return nil
}

// declaredInProject reports whether a binding in the project control plane
// resolves to this context. Those bindings name the network's namespace or fall
// back to their own, which is the rule the binding controller resolves the
// context's namespace by.
func declaredInProject(
	ctx context.Context,
	projectClient client.Client,
	networkContext *networkingv1alpha.NetworkContext,
) (bool, error) {
	var bindings networkingv1alpha.NetworkBindingList
	if err := projectClient.List(ctx, &bindings); err != nil {
		return false, fmt.Errorf("failed listing network bindings in the project: %w", err)
	}

	for i := range bindings.Items {
		binding := &bindings.Items[i]
		if !binding.DeletionTimestamp.IsZero() {
			continue
		}
		namespace := binding.Spec.Network.Namespace
		if namespace == "" {
			namespace = binding.Namespace
		}
		if namespace == networkContext.Namespace && networkContextNameForBinding(binding) == networkContext.Name {
			return true, nil
		}
	}
	return false, nil
}

// reclaim clears a wait that a declaration has since ended, so a presence that
// goes unclaimed again later is given the whole wait rather than what is left
// of an old one.
func (r *NetworkPresenceReconciler) reclaim(
	ctx context.Context,
	projectClient client.Client,
	networkContext *networkingv1alpha.NetworkContext,
) error {
	if _, ok := networkContext.Annotations[networkingv1alpha.NetworkContextUnclaimedSinceAnnotation]; !ok {
		return nil
	}

	patch := client.MergeFrom(networkContext.DeepCopy())
	delete(networkContext.Annotations, networkingv1alpha.NetworkContextUnclaimedSinceAnnotation)
	if err := projectClient.Patch(ctx, networkContext, patch); err != nil {
		return fmt.Errorf("failed clearing the unclaimed-since stamp on network presence %q: %w",
			networkContext.Name, err)
	}
	return nil
}

// grace reports how much longer a presence nothing declares is kept. The instant
// the last declaration went away is recorded on the object rather than held in
// memory, so a restart or a change of leader does not restart the wait, and does
// not skip it either.
func (r *NetworkPresenceReconciler) grace(
	ctx context.Context,
	projectClient client.Client,
	networkContext *networkingv1alpha.NetworkContext,
) (time.Duration, error) {
	if r.UnclaimedGracePeriod <= 0 {
		return 0, nil
	}

	// An unparseable stamp is treated as no stamp: the wait restarts rather than
	// a presence being torn down on the strength of a value nothing can read.
	if stamp := networkContext.Annotations[networkingv1alpha.NetworkContextUnclaimedSinceAnnotation]; stamp != "" {
		if since, err := time.Parse(time.RFC3339, stamp); err == nil {
			remaining := r.UnclaimedGracePeriod - time.Since(since)
			if remaining < 0 {
				remaining = 0
			}
			return remaining, nil
		}
		log.FromContext(ctx).Info("network presence carries an unreadable unclaimed-since stamp, restarting the wait",
			"stamp", stamp)
	}

	patch := client.MergeFrom(networkContext.DeepCopy())
	if networkContext.Annotations == nil {
		networkContext.Annotations = map[string]string{}
	}
	networkContext.Annotations[networkingv1alpha.NetworkContextUnclaimedSinceAnnotation] =
		time.Now().UTC().Format(time.RFC3339)

	if err := projectClient.Patch(ctx, networkContext, patch); err != nil {
		return 0, fmt.Errorf("failed recording when network presence %q went unclaimed: %w",
			networkContext.Name, err)
	}
	return r.UnclaimedGracePeriod, nil
}

// ensure reports whether it refused, so a refusal with no watch behind it gets
// a way back.
func (r *NetworkPresenceReconciler) ensure(
	ctx context.Context,
	req ctrl.Request,
	holders []networkingv1alpha.NetworkBinding,
) (bool, error) {
	pair := holders[0].Spec

	target, refused, err := r.resolve(ctx, req, &pair)
	if err != nil {
		return false, err
	}
	if refused != nil {
		return true, r.report(ctx, holders, nil, *refused)
	}

	if !target.network.DeletionTimestamp.IsZero() {
		if err := r.report(ctx, holders, nil, refusal(
			networkingv1alpha.NetworkBindingReasonNetworkContextTerminating,
			fmt.Sprintf("Network %q is being deleted, so it is being removed from location %q",
				target.network.Name, pair.Location.Name))); err != nil {
			return false, err
		}
		return false, errNetworkDeleting
	}

	if err := r.stamp(ctx, holders, target.network); err != nil {
		return false, err
	}

	networkContext, err := r.project(ctx, req, target.projectClient, target.routing, &pair, target.network)
	if err != nil {
		// A context being deleted is not a context. Adopting it would hand every
		// consumer a reference to an object that is about to go, and the
		// finalizers still running on it would take the location's address space
		// with them.
		var terminating *networkContextTerminating
		if errors.As(err, &terminating) {
			return true, r.report(ctx, holders, nil, refusal(
				networkingv1alpha.NetworkBindingReasonNetworkContextTerminating, terminating.Error()))
		}
		return false, err
	}

	ref := &networkingv1alpha.NetworkContextRef{
		Namespace: networkContext.Namespace,
		Name:      networkContext.Name,
	}

	// The context is in a control plane this controller does not watch, so its
	// becoming ready is not an event here. Without a way back the binding would
	// report NotReady for as long as it exists.
	if !apimeta.IsStatusConditionTrue(networkContext.Status.Conditions, networkingv1alpha.NetworkContextReady) {
		return true, r.report(ctx, holders, ref, refusal(
			networkingv1alpha.NetworkBindingReasonNetworkContextNotReady,
			"Network context is not ready."))
	}

	return false, r.report(ctx, holders, ref, metav1.Condition{
		Type:    networkingv1alpha.NetworkBindingReady,
		Status:  metav1.ConditionTrue,
		Reason:  networkingv1alpha.NetworkBindingReasonNetworkContextReady,
		Message: "Network context is ready.",
	})
}

// presenceTarget is what a presence is written from: the project control plane
// it lives in and the network it projects.
type presenceTarget struct {
	routing       projectRouting
	projectClient client.Client
	network       *networkingv1alpha.Network
}

// resolve reads what a presence is declared for. A refusal names what is
// missing, for the bindings to report; it is not an error.
func (r *NetworkPresenceReconciler) resolve(
	ctx context.Context,
	req ctrl.Request,
	pair *networkingv1alpha.NetworkBindingSpec,
) (*presenceTarget, *metav1.Condition, error) {
	routing, err := resolveProjectRouting(ctx, r.hub, req.Namespace)
	if err != nil {
		var unresolvable *projectUnresolvable
		if errors.As(err, &unresolvable) {
			return nil, ptr.To(refusal(networkingv1alpha.NetworkBindingReasonProjectUnresolved, unresolvable.Error())), nil
		}
		return nil, nil, err
	}

	projectCluster, err := r.Projects.ClusterForProject(ctx, routing.project)
	if err != nil {
		if errors.Is(err, multicluster.ErrClusterNotFound) {
			return nil, ptr.To(refusal(networkingv1alpha.NetworkBindingReasonProjectUnresolved,
				fmt.Sprintf("Project %q is not engaged by this operator", routing.project))), nil
		}
		return nil, nil, fmt.Errorf("failed reaching project %q: %w", routing.project, err)
	}

	target := &presenceTarget{routing: routing, projectClient: projectCluster.GetClient()}
	network, refusedFor, err := declaredNetwork(ctx, target, pair)
	if network == nil {
		return nil, refusedFor, err
	}
	target.network = network
	return target, nil, nil
}

// declaredNetwork reads the network a presence is declared for, in a location
// the project may use.
func declaredNetwork(
	ctx context.Context,
	target *presenceTarget,
	pair *networkingv1alpha.NetworkBindingSpec,
) (*networkingv1alpha.Network, *metav1.Condition, error) {
	var location locationsv1alpha1.Location
	if err := target.projectClient.Get(ctx, client.ObjectKey{Name: pair.Location.Name}, &location); err != nil {
		if locationsNotServed(err) {
			return nil, ptr.To(refusal(networkingv1alpha.NetworkBindingReasonLocationNotAvailable,
				fmt.Sprintf("Project %q has not been offered location %q",
					target.routing.project, pair.Location.Name))), nil
		}
		return nil, nil, fmt.Errorf("failed reading location %q: %w", pair.Location.Name, err)
	}

	networkKey := client.ObjectKey{Namespace: target.routing.projectNamespace, Name: pair.Network.Name}
	if pair.Network.Namespace != "" {
		networkKey.Namespace = pair.Network.Namespace
	}

	var network networkingv1alpha.Network
	if err := target.projectClient.Get(ctx, networkKey, &network); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ptr.To(refusal(networkingv1alpha.NetworkBindingReasonNetworkNotFound,
				fmt.Sprintf("Network %q was not found in namespace %q of project %q",
					networkKey.Name, networkKey.Namespace, target.routing.project))), nil
		}
		return nil, nil, fmt.Errorf("failed reading network %q: %w", networkKey.Name, err)
	}
	return &network, nil, nil
}

// stamp records the network's UID on every binding declaring the presence, which
// is what garbage collection keys on. A consumer cannot be asked for it: the
// binding names a network by name and the UID lives in a control plane the
// consumer may not read.
//
// It runs before the context is written, so a binding is countable by the time
// anything it caused to exist is.
func (r *NetworkPresenceReconciler) stamp(
	ctx context.Context,
	holders []networkingv1alpha.NetworkBinding,
	network *networkingv1alpha.Network,
) error {
	var errs []error
	for i := range holders {
		binding := &holders[i]
		if binding.Labels[networkingv1alpha.NetworkUIDLabel] == string(network.UID) {
			continue
		}

		patch := client.MergeFrom(binding.DeepCopy())
		if binding.Labels == nil {
			binding.Labels = map[string]string{}
		}
		binding.Labels[networkingv1alpha.NetworkUIDLabel] = string(network.UID)

		if err := r.hub.Patch(ctx, binding, patch); err != nil {
			errs = append(errs, fmt.Errorf("failed labelling network binding %q: %w", binding.Name, err))
		}
	}
	return errors.Join(errs...)
}

// project writes the network's rules into the context, in the project control
// plane, owned by the network. The apiserver collects it when the network goes,
// and the replicator carries it to the hub and on to the cells. Everything a
// location reads is in spec, because propagation carries nothing else.
func (r *NetworkPresenceReconciler) project(
	ctx context.Context,
	req ctrl.Request,
	projectClient client.Client,
	routing projectRouting,
	pair *networkingv1alpha.NetworkBindingSpec,
	network *networkingv1alpha.Network,
) (*networkingv1alpha.NetworkContext, error) {
	networkContext := &networkingv1alpha.NetworkContext{}
	networkContext.Namespace = routing.projectNamespace
	networkContext.Name = req.Name

	_, err := controllerutil.CreateOrUpdate(ctx, projectClient, networkContext, func() error {
		// The guard is here rather than only in the caller so the invariant does
		// not depend on the order anything else happens in: CreateOrUpdate reads
		// the object immediately before this runs, which is the last moment the
		// answer can still be current.
		//
		// A marked context is ending too. This runs only for a network that is not
		// being deleted, so the mark is an earlier network's of the same name, and
		// the owner reference cannot say so: it is matched by name, not UID.
		if !networkContext.DeletionTimestamp.IsZero() || networkContext.Spec.NetworkDeleting {
			return &networkContextTerminating{name: networkContext.Name}
		}

		// The presence is declared again, so whatever wait was running is over.
		delete(networkContext.Annotations, networkingv1alpha.NetworkContextUnclaimedSinceAnnotation)

		if networkContext.Labels == nil {
			networkContext.Labels = map[string]string{}
		}
		networkContext.Labels[downstreamclient.UpstreamOwnerClusterNameLabel] = routing.clusterNameLabel
		networkContext.Labels[downstreamclient.UpstreamOwnerNamespaceLabel] = routing.projectNamespace
		networkContext.Labels[networkingv1alpha.NetworkLabel] = pair.Network.Name
		networkContext.Labels[networkingv1alpha.LocationLabel] = pair.Location.Name
		networkContext.Labels[networkingv1alpha.NetworkUIDLabel] = string(network.UID)

		networkContext.Spec.Network = networkingv1alpha.LocalNetworkRef{Name: pair.Network.Name}
		networkContext.Spec.Location = pair.Location
		networkContext.Spec.IPFamilies = append([]networkingv1alpha.IPFamily(nil), network.Spec.IPFamilies...)
		networkContext.Spec.MTU = network.Spec.MTU
		networkContext.Spec.NetworkGeneration = network.Generation
		networkContext.Spec.Egress = projectInternetEgress(network, r.DefaultInternetEgressMode)

		return controllerutil.SetControllerReference(network, networkContext, projectClient.Scheme())
	})
	if err != nil {
		var terminating *networkContextTerminating
		if errors.As(err, &terminating) {
			return nil, err
		}
		return nil, fmt.Errorf("failed writing network context %q: %w", req.Name, err)
	}

	return networkContext, nil
}

// networkContextTerminating says the presence for this pair still exists and is
// being deleted.
type networkContextTerminating struct {
	name string
}

func (e *networkContextTerminating) Error() string {
	return fmt.Sprintf("Network context %q is being deleted, so the network is not present in this location", e.name)
}

// report writes the same answer onto every binding for the pair, so a consumer
// never has to find the shared context or reason about the other consumers of
// it. Status is written only where it differs from what is already recorded.
func (r *NetworkPresenceReconciler) report(
	ctx context.Context,
	holders []networkingv1alpha.NetworkBinding,
	ref *networkingv1alpha.NetworkContextRef,
	condition metav1.Condition,
) error {
	var errs []error
	for i := range holders {
		binding := &holders[i]
		base := binding.DeepCopy()

		changed := false
		// The reference is the current answer, not the first one: a refusal that
		// means there is no context clears it, so a consumer is never pointed at
		// an object that has gone.
		if !equality.Semantic.DeepEqual(binding.Status.NetworkContextRef, ref) {
			binding.Status.NetworkContextRef = ref
			changed = true
		}

		condition.ObservedGeneration = binding.Generation
		if apimeta.SetStatusCondition(&binding.Status.Conditions, condition) {
			changed = true
		}

		if !changed {
			continue
		}

		// Presence owns this status, while consumers and replication update
		// metadata. Patch only changed status fields so those unrelated writes
		// cannot invalidate a whole-object resourceVersion update.
		if err := r.hub.Status().Patch(ctx, binding, client.MergeFrom(base)); err != nil {
			if apierrors.IsNotFound(err) {
				log.FromContext(ctx).V(1).Info("network binding deleted before presence reported status", "binding", client.ObjectKeyFromObject(binding))
			} else {
				errs = append(errs, fmt.Errorf("failed updating status of network binding %q: %w", binding.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

func refusal(reason, message string) metav1.Condition {
	return metav1.Condition{
		Type:    networkingv1alpha.NetworkBindingReady,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	}
}

// isHubNamespace reports whether a namespace was created to hold one project's
// objects, which is what makes it a hub namespace rather than a namespace in a
// project control plane.
//
// Either label is enough. A namespace carrying one of them is a hub namespace
// that is missing the other, and it has to stay this controller's so the
// binding reports ProjectUnresolved rather than being served by both
// controllers or by neither.
func isHubNamespace(ctx context.Context, cl client.Client, namespaceName string) (bool, error) {
	var namespace corev1.Namespace
	if err := cl.Get(ctx, client.ObjectKey{Name: namespaceName}, &namespace); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed reading namespace %q: %w", namespaceName, err)
	}

	for _, label := range []string{
		downstreamclient.UpstreamOwnerClusterNameLabel,
		downstreamclient.UpstreamOwnerNamespaceLabel,
	} {
		if namespace.Labels[label] != "" {
			return true, nil
		}
	}
	return false, nil
}

// SetupWithManager registers the controller against the hub.
//
// This must be a manager that runs one replica. The sharded managers run three
// with leader election disabled, so registering there reconciles every hub
// object in all three.
func (r *NetworkPresenceReconciler) SetupWithManager(mgr manager.Manager) error {
	if r.Projects == nil {
		return errors.New("a project cluster resolver is required")
	}
	r.hub = mgr.GetClient()

	return ctrl.NewControllerManagedBy(mgr).
		// A presence is keyed as the hub's copy of its context is: the same
		// namespace and name. The copy lasts as long as the presence does, so the
		// list of copies on start brings back every presence, the ones nothing
		// declares included, whose waits went with the process that set them.
		For(&networkingv1alpha.NetworkContext{}).
		// A binding declares a presence, also before its context has a copy.
		Watches(&networkingv1alpha.NetworkBinding{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, obj client.Object) []reconcile.Request {
				binding, ok := obj.(*networkingv1alpha.NetworkBinding)
				if !ok {
					return nil
				}
				return []reconcile.Request{{NamespacedName: client.ObjectKey{
					Namespace: binding.Namespace,
					Name:      networkContextNameForBinding(binding),
				}}}
			})).
		// A presence ends only once its location holds no interface of the
		// network, and the copies each cell publishes here are how the hub sees it.
		Watches(&networkingv1alpha.NetworkInterface{}, handler.EnqueueRequestsFromMapFunc(presenceOfInterfaceCopy)).
		// A presence nothing declares hears its network's deletion from nothing
		// else: the replicator deletes the hub's mirror of the network at once.
		Watches(&networkingv1alpha.Network{}, handler.EnqueueRequestsFromMapFunc(r.presencesOfNetworkMirror),
			builder.WithPredicates(networkMirrorGoing())).
		Named("networkpresence").
		Complete(r)
}
