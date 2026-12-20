// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	envoygatewayv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwapiv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mccontext "sigs.k8s.io/multicluster-runtime/pkg/context"
	mchandler "sigs.k8s.io/multicluster-runtime/pkg/handler"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"
	mcsource "sigs.k8s.io/multicluster-runtime/pkg/source"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	networkingv1alpha1 "go.datum.net/network-services-operator/api/v1alpha1"
	"go.datum.net/network-services-operator/internal/config"
	"go.datum.net/network-services-operator/internal/connectorbinding"
	downstreamclient "go.datum.net/network-services-operator/internal/downstreamclient"
	gatewaystatus "go.datum.net/network-services-operator/internal/gatewayapi/status"
	"go.datum.net/network-services-operator/internal/util/finalizer"
	"go.datum.net/network-services-operator/internal/util/status"
)

const (
	// internalDNSRecheckInterval is how often a hub copy carrying DNS
	// annotations is checked against DNS again, since DNS objects aren't
	// watched here.
	internalDNSRecheckInterval = 5 * time.Minute

	gatewayResourceReplicatorControllerName = "gateway_resource_replicator"
	gatewayResourceReplicatorFinalizer      = "gateway.networking.datumapis.com/gateway-resource-replicator"
)

// +kubebuilder:rbac:groups=networking.datumapis.com,resources=trafficprotectionpolicies,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=trafficprotectionpolicies/finalizers,verbs=update
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=httpproxies,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=httpproxies/finalizers,verbs=update
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=connectors,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=connectors/finalizers,verbs=update
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=connectors/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=networks,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=networkcontexts/finalizers;subnets/finalizers;networks/finalizers,verbs=update
// The replicator's default resource set also mirrors label-selected ConfigMaps/Secrets and the
// Envoy Gateway policy types. These watches require list/watch on the upstream cluster; without
// them the corresponding informers fail to sync and the replicator silently never reconciles ANY
// resource (including TrafficProtectionPolicy/HTTPProxy/Connector). See config.go
// SetDefaults_GatewayResourceReplicatorConfig.
// +kubebuilder:rbac:groups="",resources=configmaps;secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.envoyproxy.io,resources=backends;backendtrafficpolicies;httproutefilters;securitypolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.envoyproxy.io,resources=backends/finalizers;backendtrafficpolicies/finalizers;securitypolicies/finalizers,verbs=update
// +kubebuilder:rbac:groups=gateway.envoyproxy.io,resources=backends/status;backendtrafficpolicies/status;httproutefilters/status;securitypolicies/status,verbs=get;update;patch

type statusTransformFunc func(ctx context.Context, upstreamNamespace string, controllerName string, status map[string]any) (map[string]any, error)

type reasonHandler struct {
	Message     string
	MessageFunc func(string) string
}

type conditionReasonHandlers map[string]map[string]reasonHandler

type replicationResourceConfig struct {
	statusGVK             *schema.GroupVersionKind
	statusTransform       statusTransformFunc
	conditionHandlers     conditionReasonHandlers
	propagatedAnnotations []string

	// mirrorStatusToAnnotation, when true, copies the upstream resource's full
	// .status verbatim into the UpstreamStatusAnnotation on the downstream
	// object's metadata. Karmada propagates resource-template annotations (but
	// NOT the status subresource) to member clusters, so this is how an upstream
	// status reaches a downstream consumer on a member cluster. Resource-agnostic
	// and opt-in per type. Implies skipUpstreamStatusSync should also be set.
	mirrorStatusToAnnotation bool

	// skipUpstreamStatusSync suppresses the normal downstream→upstream status
	// propagation. Set this for resource types where the upstream status is
	// managed by NSO's own controllers (not by a downstream controller), so
	// the replicator must NOT overwrite or clear it.
	skipUpstreamStatusSync bool

	// stampUpstreamGeneration, when true, writes the upstream object's
	// metadata.generation into the UpstreamGenerationAnnotation on the
	// downstream object, in the same update as the spec.
	stampUpstreamGeneration bool

	// propagatedLabels names upstream labels to copy onto the downstream object.
	// The downstream copy otherwise carries only the meta.datumapis.com/upstream-*
	// labels the strategy stamps, and a federation policy selecting on anything
	// else would match nothing.
	propagatedLabels []string

	// verifyInternalDNSIntent, when true, propagates the internal DNS
	// annotations only once they match the access DNS accepted for the
	// object's network. Otherwise the downstream copy keeps the ones it has.
	verifyInternalDNSIntent bool

	stampConnectorKeyBinding bool
}

type replicationResource struct {
	gvk                       schema.GroupVersionKind
	downstreamGVK             schema.GroupVersionKind
	replicationResourceConfig replicationResourceConfig
	controllerName            string
}

var defaultReplicationResourceConfigs = initReplicationResourceConfigs()

