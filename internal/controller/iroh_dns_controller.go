// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/source"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mchandler "sigs.k8s.io/multicluster-runtime/pkg/handler"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"
	mcsource "sigs.k8s.io/multicluster-runtime/pkg/source"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"

	networkingv1alpha1 "go.datum.net/network-services-operator/api/v1alpha1"
	"go.datum.net/network-services-operator/internal/config"
	"go.datum.net/network-services-operator/internal/connectorbinding"
	"go.datum.net/network-services-operator/internal/downstreamclient"
	"go.datum.net/network-services-operator/internal/iroh"
	"go.datum.net/network-services-operator/internal/util/addressrange"
)

const (
	irohDNSFinalizer    = "networking.datumapis.com/iroh-dns-cleanup"
	irohDNSFieldManager = "network-services-operator/iroh-dns"

	irohDisplacedQueueSize = 64

	// labels stamped on every DNSRecordSet we manage. Used both for
	// observability and (more importantly) so the downstream watch
	// can route an event back to the owning Connector across clusters.
	irohDNSManagedByLabelValue     = "networking.datumapis.com"
	irohDNSClaimedByUIDLabel       = "networking.datumapis.com/iroh-dns-claimed-by-uid"
	irohDNSConnectorClusterLabel   = "networking.datumapis.com/iroh-dns-connector-cluster"
	irohDNSConnectorNamespaceLabel = "networking.datumapis.com/iroh-dns-connector-namespace"
	irohDNSConnectorNameLabel      = "networking.datumapis.com/iroh-dns-connector-name"
	irohDNSKeyBindingLabel         = "networking.datumapis.com/iroh-dns-key-binding"
	irohDNSClaimantPrefix          = "networking.datumapis.com/iroh-dns-claimant-"

	// Connector status condition surfacing whether *this* Connector is the
	// one publishing the iroh DNS record for its endpoint id.
	connectorConditionIrohDNSPublished = "IrohDNSPublished"

	connectorReasonIrohOwner           = "Owner"
	connectorReasonIrohDeferredToOwner = "DeferredToOwner"
	connectorReasonIrohPending         = "Pending"
	connectorReasonIrohKeyUnbound      = "KeyBindingNotVerified"
	connectorReasonIrohNoPublicAddress = "NoPublicAddress"

	irohDeferredToOwnerMessage = "This endpoint ID is already published by another connector."
	irohKeyUnboundMessage      = "Connector status does not carry a verified binding to its endpoint key."
	irohPendingMessage         = "Connector status does not yet carry connection details."
	irohNoPublicAddressMessage = "Connector status carries no relay and no public address to publish."
)

// allowedIrohControllerNames is the set of ConnectorClass.spec.controllerName
// values for which we publish iroh DNS records. Both names refer to the same
// controller; "datum-connect" is the legacy name kept alive while older
// desktop builds churn out.
var allowedIrohControllerNames = map[string]struct{}{
	"networking.datumapis.com/datum-connect":    {},
	"networking.datumapis.com/iroh-quic-tunnel": {},
}

// IrohDNSReconciler watches Connectors backed by an iroh-routed
// ConnectorClass and maintains a single downstream DNSRecordSet per iroh
// endpoint id (z32-encoded public key) carrying the iroh DNS-discovery
// TXT records. Multiple Connectors that share the same iroh keypair (e.g.
// the same agent registered against two projects) collapse to one
// DNSRecordSet — the first to claim wins, and the loser surfaces a
// DeferredToOwner condition rather than fighting at the DNS layer.
type IrohDNSReconciler struct {
	mgr        mcmanager.Manager
	Config     config.NetworkServicesOperator
	Downstream cluster.Cluster
	// Projects tells a project that is gone from one that cannot be read. A
	// release reads each waiting Connector through it.
	Projects ProjectDirectory

	displaced chan event.TypedGenericEvent[mcreconcile.Request]
}

// +kubebuilder:rbac:groups=networking.datumapis.com,resources=connectors,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=connectors/status,verbs=update;patch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=connectors/finalizers,verbs=update
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=connectorclasses,verbs=get;list;watch

