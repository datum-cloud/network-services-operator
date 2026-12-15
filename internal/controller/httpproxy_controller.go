// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	envoygatewayv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"
	mcsource "sigs.k8s.io/multicluster-runtime/pkg/source"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	networkingv1alpha1 "go.datum.net/network-services-operator/api/v1alpha1"
	certificatesv1alpha1 "go.datum.net/network-services-operator/internal/certificates/v1alpha1"
	"go.datum.net/network-services-operator/internal/config"
	downstreamclient "go.datum.net/network-services-operator/internal/downstreamclient"
	conditionutil "go.datum.net/network-services-operator/internal/util/condition"
	"go.datum.net/network-services-operator/internal/util/finalizer"
	gatewayutil "go.datum.net/network-services-operator/internal/util/gateway"
	"go.datum.net/network-services-operator/internal/util/resourcename"
	"go.datum.net/network-services-operator/internal/util/status"
	"go.datum.net/network-services-operator/internal/validation"
	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"
)

// HTTPProxyReconciler reconciles a HTTPProxy object
type HTTPProxyReconciler struct {
	mgr    mcmanager.Manager
	Config config.NetworkServicesOperator

	DownstreamCluster cluster.Cluster

	routing *routingObserver

	backendAddresses *backendAddressObserver
}

type desiredHTTPProxyResources struct {
	gateway          *gatewayv1.Gateway
	httpRoute        *gatewayv1.HTTPRoute
	endpointSlices   []*discoveryv1.EndpointSlice
	httpRouteFilters []*envoygatewayv1alpha1.HTTPRouteFilter

	// partialProgramming is set when the resources were built, and can be
	// programmed, but do not carry everything the spec asked for.
	partialProgramming *partialProgramming
}

type partialProgramming struct {
	reason  string
	message string
}

// errInstanceBackendNotFound is returned by collectDesiredResources when an
// instance backend references an EndpointSlice that doesn't exist. Reconcile
// detects it with errors.As and surfaces a Programmed=False condition
// instead of a generic requeue.
type errInstanceBackendNotFound struct {
	name string
}

func (e *errInstanceBackendNotFound) Error() string {
	return fmt.Sprintf("referenced EndpointSlice %q not found", e.name)
}

// collectDesiredResourcesErrorResult turns a collectDesiredResources error
// into the (Result, error) Reconcile should return, or done=false if err is
// nil and Reconcile should keep going. An instance backend referencing a
// missing EndpointSlice gets its own Programmed=False condition and a short
// requeue (the referenced pod may simply not have started yet) instead of a
// bare generic requeue. Kept out of Reconcile as a single call so adding
// this case doesn't grow Reconcile's own cyclomatic complexity.
func collectDesiredResourcesErrorResult(err error, programmedCondition *metav1.Condition) (result ctrl.Result, retErr error, done bool) {
	if err == nil {
		return ctrl.Result{}, nil, false
	}

	var notFound *errInstanceBackendNotFound
	if errors.As(err, &notFound) {
		programmedCondition.Status = metav1.ConditionFalse
		programmedCondition.Reason = networkingv1alpha.HTTPProxyReasonInstanceBackendNotFound
		programmedCondition.Message = fmt.Sprintf("The HTTPProxy cannot be programmed: %s", notFound.Error())
		return ctrl.Result{RequeueAfter: retryAfterConflict}, nil, true
	}

	var serviceNotFound *errNetworkServiceBackendNotFound
	if errors.As(err, &serviceNotFound) {
		programmedCondition.Status = metav1.ConditionFalse
		programmedCondition.Reason = networkingv1alpha.HTTPProxyReasonNetworkServiceBackendNotFound
		programmedCondition.Message = fmt.Sprintf("The HTTPProxy cannot be programmed: %s", serviceNotFound.Error())
		return ctrl.Result{RequeueAfter: retryAfterConflict}, nil, true
	}

	var unsupportedRange *errNetworkServiceBackendUnsupportedRange
	if errors.As(err, &unsupportedRange) {
		programmedCondition.Status = metav1.ConditionFalse
		programmedCondition.Reason = "UnsupportedBackendPortRange"
		programmedCondition.Message = unsupportedRange.Error()
		return ctrl.Result{RequeueAfter: retryAfterInvalid}, nil, true
	}

	var unsupportedProtocol *errNetworkServiceBackendUnsupportedProtocol
	if errors.As(err, &unsupportedProtocol) {
		programmedCondition.Status = metav1.ConditionFalse
		programmedCondition.Reason = networkingv1alpha.HTTPProxyReasonUnsupportedBackendProtocol
		programmedCondition.Message = unsupportedProtocol.Error()
		return ctrl.Result{RequeueAfter: retryAfterInvalid}, nil, true
	}

	// The reason stays Pending rather than becoming Invalid: a collect
	// failure can as easily be a read that succeeds on retry as a permanent
	// configuration problem, and the reason should not claim to know which.
	return ctrl.Result{}, fmt.Errorf("failed to collect desired resources: %w", err), true
}

const (
	httpProxyControllerName = "httpproxy"
	httpProxyFinalizer      = "networking.datumapis.com/httpproxy-cleanup"
)

const retryAfterInvalid = 5 * time.Minute
const connectorPlaceholderHost = "connector.local"
const connectorOfflineFilterPrefix = "connector-offline"

// BackendCertHostnameAnnotation is set on the upstream EndpointSlice by the
// HTTPProxy controller to record the hostname expected on the backend's TLS
// certificate. The gateway controller reads it when building a
// BackendTLSPolicy so SAN validation continues to target the real backend
// FQDN even when URLRewrite.Hostname has been redirected to a user-supplied
// Host header override.
const BackendCertHostnameAnnotation = "networking.datumapis.com/backend-cert-hostname"

// LoadBalancerAnnotation carries an HTTPProxy's spec.loadBalancer, JSON
// encoded, on the upstream HTTPRoute this controller synthesizes. The
// gateway controller reads it back off that HTTPRoute to build the
// downstream BackendTrafficPolicy, since load balancing policy must target
// the downstream/dataplane cluster this (upstream-only) controller has no
// access to.
const LoadBalancerAnnotation = "networking.datumapis.com/load-balancer"

// HealthCheckAnnotation carries an HTTPProxy's spec.healthCheck, JSON
// encoded, on the upstream HTTPRoute this controller synthesizes. The
// gateway controller reads it back off that HTTPRoute to build the
// downstream BackendTrafficPolicy, since health-check policy must target
// the downstream/dataplane cluster this (upstream-only) controller has no
// access to.
const HealthCheckAnnotation = "networking.datumapis.com/health-check"

const (
	SchemeHTTP  = "http"
	SchemeHTTPS = "https"

	DefaultHTTPPort  = 80
	DefaultHTTPSPort = 443
)

// +kubebuilder:rbac:groups=networking.datumapis.com,resources=httpproxies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=httpproxies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=httpproxies/finalizers,verbs=update
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=connectors,verbs=get;list;watch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=networkservices,verbs=get;list;watch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=networkinterfaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.envoyproxy.io,resources=httproutefilters,verbs=get;list;watch;create;update;patch;delete
// HTTPProxy controller reads cert-manager Certificate resources in the downstream cluster for status; ensure downstream role has cert-manager.io/certificates get;list;watch.