func initReplicationResourceConfigs() map[string]replicationResourceConfig {
	configs := make(map[string]replicationResourceConfig)

	gatewayEnvoyGVKs := []schema.GroupVersionKind{
		{Group: groupEnvoyGateway, Version: versionV1Alpha1, Kind: "BackendTrafficPolicy"},
		{Group: groupEnvoyGateway, Version: versionV1Alpha1, Kind: "SecurityPolicy"},
		{Group: groupEnvoyGateway, Version: versionV1Alpha1, Kind: "HTTPRouteFilter"},
		{Group: groupGatewayNetworking, Version: "v1alpha3", Kind: KindBackendTLSPolicy},
	}

	for _, gvk := range gatewayEnvoyGVKs {
		cfg := replicationResourceConfig{
			statusTransform:   transformGatewayEnvoyPolicyStatus,
			conditionHandlers: defaultGatewayEnvoyReasonHandlers(),
		}

		// Status updates have to go to the storage version of a resource
		if gvk.Group == groupGatewayNetworking && gvk.Kind == KindBackendTLSPolicy {
			cfg.statusGVK = &schema.GroupVersionKind{
				Group:   groupGatewayNetworking,
				Version: "v1",
				Kind:    KindBackendTLSPolicy,
			}
		}

		configs[gvkKey(gvk)] = cfg
	}

	backendGVK := schema.GroupVersionKind{Group: groupEnvoyGateway, Version: versionV1Alpha1, Kind: "Backend"}

	configs[gvkKey(backendGVK)] = replicationResourceConfig{
		statusTransform: func(ctx context.Context, upstreamNamespace, controllerName string, status map[string]any) (map[string]any, error) {
			return status, nil
		},
		conditionHandlers: defaultGatewayEnvoyReasonHandlers(),
	}

	// Policy types whose status is owned by NSO's upstream controllers —
	// the replicator mirrors spec downstream so the extension server can read
	// them from the local edge cluster. The replicator must NOT propagate
	// downstream status back upstream wholesale: the extension server writes
	// edge-local Programmed on TPP (NSO#266), and the upstream TPP reconciler
	// explicitly mirrors the Karmada-aggregated Programmed condition.
	policyGVKs := []schema.GroupVersionKind{
		{Group: groupNetworkingDatumAPIs, Version: versionV1Alpha, Kind: KindTrafficProtectionPolicy},
		{Group: groupNetworkingDatumAPIs, Version: versionV1Alpha, Kind: KindHTTPProxy},
	}
	for _, gvk := range policyGVKs {
		configs[gvkKey(gvk)] = replicationResourceConfig{
			skipUpstreamStatusSync: true,
			// The TPP Programmed check compares the hub copy's upstream
			// generation with the upstream policy's (NSO#266).
			stampUpstreamGeneration: gvk.Kind == KindTrafficProtectionPolicy,
		}
	}

	// Connector status (Ready condition + connectionDetails) is authoritative
	// upstream and must be readable by the edge extension server so it can
	// determine whether a tunnel is online before injecting connector cluster
	// patches. The extension server runs on a member cluster, and Karmada does
	// not propagate the status subresource hub→member — only spec + metadata.
	// Mirror the upstream status into an annotation (which Karmada DOES
	// propagate) instead. Do not propagate status back upstream.
	connectorGVK := schema.GroupVersionKind{Group: groupNetworkingDatumAPIs, Version: versionV1Alpha1, Kind: KindConnector}
	configs[gvkKey(connectorGVK)] = replicationResourceConfig{
		mirrorStatusToAnnotation: true,
		skipUpstreamStatusSync:   true,
		stampConnectorKeyBinding: true,
	}

	// A network's presence in a location, and the range that location is
	// addressed from. Both are written in the project control plane and both are
	// read at the cell serving the location, so both are mirrored onto the hub
	// for the federation control plane to carry the rest of the way. Their status
	// is NSO's own and must not be overwritten from downstream, and the location
	// label is what the per-location propagation policy selects on.
	//
	// The Subnet copy also carries the upstream generation: the cells' data plane
	// reports Programmed against it, and the subnet controller reads that report
	// off the hub copy itself rather than through a wholesale status sync.
	networkContextGVK := schema.GroupVersionKind{Group: groupNetworkingDatumAPIs, Version: versionV1Alpha, Kind: KindNetworkContext}
	presenceGVKs := []schema.GroupVersionKind{
		networkContextGVK,
		{Group: groupNetworkingDatumAPIs, Version: versionV1Alpha, Kind: KindSubnet},
	}
	for _, gvk := range presenceGVKs {
		configs[gvkKey(gvk)] = replicationResourceConfig{
			skipUpstreamStatusSync:  true,
			stampUpstreamGeneration: gvk.Kind == KindSubnet,
			propagatedLabels: []string{
				networkingv1alpha.LocationLabel,
				networkingv1alpha.NetworkLabel,
			},
		}
	}
	contextConfig := configs[gvkKey(networkContextGVK)]
	contextConfig.propagatedLabels = append(contextConfig.propagatedLabels, networkingv1alpha.NetworkUIDLabel)
	contextConfig.propagatedAnnotations = internalDNSIntentAnnotations()
	contextConfig.verifyInternalDNSIntent = true
	configs[gvkKey(networkContextGVK)] = contextConfig

	// The network itself, mirrored onto the hub so the central allocator of a
	// network's fabric identity can be driven by the network rather than infer
	// it from the contexts that happen to name it. Only that way can it tell a
	// network that was deleted from one that is required nowhere right now.
	//
	// No propagated labels: the per-location policies select contexts and
	// subnets to carry them to a cell, and nothing carries a Network past the
	// hub. Its status is NSO's own.
	networkGVK := schema.GroupVersionKind{Group: groupNetworkingDatumAPIs, Version: versionV1Alpha, Kind: KindNetwork}
	configs[gvkKey(networkGVK)] = replicationResourceConfig{
		skipUpstreamStatusSync: true,
	}

	return configs
}

// GatewayResourceReplicatorReconciler mirrors configured upstream resources into the downstream control plane.
type GatewayResourceReplicatorReconciler struct {
	mgr    mcmanager.Manager
	Config config.NetworkServicesOperator
	// IPAM reads the DNS service address a network holds, when DNS addresses
	// are claimed from IPAM.
	IPAM IPAMClientFactory

	DownstreamCluster cluster.Cluster
	FederationStatus  *gatewaystatus.SilentMemberResolver

	resources map[string]replicationResource
}