func (r *IrohDNSReconciler) Reconcile(ctx context.Context, req mcreconcile.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx, "cluster", req.ClusterName)
	ctx = log.IntoContext(ctx, logger)

	cl, err := r.mgr.GetCluster(ctx, req.ClusterName)
	if err != nil {
		return ctrl.Result{}, err
	}

	var connector networkingv1alpha1.Connector
	if err := cl.GetClient().Get(ctx, req.NamespacedName, &connector); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !connector.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, cl, &connector)
	}

	matches, err := r.classRoutesToIroh(ctx, cl, &connector)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !matches {
		// Class doesn't route here. If we previously held a claim, release it.
		return ctrl.Result{}, r.releaseClaims(ctx, &connector, "")
	}

	if !controllerutil.ContainsFinalizer(&connector, irohDNSFinalizer) {
		controllerutil.AddFinalizer(&connector, irohDNSFinalizer)
		if err := cl.GetClient().Update(ctx, &connector); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer: %w", err)
		}
		return ctrl.Result{}, nil
	}

	verdict := connectorbinding.VerifyStatus(string(connector.UID), &connector.Status)
	if r.Config.Connector.KeyBinding.Enforcing() && verdict != connectorbinding.Verified {
		if err := r.releaseClaims(ctx, &connector, ""); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.setPublishedCondition(ctx, cl, &connector, metav1.ConditionFalse, connectorReasonIrohKeyUnbound, irohKeyUnboundMessage)
	}

	desired, ok, err := r.buildDesiredRecordSet(string(req.ClusterName), &connector)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ok {
		if err := r.releaseClaims(ctx, &connector, ""); err != nil {
			return ctrl.Result{}, err
		}
		reason, message := irohUnpublishedReason(&connector)
		return ctrl.Result{}, r.setPublishedCondition(ctx, cl, &connector, metav1.ConditionFalse, reason, message)
	}

	desired.Labels[irohDNSKeyBindingLabel] = string(verdict)
	return ctrl.Result{}, r.publish(ctx, cl, &connector, desired)
}

func (r *IrohDNSReconciler) publish(ctx context.Context, cl cluster.Cluster, connector *networkingv1alpha1.Connector, desired *dnsv1alpha1.DNSRecordSet) error {
	waited := irohDeferredToOwner(connector)
	if err := r.applyClaim(ctx, cl, connector, desired); err != nil {
		return err
	}
	if r.Config.Connector.Iroh.OrphanRelease.Enforcing() {
		return r.releaseClaims(ctx, connector, desired.Name)
	}
	if !waited {
		return nil
	}
	return r.stopWaiting(ctx, connector, desired.Name)
}

// applyClaim implements the claim-then-write loop:
//   - Get the DNSRecordSet at the deterministic z32-derived name.
//   - Not found → Create with our claim. AlreadyExists means a sibling beat
//     us; we re-fetch and continue.
//   - Found, our claim, or the claim of a Connector that had our name
//     before us → SSA refresh content.
//   - Found, foreign claim → list us as a claimant once, and surface a
//     status condition that does not identify the owner.
func (r *IrohDNSReconciler) applyClaim(ctx context.Context, cl cluster.Cluster, connector *networkingv1alpha1.Connector, desired *dnsv1alpha1.DNSRecordSet) error {
	key := client.ObjectKeyFromObject(desired)
	var existing dnsv1alpha1.DNSRecordSet
	err := r.Downstream.GetClient().Get(ctx, key, &existing)

	switch {
	case apierrors.IsNotFound(err):
		if err := r.Downstream.GetClient().Create(ctx, desired); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("create DNSRecordSet: %w", err)
			}
			// Sibling raced us. Refetch and fall through to the foreign-claim
			// branch on next reconcile.
			return nil
		}
		return r.setPublishedCondition(ctx, cl, connector, metav1.ConditionTrue, connectorReasonIrohOwner, "Owns iroh DNS record.")

	case err != nil:
		return fmt.Errorf("get DNSRecordSet: %w", err)
	}

	owner := irohClaimOf(&existing)
	var displaced *dnsv1alpha1.DNSRecordSet
	switch {
	case owner.uid == string(connector.UID):
	case owner.replacedBy(irohClaimOf(desired)):
		log.FromContext(ctx).WithValues(owner.keysAndValues()...).Info(
			"taking over iroh DNS record from the Connector that had this name before", "dnsRecordSet", key.String())
		desired.ResourceVersion = existing.ResourceVersion
	case r.displacesClaim(desired, &existing):
		log.FromContext(ctx).WithValues(owner.keysAndValues()...).Info(
			"taking over iroh DNS record from a Connector not bound to its endpoint key", "dnsRecordSet", key.String())
		desired.ResourceVersion = existing.ResourceVersion
		displaced = &existing
	default:
		return r.waitForClaim(ctx, cl, connector, &existing, desired)
	}

	// We own it. SSA the desired content.
	// client.Apply is deprecated in favour of client.Client.Apply(), which requires a generated
	// runtime.ApplyConfiguration typed struct. desired is *dnsv1alpha1.DNSRecordSet (a concrete
	// typed object), so switching to the new typed API would require a larger refactor out of scope.
	if err := r.Downstream.GetClient().Patch(ctx, desired, client.Apply, client.FieldOwner(irohDNSFieldManager), client.ForceOwnership); err != nil { //nolint:staticcheck // SA1019: see comment above
		return fmt.Errorf("apply DNSRecordSet: %w", err)
	}
	if displaced != nil {
		r.enqueueDisplaced(ctx, displaced)
	}
	return r.setPublishedCondition(ctx, cl, connector, metav1.ConditionTrue, connectorReasonIrohOwner, "Owns iroh DNS record.")
}

