// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	envoygatewayv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayac "sigs.k8s.io/gateway-api/applyconfiguration/apis/v1"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mchandler "sigs.k8s.io/multicluster-runtime/pkg/handler"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"
	mcsource "sigs.k8s.io/multicluster-runtime/pkg/source"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	certificatesv1alpha1 "go.datum.net/network-services-operator/internal/certificates/v1alpha1"
	"go.datum.net/network-services-operator/internal/config"
	downstreamclient "go.datum.net/network-services-operator/internal/downstreamclient"
	"go.datum.net/network-services-operator/internal/galactic/identifier"
	gatewaystatus "go.datum.net/network-services-operator/internal/gatewayapi/status"
	"go.datum.net/network-services-operator/internal/util/addressrange"
	gatewayutil "go.datum.net/network-services-operator/internal/util/gateway"
	"go.datum.net/network-services-operator/internal/util/resourcename"
	"go.datum.net/network-services-operator/internal/validation"
	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"
)

const (
	gatewayControllerName      = "gateway"
	gatewayControllerFinalizer = "gateway.networking.datumapis.com/gateway-controller"
)

const (
	gatewayControllerGCFinalizer = "gateway.networking.datumapis.com/gateway-controller-gc"
	gatewayGCFinalizerOwner      = "gateway-gc"
)

const certificateIssuerTLSOption = "gateway.networking.datumapis.com/certificate-issuer"

// autoIssuerSentinel is the placeholder value the defaulting webhook stamps
// onto the operator-injected default-https listener via
// listenerTLSOptions. It means "use whichever real issuer the user's other
// TLS listener on this gateway specified" — see resolveAutoIssuer.
const autoIssuerSentinel = "auto"
const annotationReissuanceCount = "networking.datumapis.com/reissuance-count"

const gatewayClassRequeueInterval = 30 * time.Second

const KindGateway = "Gateway"
const KindHTTPRoute = "HTTPRoute"
const KindService = "Service"
const KindEndpointSlice = "EndpointSlice"

// VPCPodTenantIDLabel is the label galactic-cni (#854) sets on the
// EndpointSlice it publishes for a VPC pod, identifying the owning tenant.
// Its presence on an EndpointSlice an instance HTTPProxy backend references
// (api/v1alpha.InstanceBackendRef) tells this controller to route straight
// through to the pod's real address instead of synthesizing a ClusterIP
// Service — Envoy needs a real endpoint address for the tenant-VRF/SRv6
// socket-bind mechanism (#855) to work.
//
// Confirmed against galactic's own source of truth
// (internal/crdnames.LabelTenantID) — same name, and same value shape:
// galactic's crdnames.TenantIdentifier(vpc, vpcAttachment), an unencoded
// "<vpc>-<vpcAttachment>" join. The extension server's vrfDeviceName
// (internal/extensionserver/mutate/vpcpod.go) depends on that exact shape
// to recover vpc from this label's value.
const VPCPodTenantIDLabel = "galactic.datum.net/tenant-id"

// GatewayReconciler reconciles a Gateway object
type GatewayReconciler struct {
	mgr    mcmanager.Manager
	Config config.NetworkServicesOperator

	DownstreamCluster cluster.Cluster

	// CertificateServiceReader reads the certificate service's cluster, where
	// each issued key pair is stored. Required when
	// Config.Gateway.CertificateService.Enabled.
	CertificateServiceReader client.Reader

	// CertificateServiceRoots are the roots an issued chain must verify
	// against when Config.Gateway.CertificateService.VerifyChain is set. Nil
	// means the system roots.
	CertificateServiceRoots *x509.CertPool

	// WildcardEntitlements decides whether a project may hold wildcard
	// hostnames. Nil denies every project.
	WildcardEntitlements WildcardEntitlementChecker
	FederationStatus     *gatewaystatus.SilentMemberResolver

	certificateServiceFailures  sync.Map
	certificateServiceStates    sync.Map
	certificateServiceListeners sync.Map

	routeWriteRaces sync.Map

	routing *routingObserver
}

// +kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=services/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core,resources=services/finalizers,verbs=update
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices/finalizers,verbs=update

// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways/finalizers,verbs=update
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes/finalizers,verbs=update
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=backendtlspolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=backendtlspolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=backendtlspolicies/finalizers,verbs=update

// +kubebuilder:rbac:groups=gateway.envoyproxy.io,resources=backendtrafficpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.envoyproxy.io,resources=backendtrafficpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.envoyproxy.io,resources=clienttrafficpolicies,verbs=get;list;watch;create;update;patch;delete

// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;watch;create;update;patch;delete

// +kubebuilder:rbac:groups=externaldns.k8s.io,resources=dnsendpoints,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=externaldns.k8s.io,resources=dnsendpoints/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=externaldns.k8s.io,resources=dnsendpoints/finalizers,verbs=update

func (r *GatewayReconciler) Reconcile(ctx context.Context, req mcreconcile.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx, "cluster", req.ClusterName, "namespace", req.Namespace, jsonKeyName, req.Name)
	ctx = log.IntoContext(ctx, logger)

	logger.V(1).Info("gateway reconcile dequeued")

	cl, err := r.mgr.GetCluster(ctx, req.ClusterName)
	if err != nil {
		logger.Error(err, "failed to get cluster")
		return ctrl.Result{}, err
	}

	logger.V(1).Info("got cluster, fetching gateway")

	var gateway gatewayv1.Gateway
	if err := cl.GetClient().Get(ctx, req.NamespacedName, &gateway); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("gateway not found, skipping")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to get gateway")
		return ctrl.Result{}, err
	}

	downstreamStrategy := downstreamclient.NewMappedNamespaceResourceStrategy(string(req.ClusterName), cl.GetClient(), r.DownstreamCluster.GetClient())

	// Finalization must not depend on the GatewayClass still existing. Project
	// teardown can remove cluster-scoped dependencies before namespaced
	// resources; checking the class first would leave this finalizer behind
	// forever once the class was gone.
	if !gateway.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&gateway, gatewayControllerFinalizer) {
			if result := r.finalizeGateway(ctx, string(req.ClusterName), cl.GetClient(), &gateway, downstreamStrategy); result.ShouldReturn() {
				return result.Complete(ctx)
			}

			result, err := removeFinalizer(ctx, cl, &gateway, gatewayControllerFinalizer, fieldOwner(gatewayControllerName))
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to remove finalizer from gateway: %w", err)
			}
			return result, nil
		}

		return ctrl.Result{}, nil
	}

	// Look up the GatewayClass to determine if it's applicable to this controller
	var upstreamGatewayClass gatewayv1.GatewayClass
	if err := cl.GetClient().Get(ctx, types.NamespacedName{Name: string(gateway.Spec.GatewayClassName)}, &upstreamGatewayClass); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("gateway class not found, requeueing", "requeueAfter", gatewayClassRequeueInterval)
			return ctrl.Result{RequeueAfter: gatewayClassRequeueInterval}, nil
		}
		logger.Error(err, "failed to get gateway class")
		return ctrl.Result{}, err
	}

	if upstreamGatewayClass.Spec.ControllerName != r.Config.Gateway.ControllerName {
		logger.Info("gateway class controller name mismatch, requeueing", "expected", r.Config.Gateway.ControllerName, "actual", upstreamGatewayClass.Spec.ControllerName, "requeueAfter", gatewayClassRequeueInterval)
		return ctrl.Result{RequeueAfter: gatewayClassRequeueInterval}, nil
	}

	if intent, missing := r.upstreamGatewayIntent(&gateway); missing {
		logger.Info("preparing upstream gateway (adding finalizer/defaults)")
		if err := cl.GetClient().Apply(ctx, intent, client.FieldOwner(fieldOwner(gatewayControllerName)), client.ForceOwnership); err != nil {
			logger.Error(err, "failed preparing upstream gateway")
			return ctrl.Result{}, fmt.Errorf("failed preparing upstream gateway: %w", err)
		}

		return ctrl.Result{}, nil
	}

	logger.V(1).Info("reconciling gateway")
	defer logger.V(1).Info("reconcile complete")

	result, _ := r.ensureDownstreamGateway(ctx, string(req.ClusterName), cl.GetClient(), &gateway, downstreamStrategy)
	if result.ShouldReturn() {
		return result.Complete(ctx)
	}

	return result.Complete(ctx)
}

// upstreamGatewayIntent is all the gateway controller owns on an upstream
// gateway: its finalizer, and the canonical hostname on each default listener
// whose hostname is empty or already canonical. A hostname someone else set
// stays theirs. It reports whether the gateway lacks any of it. The webhook
// cannot set the hostname, because it derives from the UID, which a create
// does not yet have.
func (r *GatewayReconciler) upstreamGatewayIntent(gateway *gatewayv1.Gateway) (*gatewayac.GatewayApplyConfiguration, bool) {
	canonical := gatewayv1.Hostname(r.gatewayCanonicalHostname(gateway))
	missing := !controllerutil.ContainsFinalizer(gateway, gatewayControllerFinalizer)
	spec := gatewayac.GatewaySpec()
	for _, name := range []gatewayv1.SectionName{gatewayutil.DefaultHTTPListenerName, gatewayutil.DefaultHTTPSListenerName} {
		listener := gatewayutil.GetListenerByName(gateway.Spec.Listeners, name)
		switch {
		case listener == nil:
			continue
		case listener.Hostname == nil:
			missing = true
		case *listener.Hostname != canonical:
			continue
		}
		spec.WithListeners(gatewayac.Listener().WithName(name).WithHostname(canonical))
	}
	return gatewayac.Gateway(gateway.Name, gateway.Namespace).
		WithUID(gateway.UID).
		WithFinalizers(gatewayControllerFinalizer).
		WithSpec(spec), missing
}

func (r *GatewayReconciler) ensureDownstreamGateway(
	ctx context.Context,
	upstreamClusterName string,
	upstreamClient client.Client,
	upstreamGateway *gatewayv1.Gateway,
	downstreamStrategy downstreamclient.ResourceStrategy,
) (result Result, downstreamGateway *gatewayv1.Gateway) {

	// Get the upstream gateway class so that we can pull the controller name out
	// of it and use it in route status updates.
	var upstreamGatewayClass gatewayv1.GatewayClass
	if err := upstreamClient.Get(ctx, types.NamespacedName{Name: string(upstreamGateway.Spec.GatewayClassName)}, &upstreamGatewayClass); err != nil {
		result.Err = err
		return result, nil
	}
	upstreamGatewayClassControllerName := string(upstreamGatewayClass.Spec.ControllerName)

	targetDomainHostnames := r.targetDomainHostnames(upstreamGateway)

	downstreamClient := downstreamStrategy.GetClient()
	downstreamGatewayObjectMeta, err := downstreamStrategy.ObjectMetaFromUpstreamObject(ctx, upstreamGateway)
	if err != nil {
		result.Err = fmt.Errorf("failed to get downstream gateway object metadata: %w", err)
		return result, nil
	}

	downstreamGateway = &gatewayv1.Gateway{
		ObjectMeta: downstreamGatewayObjectMeta,
	}

	if err := downstreamClient.Get(ctx, client.ObjectKeyFromObject(downstreamGateway), downstreamGateway); client.IgnoreNotFound(err) != nil {
		result.Err = fmt.Errorf("failed to get downstream gateway: %w", err)
		return result, nil
	}

	verifiedHostnames, claimedHostnames, hostnameRefusals, err := r.ensureHostnamesClaimed(
		ctx,
		upstreamClusterName,
		upstreamClient,
		upstreamGateway,
		downstreamGateway,
	)
	if err != nil {
		result.Err = err
		return result, nil
	}

	// Evaluate certificate health once so the listener we propagate and the
	// status we report to the user can never disagree.
	//
	// Deliberately separate from fast-track re-issuance (see
	// reissueFailedCertificate): this path is read-only and gates on any
	// unusable cert, re-issuance mutates and fires only on cert-manager
	// hard-fail (LastFailureTime). See #260.
	listenerCertHealth := r.evaluateListenerCertHealth(
		ctx,
		upstreamClusterName,
		upstreamClient,
		downstreamClient,
		downstreamGateway.Namespace,
		upstreamGateway,
		claimedHostnames,
	)
	defer recordListenerCertMetrics(ctx, upstreamClusterName, upstreamGateway, listenerCertHealth)

	desiredDownstreamGateway := r.getDesiredDownstreamGateway(
		ctx,
		upstreamGateway,
		claimedHostnames,
		listenerCertHealth,
	)

	if err := writeDownstreamGateway(ctx, downstreamStrategy, upstreamGateway, downstreamGateway,
		desiredDownstreamGateway.Spec, awaitsHostnameClaim(hostnameRefusals)); err != nil {
		result.Err = err
		return result, nil
	}

	// The policy tunes how the edge serves clients, and routing does not wait
	// on it: a failed write is retried without holding up DNS, status or routes.
	result.Err = ensureDownstreamClientTrafficPolicy(ctx, downstreamClient,
		r.Config.Gateway.DownstreamClientTraffic, downstreamGateway)

	var certificateServiceRequeue time.Duration
	if r.Config.Gateway.CertificateService.Enabled {
		// The service is a dependency of issuance, not of routing: whatever it
		// does, DNS, status and routes below still reconcile, and a listener
		// that could not be served tells the customer why.
		serviceResult, issues := r.ensureListenerTLSCertificates(
			ctx,
			upstreamClusterName,
			upstreamClient,
			upstreamGateway,
			downstreamGateway,
			downstreamStrategy,
			claimedHostnames,
		)
		for name, issue := range issues {
			status, gated := listenerCertHealth[name]
			if !gated {
				continue
			}
			if issue.reason == certificateServiceReasonWildcardNotEntitled {
				status.healthy = false
				status.message = issue.message
				status.issuanceBlocked = true
				status.issuanceReason = issue.reason
				status.renewalBlocked = ""
			} else if status.healthy {
				status.renewalBlocked = issue.message
			} else {
				status.message = issue.message
				status.issuanceBlocked = true
			}
			listenerCertHealth[name] = status
		}
		certificateServiceRequeue = serviceResult.RequeueAfter
	} else {
		clearCertificateServiceFailing(upstreamClusterName, upstreamGateway)
	}

	// A listener the user asked for that never reaches the downstream gateway
	// makes the gateway dishonest about being programmed, whatever held it back.
	// Derived from the listener set actually built, so a new reason to withhold
	// one is covered without being enumerated here. Summarized after the
	// certificate service so an entitlement block is known.
	droppedListeners := summarizeDroppedListeners(
		upstreamGateway,
		desiredDownstreamGateway,
		listenerCertHealth,
	)

	certResult := r.ensureListenerCertificates(
		ctx,
		upstreamGateway,
		downstreamGateway,
		downstreamClient,
		downstreamStrategy,
		claimedHostnames,
	)
	if certResult.ShouldReturn() {
		return certResult.Merge(result), nil
	}

	dnsResult := r.ensureDownstreamGatewayDNSEndpoints(
		ctx,
		downstreamGateway,
		downstreamStrategy,
		targetDomainHostnames,
	)
	if dnsResult.Err != nil || dnsResult.StopProcessing {
		return dnsResult.Merge(result), nil
	}
	// Carry dnsResult without blocking downstream HTTPRoute creation or
	// gateway status updates.
	result = result.Merge(dnsResult)

	// The authority recheck is carried, not returned on: a kept record set must
	// not stop the gateway's status and routes from reconciling.
	hostnameStatuses, dnsProgramResult, dnsAuthorityRecheck := r.ensureDNSRecordSets(
		ctx,
		upstreamClient,
		upstreamGateway,
		claimedHostnames,
	)
	if dnsProgramResult.ShouldReturn() {
		return dnsProgramResult.Merge(result), nil
	}
	result = result.Merge(dnsProgramResult)

	// With no hostname left for Datum DNS, this removes the condition an earlier
	// state left.
	result = result.Merge(r.reconcileDNSStatus(upstreamClient, upstreamGateway, hostnameStatuses))

	if r.FederationStatus != nil {
		condition := apimeta.FindStatusCondition(downstreamGateway.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed))
		recheck, err := r.FederationStatus.ResolveCondition(ctx, condition)
		if err != nil {
			result.Err = errors.Join(result.Err, err)
		} else {
			result.RequeueAfter = earliestRequeue(result.RequeueAfter, recheck)
		}
	}

	gatewayStatusResult := r.reconcileGatewayStatus(
		upstreamClusterName,
		upstreamClient,
		upstreamGateway,
		downstreamGateway,
		droppedListeners,
	)
	if gatewayStatusResult.Err != nil || gatewayStatusResult.StopProcessing {
		return gatewayStatusResult.Merge(result), nil
	}
	// Carry the status updates without blocking HTTPRoute creation.
	result = result.Merge(gatewayStatusResult)

	httpRouteResult := r.ensureDownstreamGatewayHTTPRoutes(
		ctx,
		upstreamClient,
		upstreamGateway,
		upstreamGatewayClassControllerName,
		downstreamGateway,
		downstreamStrategy,
		verifiedHostnames,
		hostnameRefusals,
		listenerCertHealth,
	)

	// When a listener is only waiting on a certificate to be issued, check back
	// soon so it starts serving promptly once the certificate is ready.
	for _, status := range listenerCertHealth {
		if !status.healthy && status.pending {
			result.RequeueAfter = max(result.RequeueAfter, 1*time.Minute)
			break
		}
	}
	// Quota grants are not watched here. Retry a refused domain periodically
	// so increasing quota recovers the listener without another spec change.
	result.RequeueAfter = earliestRequeue(result.RequeueAfter, domainQuotaRequeue(hostnameRefusals))
	result.RequeueAfter = earliestRequeue(result.RequeueAfter, certificateServiceRequeue, dnsAuthorityRecheck)

	addresses := make([]gatewayv1.GatewayStatusAddress, 0, len(targetDomainHostnames))

	for _, hostname := range targetDomainHostnames {
		addresses = append(addresses, gatewayv1.GatewayStatusAddress{
			Type:  ptr.To(gatewayv1.HostnameAddressType),
			Value: hostname,
		})
	}

	if !equality.Semantic.DeepEqual(upstreamGateway.Status.Addresses, addresses) {
		upstreamGateway.Status.Addresses = addresses
		result.AddStatusPatch(upstreamClient, upstreamGateway, fieldOwner(gatewayControllerName))
	}

	return httpRouteResult.Merge(result), downstreamGateway
}

// earliestRequeue returns the shortest positive wait among current and the
// others, or zero when none is positive, so that every reason to check back is
// honoured by the soonest of them.
func earliestRequeue(current time.Duration, others ...time.Duration) time.Duration {
	for _, wait := range others {
		if wait > 0 && (current == 0 || wait < current) {
			current = wait
		}
	}
	return current
}

// targetDomainHostnames returns the default hostnames that are unique to the
// gateway and get DNS records. Those already in its status are kept; otherwise
// they are its canonical hostname and, per enabled IP family, its v4. and v6.
// forms. Custom hostnames in listeners are never added to the status addresses.
func (r *GatewayReconciler) targetDomainHostnames(upstreamGateway *gatewayv1.Gateway) []string {
	var hostnames []string
	if len(upstreamGateway.Status.Addresses) > 0 {
		for _, addr := range upstreamGateway.Status.Addresses {
			if ptr.Deref(addr.Type, "") == gatewayv1.HostnameAddressType {
				hostnames = append(hostnames, addr.Value)
			}
		}
		return hostnames
	}

	gatewayDNSAddress := r.gatewayCanonicalHostname(upstreamGateway)
	hostnames = append(hostnames, gatewayDNSAddress)
	if r.Config.Gateway.IPv4Enabled() {
		hostnames = append(hostnames, fmt.Sprintf("v4.%s", gatewayDNSAddress))
	}
	if r.Config.Gateway.IPv6Enabled() {
		hostnames = append(hostnames, fmt.Sprintf("v6.%s", gatewayDNSAddress))
	}
	return hostnames
}

// listenerCertExpiryMargin keeps a certificate that is mid-renewal from briefly
// looking expired and dropping the listener.
const listenerCertExpiryMargin = 1 * time.Minute

// listenerCertStatus describes whether a listener's TLS certificate is usable.
// A listener with no entry is never gated: its certificate is managed elsewhere
// (for example the shared platform certificate) and a customer's certificate
// failure must never disable it.
type listenerCertStatus struct {
	healthy bool
	// reason is the listener status reason shown when the certificate is unusable.
	reason gatewayv1.ListenerConditionReason
	// message is a plain-language explanation shown to the customer.
	message string
	// pending means the listener is only waiting on a certificate to be issued,
	// so the reconcile should check back to let it recover.
	pending bool
	// notAfter is the certificate's expiry time, populated only when the
	// certificate is healthy and its expiry is known. Used to set the expiry
	// gauge so operators can alert before a cert expires.
	notAfter       *metav1.Time
	withheldReason string
	// secretName is the downstream Secret that holds the certificate material.
	// Carried here so the expiry gauge can be labelled with the secret name
	// without recomputing it outside listenerCertHealth.
	secretName string
	// renewalBlocked, when set on a healthy listener, says the certificate it
	// serves cannot be replaced and why, so the customer hears about it before
	// the expiry turns it into an outage.
	renewalBlocked string
	// issuanceBlocked, when set on an unhealthy listener, says the certificate
	// step itself failed rather than issuance merely being underway.
	issuanceBlocked bool
	// issuanceReason overrides the reason on the issuance-blocked condition.
	issuanceReason string
}