// Reconcile ensures the downstream resource mirrors the upstream resource, handling lifecycle via finalizers.
func (r *GatewayResourceReplicatorReconciler) Reconcile(ctx context.Context, req GVKRequest) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues(
		"gvk", req.GVK.String(),
		"cluster", req.ClusterName,
		jsonKeyNamespace, req.Namespace,
		jsonKeyName, req.Name,
	)
	ctx = log.IntoContext(ctx, logger)
	ctx = mccontext.WithCluster(ctx, req.ClusterName)

	resourceCfg, ok := r.resources[gvkKey(req.GVK)]
	if !ok {
		logger.Info("gvk not configured, skipping")
		return ctrl.Result{}, nil
	}

	upstreamCluster, err := r.mgr.GetCluster(ctx, req.ClusterName)
	if err != nil {
		return ctrl.Result{}, err
	}

	upstreamClient := upstreamCluster.GetClient()

	// In single-cluster mode the downstream ns-<uid> namespaces live in the same
	// cluster as upstream namespaces. Skip objects whose namespace is already a
	// downstream-mapped namespace to prevent unbounded ns-<uid>→ns-ns-<uid>→…
	// replication recursion.
	if req.Namespace != "" {
		var ns corev1.Namespace
		if err := upstreamClient.Get(ctx, client.ObjectKey{Name: req.Namespace}, &ns); err == nil {
			if _, ok := ns.Labels[downstreamclient.UpstreamOwnerNamespaceLabel]; ok {
				logger.V(5).Info("skipping downstream-mapped namespace as replication source")
				return ctrl.Result{}, nil
			}
		} else if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to check namespace labels: %w", err)
		}
	}

	upstreamObj := &unstructured.Unstructured{}
	upstreamObj.SetGroupVersionKind(req.GVK)
	if err := upstreamClient.Get(ctx, req.NamespacedName, upstreamObj); err != nil {
		if apierrors.IsNotFound(err) {
			if resourceCfg.replicationResourceConfig.stampConnectorKeyBinding {
				connectorKeyBindings.forget(req.ClusterName, req.NamespacedName)
			}
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	logger.V(1).Info("reconciling resource")
	defer logger.V(1).Info("reconcile complete")

	downstreamStrategy := downstreamclient.NewMappedNamespaceResourceStrategy(string(req.ClusterName), upstreamClient, r.DownstreamCluster.GetClient())

	if !upstreamObj.GetDeletionTimestamp().IsZero() {
		if resourceCfg.replicationResourceConfig.stampConnectorKeyBinding {
			connectorKeyBindings.forget(req.ClusterName, req.NamespacedName)
		}
		return r.finalizeResource(ctx, resourceCfg, upstreamCluster, upstreamObj, downstreamStrategy)
	}

	if !controllerutil.ContainsFinalizer(upstreamObj, gatewayResourceReplicatorFinalizer) {
		if err := finalizer.Add(ctx, upstreamClient, upstreamObj, gatewayResourceReplicatorFinalizer, fieldOwner(gatewayResourceReplicatorControllerName)); err != nil {
			if apierrors.IsNotFound(err) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer to %s/%s: %w", upstreamObj.GetNamespace(), upstreamObj.GetName(), err)
		}
		return ctrl.Result{}, nil
	}

	return r.ensureDownstreamResource(ctx, resourceCfg, upstreamClient, upstreamObj, downstreamStrategy)
}

// nolint:unparam
func (r *GatewayResourceReplicatorReconciler) finalizeResource(
	ctx context.Context,
	resource replicationResource,
	upstreamCluster finalizer.Cluster,
	upstreamObj *unstructured.Unstructured,
	downstreamStrategy downstreamclient.ResourceStrategy,
) (ctrl.Result, error) {
	if controllerutil.ContainsFinalizer(upstreamObj, gatewayResourceReplicatorFinalizer) {
		if err := r.finalize(ctx, resource, upstreamObj, downstreamStrategy); err != nil {
			return ctrl.Result{}, err
		}

		if isSecurityPolicyGVK(resource.gvk) {
			if err := r.reconcileReferencedSecretLabels(ctx, upstreamCluster.GetClient(), resource.gvk, upstreamObj.GetNamespace()); err != nil {
				return ctrl.Result{}, err
			}
		}

		result, err := removeFinalizer(ctx, upstreamCluster, upstreamObj, gatewayResourceReplicatorFinalizer, fieldOwner(gatewayResourceReplicatorControllerName))
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to remove finalizer from %s/%s: %w", upstreamObj.GetNamespace(), upstreamObj.GetName(), err)
		}
		return result, nil
	}

	return ctrl.Result{}, nil
}