func (r *IrohDNSReconciler) waitForClaim(ctx context.Context, cl cluster.Cluster, connector *networkingv1alpha1.Connector, existing, desired *dnsv1alpha1.DNSRecordSet) error {
	if !irohDeferredToOwner(connector) {
		log.FromContext(ctx).WithValues(irohClaimOf(existing).keysAndValues()...).Info(
			"iroh DNS record is claimed by another Connector", "dnsRecordSet", existing.Name)
	}
	claimant := irohClaimOf(desired)
	if _, listed := existing.Labels[claimant.claimantLabel()]; !listed {
		patch := client.MergeFrom(existing.DeepCopy())
		metav1.SetMetaDataLabel(&existing.ObjectMeta, claimant.claimantLabel(), "")
		metav1.SetMetaDataAnnotation(&existing.ObjectMeta, claimant.claimantLabel(), claimant.location())
		if err := r.Downstream.GetClient().Patch(ctx, existing, patch); err != nil {
			return fmt.Errorf("list the Connector as a claimant of DNSRecordSet %s: %w", existing.Name, err)
		}
	}
	return r.setPublishedCondition(ctx, cl, connector, metav1.ConditionFalse, connectorReasonIrohDeferredToOwner, irohDeferredToOwnerMessage)
}

func irohDeferredToOwner(connector *networkingv1alpha1.Connector) bool {
	prior := apimeta.FindStatusCondition(connector.Status.Conditions, connectorConditionIrohDNSPublished)
	return prior != nil && prior.Status == metav1.ConditionFalse && prior.Reason == connectorReasonIrohDeferredToOwner
}

func (r *IrohDNSReconciler) enqueueDisplaced(ctx context.Context, previous *dnsv1alpha1.DNSRecordSet) {
	name := previous.Labels[irohDNSConnectorNameLabel]
	namespace := previous.Labels[irohDNSConnectorNamespaceLabel]
	if r.displaced == nil || name == "" || namespace == "" {
		return
	}
	req := mcreconcile.Request{
		ClusterName: multicluster.ClusterName(decodeIrohClusterLabel(previous.Labels[irohDNSConnectorClusterLabel])),
		Request:     ctrl.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}},
	}
	select {
	case r.displaced <- event.TypedGenericEvent[mcreconcile.Request]{Object: req}:
	case <-ctx.Done():
	}
}

func (r *IrohDNSReconciler) displacesClaim(desired, existing *dnsv1alpha1.DNSRecordSet) bool {
	return r.Config.Connector.KeyBinding.Enforcing() &&
		desired.Labels[irohDNSKeyBindingLabel] == string(connectorbinding.Verified) &&
		existing.Labels[irohDNSKeyBindingLabel] != string(connectorbinding.Verified)
}

