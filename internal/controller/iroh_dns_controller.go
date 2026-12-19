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
	result, err := r.reconcileConnector(ctx, cl, req)
	if apierrors.IsConflict(err) {
		logger.Info("resource changed while reconciling; requeueing", "error", err.Error())
		return ctrl.Result{RequeueAfter: conflictRequeueInterval}, nil
	}
	return result, err
}

func (r *IrohDNSReconciler) reconcileConnector(ctx context.Context, cl cluster.Cluster, req mcreconcile.Request) (ctrl.Result, error) {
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
		return ctrl.Result{}, r.releaseCachedClaims(ctx, &connector, "")
	}

	if !controllerutil.ContainsFinalizer(&connector, irohDNSFinalizer) {
		controllerutil.AddFinalizer(&connector, irohDNSFinalizer)
		if err := cl.GetClient().Update(ctx, &connector); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer: %w", err)
		}
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, r.publish(ctx, cl, string(req.ClusterName), &connector)
}

func (r *IrohDNSReconciler) publish(ctx context.Context, cl cluster.Cluster, clusterName string, connector *networkingv1alpha1.Connector) error {
	verdict := connectorbinding.VerifyStatus(string(connector.UID), &connector.Status)
	if r.Config.Connector.KeyBinding.Enforcing() && verdict != connectorbinding.Verified {
		return r.unpublish(ctx, cl, connector, connectorReasonIrohKeyUnbound, irohKeyUnboundMessage)
	}

	desired, ok, err := r.buildDesiredRecordSet(clusterName, connector)
	if err != nil {
		return err
	}
	if !ok {
		reason, message := irohUnpublishedReason(connector)
		return r.unpublish(ctx, cl, connector, reason, message)
	}

	desired.Labels[irohDNSKeyBindingLabel] = string(verdict)
	if err := r.applyClaim(ctx, cl, connector, desired); err != nil {
		return err
	}
	return r.releaseCachedClaims(ctx, connector, desired.Name)
}

func (r *IrohDNSReconciler) unpublish(ctx context.Context, cl cluster.Cluster, connector *networkingv1alpha1.Connector, reason, message string) error {
	if err := r.releaseCachedClaims(ctx, connector, ""); err != nil {
		return err
	}
	return r.setPublishedCondition(ctx, cl, connector, metav1.ConditionFalse, reason, message)
}