func (r *GatewayResourceReplicatorReconciler) ensureDownstreamResource(
	ctx context.Context,
	resource replicationResource,
	upstreamClient client.Client,
	upstreamObj *unstructured.Unstructured,
	downstreamStrategy downstreamclient.ResourceStrategy,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Time the full downstream sync (CreateOrPatch) per resource kind so
	// replication latency regressions per family are attributable.
	syncStart := time.Now()
	syncOutcome := "success"
	defer func() {
		replicatorSyncDuration.WithLabelValues(resource.gvk.Kind, syncOutcome).Observe(
			time.Since(syncStart).Seconds(),
		)
	}()

	downstreamObjectMeta, err := downstreamStrategy.ObjectMetaFromUpstreamObject(ctx, upstreamObj)
	if err != nil {
		syncOutcome = syncOutcomeError
		return ctrl.Result{}, fmt.Errorf("failed to derive downstream metadata: %w", err)
	}

	if isSecurityPolicyGVK(resource.gvk) {
		if err := r.reconcileReferencedSecretLabels(ctx, upstreamClient, resource.gvk, upstreamObj.GetNamespace()); err != nil {
			syncOutcome = syncOutcomeError
			return ctrl.Result{}, err
		}

		missing, err := r.missingDownstreamSecrets(ctx, upstreamObj, downstreamStrategy)
		if err != nil {
			syncOutcome = syncOutcomeError
			return ctrl.Result{}, err
		}
		if len(missing) > 0 {
			if err := r.holdSecurityPolicy(ctx, resource, upstreamClient, upstreamObj, missing); err != nil {
				syncOutcome = syncOutcomeError
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}
	}

	decision, upstreamErr, verifyErr := r.annotationsVerified(ctx, resource, upstreamClient, upstreamObj)
	var keyBinding connectorbinding.Verdict
	if resource.replicationResourceConfig.stampConnectorKeyBinding {
		keyBinding = upstreamConnectorKeyBinding(upstreamObj)
	}
	var result ctrl.Result

	downstreamObj := &unstructured.Unstructured{}
	downstreamObj.SetGroupVersionKind(resource.downstreamGVK)
	downstreamObj.SetName(downstreamObjectMeta.Name)
	downstreamObj.SetNamespace(downstreamObjectMeta.Namespace)

	// The replicator owns spec and selected metadata; downstream controllers
	// independently write status and placement metadata. Patch the owned changes
	// rather than replacing an object read at an obsolete resourceVersion.
	operation, err := controllerutil.CreateOrPatch(ctx, downstreamStrategy.GetClient(), downstreamObj, func() error {
		if spec, ok := upstreamObj.Object["spec"]; ok {
			downstreamObj.Object["spec"] = runtime.DeepCopyJSONValue(spec)
		} else {
			delete(downstreamObj.Object, "spec")
		}

		if data, ok := upstreamObj.Object["data"]; ok {
			downstreamObj.Object["data"] = runtime.DeepCopyJSONValue(data)
		}

		if err := downstreamStrategy.SetControllerReference(ctx, upstreamObj, downstreamObj); err != nil {
			return fmt.Errorf("failed to set downstream controller reference: %w", err)
		}

		propagateLabels(upstreamObj, downstreamObj, resource.replicationResourceConfig.propagatedLabels)
		names := resource.replicationResourceConfig.propagatedAnnotations
		switch decision {
		case annotationsPropagate:
			propagateAnnotations(upstreamObj, downstreamObj, names)
			if resource.replicationResourceConfig.verifyInternalDNSIntent && internalDNSIntentComplete(upstreamObj.GetAnnotations()) {
				result.RequeueAfter = internalDNSRecheckInterval
			}
		case annotationsWithdraw:
			removeAnnotations(downstreamObj, names)
		case annotationsHold:
			if !annotationsDiffer(upstreamObj, downstreamObj, names) {
				// A copy equal to the project keeps access DNS only stopped
				// accepting, so an outage withdraws nothing. Access that is
				// gone or belongs to another network lifetime is withdrawn.
				if errors.Is(upstreamErr, errInternalDNSIntentUnverified) &&
					!errors.Is(upstreamErr, errInternalDNSAccessNotAccepted) {
					log.FromContext(ctx).Info("withdrawing DNS annotations that no longer verify", "reason", upstreamErr.Error())
					removeAnnotations(downstreamObj, names)
				} else if upstreamErr != nil {
					result.RequeueAfter = internalDNSRecheckInterval
				}
				break
			}
			// DNS objects aren't watched here, so check again for the access
			// to be accepted.
			result.RequeueAfter = internalDNSResyncInterval
			if verifyErr != nil || !r.Config.InternalDNS.Enabled {
				break
			}
			held, err := r.heldAnnotationsVerified(ctx, upstreamClient, upstreamObj, downstreamObj)
			if err != nil {
				verifyErr = err
				break
			}
			if !held {
				removeAnnotations(downstreamObj, names)
			}
		}

		if resource.replicationResourceConfig.stampUpstreamGeneration {
			setUpstreamGenerationAnnotation(downstreamObj, upstreamObj)
		}

		// Mirror the upstream status into an annotation on the downstream
		// object's metadata. This is part of the same CreateOrPatch patch, so it
		// is persisted as ordinary metadata (which Karmada propagates to members)
		// — no status subresource write involved.
		if resource.replicationResourceConfig.mirrorStatusToAnnotation {
			if err := setUpstreamStatusAnnotation(downstreamObj, upstreamObj); err != nil {
				return err
			}
		}

		if resource.replicationResourceConfig.stampConnectorKeyBinding {
			setConnectorKeyBindingAnnotation(downstreamObj, keyBinding)
		}

		return nil
	})
	if err != nil {
		// Conflict errors are retried automatically by controller-runtime but are
		// otherwise invisible. Count them separately so a rising rate signals
		// replication-path saturation under high churn.
		if apierrors.IsConflict(err) {
			replicatorConflictsTotal.WithLabelValues(resource.gvk.Kind).Inc()
		}
		syncOutcome = syncOutcomeError
		return ctrl.Result{}, fmt.Errorf("failed to ensure downstream resource %s/%s: %w", downstreamObj.GetNamespace(), downstreamObj.GetName(), err)
	}

	if resource.replicationResourceConfig.stampConnectorKeyBinding {
		if clusterName, ok := mccontext.ClusterFrom(ctx); ok {
			recordConnectorKeyBinding(ctx, clusterName, upstreamObj, keyBinding)
		}
	}

	if operation != controllerutil.OperationResultNone {
		logger.Info(
			"downstream resource synced",
			"operation", operation,
			"downstreamNamespace", downstreamObj.GetNamespace(),
			"downstreamName", downstreamObj.GetName(),
			"gvk", resource.gvk.String(),
		)
	}

	if verifyErr != nil {
		syncOutcome = syncOutcomeError
		return ctrl.Result{}, verifyErr
	}

	// Propagate downstream status → upstream for types where a downstream
	// controller (e.g. Envoy Gateway) writes acceptance conditions. Skip for
	// types whose status is owned by NSO's own upstream controllers.
	if !resource.replicationResourceConfig.skipUpstreamStatusSync {
		var statusRecheck time.Duration
		if err := r.syncUpstreamStatus(ctx, resource, upstreamClient, upstreamObj, downstreamObjectMeta, downstreamStrategy, &statusRecheck); err != nil {
			syncOutcome = syncOutcomeError
			return ctrl.Result{}, err
		}
		result.RequeueAfter = earliestRequeue(result.RequeueAfter, statusRecheck)
	}

	return result, nil
}

type annotationDecision int

const (
	annotationsPropagate annotationDecision = iota
	annotationsWithdraw
	annotationsHold
)

// annotationsVerified decides what happens to the downstream copy's
// propagated annotations. A cell programs a DNS service path from the
// internal DNS annotations, so a complete set propagates only once it matches
// the access DNS accepted for the context's network, and an incomplete set is
// withdrawn rather than passed on. Otherwise the copy holds the set it has,
// as long as that set still verifies. The second result is why a complete set
// did not verify; the third is a failure to check it.
func (r *GatewayResourceReplicatorReconciler) annotationsVerified(
	ctx context.Context,
	resource replicationResource,
	upstreamClient client.Client,
	upstreamObj *unstructured.Unstructured,
) (annotationDecision, error, error) {
	if !resource.replicationResourceConfig.verifyInternalDNSIntent {
		return annotationsPropagate, nil, nil
	}
	if !internalDNSIntentComplete(upstreamObj.GetAnnotations()) {
		return annotationsWithdraw, nil, nil
	}
	if !r.Config.InternalDNS.Enabled {
		return annotationsHold, nil, nil
	}
	err := r.verifyInternalDNSAnnotations(ctx, upstreamClient, upstreamObj, upstreamObj.GetAnnotations())
	if errors.Is(err, errInternalDNSIntentUnverified) {
		log.FromContext(ctx).V(1).Info("keeping the last verified DNS annotations", "reason", err.Error())
		return annotationsHold, err, nil
	}
	if err != nil {
		return annotationsHold, nil, fmt.Errorf("verify DNS annotations: %w", err)
	}
	return annotationsPropagate, nil, nil
}

// heldAnnotationsVerified reports whether the annotations a downstream copy
// holds, while the upstream set is held back, still match the access DNS
// accepted.
func (r *GatewayResourceReplicatorReconciler) heldAnnotationsVerified(
	ctx context.Context,
	upstreamClient client.Client,
	upstreamObj, downstreamObj *unstructured.Unstructured,
) (bool, error) {
	held := downstreamObj.GetAnnotations()
	if !internalDNSIntentComplete(held) {
		return false, nil
	}
	err := r.verifyInternalDNSAnnotations(ctx, upstreamClient, upstreamObj, held)
	if errors.Is(err, errInternalDNSAccessNotAccepted) {
		return true, nil
	}
	if errors.Is(err, errInternalDNSIntentUnverified) {
		log.FromContext(ctx).Info("withdrawing DNS annotations that no longer verify", "reason", err.Error())
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("verify held DNS annotations: %w", err)
	}
	return true, nil
}

func (r *GatewayResourceReplicatorReconciler) verifyInternalDNSAnnotations(
	ctx context.Context,
	upstreamClient client.Client,
	upstreamObj *unstructured.Unstructured,
	annotations map[string]string,
) error {
	candidate := upstreamObj.DeepCopy()
	candidate.SetAnnotations(annotations)
	networkName, _, _ := unstructured.NestedString(upstreamObj.Object, "spec", "network", "name")
	destinationFor := derivedInternalDNSDestination(r.Config.InternalDNS.ServicePrefix)
	if r.IPAM != nil && r.Config.InternalDNS.IPAM.ServiceClass != "" {
		destinationFor = claimedInternalDNSDestination(upstreamClient, r.IPAM, r.Config.InternalDNS.ServicePrefix)
	}
	return verifyInternalDNSIntent(ctx, upstreamClient, candidate, networkName, destinationFor)
}

func removeAnnotations(obj *unstructured.Unstructured, names []string) {
	annotations := obj.GetAnnotations()
	if len(annotations) == 0 {
		return
	}
	for _, name := range names {
		delete(annotations, name)
	}
	obj.SetAnnotations(annotations)
}

func propagateLabels(upstreamObj, downstreamObj *unstructured.Unstructured, names []string) {
	if len(names) == 0 {
		return
	}

	upstreamLabels := upstreamObj.GetLabels()
	downstreamLabels := downstreamObj.GetLabels()
	if downstreamLabels == nil {
		downstreamLabels = map[string]string{}
	}

	for _, name := range names {
		if value, ok := upstreamLabels[name]; ok {
			downstreamLabels[name] = value
		} else {
			delete(downstreamLabels, name)
		}
	}
	downstreamObj.SetLabels(downstreamLabels)
}

func annotationsDiffer(upstreamObj, downstreamObj *unstructured.Unstructured, names []string) bool {
	upstream, downstream := upstreamObj.GetAnnotations(), downstreamObj.GetAnnotations()
	for _, name := range names {
		if upstream[name] != downstream[name] {
			return true
		}
	}
	return false
}

func propagateAnnotations(upstreamObj, downstreamObj *unstructured.Unstructured, names []string) {
	if len(names) == 0 {
		return
	}

	upstreamAnnotations := upstreamObj.GetAnnotations()
	downstreamAnnotations := downstreamObj.GetAnnotations()
	if downstreamAnnotations == nil {
		downstreamAnnotations = map[string]string{}
	}

	for _, name := range names {
		if value, ok := upstreamAnnotations[name]; ok {
			downstreamAnnotations[name] = value
		} else {
			delete(downstreamAnnotations, name)
		}
	}
	downstreamObj.SetAnnotations(downstreamAnnotations)
}

// setUpstreamGenerationAnnotation stamps the upstream object's generation on the
// downstream object. It changes only when the upstream spec does, so it adds no
// write of its own.
func setUpstreamGenerationAnnotation(downstreamObj, upstreamObj *unstructured.Unstructured) {
	annotations := downstreamObj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[networkingv1alpha1.UpstreamGenerationAnnotation] = strconv.FormatInt(upstreamObj.GetGeneration(), 10)
	downstreamObj.SetAnnotations(annotations)
}

// setUpstreamStatusAnnotation copies the upstream resource's full .status
// verbatim into the UpstreamStatusAnnotation on the downstream object's
// metadata. It is the Karmada-friendly replacement for mirroring the status
// subresource downstream: Karmada propagates a resource template's metadata
// (annotations) to member clusters but not its status, so a downstream consumer
// on a member cluster reads the upstream status from this annotation instead.
// The copy is resource-agnostic — no field-level knowledge of any status shape.
func setUpstreamStatusAnnotation(downstreamObj, upstreamObj *unstructured.Unstructured) error {
	statusRaw, ok := upstreamObj.Object[jsonKeyStatus]
	if !ok {
		// No upstream status yet — nothing to mirror.
		return nil
	}

	raw, err := json.Marshal(statusRaw)
	if err != nil {
		return fmt.Errorf("failed to marshal upstream status: %w", err)
	}

	annotations := downstreamObj.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string, 1)
	}
	annotations[networkingv1alpha1.UpstreamStatusAnnotation] = string(raw)
	downstreamObj.SetAnnotations(annotations)
	return nil
}