// handleDeletion releases the claim (if held) and removes the finalizer.
func (r *IrohDNSReconciler) handleDeletion(ctx context.Context, cl cluster.Cluster, connector *networkingv1alpha1.Connector) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(connector, irohDNSFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.releaseClaims(ctx, connector, ""); err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(connector, irohDNSFinalizer)
	if err := cl.GetClient().Update(ctx, connector); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove finalizer: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *IrohDNSReconciler) releaseClaims(ctx context.Context, connector *networkingv1alpha1.Connector, keep string) error {
	z32, err := connectorEndpointZ32(connector)
	if connector.DeletionTimestamp.IsZero() && (err != nil || z32 == "") {
		if !irohDeferredToOwner(connector) {
			return nil
		}
		return r.stopWaiting(ctx, connector, "")
	}

	claimed, err := r.recordSetsLabelled(ctx, client.MatchingLabels{irohDNSClaimedByUIDLabel: string(connector.UID)})
	if err != nil {
		return fmt.Errorf("list DNSRecordSets claimed by the Connector: %w", err)
	}
	current := irohDNSRecordSetName(z32)
	for i := range claimed {
		if !r.releasable(claimed[i].Name, current, keep) {
			continue
		}
		if err := r.release(ctx, &claimed[i]); err != nil {
			return err
		}
	}
	return r.stopWaiting(ctx, connector, keep)
}

func (r *IrohDNSReconciler) stopWaiting(ctx context.Context, connector *networkingv1alpha1.Connector, keep string) error {
	claim := irohClaim{uid: string(connector.UID)}
	waits, err := r.recordSetsLabelled(ctx, client.HasLabels{claim.claimantLabel()})
	if err != nil {
		return fmt.Errorf("list DNSRecordSets the Connector waits for: %w", err)
	}
	for i := range waits {
		if waits[i].Name == keep {
			continue
		}
		if err := dropIrohClaims(ctx, r.Downstream.GetClient(), &waits[i], []irohClaim{claim}); err != nil {
			return err
		}
	}
	return nil
}

// release hands the record set to a waiting Connector that can take it, else
// deletes it. A waiting Connector that it cannot read may be alive, so with no
// other to take the set, the release returns the error and tries again.
func (r *IrohDNSReconciler) release(ctx context.Context, drs *dnsv1alpha1.DNSRecordSet) error {
	alive, gone, err := readIrohClaims(ctx, drs, r.connectorAt)
	if err != nil && len(alive) == 0 {
		return fmt.Errorf("release DNSRecordSet %s: %w", drs.Name, err)
	}
	return releaseIrohRecordSet(ctx, r.Downstream.GetClient(), drs, alive, gone)
}

func (r *IrohDNSReconciler) connectorAt(ctx context.Context, claim irohClaim) (*networkingv1alpha1.Connector, string, error) {
	return readProjectConnector(ctx, r.Projects, claim)
}

func (r *IrohDNSReconciler) recordSetsLabelled(ctx context.Context, selector client.ListOption) ([]dnsv1alpha1.DNSRecordSet, error) {
	var list dnsv1alpha1.DNSRecordSetList
	err := r.Downstream.GetClient().List(ctx, &list, client.InNamespace(r.Config.Connector.Iroh.DNSZoneRef.Namespace), selector)
	return list.Items, err
}

func (r *IrohDNSReconciler) releasable(name, current, keep string) bool {
	return name != keep && (name == current || r.Config.Connector.Iroh.OrphanRelease.Enforcing())
}

func (r *IrohDNSReconciler) classRoutesToIroh(ctx context.Context, cl cluster.Cluster, connector *networkingv1alpha1.Connector) (bool, error) {
	if connector.Spec.ConnectorClassName == "" {
		return false, nil
	}
	var class networkingv1alpha1.ConnectorClass
	if err := cl.GetClient().Get(ctx, client.ObjectKey{Name: connector.Spec.ConnectorClassName}, &class); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get connectorclass: %w", err)
	}
	_, ok := allowedIrohControllerNames[class.Spec.ControllerName]
	return ok, nil
}