func (r *HTTPProxyReconciler) Reconcile(ctx context.Context, req mcreconcile.Request) (_ ctrl.Result, err error) {
	logger := log.FromContext(ctx, "cluster", req.ClusterName)
	ctx = log.IntoContext(ctx, logger)

	cl, err := r.mgr.GetCluster(ctx, req.ClusterName)
	if err != nil {
		return ctrl.Result{}, err
	}

	var httpProxy networkingv1alpha.HTTPProxy
	if err := cl.GetClient().Get(ctx, req.NamespacedName, &httpProxy); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !httpProxy.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&httpProxy, httpProxyFinalizer) {
			if err := r.cleanupDownstreamAnchor(ctx, cl.GetClient(), string(req.ClusterName), &httpProxy); err != nil {
				return ctrl.Result{}, err
			}
			return removeFinalizer(ctx, cl, &httpProxy, httpProxyFinalizer, fieldOwner(httpProxyControllerName))
		}
		return ctrl.Result{}, nil
	}

	logger.V(1).Info("reconciling httpproxy")
	defer logger.V(1).Info("reconcile complete")

	httpProxyCopy := httpProxy.DeepCopy()

	acceptedCondition := &metav1.Condition{
		Type:               networkingv1alpha.HTTPProxyConditionAccepted,
		Status:             metav1.ConditionFalse,
		Reason:             networkingv1alpha.HTTPProxyReasonPending,
		ObservedGeneration: httpProxy.Generation,
		Message:            "The HTTPProxy has not been scheduled",
	}

	programmedCondition := &metav1.Condition{
		Type:               networkingv1alpha.HTTPProxyConditionProgrammed,
		Status:             metav1.ConditionFalse,
		Reason:             networkingv1alpha.HTTPProxyReasonPending,
		ObservedGeneration: httpProxy.Generation,
		Message:            "The HTTPProxy has not been programmed",
	}

	dnsRecordsCondition := dnsRecordsUnread(httpProxy.Status.Conditions, httpProxy.Generation)

	observation := beginHTTPProxyReconcile(req.ClusterName, &httpProxy)

	defer func() {
		observation.failed(ctx, err, acceptedCondition, programmedCondition)
		apimeta.SetStatusCondition(&httpProxyCopy.Status.Conditions, *acceptedCondition)
		apimeta.SetStatusCondition(&httpProxyCopy.Status.Conditions, *programmedCondition)
		setDNSRecordsProgrammed(&httpProxyCopy.Status.Conditions, dnsRecordsCondition)

		var statusErr error
		if !equality.Semantic.DeepEqual(httpProxy.Status, httpProxyCopy.Status) {
			emitHTTPProxyActivityEvents(ctx, cl.GetClient(), httpProxyCopy, httpProxy.Status.Conditions)
			saved := httpProxy.DeepCopy()
			httpProxy.Status = httpProxyCopy.Status
			if statusErr = status.Patch(ctx, cl.GetClient(), &httpProxy, saved, fieldOwner(httpProxyControllerName)); statusErr != nil {
				observation.statusFailed(statusErr)
				err = errors.Join(err, fmt.Errorf("failed updating httpproxy status: %w", statusErr))
			}
			logger.Info("httpproxy status updated")
		}
		observation.finished(programmedCondition, statusErr == nil)
	}()

	if addErr := finalizer.Add(ctx, cl.GetClient(), &httpProxy, httpProxyFinalizer, fieldOwner(httpProxyControllerName)); addErr != nil {
		if apierrors.IsInvalid(addErr) {
			acceptedCondition.Reason = networkingv1alpha.HTTPProxyReasonInvalid
			acceptedCondition.Message = fmt.Sprintf("The HTTPProxy cannot be programmed because its stored spec is rejected by validation: %s", addErr.Error())
			return ctrl.Result{RequeueAfter: retryAfterInvalid}, nil
		}
		return ctrl.Result{}, addErr
	}

	if errs := validation.ValidateHTTPProxy(&httpProxy, validation.HTTPProxyOptions(r.Config.Gateway)); len(errs) > 0 {
		acceptedCondition.Status = metav1.ConditionFalse
		acceptedCondition.Reason = networkingv1alpha.HTTPProxyReasonInvalid
		acceptedCondition.Message = fmt.Sprintf("The HTTPProxy is invalid and cannot be programmed: %s", errs.ToAggregate())
		return ctrl.Result{}, nil
	}

	desiredResources, err := r.collectDesiredResources(ctx, cl.GetClient(), &httpProxy)
	if result, retErr, done := collectDesiredResourcesErrorResult(err, programmedCondition); done {
		return result, retErr
	}

	// Maintain a Gateway for the HTTPProxy, handle conflicts in names by updating the
	// Programmed condition with info about the conflict.

	observation.step = httpProxyStepGateway

	gateway, result, err := r.saveGateway(ctx, cl, &httpProxy, desiredResources.gateway)
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			programmedCondition.Status = metav1.ConditionFalse
			programmedCondition.Reason = networkingv1alpha.HTTPProxyReasonConflict
			programmedCondition.Message = fmt.Sprintf("Underlying Gateway with the name %q already exists and is owned by a different resource.", desiredResources.gateway.Name)
			return ctrl.Result{}, nil
		}
		if apierrors.IsInvalid(err) {
			markDerivedResourceInvalid(ctx, acceptedCondition, "gateway", err)
			return ctrl.Result{RequeueAfter: retryAfterInvalid}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed updating gateway resource: %w", err)
	}

	logProcessed(logger, result, "processed gateway", jsonKeyName, gateway.Name, "result", result)

	// Maintain an HTTPRoute for all rules in the HTTPProxy

	observation.step = httpProxyStepHTTPRouteFilter

	if len(desiredResources.httpRouteFilters) == 0 {
		if err := cleanupConnectorOfflineHTTPRouteFilter(ctx, cl.GetClient(), &httpProxy); err != nil {
			return ctrl.Result{}, err
		}
	} else {
		for _, desiredFilter := range desiredResources.httpRouteFilters {
			httpRouteFilter := desiredFilter.DeepCopy()
			result, err := controllerutil.CreateOrUpdate(ctx, cl.GetClient(), httpRouteFilter, func() error {
				if err := controllerutil.SetControllerReference(&httpProxy, httpRouteFilter, cl.GetScheme()); err != nil {
					return fmt.Errorf("failed to set controller on HTTPRouteFilter: %w", err)
				}
				httpRouteFilter.Spec = desiredFilter.Spec
				return nil
			})
			if err != nil {
				if apierrors.IsConflict(err) {
					return ctrl.Result{RequeueAfter: retryAfterConflict}, nil
				}
				if apierrors.IsInvalid(err) {
					markDerivedResourceInvalid(ctx, acceptedCondition, "httproutefilter", err)
					return ctrl.Result{RequeueAfter: retryAfterInvalid}, nil
				}
				return ctrl.Result{}, fmt.Errorf("failed updating httproutefilter resource: %w", err)
			}
			logProcessed(logger, result, "processed httproutefilter", jsonKeyName, httpRouteFilter.Name, "result", result)
		}
	}

	httpRoute := desiredResources.httpRoute.DeepCopy()
	observation.step = httpProxyStepHTTPRoute

	result, err = controllerutil.CreateOrUpdate(ctx, cl.GetClient(), httpRoute, func() error {
		if hasControllerConflict(httpRoute, &httpProxy) {
			// return already exists error - an httproute exists with the name we want to
			// use, but it's owned by a different resource.
			return apierrors.NewAlreadyExists(gatewayv1.Resource("HTTPRoute"), httpRoute.Name)
		}

		if err := controllerutil.SetControllerReference(&httpProxy, httpRoute, cl.GetScheme()); err != nil {
			return fmt.Errorf("failed to set controller on httproute: %w", err)
		}

		httpRoute.Annotations = desiredResources.httpRoute.Annotations
		httpRoute.Spec = desiredResources.httpRoute.Spec

		return nil
	})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			programmedCondition.Status = metav1.ConditionFalse
			programmedCondition.Reason = networkingv1alpha.HTTPProxyReasonConflict
			programmedCondition.Message = fmt.Sprintf("Underlying HTTPRoute with the name %q already exists and is owned by a different resource.", httpRoute.Name)
			return ctrl.Result{}, nil
		}
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: retryAfterConflict}, nil
		}
		if apierrors.IsInvalid(err) {
			markDerivedResourceInvalid(ctx, acceptedCondition, "httproute", err)
			return ctrl.Result{RequeueAfter: retryAfterInvalid}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed updating httproute resource: %w", err)
	}

	logProcessed(logger, result, "processed httproute", jsonKeyName, httpRoute.Name, "result", result)

	observation.step = httpProxyStepEndpointSlice
	if result, halt, err := r.reconcileEndpointSlices(ctx, cl, &httpProxy, desiredResources.endpointSlices, acceptedCondition, programmedCondition); halt || err != nil {
		return result, err
	}

	observation.step = httpProxyStepStatus
	httpProxyCopy.Status.Addresses = gateway.Status.Addresses

	if c := apimeta.FindStatusCondition(gateway.Status.Conditions, string(gatewayv1.GatewayConditionAccepted)); c != nil {
		logger.V(1).Info("gateway accepted status", "status", c.Status)
		if c.Status == metav1.ConditionTrue {
			acceptedCondition.Status = metav1.ConditionTrue
			acceptedCondition.Reason = networkingv1alpha.HTTPProxyReasonAccepted
			acceptedCondition.Message = "The HTTPProxy has been scheduled"
		} else {
			acceptedCondition.Reason = c.Reason
		}
	}

	if c := apimeta.FindStatusCondition(gateway.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed)); c != nil {
		if c.Status == metav1.ConditionTrue {
			programmedCondition.Status = metav1.ConditionTrue
			programmedCondition.Reason = networkingv1alpha.HTTPProxyReasonProgrammed
			programmedCondition.Message = "The HTTPProxy has been programmed"
		} else {
			programmedCondition.Reason = c.Reason
		}
	}

	applyRouteRefNotPermitted(httpRoute, programmedCondition)
	applyRouteBackendConfigError(httpRoute, programmedCondition)
	recheckBackendAddresses := r.applyBackendAddressNotPublic(ctx, &httpProxy, programmedCondition)
	if err := r.applyBackendSettingsNotApplied(ctx, cl.GetClient(), string(req.ClusterName), httpRoute, gateway.Name, programmedCondition); err != nil {
		return ctrl.Result{}, err
	}
	applyPartialProgramming(ctx, desiredResources.partialProgramming, programmedCondition)
	dnsRecordsCondition = dnsRecordsProgrammedFromGateway(gateway, httpProxy.Generation)

	if recheck := r.reconcileHTTPProxyHostnameStatus(ctx, cl.GetClient(), gateway, httpProxyCopy, string(req.ClusterName)); recheck {
		return ctrl.Result{RequeueAfter: routingRecheckInterval}, nil
	}
	if recheckBackendAddresses {
		return ctrl.Result{RequeueAfter: backendAddressRecheckInterval}, nil
	}

	return ctrl.Result{}, nil
}

func mergeLabels(existing, desired map[string]string) map[string]string {
	if len(desired) == 0 {
		return existing
	}

	if existing == nil {
		existing = map[string]string{}
	}
	maps.Copy(existing, desired)

	return existing
}

// applyPartialProgramming reports resources that were programmed without
// everything the spec asked for, so a partial result is never mistaken for a
// complete one. It only ever downgrades a programmed condition: an earlier
// stage that already reports the proxy unprogrammed names the thing to fix
// first, and the partial result resurfaces once that clears.
func applyPartialProgramming(ctx context.Context, partial *partialProgramming, programmedCondition *metav1.Condition) {
	if partial == nil {
		return
	}

	if programmedCondition.Status != metav1.ConditionTrue {
		log.FromContext(ctx).Info("partial programming withheld behind an earlier condition",
			"reason", partial.reason, "behind", programmedCondition.Reason)
		return
	}

	programmedCondition.Status = metav1.ConditionFalse
	programmedCondition.Reason = partial.reason
	programmedCondition.Message = partial.message
}