// applyClaim implements the claim-then-write loop:
//   - Get the DNSRecordSet at the deterministic z32-derived name.
//   - Not found → Create with our claim. AlreadyExists means a sibling beat
//     us; we re-fetch and continue.
//   - Found, our claim → SSA refresh content.
//   - Found, foreign claim → defer (no write) and surface a status
//     condition that does not identify the owner.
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

	currentClaim := existing.Labels[irohDNSClaimedByUIDLabel]
	var displaced *dnsv1alpha1.DNSRecordSet
	if currentClaim != string(connector.UID) && r.displacesClaim(desired, &existing) {
		log.FromContext(ctx).Info("taking over iroh DNS record from a Connector not bound to its endpoint key",
			"dnsRecordSet", key.String(),
			"ownerCluster", decodeIrohClusterLabel(existing.Labels[irohDNSConnectorClusterLabel]),
			"ownerNamespace", existing.Labels[irohDNSConnectorNamespaceLabel],
			"ownerName", existing.Labels[irohDNSConnectorNameLabel],
			"ownerUID", currentClaim,
		)
		desired.ResourceVersion = existing.ResourceVersion
		displaced = &existing
		currentClaim = string(connector.UID)
	}
	if currentClaim != string(connector.UID) {
		prior := apimeta.FindStatusCondition(connector.Status.Conditions, connectorConditionIrohDNSPublished)
		if prior == nil || prior.Status != metav1.ConditionFalse || prior.Reason != connectorReasonIrohDeferredToOwner {
			log.FromContext(ctx).Info("iroh DNS record is claimed by another Connector",
				"dnsRecordSet", key.String(),
				"ownerCluster", decodeIrohClusterLabel(existing.Labels[irohDNSConnectorClusterLabel]),
				"ownerNamespace", existing.Labels[irohDNSConnectorNamespaceLabel],
				"ownerName", existing.Labels[irohDNSConnectorNameLabel],
				"ownerUID", currentClaim,
			)
		}
		return r.setPublishedCondition(ctx, cl, connector, metav1.ConditionFalse, connectorReasonIrohDeferredToOwner, irohDeferredToOwnerMessage)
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

func (r *IrohDNSReconciler) handleDeletion(ctx context.Context, cl cluster.Cluster, connector *networkingv1alpha1.Connector) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(connector, irohDNSFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.releaseLiveClaims(ctx, connector); err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(connector, irohDNSFinalizer)
	if err := cl.GetClient().Update(ctx, connector); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove finalizer: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *IrohDNSReconciler) releaseCachedClaims(ctx context.Context, connector *networkingv1alpha1.Connector, keep string) error {
	return r.releaseClaims(ctx, r.Downstream.GetClient(), client.MatchingFields{irohDNSClaimedByUIDIndex: string(connector.UID)}, keep)
}

func (r *IrohDNSReconciler) releaseLiveClaims(ctx context.Context, connector *networkingv1alpha1.Connector) error {
	return r.releaseClaims(ctx, r.Downstream.GetAPIReader(), client.MatchingLabels{irohDNSClaimedByUIDLabel: string(connector.UID)}, "")
}

func (r *IrohDNSReconciler) releaseClaims(ctx context.Context, reader client.Reader, claimedBy client.ListOption, keep string) error {
	var claimed dnsv1alpha1.DNSRecordSetList
	if err := reader.List(ctx, &claimed, client.InNamespace(r.Config.Connector.Iroh.DNSZoneRef.Namespace), claimedBy); err != nil {
		return fmt.Errorf("list DNSRecordSets claimed by the Connector: %w", err)
	}
	for i := range claimed.Items {
		drs := &claimed.Items[i]
		if drs.Name == keep {
			continue
		}
		log.FromContext(ctx).Info("releasing iroh DNS record", "dnsRecordSet", client.ObjectKeyFromObject(drs).String())
		if err := r.Downstream.GetClient().Delete(ctx, drs, client.Preconditions{UID: &drs.UID, ResourceVersion: &drs.ResourceVersion}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete DNSRecordSet %s: %w", drs.Name, err)
		}
	}
	return nil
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

	drs := &dnsv1alpha1.DNSRecordSet{
		TypeMeta: metav1.TypeMeta{
			APIVersion: dnsv1alpha1.GroupVersion.String(),
			Kind:       "DNSRecordSet",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      irohDNSRecordSetName(z32),
			Namespace: cfg.DNSZoneRef.Namespace,
			Labels:    irohDNSClaimLabels(clusterName, connector),
		},
		Spec: dnsv1alpha1.DNSRecordSetSpec{
			DNSZoneRef: corev1.LocalObjectReference{Name: cfg.DNSZoneRef.Name},
			RecordType: dnsv1alpha1.RRTypeTXT,
			Records:    entries,
		},
	}
	return drs, true, nil
}

func irohDNSClaimLabels(clusterName string, connector *networkingv1alpha1.Connector) map[string]string {
	return map[string]string{
		"app.kubernetes.io/managed-by": irohDNSManagedByLabelValue,
		irohDNSClaimedByUIDLabel:       string(connector.UID),
		irohDNSConnectorClusterLabel:   encodeIrohClusterLabel(clusterName),
		irohDNSConnectorNamespaceLabel: connector.Namespace,
		irohDNSConnectorNameLabel:      connector.Name,
	}
}

func publicIrohAddresses(addrs []networkingv1alpha1.PublicKeyConnectorAddress) []networkingv1alpha1.PublicKeyConnectorAddress {
	return slices.DeleteFunc(slices.Clone(addrs), func(a networkingv1alpha1.PublicKeyConnectorAddress) bool {
		addr, err := netip.ParseAddr(a.Address)
		if err != nil {
			return true
		}
		_, refused := addressrange.Refused(addr)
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
//     even when the Connector itself hasn't changed. This is the load-bearing
//     trigger for sibling handover: when an owner Connector is deleted and
//     its DNSRecordSet is GC'd, every sibling's next lease renewal drives its
//     reconcile, and one of them wins the Create race for the now-empty z32.
//     Bound on handover ≈ leaseDurationSeconds.
//
//   - DNSRecordSet on the downstream cluster — drift detection. Mapper
//     enqueues the *current owner* Connector identified by the labels on the
//     DNSRecordSet, catching cases like a manual external delete of the
//     record. Sibling handover does NOT flow through this watch:
//     multicluster-runtime's manager exposes GetCluster(name) but no
//     enumeration, so a downstream event can't fan out to siblings across
//     project clusters. That's the Lease watch's job.
func (r *IrohDNSReconciler) SetupWithManager(mgr mcmanager.Manager) error {
	r.mgr = mgr
	if err := addIrohDNSIndexers(context.Background(), r.Downstream); err != nil {
		return err
	}
	downstreamClusterSource, err := r.downstreamRecordSetSource(mgr)
	if err != nil {
		return err
	}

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

func (r *IrohDNSReconciler) downstreamRecordSetSource(mgr mcmanager.Manager) (source.TypedSource[mcreconcile.Request], error) {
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
	downstreamClusterSource, _, err := downstreamSource.ForCluster("", r.Downstream)
	if err != nil {
		return nil, fmt.Errorf("failed to watch iroh DNS record sets: %w", err)
	}
	return downstreamClusterSource, nil
}