// irohDNSRecordSetName returns the deterministic DNSRecordSet name for an
// iroh endpoint id. One name per endpoint id means multiple Connectors
// reusing the same key collapse onto a single record.
func irohDNSRecordSetName(z32 string) string {
	return "iroh-" + z32
}

func releaseIrohRecordSet(ctx context.Context, c client.Client, drs *dnsv1alpha1.DNSRecordSet, alive, gone []irohClaim) error {
	if len(alive) > 0 && drs.DeletionTimestamp.IsZero() {
		return handOverIrohRecordSet(ctx, c, drs, alive[0], gone)
	}
	return deleteIrohRecordSet(ctx, c, drs)
}

func handOverIrohRecordSet(ctx context.Context, c client.Client, drs *dnsv1alpha1.DNSRecordSet, to irohClaim, gone []irohClaim) error {
	patch := client.MergeFromWithOptions(drs.DeepCopy(), client.MergeFromWithOptimisticLock{})
	unlistIrohClaims(drs, append([]irohClaim{to}, gone...))
	to.writeOwnerLabels(drs.Labels)
	if err := c.Patch(ctx, drs, patch); err != nil {
		return fmt.Errorf("hand DNSRecordSet %s over: %w", drs.Name, err)
	}
	log.FromContext(ctx).WithValues(to.keysAndValues()...).Info("handed an iroh DNS record set to a waiting Connector", "dnsRecordSet", drs.Name)
	return nil
}

func dropIrohClaims(ctx context.Context, c client.Client, drs *dnsv1alpha1.DNSRecordSet, claims []irohClaim) error {
	if len(claims) == 0 {
		return nil
	}
	patch := client.MergeFrom(drs.DeepCopy())
	unlistIrohClaims(drs, claims)
	if err := c.Patch(ctx, drs, patch); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("drop claimants from DNSRecordSet %s: %w", drs.Name, err)
	}
	return nil
}

func unlistIrohClaims(drs *dnsv1alpha1.DNSRecordSet, claims []irohClaim) {
	for _, claim := range claims {
		delete(drs.Labels, claim.claimantLabel())
		delete(drs.Annotations, claim.claimantLabel())
	}
}

func deleteIrohRecordSet(ctx context.Context, c client.Client, drs *dnsv1alpha1.DNSRecordSet) error {
	if !drs.DeletionTimestamp.IsZero() {
		return nil
	}
	err := c.Delete(ctx, drs, client.Preconditions{UID: &drs.UID, ResourceVersion: &drs.ResourceVersion})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete DNSRecordSet %s: %w", drs.Name, err)
	}
	log.FromContext(ctx).Info("released an iroh DNS record set", "dnsRecordSet", drs.Name)
	return nil
}

// encodeIrohClusterLabel mirrors the inline pattern in
// downstreamclient/mappednamespace.go: multicluster-runtime cluster
// names start with "/" (invalid as a k8s label value), so we map "/"
// to "_" and prefix "cluster-" to produce a label-safe form.
func encodeIrohClusterLabel(clusterName string) string {
	return "cluster-" + strings.ReplaceAll(clusterName, "/", "_")
}

func decodeIrohClusterLabel(label string) string {
	// Tolerate labels written before #196, when cluster names carried a leading
	// slash (encoded as "_"): strip it so the result matches the slash-less name
	// the provider now engages. Mirrors downstreamclient.UpstreamClusterNameFromLabel.
	name := strings.TrimPrefix(strings.ReplaceAll(label, "_", "/"), "cluster-")
	return strings.TrimPrefix(name, "/")
}

type irohClaim struct {
	uid, cluster, namespace, name string
}

func irohClaimOf(drs *dnsv1alpha1.DNSRecordSet) irohClaim {
	return irohClaim{
		uid:       drs.Labels[irohDNSClaimedByUIDLabel],
		cluster:   decodeIrohClusterLabel(drs.Labels[irohDNSConnectorClusterLabel]),
		namespace: drs.Labels[irohDNSConnectorNamespaceLabel],
		name:      drs.Labels[irohDNSConnectorNameLabel],
	}
}