const (
	listenerCertReasonDNSNotPointingToGateway = "DNSNotPointingToGateway"
	listenerCertReasonDNSDelegationMissing    = "DNSDelegationMissing"
)

const listenerConditionCertificateRenewalBlocked = "CertificateRenewalBlocked"
const listenerReasonRenewalFailing = "RenewalFailing"
const listenerConditionCertificateIssuanceBlocked = "CertificateIssuanceBlocked"
const listenerReasonIssuanceFailing = "IssuanceFailing"

// clearListenerCertMetrics removes every certificate-health gauge series for a
// gateway. Used both before re-recording each reconcile and on gateway deletion
// so a removed listener never leaves a series stuck at its last value. The gating
// counter is left alone because it is cumulative.
func clearListenerCertMetrics(project, namespace, name string) {
	labels := prometheus.Labels{metricLabelProject: project, metricLabelResourceNamespace: namespace, metricLabelResourceName: name}
	gatewayListenerCertWithheld.DeletePartialMatch(labels)
	gatewayListenerCertExpiryTime.DeletePartialMatch(labels)
	gatewayListenerCertManaged.DeletePartialMatch(labels)
}

// evaluateListenerCertHealth reports which listeners have a usable certificate.
// It only considers listeners that own a per-hostname certificate; the same
// selection the rest of the controller uses keeps what we propagate and what we
// report to the customer consistent. A listener with no certificate of its own
// is left out so it is never gated.
func (r *GatewayReconciler) evaluateListenerCertHealth(
	ctx context.Context,
	upstreamClusterName string,
	upstreamClient client.Client,
	downstreamClient client.Client,
	downstreamNamespace string,
	upstreamGateway *gatewayv1.Gateway,
	claimedHostnames []string,
) map[gatewayv1.SectionName]listenerCertStatus {
	health := make(map[gatewayv1.SectionName]listenerCertStatus)

	wildcardSuffix := "." + r.Config.Gateway.TargetDomain
	hasSharedSecret := r.Config.Gateway.HasDefaultListenerTLSSecret()
	now := time.Now()

	for _, l := range upstreamGateway.Spec.Listeners {
		// Only listeners that own a per-hostname certificate are gated.
		if l.TLS == nil || l.TLS.Options[certificateIssuerTLSOption] == "" || l.Hostname == nil {
			continue
		}
		hostname := string(*l.Hostname)
		if !slices.Contains(claimedHostnames, hostname) {
			continue
		}
		// The shared platform certificate is managed by us, not the customer,
		// so never gate listeners that use it.
		if hasSharedSecret && (strings.HasSuffix(hostname, wildcardSuffix) || hostname == r.Config.Gateway.TargetDomain) {
			continue
		}

		var status listenerCertStatus
		if _, service := r.listenerUsesCertificateService(l, claimedHostnames); service {
			status = r.listenerTLSCertificateHealth(ctx, upstreamClusterName, upstreamClient, downstreamClient, downstreamNamespace, upstreamGateway, l.Name, hostname, now)
		} else {
			status = r.listenerCertHealth(ctx, downstreamClient, downstreamNamespace, upstreamGateway.Name, l.Name, hostname, now)
			if !status.healthy && r.routing != nil &&
				r.routing.observe(ctx, hostname, r.gatewayCanonicalHostname(upstreamGateway)) == routingElsewhere {
				status.withheldReason = listenerCertReasonDNSNotPointingToGateway
			}
		}
		health[l.Name] = status
	}

	return health
}

func recordListenerCertMetrics(
	ctx context.Context,
	upstreamClusterName string,
	upstreamGateway *gatewayv1.Gateway,
	health map[gatewayv1.SectionName]listenerCertStatus,
) {
	logger := log.FromContext(ctx)

	// Drop this gateway's previous certificate metrics up front and re-record the
	// current state below, so series for listeners that recovered, changed
	// hostname, or were removed don't linger at a stale value.
	clearListenerCertMetrics(upstreamClusterName, upstreamGateway.Namespace, upstreamGateway.Name)

	for _, l := range upstreamGateway.Spec.Listeners {
		status, gated := health[l.Name]
		if !gated || l.Hostname == nil || status.issuanceReason == certificateServiceReasonWildcardNotEntitled {
			continue
		}
		hostname := string(*l.Hostname)

		// Mark this listener as managed regardless of its health, so the
		// SLI ratio (withheld / managed) can be computed fleet-wide.
		gatewayListenerCertManaged.WithLabelValues(
			upstreamClusterName, upstreamGateway.Namespace, upstreamGateway.Name, string(l.Name), hostname,
		).Set(1)

		if !status.healthy {
			logArgs := []any{
				"listener", l.Name, "hostname", hostname,
				"reason", status.reason, "message", status.message,
			}
			// Include the expiry timestamp when available so log queries can
			// identify exactly when the cert stopped being valid.
			if status.notAfter != nil {
				logArgs = append(logArgs, "cert_not_after", status.notAfter.UTC().Format(time.RFC3339))
			}
			logger.Info("listener certificate unhealthy", logArgs...)

			reason := string(status.reason)
			if status.withheldReason != "" {
				reason = status.withheldReason
			}
			gatewayListenerCertWithheld.WithLabelValues(
				upstreamClusterName, upstreamGateway.Namespace, upstreamGateway.Name,
				string(l.Name), hostname, reason,
			).Set(1)
			gatewayListenerCertGatingTotal.WithLabelValues(
				upstreamClusterName, upstreamGateway.Namespace, upstreamGateway.Name,
				string(l.Name), hostname, reason,
			).Inc()
		} else if status.notAfter != nil {
			// Record the expiry timestamp for healthy certs so operators can
			// alert before the next expiry rather than after.
			gatewayListenerCertExpiryTime.WithLabelValues(
				upstreamClusterName, upstreamGateway.Namespace, upstreamGateway.Name,
				string(l.Name), hostname, status.secretName,
			).Set(float64(status.notAfter.Unix()))
		}
	}
}

// listenerCertHealth reports whether a single listener's certificate can be
// used to serve HTTPS right now, covering every way it can be unusable: still
// being issued, not yet valid, expired, or missing.
func (r *GatewayReconciler) listenerCertHealth(
	ctx context.Context,
	downstreamClient client.Client,
	downstreamNamespace string,
	gatewayName string,
	listenerName gatewayv1.SectionName,
	hostname string,
	now time.Time,
) listenerCertStatus {
	logger := log.FromContext(ctx)

	certName := listenerCertificateName(gatewayName, listenerName)
	secretName := listenerCertificateSecretName(gatewayName, listenerName)

	// The certificate must have been issued.
	var cert cmv1.Certificate
	if err := downstreamClient.Get(ctx, client.ObjectKey{Namespace: downstreamNamespace, Name: certName}, &cert); err != nil {
		if apierrors.IsNotFound(err) {
			return listenerCertStatus{
				reason:     gatewayv1.ListenerReasonInvalidCertificateRef,
				message:    certIssuanceFailingMessage(hostname),
				pending:    true,
				secretName: secretName,
			}
		}
		// On a read error, hold the listener back but allow it to recover later.
		logger.Error(err, "failed to get listener Certificate", "certificate", certName)
		return listenerCertStatus{
			reason:     gatewayv1.ListenerReasonInvalidCertificateRef,
			message:    certIssuanceFailingMessage(hostname),
			pending:    true,
			secretName: secretName,
		}
	}

	if !certIsReady(&cert) {
		return listenerCertStatus{
			reason:     gatewayv1.ListenerReasonInvalidCertificateRef,
			message:    certIssuanceFailingMessage(hostname),
			pending:    true,
			secretName: secretName,
		}
	}

	// The certificate must be within its valid dates.
	if cert.Status.NotBefore != nil && cert.Status.NotBefore.After(now) {
		return listenerCertStatus{
			reason:     gatewayv1.ListenerReasonInvalidCertificateRef,
			message:    certNotYetValidMessage(hostname),
			secretName: secretName,
		}
	}
	if cert.Status.NotAfter != nil && !cert.Status.NotAfter.After(now.Add(listenerCertExpiryMargin)) {
		return listenerCertStatus{
			reason:     gatewayv1.ListenerReasonInvalidCertificateRef,
			message:    certExpiredMessage(hostname),
			notAfter:   cert.Status.NotAfter,
			secretName: secretName,
		}
	}

	if secretStatus := listenerSecretHealth(ctx, downstreamClient, downstreamNamespace, secretName, hostname, now); !secretStatus.healthy {
		return secretStatus
	}

	return listenerCertStatus{healthy: true, notAfter: cert.Status.NotAfter, secretName: secretName}
}

// listenerSecretHealth loads the stored certificate and key and confirms they
// match and are still valid, catching a broken or mismatched certificate that
// would otherwise be served and break HTTPS for the listener.
func listenerSecretHealth(
	ctx context.Context,
	downstreamClient client.Client,
	downstreamNamespace string,
	secretName string,
	hostname string,
	now time.Time,
) listenerCertStatus {
	logger := log.FromContext(ctx)

	var secret corev1.Secret
	if err := downstreamClient.Get(ctx, client.ObjectKey{Namespace: downstreamNamespace, Name: secretName}, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return listenerCertStatus{
				reason:     gatewayv1.ListenerReasonInvalidCertificateRef,
				message:    certMissingMessage(hostname),
				pending:    true,
				secretName: secretName,
			}
		}
		logger.Error(err, "failed to get listener Secret", "secret", secretName)
		return listenerCertStatus{
			reason:     gatewayv1.ListenerReasonInvalidCertificateRef,
			message:    certMissingMessage(hostname),
			pending:    true,
			secretName: secretName,
		}
	}

	keyPair, err := tls.X509KeyPair(secret.Data["tls.crt"], secret.Data["tls.key"])
	if err != nil {
		return listenerCertStatus{
			reason:     gatewayv1.ListenerReasonInvalidCertificateRef,
			message:    certMissingMessage(hostname),
			secretName: secretName,
		}
	}
	if leaf := keyPair.Leaf; leaf != nil && !leaf.NotAfter.After(now) {
		return listenerCertStatus{
			reason:     gatewayv1.ListenerReasonInvalidCertificateRef,
			message:    certExpiredMessage(hostname),
			secretName: secretName,
		}
	}

	status := listenerCertStatus{healthy: true, secretName: secretName}
	if leaf := keyPair.Leaf; leaf != nil {
		status.notAfter = &metav1.Time{Time: leaf.NotAfter}
	}
	return status
}

// certIsReady reports whether a cert-manager Certificate has Ready=True.
func certIsReady(cert *cmv1.Certificate) bool {
	for _, c := range cert.Status.Conditions {
		if c.Type == cmv1.CertificateConditionReady {
			return c.Status == cmmeta.ConditionTrue
		}
	}
	return false
}

// certIsServing reports whether a Certificate holds a certificate that is
// usable right now: issued, started, and not yet expired. A Certificate with no
// expiry recorded has never issued one.
func certIsServing(cert *cmv1.Certificate, now time.Time) bool {
	if !certIsReady(cert) {
		return false
	}
	if cert.Status.NotBefore != nil && cert.Status.NotBefore.After(now) {
		return false
	}
	return cert.Status.NotAfter != nil && cert.Status.NotAfter.After(now)
}

// These messages are shown to customers, so they stay plain and name the
// hostname affected.

func certExpiredMessage(hostname string) string {
	return fmt.Sprintf("The TLS certificate for %s has expired, so HTTPS for this hostname is paused until a valid certificate is issued. This usually means the domain no longer points to Datum — please check its DNS.", hostname)
}

func certNotYetValidMessage(hostname string) string {
	return fmt.Sprintf("The TLS certificate for %s isn't valid yet. HTTPS will start automatically once its start date is reached.", hostname)
}

func certIssuanceFailingMessage(hostname string) string {
	return fmt.Sprintf("We couldn't issue a TLS certificate for %s, so HTTPS for this hostname is unavailable. Please confirm the domain points to Datum.", hostname)
}

func certMissingMessage(hostname string) string {
	return fmt.Sprintf("The TLS certificate for %s is missing or unreadable, so HTTPS for this hostname is unavailable.", hostname)
}

func (r *GatewayReconciler) getDesiredDownstreamGateway(
	ctx context.Context,
	upstreamGateway *gatewayv1.Gateway,
	claimedHostnames []string,
	listenerCertHealth map[gatewayv1.SectionName]listenerCertStatus,
) *gatewayv1.Gateway {
	logger := log.FromContext(ctx)
	var downstreamGateway gatewayv1.Gateway

	var listeners []gatewayv1.Listener

	wildcardSuffix := "." + r.Config.Gateway.TargetDomain

	for listenerIndex, l := range upstreamGateway.Spec.Listeners {
		if l.Hostname != nil && !slices.Contains(claimedHostnames, string(*l.Hostname)) {
			logger.Info("skipping downstream gateway listener with unclaimed hostname", "upstream_listener_index", listenerIndex, "hostname", *l.Hostname)
			continue
		}

		// Leave out a listener whose certificate isn't usable. A bad certificate
		// then only affects its own hostname, and every other hostname on the
		// gateway keeps serving.
		if status, gated := listenerCertHealth[l.Name]; gated {
			if !status.healthy {
				logger.Info("skipping downstream gateway listener with unhealthy certificate",
					"upstream_listener_index", listenerIndex, "listener", l.Name,
					"reason", status.reason, "message", status.message)
				continue
			}
			// The listener was evaluated (it owns a per-hostname cert) and is
			// healthy: it is admitted to the downstream gateway. Log this so
			// operators can confirm recovery without correlating metric state.
			logger.Info("admitting downstream gateway listener with healthy certificate",
				"upstream_listener_index", listenerIndex, "listener", l.Name)
		}

		if l.Hostname == nil {
			logger.Info("skipping downstream gateway listener with unset hostname",
				"upstream_listener_index", listenerIndex, "listener", l.Name)
			continue
		}

		// Per-listener TLS decision: hostnames covered by the wildcard
		// (*.targetDomain) reference the pre-provisioned shared secret;
		// all others reference a per-listener secret populated by a
		// Certificate resource created in ensureListenerCertificates.
		hostname := string(*l.Hostname)
		hostnameUnderWildcard := strings.HasSuffix(hostname, wildcardSuffix) || hostname == r.Config.Gateway.TargetDomain
		useSharedTLS := hostnameUnderWildcard && r.Config.Gateway.HasDefaultListenerTLSSecret()

		listenerCopy := l.DeepCopy()
		if l.TLS != nil && l.TLS.Options[certificateIssuerTLSOption] != "" {
			delete(listenerCopy.TLS.Options, certificateIssuerTLSOption)

			tlsMode := gatewayv1.TLSModeTerminate
			if useSharedTLS {
				listenerCopy.TLS = &gatewayv1.ListenerTLSConfig{
					Mode: &tlsMode,
					CertificateRefs: []gatewayv1.SecretObjectReference{
						{
							Group: ptr.To(gatewayv1.Group("")),
							Kind:  ptr.To(gatewayv1.Kind("Secret")),
							Name:  gatewayv1.ObjectName(r.Config.Gateway.DefaultListenerTLSSecretName),
						},
					},
				}
			} else {
				// Secret name must match the Certificate created by
				// ensureListenerCertificates for this listener.
				listenerCopy.TLS = &gatewayv1.ListenerTLSConfig{
					Mode: &tlsMode,
					CertificateRefs: []gatewayv1.SecretObjectReference{
						{
							Group: ptr.To(gatewayv1.Group("")),
							Kind:  ptr.To(gatewayv1.Kind("Secret")),
							Name:  gatewayv1.ObjectName(listenerCertificateSecretName(upstreamGateway.Name, l.Name)),
						},
					},
				}
			}
		}

		listeners = append(listeners, *listenerCopy)
	}

	// TODO(jreese) get from "scheduler"
	downstreamGateway.Spec.GatewayClassName = gatewayv1.ObjectName(r.Config.Gateway.DownstreamGatewayClassName)

	downstreamGateway.Spec.Listeners = listeners

	return &downstreamGateway
}

// listenerDropReport names the spec listeners that never reached the downstream
// gateway, and records whether a certificate still on its way held back every
// one of them.
type listenerDropReport struct {
	names           []gatewayv1.SectionName
	allCertWithheld bool
}

func writeDownstreamGateway(
	ctx context.Context,
	downstreamStrategy downstreamclient.ResourceStrategy,
	upstreamGateway, downstreamGateway *gatewayv1.Gateway,
	desired gatewayv1.GatewaySpec,
	awaitingHostnameClaim bool,
) error {
	exists := !downstreamGateway.CreationTimestamp.IsZero()
	if len(desired.Listeners) == 0 {
		// The Gateway API requires at least one listener, so writing this would
		// be rejected and end the reconcile before any status reached the user.
		// Keep whatever is already serving; the reconcile carries on, so the
		// listener status can say which hostname is unavailable and why.
		log.FromContext(ctx).Info("no programmable listeners, leaving downstream gateway listeners unchanged",
			"upstream_listeners", len(upstreamGateway.Spec.Listeners))
		if !exists {
			return nil
		}
		desired = downstreamGateway.Spec
	}

	stored := downstreamGateway.DeepCopy()
	downstreamGateway.Spec = desired
	markAwaitingHostnameClaim(downstreamGateway, awaitingHostnameClaim)

	downstreamClient := downstreamStrategy.GetClient()
	if !exists {
		if err := downstreamStrategy.SetControllerReference(ctx, upstreamGateway, downstreamGateway); err != nil {
			return fmt.Errorf("failed to set controller reference on downstream gateway: %w", err)
		}
		if err := downstreamClient.Create(ctx, downstreamGateway); err != nil {
			return fmt.Errorf("failed creating downstream gateway: %w", err)
		}
		return nil
	}

	if equality.Semantic.DeepEqual(stored.Annotations, downstreamGateway.Annotations) &&
		equality.Semantic.DeepEqual(stored.Spec, downstreamGateway.Spec) {
		return nil
	}
	if err := downstreamClient.Update(ctx, downstreamGateway); err != nil {
		return fmt.Errorf("failed updating downstream gateway: %w", err)
	}
	return nil
}

// summarizeDroppedListeners compares the listeners the user asked for against
// the ones the downstream gateway will carry. Working from the built set rather
// than re-deriving each reason keeps a listener withheld by a future condition
// from going unreported.
func summarizeDroppedListeners(
	upstreamGateway *gatewayv1.Gateway,
	desiredDownstreamGateway *gatewayv1.Gateway,
	listenerCertHealth map[gatewayv1.SectionName]listenerCertStatus,
) listenerDropReport {
	programmed := make(map[gatewayv1.SectionName]struct{}, len(desiredDownstreamGateway.Spec.Listeners))
	for _, l := range desiredDownstreamGateway.Spec.Listeners {
		programmed[l.Name] = struct{}{}
	}

	report := listenerDropReport{allCertWithheld: true}
	for _, l := range upstreamGateway.Spec.Listeners {
		if _, ok := programmed[l.Name]; ok {
			continue
		}

		report.names = append(report.names, l.Name)

		if status, gated := listenerCertHealth[l.Name]; !gated || status.healthy ||
			status.issuanceReason == certificateServiceReasonWildcardNotEntitled {
			report.allCertWithheld = false
		}
	}

	if len(report.names) == 0 {
		report.allCertWithheld = false
	}

	return report
}

// listenerCertificateSecretName returns the deterministic Secret name that a
// Certificate resource will populate for a given gateway listener.
func listenerCertificateSecretName(gatewayName string, listenerName gatewayv1.SectionName) string {
	return resourcename.GetValidDNS1123Name(fmt.Sprintf("%s-%s", gatewayName, listenerName))
}

// listenerCertificateName returns the deterministic Certificate resource name
// for a given gateway listener.
func listenerCertificateName(gatewayName string, listenerName gatewayv1.SectionName) string {
	return resourcename.GetValidDNS1123Name(fmt.Sprintf("%s-%s", gatewayName, listenerName))
}