func (r *GatewayResourceReplicatorReconciler) syncUpstreamStatus(
	ctx context.Context,
	resource replicationResource,
	upstreamClient client.Client,
	upstreamObj *unstructured.Unstructured,
	downstreamMeta metav1.ObjectMeta,
	downstreamStrategy downstreamclient.ResourceStrategy,
	recheck *time.Duration,
) error {
	logger := log.FromContext(ctx)
	downstreamObj := &unstructured.Unstructured{}
	downstreamObj.SetGroupVersionKind(resource.downstreamGVK)

	if err := downstreamStrategy.GetClient().Get(ctx, client.ObjectKey{Name: downstreamMeta.Name, Namespace: downstreamMeta.Namespace}, downstreamObj); err != nil {
		if apierrors.IsNotFound(err) {
			return r.clearUpstreamStatusIfNeeded(ctx, resource, upstreamClient, upstreamObj)
		}
		return fmt.Errorf("failed to fetch downstream resource %s/%s for status sync: %w", downstreamMeta.Namespace, downstreamMeta.Name, err)
	}

	downstreamStatus, ok := downstreamObj.Object[jsonKeyStatus]
	if !ok {
		return r.clearUpstreamStatusIfNeeded(ctx, resource, upstreamClient, upstreamObj)
	}

	statusMap, ok := runtime.DeepCopyJSONValue(downstreamStatus).(map[string]any)
	if !ok {
		return fmt.Errorf("downstream status for %s/%s is not an object", downstreamMeta.Namespace, downstreamMeta.Name)
	}

	if r.FederationStatus != nil {
		wait, err := r.FederationStatus.ResolveStatus(ctx, statusMap)
		if err != nil {
			return fmt.Errorf("resolve federation member status: %w", err)
		}
		if recheck != nil {
			*recheck = wait
		}
	}

	if resource.replicationResourceConfig.statusTransform != nil {
		transformed, err := resource.replicationResourceConfig.statusTransform(ctx, upstreamObj.GetNamespace(), resource.controllerName, statusMap)
		if err != nil {
			return fmt.Errorf("failed to transform status for %s %s/%s: %w", upstreamObj.GroupVersionKind(), upstreamObj.GetNamespace(), upstreamObj.GetName(), err)
		}
		statusMap = transformed
	}

	filterConditionMessagesInStatus(statusMap, resource.replicationResourceConfig.conditionHandlers)

	existingStatus, existingHas := upstreamObj.Object[jsonKeyStatus]
	if existingHas {
		if existingMap, ok := runtime.DeepCopyJSONValue(existingStatus).(map[string]any); ok {
			if apiequality.Semantic.DeepEqual(existingMap, statusMap) {
				return nil
			}
		}
	}

	if len(statusMap) == 0 && !existingHas {
		return nil
	}

	if err := patchUpstreamStatus(ctx, upstreamClient, resource, upstreamObj, statusMap); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to update upstream status for %s %s/%s: %w", upstreamObj.GroupVersionKind(), upstreamObj.GetNamespace(), upstreamObj.GetName(), err)
	}

	logger.Info(
		"upstream status synced",
		"gvk", upstreamObj.GroupVersionKind().String(),
		jsonKeyNamespace, upstreamObj.GetNamespace(),
		jsonKeyName, upstreamObj.GetName(),
	)

	return nil
}