func (c irohClaim) writeOwnerLabels(labels map[string]string) {
	labels[irohDNSClaimedByUIDLabel] = c.uid
	labels[irohDNSConnectorClusterLabel] = encodeIrohClusterLabel(c.cluster)
	labels[irohDNSConnectorNamespaceLabel] = c.namespace
	labels[irohDNSConnectorNameLabel] = c.name
}

func (c irohClaim) keysAndValues() []any {
	return []any{"ownerCluster", c.cluster, "ownerNamespace", c.namespace, "ownerName", c.name, "ownerUID", c.uid}
}

func (c irohClaim) replacedBy(other irohClaim) bool {
	return c.uid != other.uid && c.cluster == other.cluster && c.namespace == other.namespace && c.name == other.name
}

// heldBy tells whether the Connector can take the record set: it is the
// claimant, it is not being deleted, and it still has the key of the set.
func (c irohClaim) heldBy(connector *networkingv1alpha1.Connector, recordSet string) bool {
	z32, err := connectorEndpointZ32(connector)
	return err == nil && string(connector.UID) == c.uid && connector.DeletionTimestamp.IsZero() &&
		irohDNSRecordSetName(z32) == recordSet
}

func (c irohClaim) claimantLabel() string {
	return irohDNSClaimantPrefix + c.uid
}

func (c irohClaim) location() string {
	return strings.Join([]string{encodeIrohClusterLabel(c.cluster), c.namespace, c.name}, "/")
}

func irohClaimantsOf(drs *dnsv1alpha1.DNSRecordSet) []irohClaim {
	var claimants []irohClaim
	for key := range drs.Labels {
		uid, ok := strings.CutPrefix(key, irohDNSClaimantPrefix)
		location := strings.Split(drs.Annotations[key], "/")
		if !ok || uid == drs.Labels[irohDNSClaimedByUIDLabel] || len(location) != 3 {
			continue
		}
		claimants = append(claimants, irohClaim{uid: uid, cluster: decodeIrohClusterLabel(location[0]), namespace: location[1], name: location[2]})
	}
	slices.SortFunc(claimants, func(a, b irohClaim) int { return cmp.Compare(a.uid, b.uid) })
	return claimants
}

func connectorEndpointZ32(connector *networkingv1alpha1.Connector) (string, error) {
	if connector.Status.ConnectionDetails == nil || connector.Status.ConnectionDetails.PublicKey == nil {
		return "", nil
	}
	pk := connector.Status.ConnectionDetails.PublicKey
	if pk.Id == "" {
		return "", nil
	}
	return iroh.EndpointHexToZ32(pk.Id)
}