func (r *HTTPProxyReconciler) reconcileEndpointSlices(
	ctx context.Context,
	cl cluster.Cluster,
	httpProxy *networkingv1alpha.HTTPProxy,
	desired []*discoveryv1.EndpointSlice,
	acceptedCondition *metav1.Condition,
	programmedCondition *metav1.Condition,
) (ctrl.Result, bool, error) {
	logger := log.FromContext(ctx)

	for _, desiredEndpointSlice := range desired {
		endpointSlice := desiredEndpointSlice.DeepCopy()

		existingEndpointSlice := &discoveryv1.EndpointSlice{}
		err := cl.GetClient().Get(ctx, client.ObjectKeyFromObject(endpointSlice), existingEndpointSlice)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return ctrl.Result{}, true, fmt.Errorf("failed to get endpointslice: %w", err)
		case existingEndpointSlice.AddressType != desiredEndpointSlice.AddressType &&
			!hasControllerConflict(existingEndpointSlice, httpProxy):
			if err := cl.GetClient().Delete(ctx, existingEndpointSlice); err != nil && !apierrors.IsNotFound(err) {
				if apierrors.IsConflict(err) {
					return ctrl.Result{RequeueAfter: retryAfterConflict}, true, nil
				}
				return ctrl.Result{}, true, fmt.Errorf("failed to delete endpointslice for address type change: %w", err)
			}
		}

		result, err := controllerutil.CreateOrUpdate(ctx, cl.GetClient(), endpointSlice, func() error {
			if hasControllerConflict(endpointSlice, httpProxy) {
				// return already exists error - an endpointslice exists with the name we want to
				// use, but it's owned by a different resource.
				return apierrors.NewAlreadyExists(discoveryv1.Resource("EndpointSlice"), endpointSlice.Name)
			}

			if err := controllerutil.SetControllerReference(httpProxy, endpointSlice, cl.GetScheme()); err != nil {
				return fmt.Errorf("failed to set controller reference on endpointslice: %w", err)
			}

			endpointSlice.AddressType = desiredEndpointSlice.AddressType
			endpointSlice.Endpoints = desiredEndpointSlice.Endpoints
			endpointSlice.Ports = desiredEndpointSlice.Ports

			endpointSlice.Labels = mergeLabels(endpointSlice.Labels, desiredEndpointSlice.Labels)

			// Keep the backend cert hostname annotation in sync. The gateway
			// controller reads this to build the BackendTLSPolicy when the
			// URLRewrite filter carries a user Host override instead of the
			// real backend FQDN.
			if v, ok := desiredEndpointSlice.Annotations[BackendCertHostnameAnnotation]; ok {
				if endpointSlice.Annotations == nil {
					endpointSlice.Annotations = map[string]string{}
				}
				endpointSlice.Annotations[BackendCertHostnameAnnotation] = v
			} else {
				delete(endpointSlice.Annotations, BackendCertHostnameAnnotation)
			}
			return nil
		})

		if err != nil {
			if apierrors.IsAlreadyExists(err) {
				programmedCondition.Status = metav1.ConditionFalse
				programmedCondition.Reason = networkingv1alpha.HTTPProxyReasonConflict
				programmedCondition.Message = fmt.Sprintf("Underlying EndpointSlice with the name %q already exists and is owned by a different resource.", endpointSlice.Name)
				return ctrl.Result{}, true, nil
			}

			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: retryAfterConflict}, true, nil
			}

			if apierrors.IsInvalid(err) {
				markDerivedResourceInvalid(ctx, acceptedCondition, "endpointslice", err)
				return ctrl.Result{RequeueAfter: retryAfterInvalid}, true, nil
			}

			return ctrl.Result{}, true, fmt.Errorf("failed to create or update endpointslice: %w", err)
		}

		logProcessed(logger, result, "processed endpointslice", "result", result, jsonKeyName, desiredEndpointSlice.Name)
	}

	if err := pruneEndpointSlices(ctx, cl.GetClient(), httpProxy, desired); err != nil {
		return ctrl.Result{}, true, err
	}

	return ctrl.Result{}, false, nil
}

func pruneEndpointSlices(
	ctx context.Context,
	cl client.Client,
	httpProxy *networkingv1alpha.HTTPProxy,
	desired []*discoveryv1.EndpointSlice,
) error {
	var existing discoveryv1.EndpointSliceList
	if err := cl.List(ctx, &existing, client.InNamespace(httpProxy.Namespace)); err != nil {
		return fmt.Errorf("failed listing endpointslices: %w", err)
	}

	desiredNames := make(map[string]struct{}, len(desired))
	for _, endpointSlice := range desired {
		desiredNames[endpointSlice.Name] = struct{}{}
	}

	for i := range existing.Items {
		endpointSlice := &existing.Items[i]
		if _, ok := desiredNames[endpointSlice.Name]; ok {
			continue
		}
		if !endpointSlice.DeletionTimestamp.IsZero() || !metav1.IsControlledBy(endpointSlice, httpProxy) {
			continue
		}

		if err := cl.Delete(ctx, endpointSlice); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed deleting endpointslice %q: %w", endpointSlice.Name, err)
		}
		log.FromContext(ctx).Info("pruned endpointslice", jsonKeyName, endpointSlice.Name)
	}

	return nil
}

func (r *HTTPProxyReconciler) reconcileHTTPProxyHostnameStatus(
	ctx context.Context,
	cl client.Client,
	gateway *gatewayv1.Gateway,
	httpProxyCopy *networkingv1alpha.HTTPProxy,
	clusterName string,
) (recheckRouting bool) {
	logger := log.FromContext(ctx)

	gatewayAcceptedCondition := apimeta.FindStatusCondition(gateway.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
	if gatewayAcceptedCondition == nil {
		// Should never happen due to defaulting, but just in case
		logger.Info("accepted condition not found on gateway")
		return false
	} else if gatewayAcceptedCondition.ObservedGeneration != gateway.Generation {
		logger.Info(
			"observed generation on accepted condition does not match generation on gateway, delaying processing",
			"gateway_generation", gateway.Generation,
			"condition_generation", gatewayAcceptedCondition.ObservedGeneration,
		)
		return false
	}
	logger.V(1).Info("updating hostname status")

	// CanonicalHostname is the platform-managed hostname we create for the HTTPProxy.
	httpProxyCopy.Status.CanonicalHostname = gatewayCanonicalHostnameForConfig(r.Config.Gateway, gateway)

	currentListenerStatus := map[gatewayv1.SectionName]gatewayv1.ListenerStatus{}
	for _, listener := range gateway.Status.Listeners {
		currentListenerStatus[listener.Name] = *listener.DeepCopy()
	}

	acceptedHostnames := sets.New[gatewayv1.Hostname]()
	nonAcceptedHostnames := sets.New[string]()
	inUseHostnames := sets.New[string]()
	inUseMessages := map[string]string{}
	unverified := map[string]metav1.Condition{}
	for _, listener := range gateway.Spec.Listeners {
		if listener.Hostname == nil {
			// Should only happen shortly after creation, before the default hostnames
			// are assigned
			continue
		}

		listenerStatus, ok := currentListenerStatus[listener.Name]
		if !ok {
			logger.Info("listener status not found", "listener_name", listener.Name)
			continue
		}

		listenerAcceptedCondition := apimeta.FindStatusCondition(listenerStatus.Conditions, string(gatewayv1.ListenerConditionAccepted))
		if listenerAcceptedCondition != nil {
			if listenerAcceptedCondition.Status == metav1.ConditionTrue {
				acceptedHostnames.Insert(*listener.Hostname)
			} else if listenerAcceptedCondition.Reason == networkingv1alpha.HostnameInUseReason {
				inUseHostnames.Insert(string(*listener.Hostname))
				inUseMessages[string(*listener.Hostname)] = listenerAcceptedCondition.Message
			} else {
				nonAcceptedHostnames.Insert(string(*listener.Hostname))
				unverified[string(*listener.Hostname)] = *listenerAcceptedCondition
			}
		} else {
			nonAcceptedHostnames.Insert(string(*listener.Hostname))
		}
	}

	acceptedHostnamesSlice := acceptedHostnames.UnsortedList()
	slices.Sort(acceptedHostnamesSlice)
	hostnames := make([]gatewayv1.Hostname, 0, len(acceptedHostnamesSlice))
	//nolint:staticcheck // SA1019: Hostnames is deprecated but still populated for backwards compatibility
	httpProxyCopy.Status.Hostnames = append(hostnames, acceptedHostnamesSlice...)

	if len(httpProxyCopy.Spec.Hostnames) > 0 {
		hostnamesVerifiedCondition := conditionutil.FindStatusConditionOrDefault(httpProxyCopy.Status.Conditions, &metav1.Condition{
			Type:   networkingv1alpha.HTTPProxyConditionHostnamesVerified,
			Status: metav1.ConditionFalse,
		})
		hostnamesVerifiedCondition.ObservedGeneration = httpProxyCopy.Generation

		if nonAcceptedHostnames.Len() > 0 {
			nonAcceptedHostnamesSlice := nonAcceptedHostnames.UnsortedList()
			slices.Sort(nonAcceptedHostnamesSlice)
			hostnamesVerifiedCondition.Status = metav1.ConditionFalse
			hostnamesVerifiedCondition.Reason = networkingv1alpha.UnverifiedHostnamesPresent
			hostnamesVerifiedCondition.Message = fmt.Sprintf("unverified hostnames present, check status of Domains in the same namespace: %s", strings.Join(nonAcceptedHostnamesSlice, ","))
		} else if acceptedHostnames.Len() == len(httpProxyCopy.Spec.Hostnames) || acceptedHostnames.Len() == len(httpProxyCopy.Spec.Hostnames)+1 {
			// acceptedHostnames may contain the default listener hostname if it has
			// not been removed by the user.
			hostnamesVerifiedCondition.Status = metav1.ConditionTrue
			hostnamesVerifiedCondition.Reason = networkingv1alpha.HTTPProxyReasonHostnamesVerified
			hostnamesVerifiedCondition.Message = "All hostnames have been accepted"
		} else {
			hostnamesVerifiedCondition.Status = metav1.ConditionFalse
			hostnamesVerifiedCondition.Reason = networkingv1alpha.HTTPProxyReasonPending
			hostnamesVerifiedCondition.Message = "Pending downstream Gateway status updates"
		}

		apimeta.SetStatusCondition(&httpProxyCopy.Status.Conditions, *hostnamesVerifiedCondition)

		if inUseHostnames.Len() > 0 {
			inUseHostnamesSlice := inUseHostnames.UnsortedList()
			slices.Sort(inUseHostnamesSlice)
			apimeta.SetStatusCondition(&httpProxyCopy.Status.Conditions, metav1.Condition{
				Type:               networkingv1alpha.HTTPProxyConditionHostnamesInUse,
				Status:             metav1.ConditionTrue,
				ObservedGeneration: httpProxyCopy.Generation,
				Reason:             networkingv1alpha.HostnameInUseReason,
				Message:            fmt.Sprintf("Hostnames are already attached to another resource: %s", strings.Join(inUseHostnamesSlice, ",")),
			})
		} else {
			apimeta.RemoveStatusCondition(&httpProxyCopy.Status.Conditions, networkingv1alpha.HTTPProxyConditionHostnamesInUse)
		}
	} else {
		apimeta.RemoveStatusCondition(&httpProxyCopy.Status.Conditions, networkingv1alpha.HTTPProxyConditionHostnamesVerified)
		apimeta.RemoveStatusCondition(&httpProxyCopy.Status.Conditions, networkingv1alpha.HTTPProxyConditionHostnamesInUse)
	}

	// Build per-hostname statuses
	availabilityStatuses := buildAvailabilityStatuses(acceptedHostnames, inUseHostnames, httpProxyCopy.Generation)
	if r.Config.Gateway.CertificateService.Enabled {
		explainInUseHostnames(availabilityStatuses, inUseMessages)
	}
	dnsStatuses := r.buildDNSStatuses(ctx, cl, gateway, httpProxyCopy.Generation)
	certificateStatuses := r.buildCertificateStatuses(ctx, cl, clusterName, gateway, httpProxyCopy)
	dnsRecordStatuses, recheckRouting := r.buildDNSRecordStatuses(ctx, cl, gateway, httpProxyCopy)
	var verificationStatuses []networkingv1alpha.HostnameStatus
	if r.Config.Gateway.CertificateService.Enabled {
		verificationStatuses = buildVerificationStatuses(httpProxyCopy, acceptedHostnames, inUseHostnames, unverified)
	}
	previousHostnameStatuses := httpProxyCopy.Status.HostnameStatuses
	httpProxyCopy.Status.HostnameStatuses = mergeHostnameStatuses(availabilityStatuses, verificationStatuses, dnsStatuses, certificateStatuses, dnsRecordStatuses)
	preserveHostnameConditionTransitions(httpProxyCopy.Status.HostnameStatuses, previousHostnameStatuses)

	r.setCertificatesReadyCondition(httpProxyCopy, certificateStatuses, gateway)

	return recheckRouting
}

// SetupWithManager sets up the controller with the Manager.
func (r *HTTPProxyReconciler) SetupWithManager(mgr mcmanager.Manager) error {
	r.mgr = mgr
	ownership := downstreamclient.NewEventOwnership(mgr, r.Config.DownstreamResourceManagement.EventOwnership)
	if r.routing == nil {
		r.routing = newRoutingObserver()
	}
	if r.backendAddresses == nil {
		r.backendAddresses = newBackendAddressObserver()
	}
	if window := r.Config.HTTPProxy.RecentUnprogrammedWindow; window != nil {
		httpProxyFleet.setRecentWindow(window.Duration)
	}
	if err := mgr.Add(httpProxyFleet); err != nil {
		return fmt.Errorf("failed to add httpproxy metrics collector: %w", err)
	}

	builder := mcbuilder.ControllerManagedBy(mgr).
		For(&networkingv1alpha.HTTPProxy{}).
		Owns(&gatewayv1.Gateway{}).
		Owns(&gatewayv1.HTTPRoute{}).
		Owns(&discoveryv1.EndpointSlice{}).
		Watches(
			&networkingv1alpha1.Connector{},
			func(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
				return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
					logger := log.FromContext(ctx)

					connector, ok := obj.(*networkingv1alpha1.Connector)
					if !ok {
						return nil
					}

					// List all HTTPProxies in the same namespace
					var httpProxies networkingv1alpha.HTTPProxyList
					if err := cl.GetClient().List(ctx, &httpProxies, client.InNamespace(connector.Namespace)); err != nil {
						logger.Error(err, "failed to list HTTPProxies for Connector watch", "connector", connector.Name)
						return nil
					}

					var requests []mcreconcile.Request
					for i := range httpProxies.Items {
						httpProxy := &httpProxies.Items[i]
						// Check if this HTTPProxy references the changed Connector
						if httpProxyReferencesConnector(httpProxy, connector.Name) {
							requests = append(requests, mcreconcile.Request{
								ClusterName: clusterName,
								Request: ctrl.Request{
									NamespacedName: client.ObjectKeyFromObject(httpProxy),
								},
							})
						}
					}

					if len(requests) > 0 {
						logger.Info("Connector changed, requeueing HTTPProxies",
							"connector", connector.Name,
							"httpProxyCount", len(requests))
					}

					return requests
				})
			},
		).
		Watches(
			&networkingv1alpha.NetworkService{},
			enqueueHTTPProxiesForNetworkServiceMembership(func(obj client.Object) string {
				return obj.GetName()
			}),
		).
		Watches(
			&networkingv1alpha.NetworkInterface{},
			enqueueHTTPProxiesForNetworkServiceMembership(func(client.Object) string {
				return ""
			}),
		)

	if r.DownstreamCluster != nil {
		// Watch downstream cert-manager Certificates so HTTPProxy certificate status
		// is updated when certificates become ready or fail.
		downstreamCertificateSource := mcsource.TypedKind(
			newUnstructuredForGVK(certificateGVK),
			downstreamclient.OwnedRequestsOnlyFunc(ownership, "httpproxy", r.enqueueHTTPProxyForDownstreamCertificate()),
			downstreamclient.OwnedByReplica[*unstructured.Unstructured](ownership, r.DownstreamCluster.GetClient(), "httpproxy"),
		)
		downstreamCertificateClusterSource, _, _ := downstreamCertificateSource.ForCluster("", r.DownstreamCluster)
		builder = builder.WatchesRawSource(downstreamCertificateClusterSource)

		downstreamBackendTrafficPolicySource := mcsource.TypedKind(
			&envoygatewayv1alpha1.BackendTrafficPolicy{},
			downstreamclient.OwnedRequestsOnlyFunc(ownership, "httpproxy", r.enqueueHTTPProxyForDownstreamBackendTrafficPolicy()),
			downstreamclient.OwnedByReplica[*envoygatewayv1alpha1.BackendTrafficPolicy](ownership, r.DownstreamCluster.GetClient(), "httpproxy"),
		)
		downstreamBackendTrafficPolicyClusterSource, _, _ := downstreamBackendTrafficPolicySource.ForCluster("", r.DownstreamCluster)
		builder = builder.WatchesRawSource(downstreamBackendTrafficPolicyClusterSource)
	}

	if r.Config.Gateway.CertificateService.Enabled {
		builder = builder.Watches(
			&certificatesv1alpha1.TLSCertificate{},
			r.enqueueHTTPProxyForTLSCertificate,
		)
	}

	if r.Config.Gateway.EnableDNSIntegration {
		// buildDNSStatuses copies each record set's Programmed condition into
		// the hostname status, so a change to it must reconcile the HTTPProxy.
		builder = builder.Watches(
			&dnsv1alpha1.DNSRecordSet{},
			enqueueDNSRecordSetSource,
		)
	}

	return builder.
		WithOptions(controller.TypedOptions[mcreconcile.Request]{
			MaxConcurrentReconciles: r.Config.HTTPProxy.MaxConcurrentReconciles,
		}).
		Named(httpProxyControllerName).Complete(r)
}