// resolveAutoIssuer returns the first non-`auto` certificate-issuer value
// found on any TLS listener of the gateway, mapped through ClusterIssuerMap.
// Returns "" when no listener carries a real issuer.
//
// This restores the gateway-shim era semantic where the operator set a single
// cert-manager.io/cluster-issuer annotation on the downstream Gateway from
// the first TLS listener with an issuer (see the `if !HasAnnotation` guard
// in pre-`feat: gateway controller certificates` code) and gateway-shim
// minted Certificates for every TLS listener — including the auto-injected
// default-https — using that one annotation.
func (r *GatewayReconciler) resolveAutoIssuer(gateway *gatewayv1.Gateway) string {
	for _, l := range gateway.Spec.Listeners {
		if l.TLS == nil {
			continue
		}
		issuer := string(l.TLS.Options[certificateIssuerTLSOption])
		if issuer == "" || issuer == autoIssuerSentinel {
			continue
		}
		if mapped := r.Config.Gateway.ClusterIssuerMap[issuer]; mapped != "" {
			return mapped
		}
		return issuer
	}
	return ""
}

// ensureListenerCertificates creates, updates, or deletes cert-manager
// Certificate resources for each listener that requires an individual TLS
// certificate. Listeners whose hostnames fall under the wildcard target domain
// use the shared TLS secret and do not get a Certificate.
func (r *GatewayReconciler) ensureListenerCertificates(
	ctx context.Context,
	upstreamGateway *gatewayv1.Gateway,
	downstreamGateway *gatewayv1.Gateway,
	downstreamClient client.Client,
	downstreamStrategy downstreamclient.ResourceStrategy,
	claimedHostnames []string,
) (result Result) {
	logger := log.FromContext(ctx)
	wildcardSuffix := "." + r.Config.Gateway.TargetDomain

	desiredCerts := make(map[string]bool)
	gatewayNeedsUpdate := false

	// Wildcard-covered listeners are covered by the shared TLS secret only when
	// one is configured (DefaultListenerTLSSecretName). Otherwise they need a
	// per-listener Certificate just like any other listener — the downstream
	// listener already references a per-listener secret name via
	// ensureDownstreamGateway, and nothing else creates that secret.
	hasSharedSecret := r.Config.Gateway.HasDefaultListenerTLSSecret()

	// The defaulting webhook stamps the operator-injected default-https
	// listener with `certificate-issuer: auto` (the listenerTLSOptions
	// default). Pre-`feat: gateway controller certificates`, the operator set
	// a single cert-manager.io/cluster-issuer annotation on the downstream
	// Gateway from the first listener with a real issuer, and gateway-shim
	// minted Certificates for every TLS listener from that one annotation —
	// so `auto` was implicitly resolved to whatever the user's other listener
	// specified. With per-listener Certificate creation, that implicit
	// resolution disappeared. Restore it: when a listener's issuer is `auto`,
	// fall back to the first real issuer found on any TLS listener of this
	// gateway, mapped through ClusterIssuerMap.
	autoResolved := r.resolveAutoIssuer(upstreamGateway)

	for _, l := range upstreamGateway.Spec.Listeners {
		if l.TLS == nil || l.TLS.Options[certificateIssuerTLSOption] == "" || l.Hostname == nil {
			continue
		}
		hostname := string(*l.Hostname)
		if !slices.Contains(claimedHostnames, hostname) {
			continue
		}
		if hasSharedSecret && (strings.HasSuffix(hostname, wildcardSuffix) || hostname == r.Config.Gateway.TargetDomain) {
			continue
		}
		if _, service := r.listenerUsesCertificateService(l, claimedHostnames); service {
			continue
		}

		// Apply ClusterIssuerMap translation first — this is the admin-level
		// override (e.g. mapping the `auto` sentinel to a real ClusterIssuer
		// name). Only fall back to the gateway-shim era inter-listener
		// resolution when the sentinel survives mapping unchanged, i.e. when
		// the admin hasn't provided a translation.
		clusterIssuerName := string(l.TLS.Options[certificateIssuerTLSOption])
		if mapped := r.Config.Gateway.ClusterIssuerMap[clusterIssuerName]; mapped != "" {
			clusterIssuerName = mapped
		}
		if clusterIssuerName == autoIssuerSentinel {
			if autoResolved == "" {
				// No real issuer on this gateway to inherit from — match the
				// pre-migration behavior of leaving the listener un-programmed
				// rather than creating a Certificate with an unresolvable
				// IssuerRef.
				continue
			}
			clusterIssuerName = autoResolved
		}

		certName := listenerCertificateName(upstreamGateway.Name, l.Name)
		secretName := listenerCertificateSecretName(upstreamGateway.Name, l.Name)
		desiredCerts[certName] = true

		cert := &cmv1.Certificate{
			ObjectMeta: metav1.ObjectMeta{
				Name:      certName,
				Namespace: downstreamGateway.Namespace,
			},
		}

		if err := downstreamClient.Get(ctx, client.ObjectKeyFromObject(cert), cert); client.IgnoreNotFound(err) != nil {
			result.Err = fmt.Errorf("failed to get Certificate %s: %w", certName, err)
			return result
		}

		isNew := cert.CreationTimestamp.IsZero()
		if isNew {
			if err := downstreamStrategy.SetControllerReference(ctx, upstreamGateway, cert); err != nil {
				result.Err = fmt.Errorf("failed to set strategy reference on Certificate %s: %w", certName, err)
				return result
			}
		}

		// Ensure the downstream Gateway is the controller owner. The
		// downstream certificate solver controller walks the ownership
		// chain (Challenge → Order → Certificate → Gateway) to locate
		// the Gateway when creating solver HTTPRoutes for HTTP-01
		// challenges.
		ownerRefChanged := !metav1.IsControlledBy(cert, downstreamGateway)
		if ownerRefChanged {
			if err := controllerutil.SetControllerReference(downstreamGateway, cert, downstreamClient.Scheme()); err != nil {
				result.Err = fmt.Errorf("failed to set controller reference on Certificate %s: %w", certName, err)
				return result
			}
		}

		desiredSpec := cmv1.CertificateSpec{
			SecretName: secretName,
			SecretTemplate: &cmv1.CertificateSecretTemplate{
				Labels: map[string]string{
					downstreamclient.UpstreamOwnerClusterNameLabel: cert.Labels[downstreamclient.UpstreamOwnerClusterNameLabel],
				},
			},
			DNSNames: []string{hostname},
			IssuerRef: cmmeta.ObjectReference{
				Name: clusterIssuerName,
				Kind: KindClusterIssuer,
			},
		}

		var opResult string
		var err error
		if isNew {
			reissuanceCount := getReissuanceCount(downstreamGateway, certName)
			if reissuanceCount > 0 {
				if cert.Annotations == nil {
					cert.Annotations = make(map[string]string)
				}
				cert.Annotations[annotationReissuanceCount] = fmt.Sprintf("%d", reissuanceCount)
			}
			cert.Spec = desiredSpec
			err = downstreamClient.Create(ctx, cert)
			opResult = "created"
		} else if !equality.Semantic.DeepEqual(cert.Spec, desiredSpec) || ownerRefChanged {
			cert.Spec = desiredSpec
			err = downstreamClient.Update(ctx, cert)
			opResult = "updated"
		}
		if err != nil {
			result.Err = fmt.Errorf("failed to ensure Certificate %s: %w", certName, err)
			return result
		}
		if opResult != "" {
			logger.Info("Certificate reconciled", "certificate", certName, "operation", opResult)
		}

		// Check if an existing Certificate is stuck in a failed state and
		// should be deleted so we can recreate it fresh on the next reconcile.
		//
		// Deliberately separate from health-gating (see
		// evaluateListenerCertHealth): this triggers only on cert-manager
		// hard-fail (LastFailureTime), not on every unhealthy cert, since
		// expired/missing certs recover via renewal or the isNew path. See #260.
		if !isNew {
			requeueAfter, gwChanged := r.reissueFailedCertificate(ctx, cert, certName, downstreamGateway, downstreamClient)
			if gwChanged {
				gatewayNeedsUpdate = true
			}
			if requeueAfter > 0 && (result.RequeueAfter == 0 || requeueAfter < result.RequeueAfter) {
				result.RequeueAfter = requeueAfter
			}
		}
	}

	// Persist reissuance tracking annotations on the downstream Gateway if
	// any Certificates were deleted for re-issuance.
	if gatewayNeedsUpdate {
		if err := downstreamClient.Update(ctx, downstreamGateway); err != nil {
			result.Err = fmt.Errorf("failed to update downstream gateway reissuance annotations: %w", err)
			return result
		}
	}

	// Clean up Certificate resources for listeners that no longer need them.
	// Two ownership patterns are checked:
	//  1. Certificates created by NSO via the downstream strategy (upstream-owner labels)
	//  2. Legacy Certificates created by cert-manager's gateway-shim (controller ownerRef
	//     to the downstream gateway, no upstream-owner labels)
	var certList cmv1.CertificateList
	if err := downstreamClient.List(ctx, &certList,
		client.InNamespace(downstreamGateway.Namespace),
	); err != nil {
		result.Err = fmt.Errorf("failed to list Certificates: %w", err)
		return result
	}

	for i := range certList.Items {
		cert := &certList.Items[i]
		if desiredCerts[cert.Name] {
			continue
		}

		ownedByStrategy := cert.Labels[downstreamclient.UpstreamOwnerKindLabel] == KindGateway &&
			cert.Labels[downstreamclient.UpstreamOwnerNameLabel] == upstreamGateway.Name &&
			cert.Labels[downstreamclient.UpstreamOwnerNamespaceLabel] == upstreamGateway.Namespace
		ownedByGatewayShim := metav1.IsControlledBy(cert, downstreamGateway)

		if !ownedByStrategy && !ownedByGatewayShim {
			continue
		}

		logger.Info("deleting stale Certificate", "certificate", cert.Name)
		if err := downstreamClient.Delete(ctx, cert); client.IgnoreNotFound(err) != nil {
			result.Err = fmt.Errorf("failed to delete stale Certificate %s: %w", cert.Name, err)
			return result
		}
	}

	return result
}

// reissueFailedCertificate checks whether a Certificate is stuck in a failed
// state and should be deleted so the gateway controller recreates it fresh on
// the next reconcile (bypassing cert-manager's exponential backoff).
//
// The reissuance count is tracked as an annotation on the downstream Gateway
// (keyed by certificate name) so it survives Certificate deletion.
//
// Returns:
//   - requeueAfter: non-zero if the caller should requeue after this duration
//   - gatewayChanged: true if the downstream gateway annotations were modified
//     and the caller must persist the change
func (r *GatewayReconciler) reissueFailedCertificate(
	ctx context.Context,
	cert *cmv1.Certificate,
	certName string,
	downstreamGateway *gatewayv1.Gateway,
	downstreamClient client.Client,
) (requeueAfter time.Duration, gatewayChanged bool) {
	logger := log.FromContext(ctx)
	reissuanceCfg := &r.Config.Gateway.CertificateReissuance

	if cert.Status.LastFailureTime == nil {
		if clearReissuanceCount(downstreamGateway, certName) {
			logger.V(1).Info("cleared reissuance count for healthy Certificate", "certificate", certName)
			gatewayChanged = true
		}
		return 0, gatewayChanged
	}

	if certIsServing(cert, time.Now()) {
		if clearReissuanceCount(downstreamGateway, certName) {
			gatewayChanged = true
		}
		logger.V(1).Info("Certificate failed but is still serving, deferring to renewal",
			"certificate", certName,
			"lastFailureTime", cert.Status.LastFailureTime.Time,
			"notAfter", cert.Status.NotAfter.Time,
		)
		return 0, gatewayChanged
	}

	retryCount := getReissuanceCount(downstreamGateway, certName)
	maxRetries := reissuanceCfg.GetMaxRetries()
	if retryCount >= maxRetries {
		logger.V(1).Info("Certificate has exhausted fast-track re-issuance attempts, deferring to cert-manager backoff",
			"certificate", certName,
			"reissuanceCount", retryCount,
			"maxRetries", maxRetries,
		)
		return 0, false
	}

	retryInterval := reissuanceCfg.GetRetryInterval()
	sinceFailure := time.Since(cert.Status.LastFailureTime.Time)
	if sinceFailure < retryInterval {
		remaining := retryInterval - sinceFailure
		logger.V(1).Info("Certificate failed but retry interval has not elapsed",
			"certificate", certName,
			"sinceFailure", sinceFailure,
			"retryInterval", retryInterval,
			"requeueAfter", remaining,
		)
		return remaining, false
	}

	setReissuanceCount(downstreamGateway, certName, retryCount+1)

	logger.Info("deleting failed Certificate for re-issuance",
		"certificate", certName,
		"lastFailureTime", cert.Status.LastFailureTime.Time,
		"reissuanceCount", retryCount+1,
		"maxRetries", maxRetries,
	)

	if err := downstreamClient.Delete(ctx, cert); err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Error(err, "failed to delete Certificate for re-issuance", "certificate", certName)
		}
		return 0, true
	}

	return 0, true
}

// reissuanceAnnotationKey returns the gateway annotation key used to track
// reissuance count for a given certificate name.
func reissuanceAnnotationKey(certName string) string {
	return annotationReissuanceCount + "/" + certName
}

func getReissuanceCount(gw *gatewayv1.Gateway, certName string) int {
	if gw.Annotations == nil {
		return 0
	}
	count, err := strconv.Atoi(gw.Annotations[reissuanceAnnotationKey(certName)])
	if err != nil {
		return 0
	}
	return count
}

func setReissuanceCount(gw *gatewayv1.Gateway, certName string, count int) {
	if gw.Annotations == nil {
		gw.Annotations = make(map[string]string)
	}
	gw.Annotations[reissuanceAnnotationKey(certName)] = fmt.Sprintf("%d", count)
}

// clearReissuanceCount removes the reissuance tracking annotation for a
// certificate that has recovered. Returns true if the annotation was present.
func clearReissuanceCount(gw *gatewayv1.Gateway, certName string) bool {
	key := reissuanceAnnotationKey(certName)
	if _, ok := gw.Annotations[key]; ok {
		delete(gw.Annotations, key)
		return true
	}
	return false
}

func (r *GatewayReconciler) reconcileGatewayStatus(
	upstreamClusterName string,
	upstreamClient client.Client,
	upstreamGateway *gatewayv1.Gateway,
	downstreamGateway *gatewayv1.Gateway,
	droppedListeners listenerDropReport,
) (result Result) {
	programmedReady := false

	if c := apimeta.FindStatusCondition(downstreamGateway.Status.Conditions, string(gatewayv1.GatewayConditionAccepted)); c != nil {
		message := "The Gateway has not been scheduled by Datum Gateway"
		if c.Status == metav1.ConditionTrue {
			message = "The Gateway has been scheduled by Datum Gateway"
		}

		apimeta.SetStatusCondition(&upstreamGateway.Status.Conditions, metav1.Condition{
			Message:            message,
			Type:               string(gatewayv1.GatewayConditionAccepted),
			Reason:             c.Reason,
			Status:             c.Status,
			ObservedGeneration: upstreamGateway.Generation,
		})

		result.AddStatusPatch(upstreamClient, upstreamGateway, fieldOwner(gatewayControllerName))
	}

	if c := apimeta.FindStatusCondition(downstreamGateway.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed)); c != nil {
		message := "The Gateway has not been programmed"
		status := c.Status
		reason := c.Reason
		if c.Status == metav1.ConditionTrue {
			message = "The Gateway has been programmed"
			programmedReady = true
		}

		if len(droppedListeners.names) > 0 {
			message = "One or more listeners could not be programmed. See the listener status for the reason."
			reason = string(gatewayv1.GatewayReasonListenersNotValid)

			// A listener waiting on a usable certificate is still missing from the
			// edge, so the gateway is not programmed. It is reported apart from a
			// listener dropped for any other reason because it clears on its own.
			if droppedListeners.allCertWithheld {
				message = "One or more listeners are waiting on a usable certificate. See the listener status for the reason."
				reason = string(gatewayv1.GatewayReasonPending)
			}

			status = metav1.ConditionFalse
			programmedReady = false
		}

		apimeta.SetStatusCondition(&upstreamGateway.Status.Conditions, metav1.Condition{
			Message:            message,
			Type:               string(gatewayv1.GatewayConditionProgrammed),
			Reason:             reason,
			Status:             status,
			ObservedGeneration: upstreamGateway.Generation,
		})

		result.AddStatusPatch(upstreamClient, upstreamGateway, fieldOwner(gatewayControllerName))
	}

	// Track per-gateway programmed state. Set 1 when programmed, 0 when not.
	programmedValue := 0.0
	if programmedReady {
		programmedValue = 1.0
	}
	gatewayProgrammed.WithLabelValues(upstreamClusterName, upstreamGateway.Namespace, upstreamGateway.Name).Set(programmedValue)

	return result
}

func (r *GatewayReconciler) ensureHostnamesClaimed(
	ctx context.Context,
	upstreamClusterName string,
	upstreamClient client.Client,
	upstreamGateway *gatewayv1.Gateway,
	downstreamGateway *gatewayv1.Gateway,
) (verifiedHostnames, claimedHostnames []string, refusals map[string]hostnameRefusal, err error) {

	verifiedHostnames, refusals, err = r.ensureHostnameVerification(ctx, upstreamClient, upstreamGateway, downstreamGateway)
	if err != nil {
		return nil, nil, nil, err
	}

	downstreamClient := r.DownstreamCluster.GetClient()

	upstreamGatewayReferenceName := fmt.Sprintf("%s/%s/%s", upstreamClusterName, upstreamGateway.Namespace, upstreamGateway.Name)
	project := hostnameClaimProject(upstreamClusterName)

	// Track each hostname in a ConfigMap in the downstream control plane.
	// This will need to be adjusted as the number of hostnames grows to be large,
	// but is considered sufficient for now.

	for _, hostname := range verifiedHostnames {
		// No accounting for platform-managed gateway hostnames.
		if r.isDatumManagedGatewayHostname(upstreamGateway, hostname) {
			claimedHostnames = append(claimedHostnames, hostname)
			continue
		}

		objectKey := client.ObjectKey{
			Namespace: r.Config.Gateway.DownstreamHostnameAccountingNamespace,
			Name:      hostnameClaimName(hostname),
		}

		var hostnameConfigMap corev1.ConfigMap
		if err := downstreamClient.Get(ctx, objectKey, &hostnameConfigMap); client.IgnoreNotFound(err) != nil {
			return nil, nil, nil, err
		}

		claimExists := !hostnameConfigMap.CreationTimestamp.IsZero()
		if claimExists && hostnameConfigMap.Data[jsonKeyOwner] != upstreamGatewayReferenceName {
			refusals[hostname] = hostnameInUseRefusal(hostname)
			continue
		}

		if r.Config.Gateway.CertificateService.Enabled {
			var existing *corev1.ConfigMap
			if claimExists {
				existing = &hostnameConfigMap
			}
			conflict, err := subtreeClaimConflicts(ctx, downstreamClient, objectKey.Namespace, project, hostname, existing)
			if err != nil {
				return nil, nil, nil, err
			}
			if conflict.found() {
				refusals[hostname] = hostnameRefusal{reason: networkingv1alpha.HostnameInUseReason, message: subtreeConflictMessage(hostname, conflict)}
				continue
			}
		}

		if !claimExists {
			hostnameConfigMap = corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: objectKey.Namespace,
					Name:      objectKey.Name,
					Labels: map[string]string{
						downstreamclient.UpstreamOwnerClusterNameLabel: project,
						downstreamclient.UpstreamOwnerNamespaceLabel:   upstreamGateway.Namespace,
						downstreamclient.UpstreamOwnerNameLabel:        upstreamGateway.Name,
					},
				},
				Data: map[string]string{
					jsonKeyOwner: upstreamGatewayReferenceName,
				},
			}
			if objectKey.Name != hostname {
				hostnameConfigMap.Data[jsonKeyHostname] = hostname
			}

			if err := downstreamClient.Create(ctx, &hostnameConfigMap); err != nil {
				if apierrors.IsConflict(err) {
					refusals[hostname] = hostnameInUseRefusal(hostname)
					continue
				}
				return nil, nil, nil, err
			}
		}

		claimedHostnames = append(claimedHostnames, hostname)
	}

	// Delete any claimed hostnames that are no longer in use
	// Delete all configmaps that are claiming hostnames
	downstreamClusterClient := r.DownstreamCluster.GetClient()
	listOpts := []client.ListOption{
		client.InNamespace(r.Config.Gateway.DownstreamHostnameAccountingNamespace),
		client.MatchingLabels{
			downstreamclient.UpstreamOwnerClusterNameLabel: downstreamclient.UpstreamClusterNameLabelValue(upstreamClusterName),
			downstreamclient.UpstreamOwnerNamespaceLabel:   upstreamGateway.Namespace,
			downstreamclient.UpstreamOwnerNameLabel:        upstreamGateway.Name,
		},
	}

	var hostnameConfigMapList corev1.ConfigMapList
	if err := downstreamClusterClient.List(ctx, &hostnameConfigMapList, listOpts...); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to list hostname claim configmaps: %w", err)
	}

	if len(hostnameConfigMapList.Items) > 0 {
		for _, configMap := range hostnameConfigMapList.Items {
			if slices.Contains(claimedHostnames, claimedHostname(&configMap)) {
				// Still in use
				continue
			}
			if err := downstreamClusterClient.Delete(ctx, &configMap); client.IgnoreNotFound(err) != nil {
				return nil, nil, nil, fmt.Errorf("failed to delete hostname claim configmap: %w", err)
			}
		}
	}

	slices.Sort(claimedHostnames)

	return verifiedHostnames, claimedHostnames, refusals, nil
}