// buildDesiredRecordSet builds the DNSRecordSet we want present in the
// downstream cluster. The second return value is false when the Connector
// status doesn't yet carry enough data to publish a useful record.
func (r *IrohDNSReconciler) buildDesiredRecordSet(clusterName string, connector *networkingv1alpha1.Connector) (*dnsv1alpha1.DNSRecordSet, bool, error) {
	z32, err := connectorEndpointZ32(connector)
	if err != nil {
		return nil, false, fmt.Errorf("encode endpoint id: %w", err)
	}
	if z32 == "" {
		return nil, false, nil
	}
	pk := connector.Status.ConnectionDetails.PublicKey
	publicAddresses := publicIrohAddresses(pk.Addresses)
	if pk.HomeRelay == "" && len(publicAddresses) == 0 {
		return nil, false, nil
	}

	cfg := r.Config.Connector.Iroh
	// RecordEntry.Name is relative to the DNSZone — dns-operator
	// qualifies it with the zone's spec.domainName at apply time. So
	// we never include the zone origin here; we only express the labels
	// that should sit between iroh's "_iroh" prefix and the zone root.
	recordName := cfg.RecordPrefix + "." + z32
	if cfg.RecordSuffix != "" {
		recordName = recordName + "." + cfg.RecordSuffix
	}
	ttl := int64(cfg.TTLSeconds)

	entries := make([]dnsv1alpha1.RecordEntry, 0, 1+len(publicAddresses))
	if pk.HomeRelay != "" {
		entries = append(entries, dnsv1alpha1.RecordEntry{
			Name: recordName,
			TTL:  &ttl,
			TXT:  &dnsv1alpha1.TXTRecordSpec{Content: "relay=" + pk.HomeRelay},
		})
	}
	// One TXT entry per direct address. iroh's parser expects every
	// IrohAttr::Addr value to be exactly one socket address — it calls
	// SocketAddr::from_str on the value as-is and silently drops failures
	// (iroh-relay-0.95.1/src/endpoint_info.rs:307-312). Joining multiple
	// addrs with whitespace into a single TXT line makes the whole line
	// fail to parse, so iroh sees no direct addresses.
	for _, a := range sortIrohAddresses(publicAddresses) {
		entries = append(entries, dnsv1alpha1.RecordEntry{
			Name: recordName,
			TTL:  &ttl,
			TXT:  &dnsv1alpha1.TXTRecordSpec{Content: "addr=" + net.JoinHostPort(a.Address, strconv.Itoa(int(a.Port)))},
		})
	}

	labels := map[string]string{"app.kubernetes.io/managed-by": irohDNSManagedByLabelValue}
	irohClaim{uid: string(connector.UID), cluster: clusterName, namespace: connector.Namespace, name: connector.Name}.writeOwnerLabels(labels)
	drs := &dnsv1alpha1.DNSRecordSet{
		TypeMeta: metav1.TypeMeta{
			APIVersion: dnsv1alpha1.GroupVersion.String(),
			Kind:       "DNSRecordSet",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      irohDNSRecordSetName(z32),
			Namespace: cfg.DNSZoneRef.Namespace,
			Labels:    labels,
		},
		Spec: dnsv1alpha1.DNSRecordSetSpec{
			DNSZoneRef: corev1.LocalObjectReference{Name: cfg.DNSZoneRef.Name},
			RecordType: dnsv1alpha1.RRTypeTXT,
			Records:    entries,
		},
	}
	return drs, true, nil
}

func publicIrohAddresses(addrs []networkingv1alpha1.PublicKeyConnectorAddress) []networkingv1alpha1.PublicKeyConnectorAddress {
	return slices.DeleteFunc(slices.Clone(addrs), func(a networkingv1alpha1.PublicKeyConnectorAddress) bool {
		addr, err := netip.ParseAddr(a.Address)
		if err != nil {
			return true
		}
		_, refused := addressrange.RefusedAtEdge(addr)
		return refused
	})
}

func irohUnpublishedReason(connector *networkingv1alpha1.Connector) (string, string) {
	details := connector.Status.ConnectionDetails
	if details == nil || details.PublicKey == nil {
		return connectorReasonIrohPending, irohPendingMessage
	}
	if pk := details.PublicKey; pk.Id != "" && pk.HomeRelay == "" && len(pk.Addresses) > 0 {
		return connectorReasonIrohNoPublicAddress, irohNoPublicAddressMessage
	}
	return connectorReasonIrohPending, irohPendingMessage
}

// sortIrohAddresses returns a deterministically-ordered copy of the
// input — by (address, port) lexicographic. The agent's
// iroh::Endpoint::endpoint_addr().ip_addrs() iterator is iter-over-set
// and not order-stable, so sorting here means the same set of
// endpoints produces the same DNS content across heartbeats and SSA
// stays a no-op when nothing actually changed.
func sortIrohAddresses(addrs []networkingv1alpha1.PublicKeyConnectorAddress) []networkingv1alpha1.PublicKeyConnectorAddress {
	sorted := slices.Clone(addrs)
	slices.SortFunc(sorted, func(a, b networkingv1alpha1.PublicKeyConnectorAddress) int {
		return cmp.Or(
			cmp.Compare(a.Address, b.Address),
			cmp.Compare(a.Port, b.Port),
		)
	})
	return sorted
}

func (r *IrohDNSReconciler) setPublishedCondition(ctx context.Context, cl cluster.Cluster, connector *networkingv1alpha1.Connector, status metav1.ConditionStatus, reason, message string) error {
	cond := metav1.Condition{
		Type:               connectorConditionIrohDNSPublished,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: connector.Generation,
	}
	if !apimeta.SetStatusCondition(&connector.Status.Conditions, cond) {
		return nil
	}
	if err := cl.GetClient().Status().Update(ctx, connector); err != nil {
		return fmt.Errorf("update connector status: %w", err)
	}
	return nil
}