// enqueueHTTPProxiesForNetworkServiceMembership enqueues the HTTPProxies in the
// changed object's namespace whose networkService backends the change can move.
func enqueueHTTPProxiesForNetworkServiceMembership(
	serviceName func(client.Object) string,
) func(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
	return func(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
			logger := log.FromContext(ctx)

			var httpProxies networkingv1alpha.HTTPProxyList
			if err := cl.GetClient().List(ctx, &httpProxies, client.InNamespace(obj.GetNamespace())); err != nil {
				logger.Error(err, "failed to list HTTPProxies for network service membership watch")
				return nil
			}

			var requests []mcreconcile.Request
			for i := range httpProxies.Items {
				httpProxy := &httpProxies.Items[i]
				if !httpProxyReferencesNetworkService(httpProxy, serviceName(obj)) {
					continue
				}
				requests = append(requests, mcreconcile.Request{
					ClusterName: clusterName,
					Request: ctrl.Request{
						NamespacedName: client.ObjectKeyFromObject(httpProxy),
					},
				})
			}

			return requests
		})
	}
}

// enqueueHTTPProxyForDownstreamCertificate returns a watch handler that enqueues
// the HTTPProxy (same name/namespace as the owning Gateway) when a downstream
// cert-manager Certificate changes, so certificate status is updated.
func (r *HTTPProxyReconciler) enqueueHTTPProxyForDownstreamCertificate() func(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[*unstructured.Unstructured, mcreconcile.Request] {
	return func(_ multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[*unstructured.Unstructured, mcreconcile.Request] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, cert *unstructured.Unstructured) []mcreconcile.Request {
			logger := log.FromContext(ctx)
			ownerRef := metav1.GetControllerOf(cert)
			if ownerRef == nil {
				return nil
			}
			if ownerRef.Kind != KindGateway {
				return nil
			}
			gatewayKey := client.ObjectKey{Namespace: cert.GetNamespace(), Name: ownerRef.Name}
			var gateway gatewayv1.Gateway
			if err := cl.GetClient().Get(ctx, gatewayKey, &gateway); err != nil {
				if apierrors.IsNotFound(err) {
					return nil
				}
				logger.Error(err, "failed to get Gateway owner of Certificate", "certificate", cert.GetName(), "gateway", gatewayKey)
				return nil
			}
			labels := gateway.GetLabels()
			upstreamNs := labels[downstreamclient.UpstreamOwnerNamespaceLabel]
			upstreamName := labels[downstreamclient.UpstreamOwnerNameLabel]
			upstreamCluster := labels[downstreamclient.UpstreamOwnerClusterNameLabel]
			if upstreamNs == "" || upstreamName == "" || upstreamCluster == "" {
				return nil
			}
			clusterName := multicluster.ClusterName(downstreamclient.UpstreamClusterNameFromLabel(upstreamCluster))
			return []mcreconcile.Request{{
				ClusterName: clusterName,
				Request:     ctrl.Request{NamespacedName: types.NamespacedName{Namespace: upstreamNs, Name: upstreamName}},
			}}
		})
	}
}

// httpProxyReferencesConnector checks if an HTTPProxy has any backends
// that reference the given Connector name.
func httpProxyReferencesConnector(httpProxy *networkingv1alpha.HTTPProxy, connectorName string) bool {
	for _, rule := range httpProxy.Spec.Rules {
		for _, backend := range rule.Backends {
			if backend.Connector != nil && backend.Connector.Name == connectorName {
				return true
			}
		}
	}
	return false
}

// httpProxyReferencesNetworkService reports whether the proxy has a
// networkService backend. An empty serviceName matches any of them, which is
// what a claim change needs: a claim carries no reference back to the services
// selecting it.
func httpProxyReferencesNetworkService(httpProxy *networkingv1alpha.HTTPProxy, serviceName string) bool {
	for _, rule := range httpProxy.Spec.Rules {
		for _, backend := range rule.Backends {
			if backend.NetworkService == nil {
				continue
			}
			if serviceName == "" || backend.NetworkService.Name == serviceName {
				return true
			}
		}
	}
	return false
}

func extractHostHeaderOverride(filters []gatewayv1.HTTPRouteFilter) (string, bool) {
	override, found := gatewayutil.FindHostHeaderOverride(filters)
	return override.Value, found
}