func (r *GatewayResourceReplicatorReconciler) clearUpstreamStatusIfNeeded(
	ctx context.Context,
	resource replicationResource,
	upstreamClient client.Client,
	upstreamObj *unstructured.Unstructured,
) error {
	logger := log.FromContext(ctx)
	existingStatus, ok := upstreamObj.Object[jsonKeyStatus]
	if !ok {
		return nil
	}

	if existingMap, ok := runtime.DeepCopyJSONValue(existingStatus).(map[string]any); ok && len(existingMap) == 0 {
		return nil
	}

	if err := patchUpstreamStatus(ctx, upstreamClient, resource, upstreamObj, nil); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to clear upstream status for %s %s/%s: %w", upstreamObj.GroupVersionKind(), upstreamObj.GetNamespace(), upstreamObj.GetName(), err)
	}

	logger.Info(
		"upstream status cleared",
		"gvk", upstreamObj.GroupVersionKind().String(),
		jsonKeyNamespace, upstreamObj.GetNamespace(),
		jsonKeyName, upstreamObj.GetName(),
	)

	return nil
}

// patchUpstreamStatus saves desired as the whole status of upstreamObj, or
// removes the status when desired is empty. The replicator is the only writer
// of these statuses, so a merge patch without resourceVersion is safe.
func patchUpstreamStatus(
	ctx context.Context,
	upstreamClient client.Client,
	resource replicationResource,
	upstreamObj *unstructured.Unstructured,
	desired map[string]any,
) error {
	modified := upstreamObj.DeepCopy()
	if resource.replicationResourceConfig.statusGVK != nil {
		modified.SetGroupVersionKind(*resource.replicationResourceConfig.statusGVK)
	}
	if len(desired) == 0 {
		delete(modified.Object, jsonKeyStatus)
	} else {
		modified.Object[jsonKeyStatus] = desired
	}
	return status.Patch(ctx, upstreamClient, modified, upstreamObj, fieldOwner(gatewayResourceReplicatorControllerName))
}

func filterConditionMessagesInStatus(status map[string]any, handlers conditionReasonHandlers) {
	if status == nil {
		return
	}

	filterConditionsInMap(status, handlers)
}

func filterConditionsInMap(obj map[string]any, handlers conditionReasonHandlers) {
	if obj == nil {
		return
	}

	if rawConditions, ok := obj["conditions"]; ok {
		if conditions, ok := rawConditions.([]any); ok {
			filterConditionList(conditions, handlers)
		}
	}

	for _, value := range obj {
		switch typed := value.(type) {
		case map[string]any:
			filterConditionsInMap(typed, handlers)
		case []any:
			for _, item := range typed {
				if nested, ok := item.(map[string]any); ok {
					filterConditionsInMap(nested, handlers)
				}
			}
		}
	}
}

func filterConditionList(conditions []any, handlers conditionReasonHandlers) {
	for _, item := range conditions {
		condition, ok := item.(map[string]any)
		if !ok {
			continue
		}

		statusValue, _ := condition[jsonKeyStatus].(string)
		if statusValue != string(metav1.ConditionFalse) {
			continue
		}

		typeValue, _ := condition[jsonKeyType].(string)
		reasonValue, _ := condition["reason"].(string)
		messageValue, _ := condition["message"].(string)

		condition["message"] = resolveConditionMessage(typeValue, reasonValue, messageValue, handlers)
	}
}