func hostnameInUseRefusal(hostname string) hostnameRefusal {
	return hostnameRefusal{
		reason:  networkingv1alpha.HostnameInUseReason,
		message: fmt.Sprintf("The hostname %q is already attached to a resource.", hostname),
	}
}

func (r *GatewayReconciler) isDatumManagedGatewayHostname(upstreamGateway *gatewayv1.Gateway, hostname string) bool {
	gatewayUID := string(upstreamGateway.UID)
	legacyUIDWithoutDashes := strings.ReplaceAll(gatewayUID, "-", "")

	targetDomains := r.Config.Gateway.ManagedTargetDomains()

	managedBaseHostnames := make([]string, 0, 1+3*len(targetDomains))
	managedBaseHostnames = append(managedBaseHostnames, r.gatewayCanonicalHostname(upstreamGateway))

	for _, targetDomain := range targetDomains {
		managedBaseHostnames = append(
			managedBaseHostnames,
			r.Config.Gateway.GatewayDNSAddressForDomain(upstreamGateway, targetDomain),
			fmt.Sprintf("%s.%s", legacyUIDWithoutDashes, targetDomain),
			fmt.Sprintf("%s.%s", gatewayUID, targetDomain),
		)
	}

	for _, managedHostname := range managedBaseHostnames {
		if hostname == managedHostname ||
			hostname == fmt.Sprintf("v4.%s", managedHostname) ||
			hostname == fmt.Sprintf("v6.%s", managedHostname) {
			return true
		}
	}

	return false
}

// isHostnameVerified returns hostnames found on listeners that are verified. A
// hostname is considered verified if any verified Domain is found in the same
// namespace with a `spec.domainName` value that matches the hostname exactly,
// or the hostname is a sub domain. If no matching Domain is found, one will be
// created.
func (r *GatewayReconciler) ensureHostnameVerification(
	ctx context.Context,
	upstreamClient client.Client,
	upstreamGateway *gatewayv1.Gateway,
	downstreamGateway *gatewayv1.Gateway,
) ([]string, map[string]hostnameRefusal, error) {
	logger := log.FromContext(ctx)

	refusals := map[string]hostnameRefusal{}
	gatewayDefaultHostname := r.gatewayCanonicalHostname(upstreamGateway)

	// Get a unique set of hostnames currently declared on the upstream gateway.
	// This must be computed before the downstream grace-period handling below,
	// since that logic only applies to hostnames the user still wants.
	hostnames := sets.New[string]()
	for _, l := range upstreamGateway.Spec.Listeners {
		if l.Hostname != nil {
			hostnames.Insert(string(*l.Hostname))
		}
	}

	// Allow hostnames which have been successfully configured on the downstream
	// gateway stay on the gateway, regardless of whether or not there is a
	// matching Domain that's verified. This is done in case the user deletes the
	// Domain record after verification has completed. In the future, it would be
	// better to place a lien on the Domain via a ValidatingAdmissionPolicyBinding
	// or higher level abstraction. A finalizer is undesirable as many resources
	// could leverage the Domain, and we'd want to prohibit deletion, not just
	// keep a deleted item from going away.
	//
	// For more thoughts on liens, the following issue provides good context:
	// https://github.com/kubernetes/kubernetes/issues/10179#issuecomment-2889238042
	//
	// This grace period only applies to hostnames the upstream gateway still
	// declares. Without the hostnames.Has check, a hostname the user removed
	// entirely would be read back from the downstream gateway's pre-reconcile
	// listeners and stay claimed indefinitely, since getDesiredDownstreamGateway
	// only drops listeners absent from the upstream spec -- it never revisits a
	// hostname that's gone from both, so nothing forces the extra reconcile this
	// grace period relies on to expire. See network-services-operator#283.
	verifiedHostnames := sets.New[string]()
	addressHostnames := sets.New[string]()
	addressHostnames.Insert(gatewayDefaultHostname)
	if dt := downstreamGateway.DeletionTimestamp; dt.IsZero() {
		for _, listener := range downstreamGateway.Spec.Listeners {
			if listener.Hostname != nil &&
				!strings.HasSuffix(string(*listener.Hostname), r.Config.Gateway.TargetDomain) &&
				hostnames.Has(string(*listener.Hostname)) {
				verifiedHostnames.Insert(string(*listener.Hostname))
			}
		}
	}

	// Consider any addresses programmed to be verified - this is necessary for
	// transitioning default proxy hostnames.

	for _, address := range upstreamGateway.Status.Addresses {
		if ptr.Deref(address.Type, "") == gatewayv1.HostnameAddressType {
			addressHostnames.Insert(address.Value)
		}
	}

	verifiedHostnames.Insert(addressHostnames.UnsortedList()...)

	logger.V(1).Info("collected verified hostnames from listener conditions", "hostnames", verifiedHostnames.UnsortedList())

	if r.Config.Gateway.DisableHostnameVerification {
		verifiedHostnamesSlice := hostnames.UnsortedList()
		slices.Sort(verifiedHostnamesSlice)
		return verifiedHostnamesSlice, refusals, nil
	}

	// List all Domains in the same namespace as the upstream gateway. A field
	// selector will not work here, as set based operations are not supported, and
	// there's not way to check for a suffix match.

	var domainList networkingv1alpha.DomainList
	if err := upstreamClient.List(ctx, &domainList, client.InNamespace(upstreamGateway.Namespace)); err != nil {
		return nil, nil, fmt.Errorf("failed listing domains: %w", err)
	}

	logger.V(1).Info("processing domains in same namespace", "domain_count", len(domainList.Items))

	domainsToCreate := sets.New[string]()
	for _, hostname := range hostnames.UnsortedList() {
		// Gateway DNS address hostname is exempt from verification
		if addressHostnames.Has(hostname) {
			continue
		}

		if strings.HasPrefix(hostname, "*.") {
			verifiedHostnames.Delete(hostname)
			if !r.Config.Gateway.CertificateService.Enabled {
				refusals[hostname] = hostnameRefusal{
					reason:  networkingv1alpha.HostnameVerifiedReasonWildcardNotSupported,
					message: fmt.Sprintf("The wildcard %q cannot be served: wildcard hostnames are not available on this platform.", hostname),
				}
				continue
			}
			ownership := checkWildcardOwnership(hostname, domainList.Items)
			if ownership.proven {
				verifiedHostnames.Insert(hostname)
				continue
			}
			refusals[hostname] = ownership.refusal
			if ownership.createDomain != "" {
				domainsToCreate.Insert(ownership.createDomain)
			}
			continue
		}
		foundMatchingDomain := false
		for _, domain := range domainList.Items {
			if hostname == domain.Spec.DomainName || strings.HasSuffix(hostname, "."+domain.Spec.DomainName) {
				foundMatchingDomain = true
				if !apimeta.IsStatusConditionTrue(domain.Status.Conditions, networkingv1alpha.DomainConditionVerified) {
					logger.Info("domain is not verified", "domain", domain.Name)
					continue
				}
				verifiedHostnames.Insert(hostname)
				break
			}
		}

		if !foundMatchingDomain {
			parts := strings.Split(hostname, ".")
			if len(parts) < 2 {
				logger.Info("malformed hostname, expected at least two parts", "hostname", hostname)
				continue
			}

			domainsToCreate.Insert(strings.Join(parts[len(parts)-2:], "."))
		}
	}

	if len(domainsToCreate) > 0 {
		logger.Info("creating domain resources for hostnames with no matching domain", "domains", domainsToCreate)

		// Create a Domain resource with the same name as the value that will be
		// placed in spec.domainName. This is done to avoid duplication upon cache
		// sync delays. AlreadyExists errors will be ignored.
		for _, domainName := range domainsToCreate.UnsortedList() {
			domain := &networkingv1alpha.Domain{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: upstreamGateway.Namespace,
					Name:      domainName,
				},
				Spec: networkingv1alpha.DomainSpec{
					DomainName: domainName,
				},
			}

			if err := upstreamClient.Create(ctx, domain); client.IgnoreAlreadyExists(err) != nil {
				if isDomainQuotaDenial(err) {
					for hostname := range hostnames {
						if domainCoversHostname(domainName, strings.TrimPrefix(hostname, "*.")) {
							verifiedHostnames.Delete(hostname)
							refusals[hostname] = hostnameRefusal{
								reason:  domainQuotaExceededReason,
								message: fmt.Sprintf("Cannot verify hostname %q because creating Domain %q exceeds the project's quota. Delete unused Domains or request a higher limit.", hostname, domainName),
							}
						}
					}
					continue
				}
				return nil, nil, fmt.Errorf("failed creating domain: %w", err)
			}

			logger.Info("domain created", "domain", domain.Name)
		}
	}

	verifiedHostnamesSlice := verifiedHostnames.UnsortedList()
	slices.Sort(verifiedHostnamesSlice)

	return verifiedHostnamesSlice, refusals, nil
}

const domainQuotaExceededReason = "DomainQuotaExceeded"

// Admission currently returns quota exhaustion as Forbidden with this message,
// rather than a distinct status reason. Keep the match narrow so RBAC denials
// and other admission failures remain controller errors.
func isDomainQuotaDenial(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "Insufficient quota resources.")
}

func domainQuotaRequeue(refusals map[string]hostnameRefusal) time.Duration {
	for _, refusal := range refusals {
		if refusal.reason == domainQuotaExceededReason {
			return time.Minute
		}
	}
	return 0
}

// gatewayCanonicalHostname returns the managed canonical hostname for a gateway.
// It prefers an existing status address in the configured target domain to avoid
// renaming already-programmed gateways during hostname format transitions.
func (r *GatewayReconciler) gatewayCanonicalHostname(upstreamGateway *gatewayv1.Gateway) string {
	return gatewayCanonicalHostnameForConfig(r.Config.Gateway, upstreamGateway)
}

// gatewayCanonicalHostnameForConfig is the shared implementation of
// gatewayCanonicalHostname, usable by any reconciler that has a GatewayConfig.
func gatewayCanonicalHostnameForConfig(gatewayCfg config.GatewayConfig, gw *gatewayv1.Gateway) string {
	if existing := managedGatewayHostnameFromStatus(
		gw.Status.Addresses,
		gatewayCfg.ManagedTargetDomains(),
	); existing != "" {
		return existing
	}
	return gatewayCfg.GatewayDNSAddress(gw)
}

// managedGatewayHostnameFromStatus returns the base hostname address (not v4/v6
// variants) in one of the managed target domains from gateway status, if
// present.
func managedGatewayHostnameFromStatus(
	addresses []gatewayv1.GatewayStatusAddress,
	targetDomains []string,
) string {
	for _, addr := range addresses {
		if ptr.Deref(addr.Type, "") != gatewayv1.HostnameAddressType {
			continue
		}
		if strings.HasPrefix(addr.Value, "v4.") || strings.HasPrefix(addr.Value, "v6.") {
			continue
		}
		for _, targetDomain := range targetDomains {
			if addr.Value == targetDomain || strings.HasSuffix(addr.Value, "."+targetDomain) {
				return addr.Value
			}
		}
	}

	return ""
}

func (r *GatewayReconciler) ensureDownstreamGatewayDNSEndpoints(
	ctx context.Context,
	downstreamGateway *gatewayv1.Gateway,
	downstreamStrategy downstreamclient.ResourceStrategy,
	hostnames []string,
) (result Result) {
	logger := log.FromContext(ctx)

	// Extract IP addresses from the downstream gateway's status
	// Using the `any`` type due to deep copy logic requirements in the unstructured
	// lib used to set DNSEndpoint values.
	var v4IPs, v6IPs []any
	for _, addr := range downstreamGateway.Status.Addresses {
		if addr.Type == nil {
			continue
		}
		switch *addr.Type {
		case gatewayv1.IPAddressType:
			// Check if it's an IPv4 or IPv6 address
			if strings.Contains(addr.Value, ":") {
				v6IPs = append(v6IPs, addr.Value)
			} else {
				v4IPs = append(v4IPs, addr.Value)
			}
		}
	}

	// Return early until the downstream Gateway has an address of each enabled
	// family.
	if (r.Config.Gateway.IPv4Enabled() && len(v4IPs) == 0) || (r.Config.Gateway.IPv6Enabled() && len(v6IPs) == 0) {
		logger.Info(
			"IP addresses not yet available on downstream gateway",
			"ipv4", v4IPs, "ipv4_enabled", r.Config.Gateway.IPv4Enabled(),
			"ipv6", v6IPs, "ipv6_enabled", r.Config.Gateway.IPv6Enabled(),
		)
		return result
	}

	endpoints := []any{}
	var gatewayDNSEndpoint unstructured.Unstructured
	gatewayDNSEndpoint.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "externaldns.k8s.io",
		Version: versionV1Alpha1,
		Kind:    "DNSEndpoint",
	})
	gatewayDNSEndpoint.SetNamespace(downstreamGateway.Namespace)
	gatewayDNSEndpoint.SetName(downstreamGateway.Name)

	for _, hostname := range hostnames {
		if len(v4IPs) > 0 && !strings.HasPrefix(hostname, "v6") {
			// v4 specific hostname, or hostname that includes both v4 and v6
			endpoints = append(endpoints, map[string]any{
				"dnsName":    hostname,
				"targets":    v4IPs,
				"recordType": "A",
				"recordTTL":  int64(300),
			})
		}

		if len(v6IPs) > 0 && !strings.HasPrefix(hostname, "v4") {
			// v6 specific hostname, or hostname that includes both v4 and v6
			endpoints = append(endpoints, map[string]any{
				"dnsName":    hostname,
				"targets":    v6IPs,
				"recordType": "AAAA",
				"recordTTL":  int64(300),
			})
		}
	}

	if _, err := controllerutil.CreateOrUpdate(ctx, downstreamStrategy.GetClient(), &gatewayDNSEndpoint, func() error {
		if err := controllerutil.SetControllerReference(downstreamGateway, &gatewayDNSEndpoint, downstreamStrategy.GetClient().Scheme()); err != nil {
			return err
		}
		return unstructured.SetNestedSlice(gatewayDNSEndpoint.Object, endpoints, "spec", "endpoints")
	}); err != nil {
		result.Err = err
		return result
	}

	return result
}

func (r *GatewayReconciler) finalizeGateway(
	ctx context.Context,
	upstreamClusterName string,
	upstreamClient client.Client,
	upstreamGateway *gatewayv1.Gateway,
	downstreamStrategy downstreamclient.ResourceStrategy,
) (result Result) {
	logger := log.FromContext(ctx)
	logger.Info("finalizing gateway")

	// Remove per-gateway metric series so deleted gateways do not leave stale
	// label sets that misrepresent fleet state.
	gatewayProgrammed.DeleteLabelValues(upstreamClusterName, upstreamGateway.Namespace, upstreamGateway.Name)
	// Clear this gateway's cert-health series now that it is gone.
	clearListenerCertMetrics(upstreamClusterName, upstreamGateway.Namespace, upstreamGateway.Name)
	r.forgetGateway(upstreamClusterName, upstreamGateway)

	// Clean up DNS records created by this gateway
	if r.Config.Gateway.EnableDNSIntegration {
		if cleanupResult := r.cleanupDNSRecordSets(ctx, upstreamClient, upstreamGateway); cleanupResult.ShouldReturn() {
			return cleanupResult
		}
	}

	// Go through downstream http routes that are attached to the downstream
	// gateway and remove the parentRef from the status. If it's the last parent
	// ref, delete the downstream route. If there's a race condition on delete/create,
	// it'll be reconciled again in the next cycle and fighting is not expected.

	downstreamClient := downstreamStrategy.GetClient()

	downstreamGatewayObjectMeta, err := downstreamStrategy.ObjectMetaFromUpstreamObject(ctx, upstreamGateway)
	if err != nil {
		result.Err = err
		return result
	}
	downstreamGateway := &gatewayv1.Gateway{
		ObjectMeta: downstreamGatewayObjectMeta,
	}

	if err := r.DownstreamCluster.GetAPIReader().Get(ctx, client.ObjectKeyFromObject(downstreamGateway), &gatewayv1.Gateway{}); err != nil && !apierrors.IsNotFound(err) {
		result.Err = err
		return result
	}

	// Detach HTTPRoutes from the upstream gateway
	logger.Info("detaching httproutes from upstream gateway")
	detachResult := r.detachHTTPRoutes(ctx, upstreamClient, upstreamClient, upstreamGateway, false)
	if detachResult.ShouldReturn() {
		return detachResult
	}

	// Detach HTTPRoutes from the downstream gateway
	logger.Info("detaching httproutes from downstream gateway")
	detachResult = r.detachHTTPRoutes(ctx, r.DownstreamCluster.GetAPIReader(), downstreamClient, downstreamGateway, true)
	if detachResult.ShouldReturn() {
		return detachResult
	}

	logger.Info("deleting anchor for upstream gateway")
	if err := downstreamStrategy.DeleteAnchorForObject(ctx, upstreamGateway); err != nil {
		result.Err = err
		return result
	}

	// Delete all configmaps that are claiming hostnames
	downstreamClusterClient := r.DownstreamCluster.GetClient()
	listOpts := []client.ListOption{
		client.InNamespace(r.Config.Gateway.DownstreamHostnameAccountingNamespace),
		client.MatchingLabels{
			downstreamclient.UpstreamOwnerClusterNameLabel: downstreamclient.UpstreamClusterNameLabelValue(upstreamClusterName),
			downstreamclient.UpstreamOwnerNamespaceLabel:   upstreamGateway.Namespace,
			downstreamclient.UpstreamOwnerNameLabel:        upstreamGateway.Name,
		},
	}

	var hostnameConfigMapList corev1.ConfigMapList
	if err := r.DownstreamCluster.GetAPIReader().List(ctx, &hostnameConfigMapList, listOpts...); err != nil {
		result.Err = err
		return result
	}

	if len(hostnameConfigMapList.Items) > 0 {
		for _, configMap := range hostnameConfigMapList.Items {
			if err := downstreamClusterClient.Delete(ctx, &configMap); err != nil && !apierrors.IsNotFound(err) {
				result.Err = fmt.Errorf("failed to delete hostname claim configmap: %w", err)
				return result
			}
		}
	}

	return result
}

// cleanupDNSRecordSets deletes all DNSRecordSet resources that were created by
// this gateway. This is called during gateway finalization to ensure DNS records
// are cleaned up when the gateway is deleted, since owner reference-based garbage
// collection doesn't work (the dns-operator sets itself as the controller owner).
func (r *GatewayReconciler) cleanupDNSRecordSets(
	ctx context.Context,
	upstreamClient client.Client,
	upstreamGateway *gatewayv1.Gateway,
) (result Result) {
	logger := log.FromContext(ctx)

	var recordSetList dnsv1alpha1.DNSRecordSetList
	if err := upstreamClient.List(ctx, &recordSetList,
		client.InNamespace(upstreamGateway.Namespace),
		client.MatchingLabels{
			labelDNSManaged:    labelValueTrue,
			labelManagedBy:     labelManagedByValue,
			labelDNSSourceKind: KindGateway,
			labelDNSSourceName: upstreamGateway.Name,
			labelDNSSourceNS:   upstreamGateway.Namespace,
		},
	); err != nil {
		// If the CRD doesn't exist, there's nothing to clean up
		if apimeta.IsNoMatchError(err) {
			return result
		}
		result.Err = fmt.Errorf("failed listing DNSRecordSets for cleanup: %w", err)
		return result
	}

	for _, rs := range recordSetList.Items {
		logger.Info("deleting DNSRecordSet during gateway finalization",
			jsonKeyName, rs.Name,
			"hostname", rs.Annotations[annotationDNSHostname],
		)
		if err := upstreamClient.Delete(ctx, &rs); err != nil && !apierrors.IsNotFound(err) {
			result.Err = fmt.Errorf("failed to delete DNSRecordSet %q: %w", rs.Name, err)
			return result
		}
	}

	if len(recordSetList.Items) > 0 {
		logger.Info("deleted DNSRecordSets during gateway finalization", "count", len(recordSetList.Items))
	}

	return result
}