// stripHostFromRequestHeaderModifier returns the filter list with any
// Host entry removed from each RequestHeaderModifier's Set list. If a
// RequestHeaderModifier ends up empty (no add/set/remove), the filter
// itself is dropped. This keeps Envoy Gateway from rejecting the route
// because of an "empty" RequestHeaderModifier after we've moved the
// Host override into URLRewrite.
func stripHostFromRequestHeaderModifier(filters []gatewayv1.HTTPRouteFilter) []gatewayv1.HTTPRouteFilter {
	out := make([]gatewayv1.HTTPRouteFilter, 0, len(filters))
	for _, filter := range filters {
		if filter.Type != gatewayv1.HTTPRouteFilterRequestHeaderModifier || filter.RequestHeaderModifier == nil {
			out = append(out, filter)
			continue
		}
		modifier := filter.RequestHeaderModifier
		filtered := make([]gatewayv1.HTTPHeader, 0, len(modifier.Set))
		for _, h := range modifier.Set {
			if strings.EqualFold(string(h.Name), "Host") {
				continue
			}
			filtered = append(filtered, h)
		}
		if len(filtered) == 0 && len(modifier.Add) == 0 && len(modifier.Remove) == 0 {
			// Drop the now-empty RequestHeaderModifier filter entirely.
			continue
		}
		newFilter := filter
		newModifier := *modifier
		newModifier.Set = filtered
		newFilter.RequestHeaderModifier = &newModifier
		out = append(out, newFilter)
	}
	return out
}

// setURLRewriteHostname sets Hostname on the rule's existing URLRewrite
// filter, or appends one when the rule has none.
func setURLRewriteHostname(filters []gatewayv1.HTTPRouteFilter, hostname string) []gatewayv1.HTTPRouteFilter {
	precise := ptr.To(gatewayv1.PreciseHostname(hostname))
	for i, filter := range filters {
		if filter.Type != gatewayv1.HTTPRouteFilterURLRewrite {
			continue
		}
		if filters[i].URLRewrite == nil {
			filters[i].URLRewrite = &gatewayv1.HTTPURLRewriteFilter{}
		}
		filters[i].URLRewrite.Hostname = precise
		return filters
	}
	return append(filters, gatewayv1.HTTPRouteFilter{
		Type:       gatewayv1.HTTPRouteFilterURLRewrite,
		URLRewrite: &gatewayv1.HTTPURLRewriteFilter{Hostname: precise},
	})
}

func clearURLRewriteHostname(filters []gatewayv1.HTTPRouteFilter) []gatewayv1.HTTPRouteFilter {
	out := make([]gatewayv1.HTTPRouteFilter, 0, len(filters))
	for _, filter := range filters {
		if filter.Type == gatewayv1.HTTPRouteFilterURLRewrite {
			if filter.URLRewrite == nil || filter.URLRewrite.Path == nil {
				continue
			}
			rewrite := *filter.URLRewrite
			rewrite.Hostname = nil
			filter.URLRewrite = &rewrite
		}
		out = append(out, filter)
	}
	return out
}

func applyRewriteHostnames(ruleFilters []gatewayv1.HTTPRouteFilter, backendRefs []gatewayv1.HTTPBackendRef, rewriteHostnames []string) []gatewayv1.HTTPRouteFilter {
	distinct := sets.New[string]()
	for _, hostname := range rewriteHostnames {
		if hostname != "" {
			distinct.Insert(hostname)
		}
	}

	switch distinct.Len() {
	case 0:
		return ruleFilters
	case 1:
		return setURLRewriteHostname(ruleFilters, sets.List(distinct)[0])
	}

	for i, hostname := range rewriteHostnames {
		if hostname == "" {
			continue
		}
		backendRefs[i].Filters = append(slices.Clone(backendRefs[i].Filters), gatewayv1.HTTPRouteFilter{
			Type:       gatewayv1.HTTPRouteFilterURLRewrite,
			URLRewrite: &gatewayv1.HTTPURLRewriteFilter{Hostname: ptr.To(gatewayv1.PreciseHostname(hostname))},
		})
	}
	return clearURLRewriteHostname(ruleFilters)
}