func resolveConditionMessage(conditionType, conditionReason, existing string, handlers conditionReasonHandlers) string {
	if handlers != nil {
		if reasonHandlers, ok := handlers[conditionType]; ok {
			if handler, ok := reasonHandlers[conditionReason]; ok {
				if handler.MessageFunc != nil {
					return handler.MessageFunc(existing)
				}
				if handler.Message != "" {
					return handler.Message
				}
			}
		}
	}

	return defaultFalseConditionMessage(existing)
}

func defaultFalseConditionMessage(existing string) string {
	trimmed := strings.TrimSpace(existing)
	if trimmed == "" {
		return "downstream reported a failing condition"
	}
	return trimmed
}

func transformGatewayEnvoyPolicyStatus(_ context.Context, upstreamNamespace string, controllerName string, status map[string]any) (map[string]any, error) {
	if status == nil {
		return nil, nil
	}

	var policyStatus gwapiv1alpha2.PolicyStatus
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(status, &policyStatus); err != nil {
		return nil, fmt.Errorf("failed to decode policy status: %w", err)
	}

	if upstreamNamespace != "" || controllerName != "" {
		ns := gwapiv1.Namespace(upstreamNamespace)
		for i := range policyStatus.Ancestors {
			if upstreamNamespace != "" {
				policyStatus.Ancestors[i].AncestorRef.Namespace = ptr.To(ns)
			}
			if controllerName != "" {
				policyStatus.Ancestors[i].ControllerName = gwapiv1.GatewayController(controllerName)
			}
		}
	}

	unstructuredStatus, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&policyStatus)
	if err != nil {
		return nil, fmt.Errorf("failed to encode policy status: %w", err)
	}

	return unstructuredStatus, nil
}

func defaultGatewayEnvoyReasonHandlers() conditionReasonHandlers {
	// In gateway-api v1.5.1, policy condition constants moved from v1alpha2 to v1.
	return conditionReasonHandlers{
		string(gwapiv1.PolicyConditionAccepted): {
			string(gwapiv1.PolicyReasonConflicted): {
				Message: "conflicting policy attachments detected",
			},
			string(gwapiv1.PolicyReasonInvalid): {
				Message: "policy configuration is invalid",
			},
			string(gwapiv1.PolicyReasonTargetNotFound): {
				Message: "referenced resource not found in upstream namespace",
			},
		},
	}
}

func (r *GatewayResourceReplicatorReconciler) finalize(
	ctx context.Context,
	resource replicationResource,
	upstreamObj *unstructured.Unstructured,
	downstreamStrategy downstreamclient.ResourceStrategy,
) error {
	logger := log.FromContext(ctx)
	downstreamObjectMeta, err := downstreamStrategy.ObjectMetaFromUpstreamObject(ctx, upstreamObj)
	if err != nil {
		return fmt.Errorf("failed to resolve downstream metadata for cleanup: %w", err)
	}

	downstreamObj := &unstructured.Unstructured{}
	downstreamObj.SetGroupVersionKind(resource.downstreamGVK)
	downstreamObj.SetName(downstreamObjectMeta.Name)
	downstreamObj.SetNamespace(downstreamObjectMeta.Namespace)

	if err := downstreamStrategy.GetClient().Delete(ctx, downstreamObj); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete downstream resource %s/%s: %w", downstreamObj.GetNamespace(), downstreamObj.GetName(), err)
	}
	logger.Info("downstream resource deleted", jsonKeyNamespace, downstreamObj.GetNamespace(), jsonKeyName, downstreamObj.GetName(), "gvk", upstreamObj.GroupVersionKind().String())

	if err := downstreamStrategy.DeleteAnchorForObject(ctx, upstreamObj); err != nil {
		return fmt.Errorf("failed to delete downstream anchor for %s/%s: %w", upstreamObj.GetNamespace(), upstreamObj.GetName(), err)
	}
	logger.Info("downstream anchor deleted", "gvk", upstreamObj.GroupVersionKind().String(), jsonKeyNamespace, upstreamObj.GetNamespace(), jsonKeyName, upstreamObj.GetName())

	return nil
}