// TODO(jreese) revisit the parameters here to clean them up. It's a bit messy
// as this function is used against both the upstream and downstream resources.
func (r *GatewayReconciler) detachHTTPRoutes(
	ctx context.Context,
	routeReader client.Reader,
	gatewayClient client.Client,
	gateway *gatewayv1.Gateway,
	deleteWhenNoParents bool,
) (result Result) {
	logger := log.FromContext(ctx)

	var httpRoutes gatewayv1.HTTPRouteList
	if err := routeReader.List(ctx, &httpRoutes, client.InNamespace(gateway.Namespace)); err != nil {
		result.Err = err
		return result
	}

	logger.Info("found httproutes", "count", len(httpRoutes.Items))

	for _, route := range httpRoutes.Items {
		if !route.DeletionTimestamp.IsZero() {
			continue
		}

		var remainingRefs []gatewayv1.ParentReference
		for _, ref := range route.Spec.ParentRefs {
			if ptr.Deref(ref.Group, gatewayv1.GroupName) == gatewayv1.GroupName &&
				ptr.Deref(ref.Kind, KindGateway) == KindGateway &&
				string(ref.Name) == gateway.Name {
				logger.Info("removing parent ref from httproute", jsonKeyName, route.Name, "parent", ref.Name)
				continue
			}
			remainingRefs = append(remainingRefs, ref)
		}

		if len(remainingRefs) == len(route.Spec.ParentRefs) {
			continue
		}

		if len(remainingRefs) == 0 && deleteWhenNoParents {
			logger.Info("deleting httproute due to no parents", jsonKeyName, route.Name)
			if err := gatewayClient.Delete(ctx, &route); err != nil && !apierrors.IsNotFound(err) {
				result.Err = err
				return result
			}
		} else {
			route.Spec.ParentRefs = remainingRefs
			if err := gatewayClient.Update(ctx, &route); err != nil {
				if apierrors.IsConflict(err) {
					result.RequeueAfter = conflictRequeueInterval
					return result
				}
				result.Err = err
				return result
			}
		}
	}
	return result
}

func (r *GatewayReconciler) ensureDownstreamGatewayHTTPRoutes(
	ctx context.Context,
	upstreamClient client.Client,
	upstreamGateway *gatewayv1.Gateway,
	upstreamGatewayClassControllerName string,
	downstreamGateway *gatewayv1.Gateway,
	downstreamStrategy downstreamclient.ResourceStrategy,
	verifiedHostnames []string,
	refusals map[string]hostnameRefusal,
	listenerCertHealth map[gatewayv1.SectionName]listenerCertStatus,
) (result Result) {
	logger := log.FromContext(ctx)

	// Get HTTPRoutes in the same namespace as the upstream gateway
	var httpRoutes gatewayv1.HTTPRouteList
	if err := upstreamClient.List(ctx, &httpRoutes, client.InNamespace(upstreamGateway.Namespace)); err != nil {
		result.Err = err
		return result
	}

	upstreamNS := gatewayv1.Namespace(upstreamGateway.Namespace)

	// Collect routes attached to the gateway.
	attachedRoutes := map[client.ObjectKey]gatewayv1.HTTPRoute{}
	attachedRouteCount := make(map[gatewayv1.SectionName]int32, len(upstreamGateway.Spec.Listeners))
	for _, route := range httpRoutes.Items {
		if parentRefs := route.Spec.ParentRefs; parentRefs != nil {
			for _, parentRef := range parentRefs {
				if ptr.Deref(parentRef.Namespace, upstreamNS) != upstreamNS {
					// At the time of this writing, validation prohibits namespaces to be
					// set on parent refs. This check is here as a safety for when that
					// limitation is removed, as additional programming logic will need
					// to exist to translate downstream namespace names.
					result.Err = fmt.Errorf("unexpected namespace in parent ref: %s", *parentRef.Namespace)
					return result
				} else if parentRef.Namespace != nil {
					// Translate the namespace to the downstream namespace
					parentRef.Namespace = ptr.To(gatewayv1.Namespace(downstreamGateway.Namespace))
				}

				if ptr.Deref(parentRef.Group, gatewayv1.GroupName) == gatewayv1.GroupName &&
					ptr.Deref(parentRef.Kind, KindGateway) == KindGateway &&
					string(parentRef.Name) == upstreamGateway.Name {
					// If the parentRef has a section name, only attach the route if the
					// listener exists in the gateway.
					if parentRef.SectionName != nil {
						foundSectionName := false
						for _, listener := range upstreamGateway.Spec.Listeners {
							if listener.Name == *parentRef.SectionName {
								foundSectionName = true
								break
							}
						}
						if !foundSectionName {
							logger.Info("section name not found in gateway", "section_name", *parentRef.SectionName)
							continue
						}

						attachedRouteCount[*parentRef.SectionName]++
					} else {
						// Attached to all sections, update all counts
						for _, l := range upstreamGateway.Spec.Listeners {
							attachedRouteCount[l.Name]++
						}
					}

					attachedRoutes[client.ObjectKeyFromObject(&route)] = route
				}
			}
		}
	}

	logger.V(1).Info("attached routes", "count", len(attachedRoutes))

	for _, route := range attachedRoutes {
		if !route.DeletionTimestamp.IsZero() {
			logger.Info("skipping httproute due to deletion timestamp", jsonKeyName, route.Name)
			continue
		}

		if !controllerutil.ContainsFinalizer(&route, gatewayControllerGCFinalizer) {
			controllerutil.AddFinalizer(&route, gatewayControllerGCFinalizer)
			if err := upstreamClient.Update(ctx, &route); err != nil {
				if apierrors.IsConflict(err) {
					result.RequeueAfter = conflictRequeueInterval
					return result
				}
				result.Err = errors.Join(result.Err, fmt.Errorf("failed to add finalizer to httproute: %w", err))
				continue
			}
		}

		httpRouteResult := r.ensureDownstreamHTTPRoute(
			ctx,
			upstreamClient,
			upstreamGateway,
			upstreamGatewayClassControllerName,
			downstreamGateway,
			downstreamStrategy,
			route,
		)
		result = result.Merge(httpRouteResult)
	}

	logger.V(1).Info("updating listener status", "verified_hostnames", verifiedHostnames, "refused_hostnames", len(refusals))

	currentListenerStatus := map[gatewayv1.SectionName]gatewayv1.ListenerStatus{}
	for _, listener := range upstreamGateway.Status.Listeners {
		currentListenerStatus[listener.Name] = *listener.DeepCopy()
	}

	// Update listener status for the upstream gateway
	listenerStatus := make([]gatewayv1.ListenerStatus, 0, len(upstreamGateway.Spec.Listeners))
	for _, listener := range upstreamGateway.Spec.Listeners {
		status, ok := currentListenerStatus[listener.Name]
		if !ok {
			status = gatewayv1.ListenerStatus{
				Name: listener.Name,
				SupportedKinds: []gatewayv1.RouteGroupKind{
					{
						Group: ptr.To(gatewayv1.Group(gatewayv1.GroupName)),
						Kind:  KindHTTPRoute,
					},
				},
			}
		}

		status.AttachedRoutes = attachedRouteCount[listener.Name]

		acceptedCondition := metav1.Condition{
			Type:               string(gatewayv1.ListenerConditionAccepted),
			Status:             metav1.ConditionTrue,
			Reason:             string(gatewayv1.ListenerReasonAccepted),
			Message:            "The listener has been accepted by the Datum Gateway",
			ObservedGeneration: upstreamGateway.Generation,
		}

		programmedCondition := metav1.Condition{
			Type:               string(gatewayv1.ListenerConditionProgrammed),
			Status:             metav1.ConditionTrue,
			Reason:             string(gatewayv1.ListenerReasonProgrammed),
			Message:            "The listener has been programmed by the Datum Gateway",
			ObservedGeneration: upstreamGateway.Generation,
		}

		resolvedRefsCondition := metav1.Condition{
			Type:               string(gatewayv1.ListenerConditionResolvedRefs),
			Status:             metav1.ConditionTrue,
			Reason:             string(gatewayv1.ListenerReasonResolvedRefs),
			Message:            "The listener has been resolved by the Datum Gateway",
			ObservedGeneration: upstreamGateway.Generation,
		}

		// A hostname problem is reported instead of a certificate problem, since
		// the hostname has to be sorted out first.
		hostnameProblem := false

		if listener.Hostname != nil {

			refusal, refused := refusals[string(*listener.Hostname)]
			if !slices.Contains(verifiedHostnames, string(*listener.Hostname)) {
				hostnameProblem = true
				acceptedCondition.Status = metav1.ConditionFalse
				acceptedCondition.Reason = networkingv1alpha.UnverifiedHostnamesPresent
				acceptedCondition.Message = fmt.Sprintf("The hostname %q has not been verified. Check status of Domains in the same namespace.", *listener.Hostname)
				if refused {
					acceptedCondition.Reason = refusal.reason
					acceptedCondition.Message = refusal.message
				}

				programmedCondition.Status = metav1.ConditionFalse
				programmedCondition.Reason = acceptedCondition.Reason
				programmedCondition.Message = acceptedCondition.Message
			} else if refused {
				hostnameProblem = true
				acceptedCondition.Status = metav1.ConditionFalse
				acceptedCondition.Reason = refusal.reason
				acceptedCondition.Message = refusal.message

				programmedCondition.Status = metav1.ConditionFalse
				programmedCondition.Reason = acceptedCondition.Reason
				programmedCondition.Message = acceptedCondition.Message
			}
		}

		// Tell the customer when a listener's certificate is the reason HTTPS
		// isn't running. The listener stays accepted because the configuration
		// is fine; only the certificate needs attention.
		if !hostnameProblem {
			if certStatus, gated := listenerCertHealth[listener.Name]; gated && !certStatus.healthy {
				resolvedRefsCondition.Status = metav1.ConditionFalse
				resolvedRefsCondition.Reason = string(gatewayv1.ListenerReasonInvalidCertificateRef)
				resolvedRefsCondition.Message = certStatus.message

				programmedCondition.Status = metav1.ConditionFalse
				programmedCondition.Reason = string(gatewayv1.ListenerReasonInvalid)
				programmedCondition.Message = certStatus.message
			}
		}

		apimeta.SetStatusCondition(&status.Conditions, acceptedCondition)
		apimeta.SetStatusCondition(&status.Conditions, programmedCondition)
		apimeta.SetStatusCondition(&status.Conditions, resolvedRefsCondition)

		if certStatus, gated := listenerCertHealth[listener.Name]; gated && certStatus.healthy && certStatus.renewalBlocked != "" {
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
				Type:               listenerConditionCertificateRenewalBlocked,
				Status:             metav1.ConditionTrue,
				Reason:             listenerReasonRenewalFailing,
				Message:            certStatus.renewalBlocked,
				ObservedGeneration: upstreamGateway.Generation,
			})
		} else {
			apimeta.RemoveStatusCondition(&status.Conditions, listenerConditionCertificateRenewalBlocked)
		}
		if certStatus, gated := listenerCertHealth[listener.Name]; gated && !certStatus.healthy && certStatus.issuanceBlocked {
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
				Type:               listenerConditionCertificateIssuanceBlocked,
				Status:             metav1.ConditionTrue,
				Reason:             cmp.Or(certStatus.issuanceReason, listenerReasonIssuanceFailing),
				Message:            certStatus.message,
				ObservedGeneration: upstreamGateway.Generation,
			})
		} else {
			apimeta.RemoveStatusCondition(&status.Conditions, listenerConditionCertificateIssuanceBlocked)
		}

		listenerStatus = append(listenerStatus, status)
	}

	if !equality.Semantic.DeepEqual(upstreamGateway.Status.Listeners, listenerStatus) {
		logger.Info("listener status changes present")
		upstreamGateway.Status.Listeners = listenerStatus
		result.AddStatusPatch(upstreamClient, upstreamGateway, fieldOwner(gatewayControllerName))
	} else {
		logger.V(1).Info("listener status unchanged")
	}

	return result
}

func deleteEndpointSliceOnAddressTypeChange(
	ctx context.Context,
	c client.Client,
	desired *discoveryv1.EndpointSlice,
) (bool, error) {
	existing := &discoveryv1.EndpointSlice{}
	err := c.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("failed to get downstream endpointslice: %w", err)
	case existing.AddressType == desired.AddressType:
		return false, nil
	}

	if err := c.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("failed to delete downstream endpointslice for address type change: %w", err)
	}
	return true, nil
}

func (r *GatewayReconciler) ensureDownstreamHTTPRoute(
	ctx context.Context,
	upstreamClient client.Client,
	upstreamGateway *gatewayv1.Gateway,
	upstreamGatewayClassControllerName string,
	downstreamGateway *gatewayv1.Gateway,
	downstreamStrategy downstreamclient.ResourceStrategy,
	upstreamRoute gatewayv1.HTTPRoute,
) Result {
	result := r.programDownstreamHTTPRoute(ctx, upstreamClient, upstreamGateway,
		upstreamGatewayClassControllerName, downstreamGateway, downstreamStrategy, upstreamRoute)
	if !isWriteRace(result.Err) {
		r.routeWriteRaces.Delete(routeWriteRaceKey(upstreamRoute))
		return result
	}
	races := r.recordRouteWriteRace(routeWriteRaceKey(upstreamRoute))
	if races >= maxConsecutiveRouteWriteRaces {
		result.Err = fmt.Errorf("route %s/%s hit %d write races in a row: %w",
			upstreamRoute.Namespace, upstreamRoute.Name, races, result.Err)
		return result
	}
	log.FromContext(ctx).Info("route resource changed while reconciling; requeueing",
		jsonKeyName, upstreamRoute.Name, "kind", writeRaceKind(result.Err), "object", writeRaceName(result.Err),
		"races", races, "reason", result.Err.Error())
	result.Err = nil
	result.RequeueAfter = conflictRequeueInterval
	return result
}

const maxConsecutiveRouteWriteRaces = 5

func routeWriteRaceKey(route gatewayv1.HTTPRoute) string {
	return string(route.UID) + "/" + route.Namespace + "/" + route.Name
}

func (r *GatewayReconciler) recordRouteWriteRace(key string) int {
	for {
		previous, loaded := r.routeWriteRaces.LoadOrStore(key, 1)
		if !loaded {
			return 1
		}
		next := previous.(int) + 1
		if r.routeWriteRaces.CompareAndSwap(key, previous, next) {
			return next
		}
	}
}

func writeRaceKind(err error) string {
	var status apierrors.APIStatus
	if errors.As(err, &status) && status.Status().Details != nil {
		return status.Status().Details.Kind
	}
	return ""
}

func writeRaceName(err error) string {
	var status apierrors.APIStatus
	if errors.As(err, &status) && status.Status().Details != nil {
		return status.Status().Details.Name
	}
	return ""
}

func isWriteRace(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
}