func (r *HTTPProxyReconciler) collectDesiredResources(
	ctx context.Context,
	cl client.Client,
	httpProxy *networkingv1alpha.HTTPProxy,
) (*desiredHTTPProxyResources, error) {

	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: httpProxy.Namespace,
			Name:      httpProxy.Name,
		},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: r.Config.HTTPProxy.GatewayClassName,
		},
	}

	// Hostname fields will be nil on the default listeners until the gateway
	// controller updates them. There's special handling for this in the
	// CreateOrUpdate logic for maintaining the gateway.
	gatewayutil.SetDefaultListeners(gateway, r.Config.Gateway)

	// Add listeners for each hostname
	for i, hostname := range httpProxy.Spec.Hostnames {
		gateway.Spec.Listeners = append(gateway.Spec.Listeners, gatewayv1.Listener{
			Name:     gatewayv1.SectionName(fmt.Sprintf("%s-hostname-%d", SchemeHTTP, i)),
			Protocol: gatewayv1.HTTPProtocolType,
			Port:     DefaultHTTPPort,
			Hostname: ptr.To(hostname),
			AllowedRoutes: &gatewayv1.AllowedRoutes{
				Namespaces: &gatewayv1.RouteNamespaces{
					From: ptr.To(gatewayv1.NamespacesFromSame),
				},
			},
		})

		gateway.Spec.Listeners = append(gateway.Spec.Listeners, gatewayv1.Listener{
			Name:     gatewayv1.SectionName(fmt.Sprintf("%s-hostname-%d", SchemeHTTPS, i)),
			Protocol: gatewayv1.HTTPSProtocolType,
			Port:     DefaultHTTPSPort,
			Hostname: ptr.To(hostname),
			AllowedRoutes: &gatewayv1.AllowedRoutes{
				Namespaces: &gatewayv1.RouteNamespaces{
					From: ptr.To(gatewayv1.NamespacesFromSame),
				},
			},
			TLS: &gatewayv1.ListenerTLSConfig{
				Mode:    ptr.To(gatewayv1.TLSModeTerminate),
				Options: r.Config.Gateway.ListenerTLSOptions,
			},
		})
	}

	httpRouteAnnotations := map[string]string{}
	if httpProxy.Spec.LoadBalancer != nil {
		encoded, err := json.Marshal(httpProxy.Spec.LoadBalancer)
		if err != nil {
			return nil, fmt.Errorf("failed encoding load balancer for httproute annotation: %w", err)
		}
		httpRouteAnnotations[LoadBalancerAnnotation] = string(encoded)
	}
	if httpProxy.Spec.HealthCheck != nil && httpProxy.Spec.HealthCheck.Passive != nil {
		encoded, err := json.Marshal(httpProxy.Spec.HealthCheck)
		if err != nil {
			return nil, fmt.Errorf("failed encoding health check for httproute annotation: %w", err)
		}
		httpRouteAnnotations[HealthCheckAnnotation] = string(encoded)
	}

	httpRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   httpProxy.Namespace,
			Name:        httpProxy.Name,
			Annotations: httpRouteAnnotations,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{
						Name: gatewayv1.ObjectName(gateway.Name),
					},
				},
			},
		},
	}

	var desiredEndpointSlices []*discoveryv1.EndpointSlice
	var desiredRouteFilters []*envoygatewayv1alpha1.HTTPRouteFilter
	var partial *partialProgramming

	desiredRouteRules := make([]gatewayv1.HTTPRouteRule, len(httpProxy.Spec.Rules))
	for ruleIndex, rule := range httpProxy.Spec.Rules {
		ruleFilters := slices.Clone(rule.Filters)
		backendRefs := make([]gatewayv1.HTTPBackendRef, len(rule.Backends))

		// A rule-level Host override applies uniformly to every backend in
		// the rule, so it's resolved and stripped once here rather than
		// inside the backend loop below — extracting it from ruleFilters
		// per-backend would find nothing on the second and later backends,
		// since the first backend to see it would already have stripped it
		// from the shared slice.
		ruleHostOverride, hasRuleHostOverride := extractHostHeaderOverride(rule.Filters)
		if hasRuleHostOverride {
			ruleFilters = stripHostFromRequestHeaderModifier(ruleFilters)
		}

		rewriteHostnames := make([]string, len(rule.Backends))

		for backendIndex, backend := range rule.Backends {
			if backend.Instance != nil {
				// Reference the CNI-published EndpointSlice as-is — never
				// synthesize one. Synthesizing would separate the pod
				// address from the SID annotation the tenant-VRF/SRv6
				// mechanism depends on staying joined to it.
				//
				// This Get requires an EndpointSlice named backend.Instance.Name
				// to exist in the HTTPProxy's own (upstream) namespace — see
				// api/v1alpha.InstanceBackendRef's doc comment for the open
				// question of what's responsible for putting it there.
				var referenced discoveryv1.EndpointSlice
				key := client.ObjectKey{Namespace: httpProxy.Namespace, Name: backend.Instance.Name}
				if err := cl.Get(ctx, key, &referenced); err != nil {
					if apierrors.IsNotFound(err) {
						return nil, &errInstanceBackendNotFound{name: backend.Instance.Name}
					}
					return nil, fmt.Errorf("failed getting instance backend endpointslice for backend %d in rule %d: %w", backendIndex, ruleIndex, err)
				}

				backendRefs[backendIndex] = gatewayv1.HTTPBackendRef{
					BackendRef: gatewayv1.BackendRef{
						BackendObjectReference: gatewayv1.BackendObjectReference{
							Group: ptr.To(gatewayv1.Group("discovery.k8s.io")),
							Kind:  ptr.To(gatewayv1.Kind("EndpointSlice")),
							Name:  gatewayv1.ObjectName(backend.Instance.Name),
							Port:  ptr.To(backend.Instance.Port),
						},
						Weight: backend.Weight,
					},
					Filters: backend.Filters,
				}
				continue
			}

			if backend.NetworkService != nil {
				resolved, err := resolveNetworkServiceBackend(ctx, cl, httpProxy.Namespace, backend.NetworkService)
				if err != nil {
					return nil, err
				}

				baseName := fmt.Sprintf("%s-%d-%d", httpProxy.Name, ruleIndex, backendIndex)
				portName := fmt.Sprintf("httpproxy-%d-%d", ruleIndex, backendIndex)

				shards := networkServiceEndpointSlices(httpProxy.Namespace, baseName, portName, backend.NetworkService.Name, resolved)
				desiredEndpointSlices = append(desiredEndpointSlices, shards...)

				if len(shards) > 1 && partial == nil {
					partial = &partialProgramming{
						reason: networkingv1alpha.HTTPProxyReasonNetworkServiceMembersUnreferenced,
						message: fmt.Sprintf(
							"NetworkService %q resolved %d members across %d EndpointSlices; only the %d members in %q are being served",
							backend.NetworkService.Name, len(resolved.endpoints), len(shards), maxEndpointsPerSlice, baseName,
						),
					}
				}

				if len(resolved.unaddressable) > 0 && partial == nil {
					partial = &partialProgramming{
						reason: networkingv1alpha.HTTPProxyReasonNetworkServiceMembersUnaddressable,
						message: fmt.Sprintf(
							"NetworkService %q publishes %s addresses; %d members hold none and are not being served: %s",
							backend.NetworkService.Name, resolved.addressType, len(resolved.unaddressable), strings.Join(resolved.unaddressable, ", "),
						),
					}
				}

				backendRefs[backendIndex] = gatewayv1.HTTPBackendRef{
					BackendRef: gatewayv1.BackendRef{
						BackendObjectReference: gatewayv1.BackendObjectReference{
							Group: ptr.To(gatewayv1.Group("discovery.k8s.io")),
							Kind:  ptr.To(gatewayv1.Kind("EndpointSlice")),
							Name:  gatewayv1.ObjectName(shards[0].Name),
							Port:  ptr.To(resolved.port),
						},
						Weight: backend.Weight,
					},
					Filters: backend.Filters,
				}
				continue
			}

			appProtocol := SchemeHTTP
			backendPort := DefaultHTTPPort

			u, err := url.Parse(backend.Endpoint)
			if err != nil {
				return nil, fmt.Errorf("failed parsing endpoint for backend %d in rule %d: %w", backendIndex, ruleIndex, err)
			}

			if u.Scheme == SchemeHTTPS {
				backendPort = DefaultHTTPSPort
				appProtocol = SchemeHTTPS
			}

			if endpointPort := u.Port(); endpointPort != "" {
				backendPort, err = strconv.Atoi(endpointPort)
				if err != nil {
					return nil, fmt.Errorf("failed parsing endpoint port for backend %d in rule %d: %w", backendIndex, ruleIndex, err)
				}
			}

			// TODO(jreese) Move away from FQDN and EndpointSlices
			//
			// The FQDN AddressType has been deprecated, but as we control the
			// programming of an HTTPProxy, we can easily transition to an alternative
			// once we have one. This is in an effort to not block MVP goals.
			addressType := discoveryv1.AddressTypeFQDN

			host := u.Hostname()
			endpointHost := host
			isIPAddress := false
			if backend.Connector != nil {
				// Connector backends don't rely on EndpointSlice addresses; use a safe placeholder.
				endpointHost = connectorPlaceholderHost
				addressType = discoveryv1.AddressTypeFQDN
			} else if ip := net.ParseIP(host); ip != nil {
				isIPAddress = true
				if i := ip.To4(); i != nil && len(i) == net.IPv4len {
					addressType = discoveryv1.AddressTypeIPv4
				} else {
					addressType = discoveryv1.AddressTypeIPv6
				}
			}

			// Resolve the user's Host header override, if any. Envoy Gateway
			// rejects RequestHeaderModifier filters that touch Host; the Host
			// rewrite must be expressed as URLRewrite.Hostname instead. We
			// translate the user-facing RequestHeaderModifier{Host} shape
			// (which is what datumctl and the cloud portal write) into the
			// URLRewrite.Hostname value Envoy will honour at egress, then
			// strip the now-redundant Host entry from the RequestHeaderModifier
			// so EG doesn't see the conflicting combination.
			userHostOverride, hasUserHost := ruleHostOverride, hasRuleHostOverride
			if !hasUserHost {
				userHostOverride, hasUserHost = extractHostHeaderOverride(backend.Filters)
			}
			if hasUserHost {
				backend.Filters = stripHostFromRequestHeaderModifier(backend.Filters)
			}

			// Track the backend cert hostname separately from the Host
			// rewrite value. The two can diverge when the user sets a Host
			// override — URLRewrite.Hostname carries the user's value to
			// Envoy, while certHostname (propagated via an EndpointSlice
			// annotation and read by the gateway controller) is used for
			// BackendTLSPolicy SAN validation against the real backend.
			var certHostname string
			var rewriteHostname string
			if hasUserHost {
				rewriteHostname = gatewayutil.NormalizeHostname(userHostOverride)
			}

			// For HTTPS endpoints with IP addresses, require tls.hostname for certificate validation
			// and use it as the Host header for the upstream request.
			if u.Scheme == SchemeHTTPS && isIPAddress {
				if backend.TLS == nil || backend.TLS.Hostname == nil || *backend.TLS.Hostname == "" {
					return nil, fmt.Errorf("HTTPS endpoint with IP address requires tls.hostname for backend %d in rule %d", backendIndex, ruleIndex)
				}
				certHostname = gatewayutil.NormalizeHostname(*backend.TLS.Hostname)
				if rewriteHostname == "" {
					rewriteHostname = certHostname
				}
			} else if !isIPAddress && backend.Connector == nil {
				// For FQDN endpoints, rewrite the Host header to match the
				// backend hostname unless the user supplied an override.
				certHostname = gatewayutil.NormalizeHostname(host)
				if rewriteHostname == "" {
					rewriteHostname = certHostname
				}
			} else if backend.Connector != nil && net.ParseIP(host) == nil {
				certHostname = gatewayutil.NormalizeHostname(host)
			}

			rewriteHostnames[backendIndex] = rewriteHostname

			epAnnotations := map[string]string{}
			if certHostname != "" {
				// Surface the backend cert hostname so the gateway controller
				// can build the BackendTLSPolicy without relying on the
				// URLRewrite filter (which may now carry a user-supplied Host
				// override instead of the real backend FQDN).
				epAnnotations[BackendCertHostnameAnnotation] = certHostname
			}
			endpointSlice := &discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:   httpProxy.Namespace,
					Name:        fmt.Sprintf("%s-%d-%d", httpProxy.Name, ruleIndex, backendIndex),
					Annotations: epAnnotations,
				},
				AddressType: addressType,
				Endpoints: []discoveryv1.Endpoint{
					{
						Addresses: []string{
							endpointHost,
						},
						Conditions: discoveryv1.EndpointConditions{
							Ready:       ptr.To(true),
							Serving:     ptr.To(true),
							Terminating: ptr.To(false),
						},
					},
				},
				Ports: []discoveryv1.EndpointPort{
					{
						Name:        ptr.To(fmt.Sprintf("httpproxy-%d-%d", ruleIndex, backendIndex)),
						Protocol:    ptr.To(v1.ProtocolTCP),
						AppProtocol: ptr.To(appProtocol),
						Port:        ptr.To(int32(backendPort)),
					},
				},
			}

			desiredEndpointSlices = append(desiredEndpointSlices, endpointSlice)

			backendRefs[backendIndex] = gatewayv1.HTTPBackendRef{
				BackendRef: gatewayv1.BackendRef{
					BackendObjectReference: gatewayv1.BackendObjectReference{
						Group: ptr.To(gatewayv1.Group("discovery.k8s.io")),
						Kind:  ptr.To(gatewayv1.Kind("EndpointSlice")),
						Name:  gatewayv1.ObjectName(endpointSlice.Name),
						Port:  ptr.To(gatewayv1.PortNumber(backendPort)),
					},
					Weight: backend.Weight,
				},
				Filters: backend.Filters,
			}
		}

		ruleFilters = applyRewriteHostnames(ruleFilters, backendRefs, rewriteHostnames)

		desiredRouteRules[ruleIndex] = gatewayv1.HTTPRouteRule{
			Name:        rule.Name,
			Matches:     rule.Matches,
			Filters:     ruleFilters,
			BackendRefs: backendRefs,
			Timeouts:    rule.Timeouts,
		}
	}

	httpRoute.Spec.Rules = desiredRouteRules

	return &desiredHTTPProxyResources{
		gateway:            gateway,
		httpRoute:          httpRoute,
		endpointSlices:     desiredEndpointSlices,
		httpRouteFilters:   desiredRouteFilters,
		partialProgramming: partial,
	}, nil
}

func hasControllerConflict(obj, owner metav1.Object) bool {
	if t := obj.GetCreationTimestamp(); t.IsZero() {
		return false
	}

	return controllerutil.HasControllerReference(obj) && !metav1.IsControlledBy(obj, owner)
}

// buildAvailabilityStatuses builds HostnameStatus entries with the Available
// condition based on which hostnames were accepted vs in-use.
func buildAvailabilityStatuses(
	acceptedHostnames sets.Set[gatewayv1.Hostname],
	inUseHostnames sets.Set[string],
	generation int64,
) []networkingv1alpha.HostnameStatus {
	statuses := make([]networkingv1alpha.HostnameStatus, 0, acceptedHostnames.Len()+inUseHostnames.Len())

	for hostname := range acceptedHostnames {
		hs := networkingv1alpha.HostnameStatus{Hostname: string(hostname)}
		apimeta.SetStatusCondition(&hs.Conditions, metav1.Condition{
			Type:               networkingv1alpha.HostnameConditionAvailable,
			Status:             metav1.ConditionTrue,
			Reason:             networkingv1alpha.HostnameAvailableReasonClaimed,
			Message:            "Hostname successfully claimed",
			ObservedGeneration: generation,
		})
		statuses = append(statuses, hs)
	}

	for hostname := range inUseHostnames {
		hs := networkingv1alpha.HostnameStatus{Hostname: hostname}
		apimeta.SetStatusCondition(&hs.Conditions, metav1.Condition{
			Type:               networkingv1alpha.HostnameConditionAvailable,
			Status:             metav1.ConditionFalse,
			Reason:             networkingv1alpha.HostnameAvailableReasonInUse,
			Message:            "Hostname is already in use by another resource",
			ObservedGeneration: generation,
		})
		statuses = append(statuses, hs)
	}

	return statuses
}