// SetupWithManager wires the controller for the configured resource types.
func (r *GatewayResourceReplicatorReconciler) SetupWithManager(mgr mcmanager.Manager) error {
	r.mgr = mgr
	ownership := downstreamclient.NewEventOwnership(mgr, r.Config.DownstreamResourceManagement.EventOwnership)

	resources := make(map[string]replicationResource)

	builder := mcbuilder.TypedControllerManagedBy[GVKRequest](mgr)

	for _, resourceCfg := range r.Config.Gateway.ResourceReplicator.Resources {
		if resourceCfg.Version == "" || resourceCfg.Kind == "" {
			return fmt.Errorf("invalid gateway resource replicator config entry: %+v", resourceCfg)
		}

		gvk := schema.GroupVersionKind{
			Group:   resourceCfg.Group,
			Version: resourceCfg.Version,
			Kind:    resourceCfg.Kind,
		}

		selector := labels.Everything()
		if resourceCfg.LabelSelector != nil {
			parsedSelector, err := metav1.LabelSelectorAsSelector(resourceCfg.LabelSelector)
			if err != nil {
				return fmt.Errorf("failed to parse label selector for %s: %w", gvk.String(), err)
			}
			selector = parsedSelector
		}

		resource := replicationResource{
			gvk:            gvk,
			downstreamGVK:  gvk,
			controllerName: string(r.Config.Gateway.ControllerName),
		}
		if cfg, ok := defaultReplicationResourceConfigs[gvkKey(gvk)]; ok {
			resource.replicationResourceConfig = cfg
		}

		// If the downstream cluster no longer serves the upstream version (e.g.
		// v1alpha3 removed after a Gateway API graduation), fall back to the
		// storage version for both the watch and the create path. The discovery
		// check is done once at setup so reconciles pay no extra cost.
		if resource.replicationResourceConfig.statusGVK != nil {
			if _, err := r.DownstreamCluster.GetRESTMapper().RESTMapping(
				schema.GroupKind{Group: gvk.Group, Kind: gvk.Kind}, gvk.Version,
			); err != nil && apimeta.IsNoMatchError(err) {
				resource.downstreamGVK = *resource.replicationResourceConfig.statusGVK
			}
		}

		resources[gvkKey(gvk)] = resource

		upstreamWatchObj := upstreamWatchObject(gvk)

		builder = builder.Watches(upstreamWatchObj, typedEnqueueRequestForGVK(gvk, selector))

		downstreamWatchObj := newUnstructuredForGVK(resource.downstreamGVK)

		src := mcsource.TypedKind(
			downstreamWatchObj,
			downstreamclient.OwnedRequestsOnlyFunc(ownership, "gateway_resource_replicator", typedEnqueueDownstreamGVKRequest(gvk)),
			downstreamclient.OwnedByReplica[*unstructured.Unstructured](ownership, r.DownstreamCluster.GetClient(), "gateway_resource_replicator"),
		)

		clusterSrc, _, err := src.ForCluster("", r.DownstreamCluster)
		if err != nil {
			return fmt.Errorf("failed to build downstream watch for %s: %w", gvk.String(), err)
		}

		builder = builder.WatchesRawSource(clusterSrc)

		if isSecurityPolicyGVK(gvk) {
			secretSrc := mcsource.TypedKind(
				newUnstructuredForGVK(secretGVK),
				downstreamclient.OwnedRequestsOnlyFunc(ownership, "gateway_resource_replicator", r.enqueueSecurityPoliciesForDownstreamSecret(gvk)),
				downstreamclient.OwnedByReplica[*unstructured.Unstructured](ownership, r.DownstreamCluster.GetClient(), "gateway_resource_replicator"),
			)

			secretClusterSrc, _, err := secretSrc.ForCluster("", r.DownstreamCluster)
			if err != nil {
				return fmt.Errorf("failed to build downstream secret watch for %s: %w", gvk.String(), err)
			}

			builder = builder.WatchesRawSource(secretClusterSrc)
		}
	}

	r.resources = resources

	if err := mgr.Add(connectorKeyBindings); err != nil {
		return fmt.Errorf("failed to add connector key binding tracker: %w", err)
	}

	return builder.Named(gatewayResourceReplicatorControllerName).Complete(r)
}

var sharedTypedInformers = map[schema.GroupVersionKind]func() client.Object{
	networkingv1alpha.GroupVersion.WithKind(KindHTTPProxy):               func() client.Object { return &networkingv1alpha.HTTPProxy{} },
	networkingv1alpha.GroupVersion.WithKind(KindTrafficProtectionPolicy): func() client.Object { return &networkingv1alpha.TrafficProtectionPolicy{} },
	networkingv1alpha.GroupVersion.WithKind(KindNetwork):                 func() client.Object { return &networkingv1alpha.Network{} },
	networkingv1alpha.GroupVersion.WithKind(KindNetworkContext):          func() client.Object { return &networkingv1alpha.NetworkContext{} },
	networkingv1alpha.GroupVersion.WithKind(KindSubnet):                  func() client.Object { return &networkingv1alpha.Subnet{} },
	networkingv1alpha1.GroupVersion.WithKind(KindConnector):              func() client.Object { return &networkingv1alpha1.Connector{} },
	envoygatewayv1alpha1.GroupVersion.WithKind(envoygatewayv1alpha1.KindHTTPRouteFilter): func() client.Object {
		return &envoygatewayv1alpha1.HTTPRouteFilter{}
	},
}

func upstreamWatchObject(gvk schema.GroupVersionKind) client.Object {
	if newTyped, ok := sharedTypedInformers[gvk]; ok {
		return newTyped()
	}
	return newUnstructuredForGVK(gvk)
}

func newUnstructuredForGVK(gvk schema.GroupVersionKind) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	return obj
}

func typedEnqueueDownstreamGVKRequest(gvk schema.GroupVersionKind) mchandler.TypedEventHandlerFunc[*unstructured.Unstructured, GVKRequest] {
	return func(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[*unstructured.Unstructured, GVKRequest] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj *unstructured.Unstructured) []GVKRequest {
			labels := obj.GetLabels()
			if labels == nil {
				return nil
			}

			if labels[downstreamclient.UpstreamOwnerGroupLabel] != gvk.Group || labels[downstreamclient.UpstreamOwnerKindLabel] != gvk.Kind {
				return nil
			}

			clusterLabel := labels[downstreamclient.UpstreamOwnerClusterNameLabel]
			if clusterLabel == "" {
				return nil
			}

			clusterName := multicluster.ClusterName(downstreamclient.UpstreamClusterNameFromLabel(clusterLabel))

			request := GVKRequest{
				GVK: gvk,
				Request: mcreconcile.Request{
					ClusterName: clusterName,
					Request: reconcile.Request{
						NamespacedName: types.NamespacedName{
							Name:      labels[downstreamclient.UpstreamOwnerNameLabel],
							Namespace: labels[downstreamclient.UpstreamOwnerNamespaceLabel],
						},
					},
				},
			}

			return []GVKRequest{request}
		})
	}
}

func typedEnqueueRequestForGVK(
	gvk schema.GroupVersionKind,
	selector labels.Selector,
) mchandler.TypedEventHandlerFunc[client.Object, GVKRequest] {
	return func(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[client.Object, GVKRequest] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []GVKRequest {
			if selector != nil && !selector.Matches(labels.Set(obj.GetLabels())) && !isTerminatingWithReplicatorFinalizer(obj) {
				return nil
			}

			return []GVKRequest{
				{
					GVK: gvk,
					Request: mcreconcile.Request{
						ClusterName: clusterName,
						Request: reconcile.Request{
							NamespacedName: types.NamespacedName{
								Namespace: obj.GetNamespace(),
								Name:      obj.GetName(),
							},
						},
					},
				},
			}
		})
	}
}

func isTerminatingWithReplicatorFinalizer(obj client.Object) bool {
	return !obj.GetDeletionTimestamp().IsZero() && controllerutil.ContainsFinalizer(obj, gatewayResourceReplicatorFinalizer)
}

func gvkKey(gvk schema.GroupVersionKind) string {
	return gvk.String()
}