func (r *GatewayReconciler) programDownstreamHTTPRoute(
	ctx context.Context,
	upstreamClient client.Client,
	upstreamGateway *gatewayv1.Gateway,
	upstreamGatewayClassControllerName string,
	downstreamGateway *gatewayv1.Gateway,
	downstreamStrategy downstreamclient.ResourceStrategy,
	upstreamRoute gatewayv1.HTTPRoute,
) (result Result) {
	logger := log.FromContext(ctx)
	logger.V(1).Info("processing httproute", jsonKeyName, upstreamRoute.Name)

	downstreamClient := downstreamStrategy.GetClient()
	downstreamRouteObjectMeta, err := downstreamStrategy.ObjectMetaFromUpstreamObject(ctx, &upstreamRoute)
	if err != nil {
		result.Err = fmt.Errorf("failed to get downstream httproute object metadata: %w", err)
		return result
	}

	downstreamRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: downstreamRouteObjectMeta,
	}

	rules, downstreamResources, unresolved, err := r.processDownstreamHTTPRouteRules(
		ctx,
		upstreamClient,
		upstreamGateway,
		upstreamRoute,
		downstreamGateway,
		downstreamStrategy,
	)
	var configErr *routeConfigError
	if errors.As(err, &configErr) {
		logger.Info("httproute cannot be programmed", jsonKeyName, upstreamRoute.Name, "reason", configErr.message)
		reportRouteConfigError(&result, upstreamClient, upstreamGateway, upstreamGatewayClassControllerName, &upstreamRoute, configErr)
		return result
	}
	if err != nil {
		result.Err = err
		return result
	}

	routeResult, err := controllerutil.CreateOrUpdate(ctx, downstreamClient, downstreamRoute, func() error {
		if err := downstreamStrategy.SetControllerReference(ctx, &upstreamRoute, downstreamRoute); err != nil {
			return fmt.Errorf("failed to set controller reference on downstream httproute: %w", err)
		}

		downstreamRoute.Spec = gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				// We currently only support same-namespace references, so just copy over
				// parentRefs from the upstream route.
				ParentRefs: upstreamRoute.Spec.ParentRefs,
			},
			Hostnames: upstreamRoute.Spec.Hostnames,
			Rules:     rules,
		}

		return nil
	})
	if err != nil {
		if apierrors.IsConflict(err) {
			result.RequeueAfter = 1 * time.Second
			return result
		}
		result.Err = err
		return result
	}

	// Create required downstream resources. Currently they're all specific to
	// the HTTPRoute resource, so we set it as the owner and let them get
	// cleaned up when the HTTPRoute is deleted.
	for _, resource := range downstreamResources {
		if err := controllerutil.SetControllerReference(downstreamRoute, resource, downstreamClient.Scheme()); err != nil {
			result.Err = err
			return result
		}

		if desiredSlice, ok := resource.(*discoveryv1.EndpointSlice); ok {
			deleted, err := deleteEndpointSliceOnAddressTypeChange(ctx, downstreamClient, desiredSlice)
			if err != nil {
				result.Err = err
				return result
			}
			if deleted {
				result.RequeueAfter = 1 * time.Second
				return result
			}
		}

		desiredDownstreamResource := resource.DeepCopyObject()
		resourceResult, err := controllerutil.CreateOrUpdate(ctx, downstreamClient, resource, func() error {
			switch obj := resource.(type) {
			case *corev1.Service:
				desired := desiredDownstreamResource.(*corev1.Service)
				obj.Spec.Type = desired.Spec.Type
				obj.Spec.ClusterIP = desired.Spec.ClusterIP
				obj.Spec.InternalTrafficPolicy = desired.Spec.InternalTrafficPolicy
				obj.Spec.TrafficDistribution = desired.Spec.TrafficDistribution

				// Match ports by name rather than overwriting the slice, so
				// server-defaulted fields like TargetPort are preserved on a port
				// that stays, and drop a port desired no longer holds. All other
				// user-controlled fields (Port, Protocol, AppProtocol) must be copied
				// from desired so changes to the upstream HTTPProxy backend (e.g.
				// flipping the origin scheme from https to http) propagate to the
				// downstream Service.
				ports := make([]corev1.ServicePort, 0, len(desired.Spec.Ports))
				for _, dp := range desired.Spec.Ports {
					if i := slices.IndexFunc(obj.Spec.Ports, func(ep corev1.ServicePort) bool { return ep.Name == dp.Name }); i >= 0 {
						kept := obj.Spec.Ports[i]
						kept.Port, kept.Protocol, kept.AppProtocol = dp.Port, dp.Protocol, dp.AppProtocol
						dp = kept
					}
					ports = append(ports, dp)
				}
				obj.Spec.Ports = ports
			case *discoveryv1.EndpointSlice:
				desiredEndpointSlice := desiredDownstreamResource.(*discoveryv1.EndpointSlice)
				// Since endpointslices get duplicated for routes, add them as a controller
				// owner in the downstream control plane.
				if err := controllerutil.SetControllerReference(downstreamRoute, obj, downstreamClient.Scheme()); err != nil {
					return fmt.Errorf("failed setting owner on endpointslice: %w", err)
				}
				obj.AddressType = desiredEndpointSlice.AddressType
				obj.Endpoints = desiredEndpointSlice.Endpoints
				obj.Ports = desiredEndpointSlice.Ports
			case *gatewayv1.BackendTLSPolicy:
				obj.Spec = desiredDownstreamResource.(*gatewayv1.BackendTLSPolicy).Spec
			case *envoygatewayv1alpha1.BackendTrafficPolicy:
				obj.Spec = desiredDownstreamResource.(*envoygatewayv1alpha1.BackendTrafficPolicy).Spec

				// Karmada's nso-resources ClusterPropagationPolicy only selects a
				// BackendTrafficPolicy that carries the upstream cluster label.
				// Without it the policy never leaves the federation control plane,
				// and no edge applies its load balancer, passive health check or
				// panic threshold. Copied from the downstream route here, rather
				// than set on the desired object, so a policy created before this
				// fix picks the labels up on its next reconcile.
				copyUpstreamOwnerLabels(obj, downstreamRoute)
			}
			return nil
		})
		if err != nil {
			result.Err = err
			return result
		}

		gvk, err := apiutil.GVKForObject(resource, downstreamClient.Scheme())
		if err != nil {
			result.Err = err
			return result
		}

		logProcessed(logger, resourceResult, "downstream resource processed",
			"operation_result", resourceResult,
			jsonKeyKind, gvk.Kind,
			"namespace", resource.GetNamespace(),
			jsonKeyName, resource.GetName(),
		)
	}

	if err := deleteUnneededRouteObjects(ctx, downstreamClient, downstreamRoute, downstreamResources); err != nil {
		result.Err = err
		return result
	}

	// Update the upstream route's parent status information
	// Get the status of this parent from the downstream route
	var downstreamParentStatus *gatewayv1.RouteParentStatus
	for _, parent := range downstreamRoute.Status.Parents {
		if string(parent.ParentRef.Name) == downstreamGateway.Name {
			downstreamParentStatus = &parent
			break
		}
	}

	var downstreamResolvedRefs *metav1.Condition
	if downstreamParentStatus != nil {
		downstreamResolvedRefs = apimeta.FindStatusCondition(downstreamParentStatus.Conditions, string(gatewayv1.RouteConditionResolvedRefs))
	} else {
		logger.Info("did not find downstream parent status for gateway")
	}

	statusChanged := false
	for _, intendedParentRef := range ownParentRefs(&upstreamRoute, upstreamGateway) {
		parentStatusIndex := ownParentStatusIndex(&upstreamRoute, intendedParentRef, upstreamGatewayClassControllerName)
		var parentStatus *gatewayv1.RouteParentStatus
		insertParentStatus := parentStatusIndex < 0
		if insertParentStatus {
			parentStatus = &gatewayv1.RouteParentStatus{
				ControllerName: gatewayv1.GatewayController(upstreamGatewayClassControllerName),
				ParentRef:      intendedParentRef,
			}
		} else {
			parentStatus = &upstreamRoute.Status.Parents[parentStatusIndex]
		}

		if downstreamParentStatus != nil {
			if c := apimeta.FindStatusCondition(downstreamParentStatus.Conditions, string(gatewayv1.RouteConditionAccepted)); c != nil {
				if r.FederationStatus != nil {
					recheck, err := r.FederationStatus.ResolveCondition(ctx, c)
					if err != nil {
						result.Err = errors.Join(result.Err, err)
					} else {
						result.RequeueAfter = earliestRequeue(result.RequeueAfter, recheck)
					}
				}
				message := "Route has not been accepted"
				if c.Status == metav1.ConditionTrue {
					message = "Route is accepted"
				}

				apimeta.SetStatusCondition(&parentStatus.Conditions, metav1.Condition{
					Message:            message,
					Type:               string(gatewayv1.RouteConditionAccepted),
					Reason:             c.Reason,
					Status:             c.Status,
					ObservedGeneration: upstreamRoute.Generation,
				})
			}
		}

		switch {
		case len(unresolved.refused) > 0 && !unresolved.otherRefused:
			apimeta.SetStatusCondition(&parentStatus.Conditions, metav1.Condition{
				Message:            nonPublicBackendAddressMessage(unresolved.nonPublic, unresolved.refusedSlices),
				Type:               string(gatewayv1.RouteConditionResolvedRefs),
				Reason:             string(gatewayv1.RouteReasonRefNotPermitted),
				Status:             metav1.ConditionFalse,
				ObservedGeneration: upstreamRoute.Generation,
			})
		case len(unresolved.refused) > 0:
			apimeta.SetStatusCondition(&parentStatus.Conditions, metav1.Condition{
				Message:            fmt.Sprintf("EndpointSlice refused: %s", strings.Join(unresolved.refused, "; ")),
				Type:               string(gatewayv1.RouteConditionResolvedRefs),
				Reason:             string(gatewayv1.RouteReasonRefNotPermitted),
				Status:             metav1.ConditionFalse,
				ObservedGeneration: upstreamRoute.Generation,
			})
		case len(unresolved.missing) > 0:
			apimeta.SetStatusCondition(&parentStatus.Conditions, metav1.Condition{
				Message:            fmt.Sprintf("EndpointSlice not found: %s", strings.Join(unresolved.missing, ", ")),
				Type:               string(gatewayv1.RouteConditionResolvedRefs),
				Reason:             string(gatewayv1.RouteReasonBackendNotFound),
				Status:             metav1.ConditionFalse,
				ObservedGeneration: upstreamRoute.Generation,
			})
		case downstreamResolvedRefs != nil:
			message := "Object references for the Route have not been resolved"
			if downstreamResolvedRefs.Status == metav1.ConditionTrue {
				message = "Resolved all the Object references for the Route"
			}

			apimeta.SetStatusCondition(&parentStatus.Conditions, metav1.Condition{
				Message:            message,
				Type:               string(gatewayv1.RouteConditionResolvedRefs),
				Reason:             downstreamResolvedRefs.Reason,
				Status:             downstreamResolvedRefs.Status,
				ObservedGeneration: upstreamRoute.Generation,
			})
		default:
			if c := apimeta.FindStatusCondition(parentStatus.Conditions, string(gatewayv1.RouteConditionResolvedRefs)); c != nil &&
				(c.Reason == string(gatewayv1.RouteReasonBackendNotFound) || c.Reason == string(gatewayv1.RouteReasonRefNotPermitted) ||
					c.Reason == routeReasonBackendHostnameMissing || c.Reason == routeReasonPortNotFound) {
				apimeta.RemoveStatusCondition(&parentStatus.Conditions, string(gatewayv1.RouteConditionResolvedRefs))
			}
		}

		switch {
		case insertParentStatus && len(parentStatus.Conditions) > 0:
			upstreamRoute.Status.Parents = append(upstreamRoute.Status.Parents, *parentStatus)
		case !insertParentStatus && len(parentStatus.Conditions) == 0:
			upstreamRoute.Status.Parents = slices.Delete(upstreamRoute.Status.Parents, parentStatusIndex, parentStatusIndex+1)
			statusChanged = true
		}
	}
	if prunedOwnParentStatuses(&upstreamRoute, upstreamGateway, upstreamGatewayClassControllerName) {
		statusChanged = true
	}

	if len(upstreamRoute.Status.Parents) > 0 || statusChanged {
		result.AddStatusUpdate(upstreamClient, &upstreamRoute)
	}

	logProcessed(logger, routeResult, "downstream httproute processed", "operation_result", routeResult)

	return result
}

// processDownstreamHTTPRouteRules is a helper function that processes the
// rules of an HTTPRoute and returns the rules, the downstream resources that
// need to be created or updated, and the EndpointSlices the route names that
// do not exist. Their backendRefs are still written, to a Service without
// endpoints.
func (r *GatewayReconciler) processDownstreamHTTPRouteRules(
	ctx context.Context,
	upstreamClient client.Client,
	upstreamGateway *gatewayv1.Gateway,
	upstreamRoute gatewayv1.HTTPRoute,
	downstreamGateway *gatewayv1.Gateway,
	downstreamStrategy downstreamclient.ResourceStrategy,
) (rules []gatewayv1.HTTPRouteRule, downstreamResources []client.Object, unresolved unresolvedBackends, err error) {

	// We need to create a Service for each (BackendRef, EndpointSlice)
	// combination as different backendRefs may use different hostnames in URL
	// rewrite filters which are used to drive the creation of BackendTLSPolicies.
	// A BackendTLSPolicy is associated with either an entire service, or a
	// specific port of a service, and we cannot build port aliases in the
	// downstream service, as TargetPort is ignored for headless services.
	//
	// As a result of this, we also need to create an EndpointSlice for each
	// downstream service, because an EndpointSlice may only be associated with
	// a single service.

	logger := log.FromContext(ctx)

	networkServiceBackend := false

	for ruleIdx, rule := range upstreamRoute.Spec.Rules {
		var backendRefs []gatewayv1.HTTPBackendRef
		for backendRefIdx, backendRef := range rule.BackendRefs {

			if backendRef.Kind == nil {
				// Should not happen, as the default kind is Service
				continue
			}

			switch *backendRef.Kind {
			// Transform EndpointSlice references into Service references.
			case KindEndpointSlice:
				resourceName := routeBackendResourceName(&upstreamRoute, ruleIdx, backendRefIdx)

				sliceKey := types.NamespacedName{
					Namespace: string(ptr.Deref(backendRef.Namespace, gatewayv1.Namespace(upstreamGateway.Namespace))),
					Name:      string(backendRef.Name),
				}
				if backendRef.Port == nil {
					// Should be protected by validation, but check just in case.
					logger.Info("no port defined in backendRef", "backendRef", backendRef)
					return nil, nil, unresolvedBackends{}, fmt.Errorf("no port defined in backendRef")
				}

				var upstreamEndpointSlice discoveryv1.EndpointSlice
				if err := upstreamClient.Get(ctx, sliceKey, &upstreamEndpointSlice); err != nil {
					if !apierrors.IsNotFound(err) {
						return nil, nil, unresolvedBackends{}, err
					}
					logger.V(1).Info("backend endpointslice not found", "endpointslice", sliceKey.String())
					unresolved.missing = append(unresolved.missing, sliceKey.String())
					downstreamResources = append(downstreamResources, headlessService(downstreamGateway.Namespace, resourceName, []corev1.ServicePort{
						{Port: *backendRef.Port, Protocol: corev1.ProtocolTCP},
					}))
					backendRefs = append(backendRefs, serviceBackendRef(downstreamGateway.Namespace, resourceName, backendRef))
					continue
				}

				// An instance HTTPProxy backend (api/v1alpha.InstanceBackendRef)
				// names a CNI-published EndpointSlice directly — never one
				// this operator synthesized. Recognize it by the tenant-id
				// label and route straight through to the pod's real
				// address instead of behind a synthesized ClusterIP
				// Service: Envoy needs a real endpoint address for the
				// tenant-VRF/SRv6 socket-bind mechanism to work, and the
				// pass-through slice must intercept here, before the
				// finalizer stamp below — that stamp (and everything after
				// it) assumes an object this controller owns the lifecycle
				// of, which a CNI-published EndpointSlice never is.
				refusal := r.refuseInternalEndpoints(ctx, upstreamClient, &upstreamEndpointSlice)
				if refusal.message != "" {
					logger.Info("backend endpointslice refused", "endpointslice", sliceKey.String(), "reason", refusal.message)
					unresolved.refuse(sliceKey.String(), refusal)
					downstreamResources = append(downstreamResources, headlessService(downstreamGateway.Namespace, resourceName, []corev1.ServicePort{
						{Port: *backendRef.Port, Protocol: corev1.ProtocolTCP},
					}))
					backendRefs = append(backendRefs, serviceBackendRef(downstreamGateway.Namespace, resourceName, backendRef))
					continue
				}

				if tenantID, ok := upstreamEndpointSlice.Labels[VPCPodTenantIDLabel]; ok && tenantID != "" {
					if _, _, ok := identifier.ParseTenantIdentifier(tenantID); !ok {
						refusal := endpointRefusal{message: fmt.Sprintf("label %s=%q is not a tenant identifier", VPCPodTenantIDLabel, tenantID)}
						logger.Info("backend endpointslice refused", "endpointslice", sliceKey.String(), "reason", refusal.message)
						unresolved.refuse(sliceKey.String(), refusal)
						downstreamResources = append(downstreamResources, headlessService(downstreamGateway.Namespace, resourceName, []corev1.ServicePort{
							{Port: *backendRef.Port, Protocol: corev1.ProtocolTCP},
						}))
						backendRefs = append(backendRefs, serviceBackendRef(downstreamGateway.Namespace, resourceName, backendRef))
						continue
					}
					backendRefs = append(backendRefs, passThroughVPCPodBackendRef(downstreamGateway.Namespace, backendRef))
				} else {
					if !controllerutil.ContainsFinalizer(&upstreamEndpointSlice, gatewayControllerGCFinalizer) {
						controllerutil.AddFinalizer(&upstreamEndpointSlice, gatewayControllerGCFinalizer)
						if err := upstreamClient.Update(ctx, &upstreamEndpointSlice); err != nil {
							return nil, nil, unresolvedBackends{}, fmt.Errorf("failed to add finalizer to endpointslice: %w", err)
						}
					}

					var ports []corev1.ServicePort
					var appProtocol *string
					var endpointPort *discoveryv1.EndpointPort
					for _, port := range upstreamEndpointSlice.Ports {
						ports = append(ports, corev1.ServicePort{
							Name:        ptr.Deref(port.Name, ""),
							Protocol:    ptr.Deref(port.Protocol, corev1.ProtocolTCP),
							AppProtocol: port.AppProtocol,
							Port:        *port.Port,
						})

						if *backendRef.Port == *port.Port {
							if port.Name == nil {
								// This should be protected by validation, but check just in case.
								logger.Info("no port name defined in upstream endpointslice", "endpointslice", upstreamEndpointSlice.Name, "port", port)
								return nil, nil, unresolvedBackends{}, fmt.Errorf("no port name defined in upstream endpointslice")
							}
							appProtocol = port.AppProtocol
							endpointPort = ptr.To(port)
						}
					}

					if endpointPort == nil {
						return nil, nil, unresolvedBackends{}, &routeConfigError{
							reason:  routeReasonPortNotFound,
							message: fmt.Sprintf("Port %d not found in EndpointSlice %s", *backendRef.Port, sliceKey),
						}
					}

					if upstreamEndpointSlice.Labels[NetworkServiceBackendLabel] != "" {
						networkServiceBackend = true
					}

					downstreamService := headlessService(downstreamGateway.Namespace, resourceName, ports)
					downstreamResources = append(downstreamResources, downstreamService)

					downstreamEndpointSlice := &discoveryv1.EndpointSlice{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: downstreamGateway.Namespace,
							Name:      resourceName,
							Labels: map[string]string{
								downstreamclient.UpstreamOwnerNameLabel: upstreamEndpointSlice.Name,
								discoveryv1.LabelServiceName:            downstreamService.Name,
							},
						},
						AddressType: upstreamEndpointSlice.AddressType,
						Endpoints:   upstreamEndpointSlice.Endpoints,
						Ports:       upstreamEndpointSlice.Ports,
					}

					if err := downstreamStrategy.SetControllerReference(ctx, &upstreamEndpointSlice, downstreamEndpointSlice); err != nil {
						return nil, nil, unresolvedBackends{}, fmt.Errorf("failed to set controller reference on downstream endpointslice: %w", err)
					}

					downstreamResources = append(downstreamResources, downstreamEndpointSlice)

					backendRefs = append(backendRefs, serviceBackendRef(downstreamGateway.Namespace, downstreamService.Name, backendRef))

					if appProtocol != nil && *appProtocol == SchemeHTTPS {
						var hostname *gatewayv1.PreciseHostname

						// Prefer the cert hostname recorded by the httpproxy
						// controller on the upstream EndpointSlice. URLRewrite
						// may now carry a user-supplied Host header override
						// instead of the backend FQDN, so it's no longer a
						// reliable source for BackendTLSPolicy SAN validation.
						if v, ok := upstreamEndpointSlice.Annotations[BackendCertHostnameAnnotation]; ok && v != "" {
							hostname = ptr.To(gatewayv1.PreciseHostname(v))
						}

						// Fall back to looking at rule filters for a hostname
						// (preserves behaviour for EndpointSlices that predate
						// the annotation).
						if hostname == nil {
							for _, filter := range rule.Filters {
								if filter.URLRewrite != nil {
									hostname = filter.URLRewrite.Hostname
									break
								}
							}
						}

						if hostname == nil {
							return nil, nil, unresolvedBackends{}, &routeConfigError{
								reason: routeReasonBackendHostnameMissing,
								message: fmt.Sprintf("HTTPS backend EndpointSlice %s needs a hostname to verify its certificate: "+
									"set a hostname in a URLRewrite filter on the rule, or set the %s annotation on the EndpointSlice", sliceKey, BackendCertHostnameAnnotation),
							}
						}

						// BackendTLSPolicy graduated from v1alpha3 to v1 in gateway-api v1.5.
						backendTLSPolicy := &gatewayv1.BackendTLSPolicy{
							ObjectMeta: metav1.ObjectMeta{
								Namespace: downstreamGateway.Namespace,
								Name:      resourceName,
							},
							Spec: gatewayv1.BackendTLSPolicySpec{
								TargetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{
									// TODO(jreese): We may have multiple ports that we need to set
									// the policy on.
									{
										LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{
											Kind: gatewayv1.Kind(KindService),
											Name: gatewayv1.ObjectName(downstreamService.Name),
										},
										SectionName: ptr.To(gatewayv1.SectionName(*endpointPort.Name)),
									},
								},
								Validation: gatewayv1.BackendTLSPolicyValidation{
									WellKnownCACertificates: ptr.To(gatewayv1.WellKnownCACertificatesSystem),
									Hostname:                *hostname,
								},
							},
						}

						downstreamResources = append(downstreamResources, backendTLSPolicy)
					}
				}

			case "Service":
				fallthrough
			case envoygatewayv1alpha1.KindBackend:
				backendRefs = append(backendRefs, backendRef)

			// Other types of backend refs will be handled in the future.
			default:
				logger.Info("unknown backend ref kind", jsonKeyKind, *backendRef.Kind)
				continue
			}
		}

		rules = append(rules, gatewayv1.HTTPRouteRule{
			Name:               rule.Name,
			Filters:            rule.Filters,
			Matches:            rule.Matches,
			BackendRefs:        backendRefs,
			Timeouts:           rule.Timeouts,
			Retry:              rule.Retry,
			SessionPersistence: rule.SessionPersistence,
		})
	}

	loadBalancer, err := loadBalancerFromUpstreamRoute(upstreamRoute)
	if err != nil {
		return nil, nil, unresolvedBackends{}, err
	}

	passiveHealthCheck, err := passiveHealthCheckFromUpstreamRoute(upstreamRoute)
	if err != nil {
		return nil, nil, unresolvedBackends{}, err
	}

	// A route needs the policy whenever it has a networkService backend, a
	// load balancer choice, or passive health checks. A route that stops
	// needing it loses it with every other object it no longer produces;
	// see deleteUnneededRouteObjects.
	if networkServiceBackend || loadBalancer != nil || passiveHealthCheck != nil {
		policy, err := r.backendTrafficPolicy(ctx, upstreamRoute, downstreamGateway, downstreamStrategy, networkServiceBackend, loadBalancer, passiveHealthCheck)
		if err != nil {
			return nil, nil, unresolvedBackends{}, err
		}
		downstreamResources = append(downstreamResources, policy)
	}

	return rules, downstreamResources, unresolved, nil
}

const (
	routeReasonBackendHostnameMissing = "BackendHostnameMissing"
	routeReasonPortNotFound           = "PortNotFound"
)

type routeConfigError struct {
	reason  string
	message string
}

func (e *routeConfigError) Error() string { return e.message }

func parentRefIsGateway(ref gatewayv1.ParentReference, route *gatewayv1.HTTPRoute, gateway *gatewayv1.Gateway) bool {
	return ptr.Deref(ref.Group, gatewayv1.GroupName) == gatewayv1.GroupName &&
		ptr.Deref(ref.Kind, KindGateway) == KindGateway &&
		string(ref.Name) == gateway.Name &&
		string(ptr.Deref(ref.Namespace, gatewayv1.Namespace(route.Namespace))) == gateway.Namespace
}

func ownParentRefs(route *gatewayv1.HTTPRoute, gateway *gatewayv1.Gateway) []gatewayv1.ParentReference {
	var refs []gatewayv1.ParentReference
	for _, ref := range route.Spec.ParentRefs {
		if parentRefIsGateway(ref, route, gateway) {
			refs = append(refs, gatewayv1.ParentReference{
				Group:       ref.Group,
				Kind:        ref.Kind,
				Namespace:   ref.Namespace,
				Name:        ref.Name,
				SectionName: ref.SectionName,
				Port:        ref.Port,
			})
		}
	}
	if len(refs) == 0 {
		refs = append(refs, gatewayv1.ParentReference{Name: gatewayv1.ObjectName(gateway.Name)})
	}
	return refs
}

func parentRefsEqual(a, b gatewayv1.ParentReference, routeNamespace string) bool {
	return ptr.Deref(a.Group, gatewayv1.GroupName) == ptr.Deref(b.Group, gatewayv1.GroupName) &&
		ptr.Deref(a.Kind, KindGateway) == ptr.Deref(b.Kind, KindGateway) &&
		ptr.Deref(a.Namespace, gatewayv1.Namespace(routeNamespace)) == ptr.Deref(b.Namespace, gatewayv1.Namespace(routeNamespace)) &&
		a.Name == b.Name &&
		ptr.Equal(a.SectionName, b.SectionName) &&
		ptr.Equal(a.Port, b.Port)
}