// buildVerificationStatuses reports, per custom hostname, whether its
// ownership is proven, and if not, the gateway's reason: a wildcard without
// DNS proof says so rather than reading like any unverified hostname.
func buildVerificationStatuses(
	httpProxy *networkingv1alpha.HTTPProxy,
	accepted sets.Set[gatewayv1.Hostname],
	inUse sets.Set[string],
	unverified map[string]metav1.Condition,
) []networkingv1alpha.HostnameStatus {
	statuses := make([]networkingv1alpha.HostnameStatus, 0, len(httpProxy.Spec.Hostnames))
	for _, hostname := range httpProxy.Spec.Hostnames {
		condition := metav1.Condition{
			Type:               networkingv1alpha.HostnameConditionVerified,
			ObservedGeneration: httpProxy.Generation,
		}
		listenerCondition, refused := unverified[string(hostname)]
		switch {
		case accepted.Has(hostname) || inUse.Has(string(hostname)):
			condition.Status = metav1.ConditionTrue
			condition.Reason = networkingv1alpha.HostnameVerifiedReasonVerified
			condition.Message = "Ownership of this hostname is verified"
		case refused:
			condition.Status = metav1.ConditionFalse
			condition.Reason = listenerCondition.Reason
			if condition.Reason == networkingv1alpha.UnverifiedHostnamesPresent {
				condition.Reason = networkingv1alpha.HostnameVerifiedReasonPendingVerification
			}
			condition.Message = listenerCondition.Message
		default:
			continue
		}
		hs := networkingv1alpha.HostnameStatus{Hostname: string(hostname)}
		apimeta.SetStatusCondition(&hs.Conditions, condition)
		statuses = append(statuses, hs)
	}
	return statuses
}

// explainInUseHostnames carries the gateway's reason a hostname could not be
// claimed onto its Available condition, so a hostname refused for sitting
// under another project's wildcard says so.
func explainInUseHostnames(statuses []networkingv1alpha.HostnameStatus, messages map[string]string) {
	for i := range statuses {
		message := messages[statuses[i].Hostname]
		if message == "" {
			continue
		}
		for j := range statuses[i].Conditions {
			c := &statuses[i].Conditions[j]
			if c.Type == networkingv1alpha.HostnameConditionAvailable && c.Reason == networkingv1alpha.HostnameAvailableReasonInUse {
				c.Message = message
			}
		}
	}
}

// buildDNSStatuses queries DNSRecordSets owned by the Gateway and builds
// HostnameStatus entries with the DNSRecordProgrammed condition.
func (r *HTTPProxyReconciler) buildDNSStatuses(
	ctx context.Context,
	cl client.Client,
	gateway *gatewayv1.Gateway,
	generation int64,
) []networkingv1alpha.HostnameStatus {
	if !r.Config.Gateway.EnableDNSIntegration {
		return nil
	}

	logger := log.FromContext(ctx)

	var recordSets dnsv1alpha1.DNSRecordSetList
	if err := cl.List(ctx, &recordSets,
		client.InNamespace(gateway.Namespace),
		client.MatchingLabels{
			labelDNSManaged:    labelValueTrue,
			labelDNSSourceKind: KindGateway,
			labelDNSSourceName: gateway.Name,
		},
	); err != nil {
		// Log error but don't fail - DNS statuses are supplementary
		logger.Error(err, "failed to list DNSRecordSets for hostname status")
		return nil
	}

	statuses := make([]networkingv1alpha.HostnameStatus, 0, len(recordSets.Items))
	for _, rs := range recordSets.Items {
		hostname := rs.Annotations[annotationDNSHostname]
		if hostname == "" {
			continue
		}

		hs := networkingv1alpha.HostnameStatus{Hostname: hostname}

		// Check DNSRecordSet's Programmed condition
		programmedCond := apimeta.FindStatusCondition(rs.Status.Conditions, conditionTypeProgrammed)
		if programmedCond != nil && programmedCond.Status == metav1.ConditionTrue {
			apimeta.SetStatusCondition(&hs.Conditions, metav1.Condition{
				Type:               networkingv1alpha.HostnameConditionDNSRecordProgrammed,
				Status:             metav1.ConditionTrue,
				Reason:             networkingv1alpha.DNSRecordReasonCreated,
				Message:            "DNS record is programmed",
				ObservedGeneration: generation,
			})
		} else {
			reason := networkingv1alpha.DNSRecordReasonPending
			message := "DNS record is pending"
			if programmedCond != nil {
				reason = programmedCond.Reason
				message = programmedCond.Message
			}
			apimeta.SetStatusCondition(&hs.Conditions, metav1.Condition{
				Type:               networkingv1alpha.HostnameConditionDNSRecordProgrammed,
				Status:             metav1.ConditionFalse,
				Reason:             reason,
				Message:            message,
				ObservedGeneration: generation,
			})
		}

		statuses = append(statuses, hs)
	}

	return statuses
}

// buildCertificateStatuses reads cert-manager Certificate resources from the
// downstream cluster for each HTTPS listener and returns HostnameStatus entries
// with the CertificateReady condition set. Returns nil when DownstreamCluster is
// nil (downstream unavailable).
func (r *HTTPProxyReconciler) buildCertificateStatuses(
	ctx context.Context,
	upstreamClient client.Client,
	clusterName string,
	gateway *gatewayv1.Gateway,
	httpProxy *networkingv1alpha.HTTPProxy,
) []networkingv1alpha.HostnameStatus {
	if r.DownstreamCluster == nil {
		return nil
	}

	downstreamStrategy := downstreamclient.NewMappedNamespaceResourceStrategy(
		clusterName,
		upstreamClient,
		r.DownstreamCluster.GetClient(),
	)
	downstreamNamespaceName, err := downstreamStrategy.GetDownstreamNamespaceNameForUpstreamNamespace(ctx, httpProxy.Namespace)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to get downstream namespace for certificate status")
		return nil
	}

	downstreamClient := downstreamStrategy.GetClient()
	httpsListenerCount := 0
	for _, l := range gateway.Spec.Listeners {
		if l.Protocol == gatewayv1.HTTPSProtocolType && l.Hostname != nil {
			httpsListenerCount++
		}
	}
	statuses := make([]networkingv1alpha.HostnameStatus, 0, httpsListenerCount)

	wildcardSuffix := "." + r.Config.Gateway.TargetDomain

	for _, l := range gateway.Spec.Listeners {
		if l.Protocol != gatewayv1.HTTPSProtocolType || l.Hostname == nil {
			continue
		}

		hs := networkingv1alpha.HostnameStatus{Hostname: string(*l.Hostname)}

		hostname := string(*l.Hostname)
		hostnameUnderWildcard := strings.HasSuffix(hostname, wildcardSuffix) || hostname == r.Config.Gateway.TargetDomain
		useSharedTLS := hostnameUnderWildcard && r.Config.Gateway.HasDefaultListenerTLSSecret()

		if useSharedTLS {
			apimeta.SetStatusCondition(&hs.Conditions, metav1.Condition{
				Type:               networkingv1alpha.HostnameConditionCertificateReady,
				Status:             metav1.ConditionTrue,
				Reason:             networkingv1alpha.CertificateReadyReasonCertificateIssued,
				Message:            "Using shared wildcard TLS certificate",
				ObservedGeneration: httpProxy.Generation,
			})
			statuses = append(statuses, hs)
			continue
		}

		certName := resourcename.GetValidDNS1123Name(fmt.Sprintf("%s-%s", gateway.Name, l.Name))

		if r.Config.Gateway.CertificateService.Enabled && isSingleLabelWildcard(hostname) {
			apimeta.SetStatusCondition(&hs.Conditions, r.tlsCertificateReadyCondition(ctx, upstreamClient, downstreamClient, downstreamNamespaceName, gateway.Namespace, tlsCertificateName(gateway.Name, l.Name), listenerCertificateSecretName(gateway.Name, l.Name), hostname, listenerStatusConditions(gateway, l.Name), httpProxy.Generation))
			statuses = append(statuses, hs)
			continue
		}

		certificate := newUnstructuredForGVK(certificateGVK)
		certKey := client.ObjectKey{Namespace: downstreamNamespaceName, Name: certName}

		if err := downstreamClient.Get(ctx, certKey, certificate); err != nil {
			if apierrors.IsNotFound(err) {
				apimeta.SetStatusCondition(&hs.Conditions, metav1.Condition{
					Type:               networkingv1alpha.HostnameConditionCertificateReady,
					Status:             metav1.ConditionFalse,
					Reason:             networkingv1alpha.CertificateReadyReasonPending,
					Message:            "Certificate not found in downstream cluster",
					ObservedGeneration: httpProxy.Generation,
				})
			} else {
				apimeta.SetStatusCondition(&hs.Conditions, metav1.Condition{
					Type:               networkingv1alpha.HostnameConditionCertificateReady,
					Status:             metav1.ConditionUnknown,
					Reason:             networkingv1alpha.CertificateReadyReasonPending,
					Message:            fmt.Sprintf("Failed to get certificate: %v", err),
					ObservedGeneration: httpProxy.Generation,
				})
			}
			statuses = append(statuses, hs)
			continue
		}

		ready, err := isCertificateReady(certificate)
		if err != nil {
			apimeta.SetStatusCondition(&hs.Conditions, metav1.Condition{
				Type:               networkingv1alpha.HostnameConditionCertificateReady,
				Status:             metav1.ConditionUnknown,
				Reason:             networkingv1alpha.CertificateReadyReasonPending,
				Message:            fmt.Sprintf("Failed to check certificate status: %v", err),
				ObservedGeneration: httpProxy.Generation,
			})
			statuses = append(statuses, hs)
			continue
		}

		if ready {
			apimeta.SetStatusCondition(&hs.Conditions, metav1.Condition{
				Type:               networkingv1alpha.HostnameConditionCertificateReady,
				Status:             metav1.ConditionTrue,
				Reason:             networkingv1alpha.CertificateReadyReasonCertificateIssued,
				Message:            "Certificate is ready",
				ObservedGeneration: httpProxy.Generation,
			})
		} else {
			reason, message := getCertificateReadyConditionReason(certificate)
			apimeta.SetStatusCondition(&hs.Conditions, metav1.Condition{
				Type:               networkingv1alpha.HostnameConditionCertificateReady,
				Status:             metav1.ConditionFalse,
				Reason:             reason,
				Message:            message,
				ObservedGeneration: httpProxy.Generation,
			})
		}
		statuses = append(statuses, hs)
	}

	return statuses
}

// listenerStatusConditions returns the conditions the gateway reports for one
// of its listeners, or nil.
func listenerStatusConditions(gateway *gatewayv1.Gateway, listener gatewayv1.SectionName) []metav1.Condition {
	for _, ls := range gateway.Status.Listeners {
		if ls.Name == listener {
			return ls.Conditions
		}
	}
	return nil
}