// SetupWithManager wires the reconciler. Watches:
//
//   - Connector (For) and ConnectorClass (Watches) — the primary multicluster
//     event sources.
//
//   - Lease (Watches with EnqueueRequestForOwner) — agent heartbeats renew the
//     Connector's Lease on every interval; that update fires our reconcile
//     even when the Connector itself hasn't changed.
//
//   - DNSRecordSet on the downstream cluster — drift detection. Mapper
//     enqueues the *current owner* Connector identified by the labels on the
//     DNSRecordSet, catching cases like a manual external delete of the
//     record.
func (r *IrohDNSReconciler) SetupWithManager(mgr mcmanager.Manager) error {
	r.mgr = mgr
	ownership := downstreamclient.NewEventOwnership(mgr, r.Config.DownstreamResourceManagement.EventOwnership)

	downstreamSource := mcsource.Kind(
		&dnsv1alpha1.DNSRecordSet{},
		func(_ multicluster.ClusterName, _ cluster.Cluster) handler.TypedEventHandler[*dnsv1alpha1.DNSRecordSet, mcreconcile.Request] {
			return handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, drs *dnsv1alpha1.DNSRecordSet) []mcreconcile.Request {
				name := drs.Labels[irohDNSConnectorNameLabel]
				ns := drs.Labels[irohDNSConnectorNamespaceLabel]
				if name == "" || ns == "" {
					return nil
				}
				clusterName := multicluster.ClusterName(decodeIrohClusterLabel(drs.Labels[irohDNSConnectorClusterLabel]))
				return []mcreconcile.Request{{
					ClusterName: clusterName,
					Request:     ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}},
				}}
			})
		},
		downstreamclient.OwnedByReplicaWithLabel[*dnsv1alpha1.DNSRecordSet](ownership, nil, "iroh-dns", irohDNSConnectorClusterLabel, decodeIrohClusterLabel),
	)
	downstreamClusterSource, _, _ := downstreamSource.ForCluster("", r.Downstream)

	if r.displaced == nil {
		r.displaced = make(chan event.TypedGenericEvent[mcreconcile.Request], irohDisplacedQueueSize)
	}
	displacedSource := source.TypedChannel(r.displaced, handler.TypedFuncs[mcreconcile.Request, mcreconcile.Request]{
		GenericFunc: func(_ context.Context, e event.TypedGenericEvent[mcreconcile.Request], q workqueue.TypedRateLimitingInterface[mcreconcile.Request]) {
			q.Add(e.Object)
		},
	})

	return mcbuilder.ControllerManagedBy(mgr).
		For(&networkingv1alpha1.Connector{}).
		Watches(
			&networkingv1alpha1.ConnectorClass{},
			func(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
				return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
					logger := log.FromContext(ctx)
					class, ok := obj.(*networkingv1alpha1.ConnectorClass)
					if !ok {
						return nil
					}
					var connectors networkingv1alpha1.ConnectorList
					if err := cl.GetClient().List(ctx, &connectors); err != nil {
						logger.Error(err, "list Connectors for ConnectorClass watch", "connectorClass", class.Name)
						return nil
					}
					var requests []mcreconcile.Request
					for i := range connectors.Items {
						c := &connectors.Items[i]
						if c.Spec.ConnectorClassName != class.Name {
							continue
						}
						requests = append(requests, mcreconcile.Request{
							ClusterName: clusterName,
							Request:     ctrl.Request{NamespacedName: client.ObjectKeyFromObject(c)},
						})
					}
					return requests
				})
			},
		).
		Watches(
			&coordinationv1.Lease{},
			mchandler.EnqueueRequestForOwner(&networkingv1alpha1.Connector{}, handler.OnlyControllerOwner()),
			onlyClustersServingLeases(),
		).
		WatchesRawSource(downstreamClusterSource).
		WatchesRawSource(displacedSource).
		Named("iroh-dns").
		Complete(r)
}