func ownParentStatusIndex(route *gatewayv1.HTTPRoute, intended gatewayv1.ParentReference, controllerName string) int {
	for i, parent := range route.Status.Parents {
		if parent.ControllerName == gatewayv1.GatewayController(controllerName) &&
			parentRefsEqual(parent.ParentRef, intended, route.Namespace) {
			return i
		}
	}
	return -1
}

func prunedOwnParentStatuses(route *gatewayv1.HTTPRoute, gateway *gatewayv1.Gateway, controllerName string) bool {
	intended := ownParentRefs(route, gateway)
	pruned := false
	route.Status.Parents = slices.DeleteFunc(route.Status.Parents, func(parent gatewayv1.RouteParentStatus) bool {
		if parent.ControllerName != gatewayv1.GatewayController(controllerName) ||
			!parentRefIsGateway(parent.ParentRef, route, gateway) {
			return false
		}
		stale := !slices.ContainsFunc(intended, func(ref gatewayv1.ParentReference) bool {
			return parentRefsEqual(parent.ParentRef, ref, route.Namespace)
		})
		pruned = pruned || stale
		return stale
	})
	return pruned
}

func reportRouteConfigError(
	result *Result,
	upstreamClient client.Client,
	upstreamGateway *gatewayv1.Gateway,
	controllerName string,
	route *gatewayv1.HTTPRoute,
	configErr *routeConfigError,
) {
	condition := metav1.Condition{
		Type:               string(gatewayv1.RouteConditionResolvedRefs),
		Status:             metav1.ConditionFalse,
		Reason:             configErr.reason,
		Message:            configErr.message,
		ObservedGeneration: route.Generation,
	}
	changed := false
	for _, intended := range ownParentRefs(route, upstreamGateway) {
		index := ownParentStatusIndex(route, intended, controllerName)
		if index >= 0 {
			if apimeta.SetStatusCondition(&route.Status.Parents[index].Conditions, condition) {
				changed = true
			}
			continue
		}
		parent := gatewayv1.RouteParentStatus{
			ControllerName: gatewayv1.GatewayController(controllerName),
			ParentRef:      intended,
		}
		apimeta.SetStatusCondition(&parent.Conditions, condition)
		route.Status.Parents = append(route.Status.Parents, parent)
		changed = true
	}
	if prunedOwnParentStatuses(route, upstreamGateway, controllerName) {
		changed = true
	}
	if changed {
		result.AddStatusUpdate(upstreamClient, route)
	}
}

type unresolvedBackends struct {
	missing       []string
	refused       []string
	refusedSlices []string
	nonPublic     []string
	otherRefused  bool
}

func (u *unresolvedBackends) refuse(sliceKey string, refusal endpointRefusal) {
	u.refused = append(u.refused, fmt.Sprintf("%s: %s", sliceKey, refusal.message))
	u.refusedSlices = append(u.refusedSlices, sliceKey)
	if len(refusal.nonPublic) == 0 {
		u.otherRefused = true
		return
	}
	for _, entry := range refusal.nonPublic {
		if !slices.Contains(u.nonPublic, entry) {
			u.nonPublic = append(u.nonPublic, entry)
		}
	}
}

type endpointRefusal struct {
	message   string
	nonPublic []string
}

const (
	nonPublicBackendAddressPrefix    = "Backend address not public: "
	nonPublicBackendAddressSeparator = ". Refused EndpointSlices: "
)

func nonPublicBackendAddressMessage(nonPublic, sliceKeys []string) string {
	return nonPublicBackendAddressPrefix + strings.Join(nonPublic, "; ") + nonPublicBackendAddressSeparator + strings.Join(sliceKeys, ", ")
}

func nonPublicBackendAddressDetail(message string) (string, bool) {
	rest, ok := strings.CutPrefix(message, nonPublicBackendAddressPrefix)
	if !ok {
		return "", false
	}
	detail, _, ok := strings.Cut(rest, nonPublicBackendAddressSeparator)
	if !ok || detail == "" {
		return "", false
	}
	return detail, true
}

func (r *GatewayReconciler) refuseInternalEndpoints(
	ctx context.Context,
	upstreamClient client.Client,
	slice *discoveryv1.EndpointSlice,
) endpointRefusal {
	suffixes := r.Config.Gateway.PermittedInternalUpstreamHostSuffixes
	vouched := sets.New(connectorPlaceholderHost)
	if len(validation.ValidateEndpointSliceAddresses(slice, vouched, suffixes)) == 0 {
		return endpointRefusal{}
	}

	var interfaces networkingv1alpha.NetworkInterfaceList
	if err := upstreamClient.List(ctx, &interfaces, client.InNamespace(slice.Namespace)); err != nil {
		return endpointRefusal{message: fmt.Sprintf("failed listing network interfaces: %v", err)}
	}
	for i := range interfaces.Items {
		if !isServiceMember(&interfaces.Items[i]) {
			continue
		}
		vouched.Insert(interfaceBackhaulAddresses(&interfaces.Items[i])...)
	}

	errs := validation.ValidateEndpointSliceAddresses(slice, vouched, suffixes)
	if len(errs) == 0 {
		return endpointRefusal{}
	}
	refusal := endpointRefusal{message: errs.ToAggregate().Error()}
	for _, e := range errs {
		address := fmt.Sprint(e.BadValue)
		r, ok := addressrange.RefusedHost(address)
		if !ok {
			refusal.nonPublic = nil
			return refusal
		}
		refusal.nonPublic = append(refusal.nonPublic, fmt.Sprintf("%s is in the %s range", address, r.Name))
	}
	return refusal
}

func headlessService(namespace, name string, ports []corev1.ServicePort) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeClusterIP,
			ClusterIP:             clusterIPNone,
			Ports:                 ports,
			InternalTrafficPolicy: ptr.To(corev1.ServiceInternalTrafficPolicyCluster),
			TrafficDistribution:   ptr.To(corev1.ServiceTrafficDistributionPreferClose),
		},
	}
}

func serviceBackendRef(namespace, name string, backendRef gatewayv1.HTTPBackendRef) gatewayv1.HTTPBackendRef {
	return gatewayv1.HTTPBackendRef{
		BackendRef: gatewayv1.BackendRef{
			Weight: backendRef.Weight,
			BackendObjectReference: gatewayv1.BackendObjectReference{
				Group:     ptr.To(gatewayv1.Group("")),
				Namespace: ptr.To(gatewayv1.Namespace(namespace)),
				Kind:      ptr.To(gatewayv1.Kind(KindService)),
				Name:      gatewayv1.ObjectName(name),
				Port:      backendRef.Port,
			},
		},
		Filters: backendRef.Filters,
	}
}

// loadBalancerFromUpstreamRoute decodes the HTTPProxy load balancer choice
// the httpproxy controller encodes onto the upstream HTTPRoute it
// synthesizes (see LoadBalancerAnnotation), or returns nil if the route
// carries none — either because the owning HTTPProxy left it unset, or the
// route wasn't synthesized from an HTTPProxy at all.
func loadBalancerFromUpstreamRoute(upstreamRoute gatewayv1.HTTPRoute) (*envoygatewayv1alpha1.LoadBalancer, error) {
	encoded, ok := upstreamRoute.Annotations[LoadBalancerAnnotation]
	if !ok {
		return nil, nil
	}

	var lb networkingv1alpha.HTTPProxyLoadBalancer
	if err := json.Unmarshal([]byte(encoded), &lb); err != nil {
		return nil, fmt.Errorf("failed decoding %s annotation on httproute %q: %w", LoadBalancerAnnotation, upstreamRoute.Name, err)
	}

	envoyLoadBalancer := &envoygatewayv1alpha1.LoadBalancer{}
	switch lb.Type {
	case networkingv1alpha.HTTPProxyLoadBalancerTypeRoundRobin:
		envoyLoadBalancer.Type = envoygatewayv1alpha1.RoundRobinLoadBalancerType
	case networkingv1alpha.HTTPProxyLoadBalancerTypeRandom:
		envoyLoadBalancer.Type = envoygatewayv1alpha1.RandomLoadBalancerType
	case networkingv1alpha.HTTPProxyLoadBalancerTypeLeastRequest:
		envoyLoadBalancer.Type = envoygatewayv1alpha1.LeastRequestLoadBalancerType
	case networkingv1alpha.HTTPProxyLoadBalancerTypeConsistentHash:
		if lb.ConsistentHash == nil {
			return nil, fmt.Errorf("httproute %q: consistentHash is required when type is ConsistentHash", upstreamRoute.Name)
		}
		consistentHash := &envoygatewayv1alpha1.ConsistentHash{}
		switch lb.ConsistentHash.Type {
		case networkingv1alpha.HTTPProxyConsistentHashTypeSourceIP:
			consistentHash.Type = envoygatewayv1alpha1.SourceIPConsistentHashType
		case networkingv1alpha.HTTPProxyConsistentHashTypeHeader:
			if lb.ConsistentHash.Header == nil || *lb.ConsistentHash.Header == "" {
				return nil, fmt.Errorf("httproute %q: consistentHash.header is required when consistentHash.type is Header", upstreamRoute.Name)
			}
			// Headers (plural) is the non-deprecated form; a single-entry
			// list carries the same one-header hash our user-facing API
			// exposes.
			consistentHash.Type = envoygatewayv1alpha1.HeadersConsistentHashType
			consistentHash.Headers = []*envoygatewayv1alpha1.Header{{Name: *lb.ConsistentHash.Header}}
		default:
			return nil, fmt.Errorf("httproute %q: unsupported consistentHash type %q", upstreamRoute.Name, lb.ConsistentHash.Type)
		}
		envoyLoadBalancer.Type = envoygatewayv1alpha1.ConsistentHashLoadBalancerType
		envoyLoadBalancer.ConsistentHash = consistentHash
	default:
		return nil, fmt.Errorf("httproute %q: unsupported load balancer type %q", upstreamRoute.Name, lb.Type)
	}

	return envoyLoadBalancer, nil
}

// passiveHealthCheckFromUpstreamRoute decodes the HTTPProxy health check the
// httpproxy controller encodes onto the upstream HTTPRoute it synthesizes
// (see HealthCheckAnnotation). It returns nil when the route carries none,
// or when healthCheck is set without passive — active probes are not
// supported. Unset knobs take the Datum defaults (5 consecutive 5xx, 30s
// base ejection, 50% max ejected). AlwaysEjectOneEndpoint is forced on so
// a single-endpoint backend can actually be ejected.
func passiveHealthCheckFromUpstreamRoute(upstreamRoute gatewayv1.HTTPRoute) (*envoygatewayv1alpha1.PassiveHealthCheck, error) {
	encoded, ok := upstreamRoute.Annotations[HealthCheckAnnotation]
	if !ok {
		return nil, nil
	}

	var healthCheck networkingv1alpha.HTTPProxyHealthCheck
	if err := json.Unmarshal([]byte(encoded), &healthCheck); err != nil {
		return nil, fmt.Errorf("failed decoding %s annotation on httproute %q: %w", HealthCheckAnnotation, upstreamRoute.Name, err)
	}
	if healthCheck.Passive == nil {
		return nil, nil
	}

	passive := healthCheck.Passive
	consecutive := uint32(networkingv1alpha.DefaultPassiveConsecutive5xxErrors)
	if passive.Consecutive5xxErrors != nil {
		if *passive.Consecutive5xxErrors < 1 {
			return nil, fmt.Errorf("httproute %q: consecutive5xxErrors must be at least 1", upstreamRoute.Name)
		}
		consecutive = uint32(*passive.Consecutive5xxErrors)
	}
	baseEjection := networkingv1alpha.DefaultPassiveBaseEjectionTime
	if passive.BaseEjectionTime != nil {
		baseEjection = *passive.BaseEjectionTime
	}
	maxEjected := networkingv1alpha.DefaultPassiveMaxEjectionPercent
	if passive.MaxEjectionPercent != nil {
		if *passive.MaxEjectionPercent < 1 || *passive.MaxEjectionPercent > 100 {
			return nil, fmt.Errorf("httproute %q: maxEjectionPercent must be between 1 and 100, inclusive", upstreamRoute.Name)
		}
		maxEjected = *passive.MaxEjectionPercent
	}

	return &envoygatewayv1alpha1.PassiveHealthCheck{
		Consecutive5xxErrors:   ptr.To(consecutive),
		BaseEjectionTime:       ptr.To(baseEjection),
		MaxEjectionPercent:     ptr.To(maxEjected),
		AlwaysEjectOneEndpoint: ptr.To(true),
	}, nil
}

// backendTrafficPolicy builds the single BackendTrafficPolicy a route needs:
// the panic-threshold override for a networkService backend, the HTTPProxy's
// chosen load balancer algorithm, passive health checks, or any combination.
// Those live as sibling fields on the same Envoy Gateway ClusterSettings, and
// Envoy Gateway only expects one BackendTrafficPolicy per route/target, so
// they are merged into one object rather than created as competing policies.
//
// Panic mode exists because active health checking can be wrong at scale: below
// the 50% default Envoy ignores health and spreads load over every member
// rather than overload the few that still report healthy. A NetworkService's
// health is not probed but declared — compute writes HolderAvailable from the
// instance's own state — so zero healthy members is ground truth, not a
// measurement artifact, and forwarding to a member that has said it is not
// serving only buys the caller a connect timeout. With the threshold at zero
// Envoy fails the request straight away and reports it as having no healthy
// upstream, which is what the edge brands as an offline page.
//
// Envoy Gateway's policy API attaches BackendTrafficPolicy to routes and
// gateways, never to a backend, so the policy is route-scoped even though the
// panic-threshold intent is per-backend. Outlier detection is also
// cluster-scoped: maxEjectionPercent applies to each backend's endpoints, not
// across named backends as one pool. Panic threshold 0 still fail-closes when
// outlier detection has ejected every remaining member.
//
// The policy merges into a tenant's own BackendTrafficPolicy on the Gateway
// rather than replacing it. Envoy Gateway applies a route policy with no
// MergeType instead of the Gateway's, so without the merge a tenant's rate
// limit or circuit breaker silently stops applying the moment the load
// balancer gains a networkService backend, an algorithm or health checks. With
// no Gateway policy to merge into, Envoy Gateway applies this one as is. Where
// both set a field, this one wins.
func (r *GatewayReconciler) backendTrafficPolicy(
	ctx context.Context,
	upstreamRoute gatewayv1.HTTPRoute,
	downstreamGateway *gatewayv1.Gateway,
	downstreamStrategy downstreamclient.ResourceStrategy,
	networkServiceBackend bool,
	loadBalancer *envoygatewayv1alpha1.LoadBalancer,
	passiveHealthCheck *envoygatewayv1alpha1.PassiveHealthCheck,
) (*envoygatewayv1alpha1.BackendTrafficPolicy, error) {
	downstreamRouteMeta, err := downstreamStrategy.ObjectMetaFromUpstreamObject(ctx, &upstreamRoute)
	if err != nil {
		return nil, fmt.Errorf("failed to get downstream httproute object metadata: %w", err)
	}

	clusterSettings := envoygatewayv1alpha1.ClusterSettings{
		LoadBalancer: loadBalancer,
	}
	if networkServiceBackend || passiveHealthCheck != nil {
		healthCheck := &envoygatewayv1alpha1.HealthCheck{
			Passive: passiveHealthCheck,
		}
		if networkServiceBackend {
			healthCheck.PanicThreshold = ptr.To(uint32(0))
		}
		clusterSettings.HealthCheck = healthCheck
	}

	return &envoygatewayv1alpha1.BackendTrafficPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: downstreamGateway.Namespace,
			Name:      routeBackendTrafficPolicyName(upstreamRoute.UID),
		},
		Spec: envoygatewayv1alpha1.BackendTrafficPolicySpec{
			PolicyTargetReferences: envoygatewayv1alpha1.PolicyTargetReferences{
				TargetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{{
					LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{
						Group: gatewayv1.GroupName,
						Kind:  KindHTTPRoute,
						Name:  gatewayv1.ObjectName(downstreamRouteMeta.Name),
					},
				}},
			},
			MergeType:       ptr.To(envoygatewayv1alpha1.StrategicMerge),
			ClusterSettings: clusterSettings,
		},
	}, nil
}

func routeBackendTrafficPolicyName(routeUID types.UID) string {
	return fmt.Sprintf("route-%s-panic-threshold", routeUID)
}

// passThroughVPCPodBackendRef names the downstream-native EndpointSlice
// galactic-cni (#854) publishes for a VPC pod, whether or not it exists yet,
// and passes the backendRef through to it unmodified — no synthesized Service,
// no owner reference, no finalizer. This object was never replicated from upstream (unlike every
// other resource this controller manages downstream), so its lifecycle is
// left entirely to galactic-cni: it comes and goes with the pod, and this
// controller neither owns nor garbage-collects it.
//
// TODO(#856): this assumes galactic-cni publishes the EndpointSlice into the
// same mapped downstream namespace this controller already computes
// (downstreamGateway.Namespace) under the same name the upstream backendRef
// carries. Neither assumption is confirmed with #854 — revisit once its
// implementation lands.
func passThroughVPCPodBackendRef(downstreamNamespace string, backendRef gatewayv1.HTTPBackendRef) gatewayv1.HTTPBackendRef {
	return gatewayv1.HTTPBackendRef{
		BackendRef: gatewayv1.BackendRef{
			Weight: backendRef.Weight,
			BackendObjectReference: gatewayv1.BackendObjectReference{
				Group:     ptr.To(gatewayv1.Group(discoveryv1.GroupName)),
				Kind:      ptr.To(gatewayv1.Kind(KindEndpointSlice)),
				Namespace: ptr.To(gatewayv1.Namespace(downstreamNamespace)),
				Name:      backendRef.Name,
				Port:      backendRef.Port,
			},
		},
		Filters: backendRef.Filters,
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *GatewayReconciler) SetupWithManager(mgr mcmanager.Manager) error {
	r.mgr = mgr
	if r.routing == nil {
		r.routing = newRoutingObserver()
	}
	ownership := downstreamclient.NewEventOwnership(mgr, r.Config.DownstreamResourceManagement.EventOwnership)

	if r.Config.Gateway.PreciseEndpointSliceMapping {
		if err := addHTTPRouteIndexers(context.Background(), mgr); err != nil {
			return err
		}
	}

	if r.Config.Gateway.CertificateService.Enabled {
		if err := r.DownstreamCluster.GetFieldIndexer().IndexField(
			context.Background(),
			&corev1.ConfigMap{},
			hostnameClaimAncestorIndex,
			hostnameClaimAncestorIndexFunc(r.Config.Gateway.DownstreamHostnameAccountingNamespace),
		); err != nil {
			return fmt.Errorf("failed to index hostname claims: %w", err)
		}
	}

	if err := r.DownstreamCluster.GetFieldIndexer().IndexField(
		context.Background(),
		&gatewayv1.Gateway{},
		awaitingHostnameClaimIndex,
		awaitingHostnameClaimIndexFunc,
	); err != nil {
		return fmt.Errorf("failed to index gateways awaiting a hostname claim: %w", err)
	}

	releasedHostnameClaimSource, _, err := mcsource.TypedKind(
		&corev1.ConfigMap{},
		r.listGatewaysAwaitingHostnameClaim,
		hostnameClaimReleasePredicate(r.Config.Gateway.DownstreamHostnameAccountingNamespace),
	).ForCluster("", r.DownstreamCluster)
	if err != nil {
		return fmt.Errorf("failed to watch released hostname claims: %w", err)
	}

	downstreamGatewaySource := mcsource.TypedKind(
		&gatewayv1.Gateway{},
		downstreamclient.TypedEnqueueRequestForUpstreamOwner[*gatewayv1.Gateway](&gatewayv1.Gateway{}),
		downstreamclient.OwnedByReplica[*gatewayv1.Gateway](ownership, r.DownstreamCluster.GetClient(), "gateway"),
	)

	downstreamGatewayClusterSource, _, _ := downstreamGatewaySource.ForCluster("", r.DownstreamCluster)

	downstreamHTTPRouteSource := mcsource.Kind(
		&gatewayv1.HTTPRoute{},
		r.listGatewaysAttachedByDownstreamHTTPRoute,
		downstreamclient.OwnedByReplica[*gatewayv1.HTTPRoute](ownership, r.DownstreamCluster.GetClient(), "gateway"),
	)

	downstreamHTTPRouteClusterSource, _, _ := downstreamHTTPRouteSource.ForCluster("", r.DownstreamCluster)

	downstreamCertificateSource := mcsource.TypedKind(
		&cmv1.Certificate{},
		downstreamclient.TypedEnqueueRequestForUpstreamOwner[*cmv1.Certificate](&gatewayv1.Gateway{}),
		downstreamclient.OwnedByReplica[*cmv1.Certificate](ownership, r.DownstreamCluster.GetClient(), "gateway"),
	)

	downstreamCertificateClusterSource, _, _ := downstreamCertificateSource.ForCluster("", r.DownstreamCluster)

	endpointSliceMappers := r.endpointSliceMappers()

	// A CNI-published EndpointSlice carries no owner labels of this operator,
	// so it maps to Gateways through the downstream routes that name it.
	downstreamVPCPodEndpointSliceSource := mcsource.Kind(
		&discoveryv1.EndpointSlice{},
		downstreamclient.OwnedRequestsOnlyFunc(ownership, "gateway", endpointSliceMappers.vpcPod),
		append(
			[]predicate.TypedPredicate[*discoveryv1.EndpointSlice]{
				downstreamclient.OwnedByReplica[*discoveryv1.EndpointSlice](ownership, r.DownstreamCluster.GetClient(), "gateway"),
			},
			endpointSliceMappers.vpcPodPredicates...,
		)...,
	)

	downstreamVPCPodEndpointSliceClusterSource, _, _ := downstreamVPCPodEndpointSliceSource.ForCluster("", r.DownstreamCluster)

	builder := mcbuilder.ControllerManagedBy(mgr).
		For(&gatewayv1.Gateway{}).
		Watches(
			&gatewayv1.HTTPRoute{},
			mchandler.EnqueueRequestsFromMapFunc(r.listGatewaysAttachedByHTTPRoute),
		).
		Watches(
			&discoveryv1.EndpointSlice{},
			endpointSliceMappers.upstream,
		).
		Watches(
			&networkingv1alpha.Domain{},
			r.listGatewaysForDomainFunc,
		).
		Watches(
			&envoygatewayv1alpha1.HTTPRouteFilter{},
			r.listGatewaysForHTTPRouteFilterFunc,
		).
		WatchesRawSource(downstreamGatewayClusterSource).
		WatchesRawSource(downstreamHTTPRouteClusterSource).
		WatchesRawSource(downstreamCertificateClusterSource).
		WatchesRawSource(downstreamVPCPodEndpointSliceClusterSource).
		WatchesRawSource(releasedHostnameClaimSource)

	if r.Config.Gateway.EnableDNSIntegration {
		builder = r.watchDNSZones(builder).
			Watches(
				&dnsv1alpha1.DNSRecordSet{},
				r.listGatewaysForDNSRecordSetFunc,
			)
	}

	if r.Config.Gateway.CertificateService.Enabled {
		builder = builder.Watches(
			&certificatesv1alpha1.TLSCertificate{},
			r.listGatewaysForTLSCertificateFunc,
		)
	}

	return builder.
		WithOptions(controller.TypedOptions[mcreconcile.Request]{
			MaxConcurrentReconciles: r.Config.Gateway.MaxConcurrentReconciles,
		}).
		Named(gatewayControllerName).Complete(r)
}

// listGatewaysAttachedByHTTPRoute is a watch predicate which finds all Gateways mentioned
// in HTTPRoutes' Parents field.
func (r *GatewayReconciler) listGatewaysAttachedByHTTPRoute(ctx context.Context, obj client.Object) []ctrl.Request {
	logger := log.FromContext(ctx)

	httpRoute, ok := obj.(*gatewayv1.HTTPRoute)
	if !ok {
		logger.Error(
			fmt.Errorf("unexpected object type"),
			"HTTPRoute watch predicate received unexpected object type",
			"expected", "*gatewayapi.HTTPRoute", "found", fmt.Sprintf("%T", obj),
		)
		return nil
	}

	var reqs []ctrl.Request

	for _, parentRef := range httpRoute.Spec.ParentRefs {
		if ptr.Deref(parentRef.Group, gatewayv1.GroupName) == gatewayv1.GroupName &&
			ptr.Deref(parentRef.Kind, KindGateway) == KindGateway {
			reqs = append(reqs, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Namespace: string(ptr.Deref(parentRef.Namespace, gatewayv1.Namespace(httpRoute.Namespace))),
					Name:      string(parentRef.Name),
				},
			})
		}
	}

	return reqs
}