// getCertificateReadyConditionReason returns the reason and message for the
// CertificateReady condition based on the cert-manager Certificate's Ready condition.
func getCertificateReadyConditionReason(certificate *unstructured.Unstructured) (string, string) {
	conditions, found, err := unstructured.NestedSlice(certificate.Object, jsonKeyStatus, "conditions")
	if err != nil || !found {
		return networkingv1alpha.CertificateReadyReasonPending, "Certificate status not yet available"
	}

	for _, cond := range conditions {
		condMap, ok := cond.(map[string]any)
		if !ok {
			continue
		}
		if condMap[jsonKeyType] != certManagerConditionTypeReady {
			continue
		}
		if condMap[jsonKeyStatus] == string(metav1.ConditionTrue) {
			return networkingv1alpha.CertificateReadyReasonCertificateIssued, "Certificate is ready"
		}
		// Ready=False
		reason, _ := condMap["reason"].(string)
		message, _ := condMap["message"].(string)
		if message == "" {
			message = "Certificate is not ready"
		}
		// Treat known failure reasons as ProvisioningFailed
		switch reason {
		case "InvalidCertificate", "CertificateRequestFailed":
			return networkingv1alpha.CertificateReadyReasonProvisioningFailed, message
		case "DoesNotExist":
			// cert-manager: "Issuing certificate as Secret does not exist" — normal during first issuance
			return networkingv1alpha.CertificateReadyReasonPending, "We're provisioning and applying a certificate to this hostname - it may take a few minutes"
		default:
			// Translate raw cert-manager message when it's the "Secret does not exist" issuance message
			if strings.Contains(message, "Issuing certificate as Secret does not exist") {
				return networkingv1alpha.CertificateReadyReasonPending, "We're provisioning and applying a certificate to this hostname - it may take a few minutes"
			}
			return networkingv1alpha.CertificateReadyReasonPending, message
		}
	}

	return networkingv1alpha.CertificateReadyReasonPending, "Certificate status not yet available"
}

// setCertificatesReadyCondition sets or removes the CertificatesReady aggregate
// condition on HTTPProxy status based on per-hostname certificate statuses.
func (r *HTTPProxyReconciler) setCertificatesReadyCondition(
	httpProxy *networkingv1alpha.HTTPProxy,
	certificateStatuses []networkingv1alpha.HostnameStatus,
	gateway *gatewayv1.Gateway,
) {
	hasHTTPSListeners := false
	for _, l := range gateway.Spec.Listeners {
		if l.Protocol == gatewayv1.HTTPSProtocolType && l.Hostname != nil {
			hasHTTPSListeners = true
			break
		}
	}

	if certificateStatuses == nil {
		if hasHTTPSListeners {
			apimeta.SetStatusCondition(&httpProxy.Status.Conditions, metav1.Condition{
				Type:               networkingv1alpha.HTTPProxyConditionCertificatesReady,
				Status:             metav1.ConditionUnknown,
				Reason:             networkingv1alpha.CertificatesReadyReasonCertificatesPending,
				Message:            "Downstream cluster unavailable; certificate status unknown",
				ObservedGeneration: httpProxy.Generation,
			})
		} else {
			apimeta.RemoveStatusCondition(&httpProxy.Status.Conditions, networkingv1alpha.HTTPProxyConditionCertificatesReady)
		}
		return
	}

	if len(certificateStatuses) == 0 {
		apimeta.RemoveStatusCondition(&httpProxy.Status.Conditions, networkingv1alpha.HTTPProxyConditionCertificatesReady)
		return
	}

	byHostname := make(map[string]networkingv1alpha.HostnameStatus)
	for _, hs := range httpProxy.Status.HostnameStatuses {
		byHostname[hs.Hostname] = hs
	}

	anyFailed := false
	anyPending := false
	allReady := true

	for _, hs := range certificateStatuses {
		merged, ok := byHostname[hs.Hostname]
		if !ok {
			anyPending = true
			allReady = false
			continue
		}
		cond := apimeta.FindStatusCondition(merged.Conditions, networkingv1alpha.HostnameConditionCertificateReady)
		if cond == nil {
			anyPending = true
			allReady = false
			continue
		}
		if cond.Status != metav1.ConditionTrue {
			allReady = false
			if cond.Reason == networkingv1alpha.CertificateReadyReasonProvisioningFailed {
				anyFailed = true
			} else {
				anyPending = true
			}
		}
	}

	if anyFailed {
		apimeta.SetStatusCondition(&httpProxy.Status.Conditions, metav1.Condition{
			Type:               networkingv1alpha.HTTPProxyConditionCertificatesReady,
			Status:             metav1.ConditionFalse,
			Reason:             networkingv1alpha.CertificatesReadyReasonCertificatesFailed,
			Message:            "One or more certificates failed to provision",
			ObservedGeneration: httpProxy.Generation,
		})
	} else if anyPending || !allReady {
		apimeta.SetStatusCondition(&httpProxy.Status.Conditions, metav1.Condition{
			Type:               networkingv1alpha.HTTPProxyConditionCertificatesReady,
			Status:             metav1.ConditionFalse,
			Reason:             networkingv1alpha.CertificatesReadyReasonCertificatesPending,
			Message:            "One or more certificates are pending or in progress",
			ObservedGeneration: httpProxy.Generation,
		})
	} else {
		apimeta.SetStatusCondition(&httpProxy.Status.Conditions, metav1.Condition{
			Type:               networkingv1alpha.HTTPProxyConditionCertificatesReady,
			Status:             metav1.ConditionTrue,
			Reason:             networkingv1alpha.CertificatesReadyReasonAllCertificatesReady,
			Message:            "All certificates are ready",
			ObservedGeneration: httpProxy.Generation,
		})
	}
}

// mergeHostnameStatuses merges multiple slices of HostnameStatus, combining
// conditions for the same hostname. Returns a sorted slice for deterministic output.
func mergeHostnameStatuses(statusSets ...[]networkingv1alpha.HostnameStatus) []networkingv1alpha.HostnameStatus {
	byHostname := make(map[string]*networkingv1alpha.HostnameStatus)

	for _, statuses := range statusSets {
		for _, hs := range statuses {
			if existing, ok := byHostname[hs.Hostname]; ok {
				for _, c := range hs.Conditions {
					apimeta.SetStatusCondition(&existing.Conditions, c)
				}
				existing.DNSRecords = append(existing.DNSRecords, hs.DNSRecords...)
			} else {
				copy := hs
				byHostname[hs.Hostname] = &copy
			}
		}
	}

	result := make([]networkingv1alpha.HostnameStatus, 0, len(byHostname))
	for _, hs := range byHostname {
		result = append(result, *hs)
	}

	// Sort for deterministic output
	slices.SortFunc(result, func(a, b networkingv1alpha.HostnameStatus) int {
		return strings.Compare(a.Hostname, b.Hostname)
	})

	return result
}

// preserveHostnameConditionTransitions retains the original LastTransitionTime
// for hostname conditions whose Status has not changed. Without this, freshly-
// built HostnameStatus objects always get LastTransitionTime=now, which causes
// a spurious status diff on every reconcile and drives an infinite loop.
func preserveHostnameConditionTransitions(
	newStatuses, oldStatuses []networkingv1alpha.HostnameStatus,
) {
	oldByHostname := make(map[string]networkingv1alpha.HostnameStatus, len(oldStatuses))
	for _, hs := range oldStatuses {
		oldByHostname[hs.Hostname] = hs
	}

	for i, newHS := range newStatuses {
		oldHS, ok := oldByHostname[newHS.Hostname]
		if !ok {
			continue
		}
		for j, newCond := range newHS.Conditions {
			oldCond := apimeta.FindStatusCondition(oldHS.Conditions, newCond.Type)
			if oldCond != nil && oldCond.Status == newCond.Status {
				newStatuses[i].Conditions[j].LastTransitionTime = oldCond.LastTransitionTime
			}
		}
	}
}

func (r *HTTPProxyReconciler) cleanupDownstreamAnchor(
	ctx context.Context,
	upstreamClient client.Client,
	clusterName string,
	httpProxy *networkingv1alpha.HTTPProxy,
) error {
	if r.DownstreamCluster == nil {
		return nil
	}

	downstreamStrategy := downstreamclient.NewMappedNamespaceResourceStrategy(
		clusterName,
		upstreamClient,
		r.DownstreamCluster.GetClient(),
	)

	return downstreamStrategy.DeleteAnchorForObject(ctx, httpProxy)
}

func markDerivedResourceInvalid(ctx context.Context, acceptedCondition *metav1.Condition, step string, err error) {
	log.FromContext(ctx).Info("derived resource rejected by validation", "step", step, "error", err.Error())
	message, ok := derivedResourceInvalidMessage(err)
	if !ok {
		message = "The HTTPProxy cannot be programmed: a resource generated from it was rejected by validation"
	}
	acceptedCondition.Status = metav1.ConditionFalse
	acceptedCondition.Reason = networkingv1alpha.HTTPProxyReasonDerivedResourceInvalid
	acceptedCondition.Message = sanitizeConditionMessage(message)
}

func derivedResourceInvalidMessage(err error) (string, bool) {
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Details == nil {
		return "", false
	}
	details := status.Status().Details

	causes := make([]string, 0, len(details.Causes))
	for _, cause := range details.Causes {
		if cause.Field == "" || cause.Field == "<nil>" {
			continue
		}
		causes = append(causes, fmt.Sprintf("%s: %s", cause.Field, cause.Message))
	}
	if len(causes) == 0 {
		return "", false
	}

	kind := details.Kind
	if kind == "" {
		kind = "resource"
	}
	return fmt.Sprintf("The HTTPProxy cannot be programmed: the %s generated from it is invalid: %s", kind, strings.Join(causes, "; ")), true
}

const maxConditionMessageRunes = 512

var conditionMessageURL = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://\S+`)

func sanitizeConditionMessage(msg string) string {
	msg = conditionMessageURL.ReplaceAllString(msg, "<redacted>")
	msg = strings.Join(strings.Fields(msg), " ")
	if runes := []rune(msg); len(runes) > maxConditionMessageRunes {
		msg = string(runes[:maxConditionMessageRunes-1]) + "…"
	}
	return msg
}

func cleanupConnectorOfflineHTTPRouteFilter(ctx context.Context, cl client.Client, httpProxy *networkingv1alpha.HTTPProxy) error {
	filterKey := client.ObjectKey{Namespace: httpProxy.Namespace, Name: connectorOfflineFilterName(httpProxy)}
	var filter envoygatewayv1alpha1.HTTPRouteFilter
	if err := cl.Get(ctx, filterKey, &filter); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return cl.Delete(ctx, &filter)
}

func connectorOfflineFilterName(httpProxy *networkingv1alpha.HTTPProxy) string {
	return fmt.Sprintf("%s-%s", connectorOfflineFilterPrefix, httpProxy.Name)
}