// listGatewaysAttachedByDownstreamHTTPRoute enqueues reconciliation requests for Gateways
// referenced by a downstream HTTPRoute's ParentRefs.
func (r *GatewayReconciler) listGatewaysAttachedByDownstreamHTTPRoute(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[*gatewayv1.HTTPRoute, mcreconcile.Request] {
	return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, httpRoute *gatewayv1.HTTPRoute) []mcreconcile.Request {
		logger := log.FromContext(ctx)
		logger.Info("enqueueing upstream gateway for downstream httproute", jsonKeyName, httpRoute.Name)

		return upstreamGatewaysForDownstreamHTTPRoute(httpRoute)
	})
}

// upstreamGatewaysForDownstreamHTTPRoute returns a request for each upstream
// Gateway a downstream HTTPRoute's ParentRefs name, in the upstream cluster and
// namespace its owner labels record. A route without the cluster label maps to
// nothing.
func upstreamGatewaysForDownstreamHTTPRoute(httpRoute *gatewayv1.HTTPRoute) []mcreconcile.Request {
	clusterLabel, ok := httpRoute.Labels[downstreamclient.UpstreamOwnerClusterNameLabel]
	if !ok {
		return nil
	}

	var reqs []mcreconcile.Request
	for _, parentRef := range httpRoute.Spec.ParentRefs {
		reqs = append(reqs, mcreconcile.Request{
			Request: ctrl.Request{
				NamespacedName: types.NamespacedName{
					Namespace: httpRoute.Labels[downstreamclient.UpstreamOwnerNamespaceLabel],
					Name:      string(parentRef.Name),
				},
			},
			ClusterName: multicluster.ClusterName(downstreamclient.UpstreamClusterNameFromLabel(clusterLabel)),
		})
	}
	return reqs
}

type gatewayEndpointSliceMappers struct {
	vpcPod           mchandler.TypedEventHandlerFunc[*discoveryv1.EndpointSlice, mcreconcile.Request]
	vpcPodPredicates []predicate.TypedPredicate[*discoveryv1.EndpointSlice]
	upstream         mchandler.TypedEventHandlerFunc[client.Object, mcreconcile.Request]
}

func (r *GatewayReconciler) endpointSliceMappers() gatewayEndpointSliceMappers {
	if !r.Config.Gateway.PreciseEndpointSliceMapping {
		return gatewayEndpointSliceMappers{
			vpcPod:   r.listGatewaysForDownstreamVPCPodEndpointSlice,
			upstream: r.listGatewaysForEndpointSliceFuncUnindexed,
		}
	}

	return gatewayEndpointSliceMappers{
		vpcPod:           r.listGatewaysForDownstreamVPCPodEndpointSliceByProject,
		vpcPodPredicates: []predicate.TypedPredicate[*discoveryv1.EndpointSlice]{vpcPodEndpointSliceRoutingChanged()},
		upstream:         r.listGatewaysForEndpointSliceFunc,
	}
}

func (r *GatewayReconciler) listGatewaysForDownstreamVPCPodEndpointSliceByProject(_ multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[*discoveryv1.EndpointSlice, mcreconcile.Request] {
	return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, endpointSlice *discoveryv1.EndpointSlice) []mcreconcile.Request {
		if _, ok := endpointSlice.Labels[VPCPodTenantIDLabel]; !ok {
			return nil
		}

		clusterLabel := endpointSlice.Labels[downstreamclient.UpstreamOwnerClusterNameLabel]
		upstreamNamespace := endpointSlice.Labels[downstreamclient.UpstreamOwnerNamespaceLabel]
		if clusterLabel == "" || upstreamNamespace == "" {
			return gatewaysForDownstreamVPCPodEndpointSlice(ctx, cl, endpointSlice)
		}

		backendName := endpointSlice.Annotations[VPCEndpointSliceSourceNameAnnotation]
		if backendName == "" {
			backendName = endpointSlice.Name
		}

		clusterName := multicluster.ClusterName(downstreamclient.UpstreamClusterNameFromLabel(clusterLabel))
		projectCluster, err := r.mgr.GetCluster(ctx, clusterName)
		if err != nil {
			log.FromContext(ctx).V(1).Info("skipping vpcPod endpointslice for unavailable project cluster",
				"cluster", clusterName, "endpointslice", client.ObjectKeyFromObject(endpointSlice), "error", err.Error())
			return nil
		}

		return gatewayRequestsForEndpointSliceBackend(ctx, projectCluster.GetClient(), clusterName, upstreamNamespace, backendName)
	})
}

func vpcPodEndpointSliceRoutingChanged() predicate.TypedPredicate[*discoveryv1.EndpointSlice] {
	return predicate.TypedFuncs[*discoveryv1.EndpointSlice]{
		UpdateFunc: func(e event.TypedUpdateEvent[*discoveryv1.EndpointSlice]) bool {
			return !equality.Semantic.DeepEqual(withoutEndpointConditions(e.ObjectOld), withoutEndpointConditions(e.ObjectNew))
		},
	}
}

func withoutEndpointConditions(s *discoveryv1.EndpointSlice) map[string]any {
	endpoints := make([]discoveryv1.Endpoint, len(s.Endpoints))
	for i, ep := range s.Endpoints {
		ep.Conditions = discoveryv1.EndpointConditions{}
		endpoints[i] = ep
	}
	return map[string]any{
		"labels":      s.Labels,
		"annotations": s.Annotations,
		"addressType": s.AddressType,
		"ports":       s.Ports,
		"endpoints":   endpoints,
	}
}

func gatewayRequestsForEndpointSliceBackend(
	ctx context.Context,
	cl client.Reader,
	clusterName multicluster.ClusterName,
	namespace, name string,
) []mcreconcile.Request {
	var httpRoutes gatewayv1.HTTPRouteList
	if err := cl.List(ctx, &httpRoutes, client.MatchingFields{
		httpRouteEndpointSliceBackendIndex: endpointSliceBackendIndexKey(namespace, name),
	}); err != nil {
		log.FromContext(ctx).Error(err, "failed to list HTTPRoutes for endpointslice", "cluster", clusterName, "namespace", namespace, "name", name)
		return nil
	}

	seen := sets.New[types.NamespacedName]()
	var requests []mcreconcile.Request
	for _, route := range httpRoutes.Items {
		for _, parentRef := range route.Spec.ParentRefs {
			if ptr.Deref(parentRef.Group, gatewayv1.GroupName) != gatewayv1.GroupName ||
				ptr.Deref(parentRef.Kind, KindGateway) != KindGateway {
				continue
			}
			key := types.NamespacedName{
				Namespace: string(ptr.Deref(parentRef.Namespace, gatewayv1.Namespace(route.Namespace))),
				Name:      string(parentRef.Name),
			}
			if seen.Has(key) {
				continue
			}
			seen.Insert(key)
			requests = append(requests, mcreconcile.Request{
				ClusterName: clusterName,
				Request:     reconcile.Request{NamespacedName: key},
			})
		}
	}

	return requests
}

// listGatewaysForEndpointSliceFunc creates an event handler that watches EndpointSlice changes
// and determines which Gateways need to be reconciled as a result of those changes.
//
// This function implements the watch pattern for EndpointSlice resources in multi-cluster scenarios.
// When an EndpointSlice changes (created, updated, or deleted), this handler:
//
//  1. Looks up, through an index, the HTTPRoutes in the cluster that reference the changed EndpointSlice
//     as a backend (via BackendRefs with Kind=EndpointSlice)
//  2. For each matching HTTPRoute, identifies the parent Gateways referenced in ParentRefs
//  3. Returns reconcile requests for those Gateways so they can update their configuration
//
// This ensures that Gateway resources are automatically updated when their backend EndpointSlices
// change, maintaining proper traffic routing and load balancing.
func (r *GatewayReconciler) listGatewaysForEndpointSliceFunc(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
	return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
		endpointSlice := obj.(*discoveryv1.EndpointSlice)
		return gatewayRequestsForEndpointSliceBackend(ctx, cl.GetClient(), clusterName, endpointSlice.Namespace, endpointSlice.Name)
	})
}

// listGatewaysForDownstreamVPCPodEndpointSlice enqueues the upstream Gateways
// whose downstream HTTPRoutes name a changed VPC pod EndpointSlice: only they
// read it, through passThroughVPCPodBackendRef. The routes come from the
// downstream HTTPRoute source's cache.
//
// A Gateway whose reconcile failed before its route named the slice is not
// enqueued here; its error backoff retries it.
func (r *GatewayReconciler) listGatewaysForDownstreamVPCPodEndpointSlice(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[*discoveryv1.EndpointSlice, mcreconcile.Request] {
	return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, endpointSlice *discoveryv1.EndpointSlice) []mcreconcile.Request {
		return gatewaysForDownstreamVPCPodEndpointSlice(ctx, cl, endpointSlice)
	})
}

func gatewaysForDownstreamVPCPodEndpointSlice(ctx context.Context, cl cluster.Cluster, endpointSlice *discoveryv1.EndpointSlice) []mcreconcile.Request {
	if _, ok := endpointSlice.Labels[VPCPodTenantIDLabel]; !ok {
		return nil
	}

	logger := log.FromContext(ctx)

	var downstreamRoutes gatewayv1.HTTPRouteList
	if err := cl.GetClient().List(ctx, &downstreamRoutes, client.InNamespace(endpointSlice.Namespace)); err != nil {
		logger.Error(err, "failed to list downstream httproutes for vpcPod endpointslice")
		return nil
	}

	var reqs []mcreconcile.Request
	for i := range downstreamRoutes.Items {
		route := &downstreamRoutes.Items[i]
		if routeNamesEndpointSlice(route, endpointSlice) {
			reqs = append(reqs, upstreamGatewaysForDownstreamHTTPRoute(route)...)
		}
	}

	return reqs
}

// routeNamesEndpointSlice reports whether any of a route's backendRefs names
// the EndpointSlice directly.
func routeNamesEndpointSlice(route *gatewayv1.HTTPRoute, endpointSlice *discoveryv1.EndpointSlice) bool {
	for _, rule := range route.Spec.Rules {
		for _, backendRef := range rule.BackendRefs {
			if ptr.Deref(backendRef.Group, "") != discoveryv1.GroupName ||
				ptr.Deref(backendRef.Kind, "") != KindEndpointSlice {
				continue
			}
			namespace := string(ptr.Deref(backendRef.Namespace, gatewayv1.Namespace(route.Namespace)))
			if namespace == endpointSlice.Namespace && string(backendRef.Name) == endpointSlice.Name {
				return true
			}
		}
	}
	return false
}

func hostnameClaimReleasePredicate(namespace string) predicate.TypedPredicate[*corev1.ConfigMap] {
	return predicate.TypedFuncs[*corev1.ConfigMap]{
		CreateFunc:  func(event.TypedCreateEvent[*corev1.ConfigMap]) bool { return false },
		UpdateFunc:  func(event.TypedUpdateEvent[*corev1.ConfigMap]) bool { return false },
		GenericFunc: func(event.TypedGenericEvent[*corev1.ConfigMap]) bool { return false },
		DeleteFunc: func(e event.TypedDeleteEvent[*corev1.ConfigMap]) bool {
			return isHostnameClaim(e.Object, namespace)
		},
	}
}

func (r *GatewayReconciler) listGatewaysAwaitingHostnameClaim(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[*corev1.ConfigMap, mcreconcile.Request] {
	return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, _ *corev1.ConfigMap) []mcreconcile.Request {
		var awaiting gatewayv1.GatewayList
		if err := cl.GetClient().List(ctx, &awaiting, client.MatchingFields{awaitingHostnameClaimIndex: awaitingHostnameClaimValue}); err != nil {
			log.FromContext(ctx).Error(err, "failed to list gateways awaiting a hostname claim")
			return nil
		}

		reqs := make([]mcreconcile.Request, 0, len(awaiting.Items))
		for i := range awaiting.Items {
			reqs = append(reqs, downstreamclient.UpstreamOwnerRequest(&awaiting.Items[i]))
		}
		return reqs
	})
}

func (r *GatewayReconciler) listGatewaysForEndpointSliceFuncUnindexed(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
	return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
		endpointSlice := obj.(*discoveryv1.EndpointSlice)
		logger := log.FromContext(ctx)

		var httpRoutes gatewayv1.HTTPRouteList
		if err := cl.GetClient().List(ctx, &httpRoutes); err != nil {
			logger.Error(err, "failed to list HTTPRoutes")
			return nil
		}

		var requests []mcreconcile.Request

		for _, route := range httpRoutes.Items {
			for _, rule := range route.Spec.Rules {
				for _, backendRef := range rule.BackendRefs {
					if ptr.Deref(backendRef.Kind, "") == KindEndpointSlice {
						backendNamespace := string(ptr.Deref(backendRef.Namespace, gatewayv1.Namespace(route.Namespace)))

						if backendNamespace == endpointSlice.Namespace && string(backendRef.Name) == endpointSlice.Name {
							for _, parentRef := range route.Spec.ParentRefs {
								if ptr.Deref(parentRef.Group, gatewayv1.GroupName) == gatewayv1.GroupName &&
									ptr.Deref(parentRef.Kind, KindGateway) == KindGateway {
									gatewayNamespace := string(ptr.Deref(parentRef.Namespace, gatewayv1.Namespace(route.Namespace)))

									requests = append(requests, mcreconcile.Request{
										ClusterName: clusterName,
										Request: reconcile.Request{
											NamespacedName: types.NamespacedName{
												Namespace: gatewayNamespace,
												Name:      string(parentRef.Name),
											},
										},
									})
								}
							}
						}
					}
				}
			}
		}

		return requests
	})
}

func (r *GatewayReconciler) listGatewaysForDomainFunc(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
	return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
		domain := obj.(*networkingv1alpha.Domain)

		// Only enqueue if the domain is verified
		if !apimeta.IsStatusConditionTrue(domain.Status.Conditions, networkingv1alpha.DomainConditionVerified) {
			return nil
		}

		return listGatewaysCoveredByDomain(ctx, cl.GetClient(), clusterName, domain.Namespace, domain.Spec.DomainName)
	})
}

// listGatewaysCoveredByDomain returns a request for each Gateway in namespace
// with a listener hostname that domainName covers: the name itself or a name
// under it.
func listGatewaysCoveredByDomain(
	ctx context.Context,
	c client.Client,
	clusterName multicluster.ClusterName,
	namespace, domainName string,
) []mcreconcile.Request {
	var gatewayList gatewayv1.GatewayList
	if err := c.List(ctx, &gatewayList, client.InNamespace(namespace)); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Gateways", "domain", domainName)
		return nil
	}

	var requests []mcreconcile.Request
	for i := range gatewayList.Items {
		if gatewayHasHostnameUnder(&gatewayList.Items[i], domainName) {
			requests = append(requests, mcreconcile.Request{
				ClusterName: clusterName,
				Request:     reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&gatewayList.Items[i])},
			})
		}
	}
	return requests
}

func gatewayHasHostnameUnder(gateway *gatewayv1.Gateway, domainName string) bool {
	for _, l := range gateway.Spec.Listeners {
		if l.Hostname != nil && domainCoversHostname(domainName, string(*l.Hostname)) {
			return true
		}
	}
	return false
}

func (r *GatewayReconciler) listGatewaysForHTTPRouteFilterFunc(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
	return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
		httpRouteFilter := obj.(*envoygatewayv1alpha1.HTTPRouteFilter)

		logger := log.FromContext(ctx)

		var httpRoutes gatewayv1.HTTPRouteList
		if err := cl.GetClient().List(ctx, &httpRoutes, client.InNamespace(httpRouteFilter.Namespace)); err != nil {
			logger.Error(err, "failed to list HTTPRoutes")
			return nil
		}

		var requests []mcreconcile.Request

		for _, route := range httpRoutes.Items {
			for _, rule := range route.Spec.Rules {
				for _, backendRef := range rule.BackendRefs {
					for _, filter := range backendRef.Filters {
						if filter.ExtensionRef != nil &&
							filter.ExtensionRef.Group == envoygatewayv1alpha1.GroupName &&
							filter.ExtensionRef.Kind == envoygatewayv1alpha1.KindHTTPRouteFilter &&
							string(filter.ExtensionRef.Name) == httpRouteFilter.Name {
							for _, parentRef := range route.Spec.ParentRefs {
								if ptr.Deref(parentRef.Group, gatewayv1.GroupName) == gatewayv1.GroupName &&
									ptr.Deref(parentRef.Kind, KindGateway) == KindGateway {
									gatewayNamespace := string(ptr.Deref(parentRef.Namespace, gatewayv1.Namespace(route.Namespace)))

									requests = append(requests, mcreconcile.Request{
										ClusterName: clusterName,
										Request: reconcile.Request{
											NamespacedName: types.NamespacedName{
												Namespace: gatewayNamespace,
												Name:      string(parentRef.Name),
											},
										},
									})
								}
							}
						}
					}
				}
			}
		}

		return requests
	})
}
