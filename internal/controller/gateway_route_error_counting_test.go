// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"testing"
	"time"

	envoygatewayv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.datum.net/network-services-operator/internal/downstreamclient"
)

var endpointSlices = schema.GroupResource{Group: discoveryv1.GroupName, Resource: "endpointslices"}

func httpsBackendSlice(name string) *discoveryv1.EndpointSlice {
	slice := backendSlice(name)
	slice.Ports[0].Name = ptr.To("https")
	slice.Ports[0].AppProtocol = ptr.To(SchemeHTTPS)
	return slice
}

func (r *missingBackendRig) interceptDownstream(funcs interceptor.Funcs) {
	r.downstream = interceptor.NewClient(r.downstream.(client.WithWatch), funcs)
	r.strategy = downstreamclient.NewMappedNamespaceResourceStrategy("test", r.upstream, r.downstream)
}

func (r *missingBackendRig) interceptUpstream(funcs interceptor.Funcs) {
	r.upstream = interceptor.NewClient(r.upstream.(client.WithWatch), funcs)
	r.strategy = downstreamclient.NewMappedNamespaceResourceStrategy("test", r.upstream, r.downstream)
}

func (r *missingBackendRig) reconcileRoutesResult() Result {
	r.t.Helper()
	return r.reconciler.ensureDownstreamGatewayHTTPRoutes(r.ctx, r.upstream, r.gateway, "test", r.hubGateway, r.strategy, nil, nil, nil)
}

func TestAnHTTPSBackendWithoutAHostnameIsReportedOnTheRoute(t *testing.T) {
	rig := newMissingBackendRig(t, routeToEndpointSlice("nohost", "tls"), routeToEndpointSlice("served", "present"))
	require.NoError(t, rig.upstream.Create(rig.ctx, httpsBackendSlice("tls")))
	require.NoError(t, rig.upstream.Create(rig.ctx, backendSlice("present")))

	rig.reconcileRoutes()

	condition := rig.resolvedRefs("nohost")
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, routeReasonBackendHostnameMissing, condition.Reason)
	assert.Contains(t, condition.Message, "test/tls")
	assert.Contains(t, condition.Message, "URLRewrite")
	assert.Contains(t, condition.Message, BackendCertHostnameAnnotation)
	assert.NoError(t, rig.hubService(rig.hubRoute("served").Spec.Rules[0].BackendRefs[0].Name),
		"the other route on the Gateway is still programmed")

	var slice discoveryv1.EndpointSlice
	require.NoError(t, rig.upstream.Get(rig.ctx, client.ObjectKey{Namespace: "test", Name: "tls"}, &slice))
	slice.Annotations = map[string]string{BackendCertHostnameAnnotation: "origin.example.com"}
	require.NoError(t, rig.upstream.Update(rig.ctx, &slice))

	rig.reconcileRoutes()

	assert.Nil(t, rig.resolvedRefs("nohost"), "fixing the backend clears the condition")
	var policy gatewayv1.BackendTLSPolicy
	require.NoError(t, rig.downstream.Get(rig.ctx, client.ObjectKey{
		Namespace: rig.hubGateway.Namespace,
		Name:      string(rig.hubRoute("nohost").Spec.Rules[0].BackendRefs[0].Name),
	}, &policy))
	assert.Equal(t, gatewayv1.PreciseHostname("origin.example.com"), policy.Spec.Validation.Hostname)
}

func TestABackendPortMissingFromItsEndpointSliceIsReportedOnTheRoute(t *testing.T) {
	rig := newMissingBackendRig(t, routeToEndpointSlice("wrongport", "other-port"))
	slice := backendSlice("other-port")
	slice.Ports[0].Port = ptr.To(int32(9090))
	require.NoError(t, rig.upstream.Create(rig.ctx, slice))

	rig.reconcileRoutes()

	condition := rig.resolvedRefs("wrongport")
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, routeReasonPortNotFound, condition.Reason)
	assert.Contains(t, condition.Message, "8080")
}

func TestANewParentStatusCopiesTheRouteParentRef(t *testing.T) {
	route := routeToEndpointSlice("route", "present")
	section := gatewayv1.SectionName("web")
	route.Spec.ParentRefs = []gatewayv1.ParentReference{{
		Group:       ptr.To(gatewayv1.Group(gatewayv1.GroupName)),
		Kind:        ptr.To(gatewayv1.Kind(KindGateway)),
		Namespace:   ptr.To(gatewayv1.Namespace("test")),
		Name:        "test",
		SectionName: &section,
		Port:        ptr.To(gatewayv1.PortNumber(443)),
	}}
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "test"}}
	var result Result

	reportRouteConfigError(&result, nil, gw, "controller", route, &routeConfigError{reason: routeReasonPortNotFound, message: "m"})

	require.Len(t, route.Status.Parents, 1)
	assert.Equal(t, route.Spec.ParentRefs[0], route.Status.Parents[0].ParentRef)
}

func TestADownstreamCreateRacingTheCacheRequeues(t *testing.T) {
	rig := newMissingBackendRig(t, routeToEndpointSlice("route", "present"))
	require.NoError(t, rig.upstream.Create(rig.ctx, backendSlice("present")))
	rig.interceptDownstream(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*discoveryv1.EndpointSlice); ok {
				return apierrors.NewAlreadyExists(endpointSlices, obj.GetName())
			}
			return cl.Create(ctx, obj, opts...)
		},
	})

	result := rig.reconcileRoutesResult()

	require.NoError(t, result.Err)
	assert.Equal(t, conflictRequeueInterval, result.RequeueAfter, "the race requeues after the fixed interval")
}

func TestABackendTrafficPolicyCreateRacingTheCacheRequeues(t *testing.T) {
	route := routeToEndpointSlice("route", "present")
	rig := newMissingBackendRig(t, route)
	slice := backendSlice("present")
	slice.Labels = map[string]string{NetworkServiceBackendLabel: "service"}
	require.NoError(t, rig.upstream.Create(rig.ctx, slice))
	rig.interceptDownstream(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*envoygatewayv1alpha1.BackendTrafficPolicy); ok {
				return apierrors.NewAlreadyExists(schema.GroupResource{
					Group: envoygatewayv1alpha1.GroupName, Resource: "backendtrafficpolicies",
				}, obj.GetName())
			}
			return cl.Create(ctx, obj, opts...)
		},
	})

	result := rig.reconcileRoutesResult()

	require.NoError(t, result.Err)
	assert.Equal(t, conflictRequeueInterval, result.RequeueAfter, "the race requeues after the fixed interval")
}

func TestADownstreamEndpointSliceUpdateConflictRequeues(t *testing.T) {
	rig := newMissingBackendRig(t, routeToEndpointSlice("route", "present"))
	require.NoError(t, rig.upstream.Create(rig.ctx, backendSlice("present")))
	rig.reconcileRoutes()

	var slice discoveryv1.EndpointSlice
	require.NoError(t, rig.upstream.Get(rig.ctx, client.ObjectKey{Namespace: "test", Name: "present"}, &slice))
	slice.Endpoints = []discoveryv1.Endpoint{{Addresses: []string{"8.8.4.4"}}}
	require.NoError(t, rig.upstream.Update(rig.ctx, &slice))
	rig.interceptDownstream(interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*discoveryv1.EndpointSlice); ok {
				return apierrors.NewConflict(endpointSlices, obj.GetName(), nil)
			}
			return cl.Update(ctx, obj, opts...)
		},
	})

	result := rig.reconcileRoutesResult()

	require.NoError(t, result.Err)
	assert.Equal(t, conflictRequeueInterval, result.RequeueAfter, "the conflict requeues after the fixed interval")
}

func TestAnUpstreamEndpointSliceFinalizerConflictRequeues(t *testing.T) {
	rig := newMissingBackendRig(t, routeToEndpointSlice("route", "present"))
	require.NoError(t, rig.upstream.Create(rig.ctx, backendSlice("present")))
	rig.interceptUpstream(interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*discoveryv1.EndpointSlice); ok {
				return apierrors.NewConflict(endpointSlices, obj.GetName(), nil)
			}
			return cl.Update(ctx, obj, opts...)
		},
	})

	result := rig.reconcileRoutesResult()

	require.NoError(t, result.Err)
	assert.Equal(t, conflictRequeueInterval, result.RequeueAfter, "the conflict requeues after the fixed interval")
}

func TestOtherDownstreamWriteFailuresStillSurface(t *testing.T) {
	rig := newMissingBackendRig(t, routeToEndpointSlice("route", "present"))
	require.NoError(t, rig.upstream.Create(rig.ctx, backendSlice("present")))
	rig.interceptDownstream(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Service); ok {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, obj.GetName(), nil)
			}
			return cl.Create(ctx, obj, opts...)
		},
	})

	result := rig.reconcileRoutesResult()

	require.Error(t, result.Err)
	assert.True(t, apierrors.IsForbidden(result.Err))
}

func foreignParentStatus(ref gatewayv1.ParentReference) gatewayv1.RouteParentStatus {
	return gatewayv1.RouteParentStatus{
		ControllerName: "example.com/other-controller",
		ParentRef:      ref,
		Conditions: []metav1.Condition{{
			Type:               string(gatewayv1.RouteConditionAccepted),
			Status:             metav1.ConditionTrue,
			Reason:             string(gatewayv1.RouteReasonAccepted),
			Message:            "accepted by another controller",
			ObservedGeneration: 1,
			LastTransitionTime: metav1.NewTime(time.Unix(1700000000, 0)),
		}},
	}
}

func TestAnotherControllersParentStatusIsLeftAloneWhenAnErrorAppearsAndClears(t *testing.T) {
	foreign := foreignParentStatus(gatewayv1.ParentReference{Name: "test"})
	route := routeToEndpointSlice("route", "other-port")
	route.Status.Parents = []gatewayv1.RouteParentStatus{foreign}
	rig := newMissingBackendRig(t, route)
	slice := backendSlice("other-port")
	slice.Ports[0].Port = ptr.To(int32(9090))
	require.NoError(t, rig.upstream.Create(rig.ctx, slice))

	rig.reconcileRoutes()

	var got gatewayv1.HTTPRoute
	require.NoError(t, rig.upstream.Get(rig.ctx, client.ObjectKeyFromObject(route), &got))
	require.Len(t, got.Status.Parents, 2)
	assert.Equal(t, foreign, got.Status.Parents[0], "the other controller's entry is untouched")
	assert.Equal(t, gatewayv1.GatewayController("test"), got.Status.Parents[1].ControllerName)
	condition := apimeta.FindStatusCondition(got.Status.Parents[1].Conditions, string(gatewayv1.RouteConditionResolvedRefs))
	require.NotNil(t, condition)
	assert.Equal(t, routeReasonPortNotFound, condition.Reason)

	require.NoError(t, rig.upstream.Get(rig.ctx, client.ObjectKey{Namespace: "test", Name: "other-port"}, slice))
	slice.Ports[0].Port = ptr.To(int32(8080))
	require.NoError(t, rig.upstream.Update(rig.ctx, slice))

	rig.reconcileRoutes()

	require.NoError(t, rig.upstream.Get(rig.ctx, client.ObjectKeyFromObject(route), &got))
	require.NotEmpty(t, got.Status.Parents)
	assert.Equal(t, foreign, got.Status.Parents[0], "the other controller's entry is untouched after recovery")
	for _, parent := range got.Status.Parents[1:] {
		assert.Nil(t, apimeta.FindStatusCondition(parent.Conditions, string(gatewayv1.RouteConditionResolvedRefs)),
			"our ResolvedRefs condition is cleared")
	}
}

func TestParentStatusMatchingNeedsTheSameControllerAndFullParentRef(t *testing.T) {
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "test"}}
	web := gatewayv1.SectionName("web")
	api := gatewayv1.SectionName("api")
	specRef := gatewayv1.ParentReference{Name: "test", SectionName: &web, Port: ptr.To(gatewayv1.PortNumber(443))}

	cases := map[string]struct {
		existing gatewayv1.RouteParentStatus
		kept     bool
	}{
		"same controller, different section": {
			existing: gatewayv1.RouteParentStatus{
				ControllerName: "controller",
				ParentRef:      gatewayv1.ParentReference{Name: "test", SectionName: &api, Port: ptr.To(gatewayv1.PortNumber(443))},
			},
		},
		"same controller, different port": {
			existing: gatewayv1.RouteParentStatus{
				ControllerName: "controller",
				ParentRef:      gatewayv1.ParentReference{Name: "test", SectionName: &web, Port: ptr.To(gatewayv1.PortNumber(80))},
			},
		},
		"same controller, no section or port": {
			existing: gatewayv1.RouteParentStatus{
				ControllerName: "controller",
				ParentRef:      gatewayv1.ParentReference{Name: "test"},
			},
		},
		"different controller, same ref": {
			existing: gatewayv1.RouteParentStatus{
				ControllerName: "example.com/other-controller",
				ParentRef:      specRef,
			},
			kept: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			existing := tc.existing
			existing.Conditions = []metav1.Condition{{
				Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, Reason: "Accepted",
			}}
			route := routeToEndpointSlice("route", "present")
			route.Spec.ParentRefs = []gatewayv1.ParentReference{specRef}
			route.Status.Parents = []gatewayv1.RouteParentStatus{*existing.DeepCopy()}
			var result Result

			reportRouteConfigError(&result, nil, gw, "controller", route, &routeConfigError{reason: routeReasonPortNotFound, message: "m"})

			last := route.Status.Parents[len(route.Status.Parents)-1]
			assert.Equal(t, gatewayv1.GatewayController("controller"), last.ControllerName)
			assert.Equal(t, specRef, last.ParentRef)
			if tc.kept {
				require.Len(t, route.Status.Parents, 2)
				assert.Equal(t, existing, route.Status.Parents[0], "the other controller's entry is untouched")
			} else {
				require.Len(t, route.Status.Parents, 1, "our entry for a ref the spec no longer has is pruned")
			}
		})
	}

	t.Run("our own entry with the defaulted ref is updated in place", func(t *testing.T) {
		route := routeToEndpointSlice("route", "present")
		route.Spec.ParentRefs = []gatewayv1.ParentReference{{
			Group:     ptr.To(gatewayv1.Group(gatewayv1.GroupName)),
			Kind:      ptr.To(gatewayv1.Kind(KindGateway)),
			Namespace: ptr.To(gatewayv1.Namespace("test")),
			Name:      "test",
		}}
		route.Status.Parents = []gatewayv1.RouteParentStatus{{
			ControllerName: "controller",
			ParentRef:      gatewayv1.ParentReference{Name: "test"},
		}}
		var result Result

		reportRouteConfigError(&result, nil, gw, "controller", route, &routeConfigError{reason: routeReasonPortNotFound, message: "m"})

		require.Len(t, route.Status.Parents, 1)
		assert.NotNil(t, apimeta.FindStatusCondition(route.Status.Parents[0].Conditions, string(gatewayv1.RouteConditionResolvedRefs)))
	})
}

func TestALastingWriteRaceSurfacesAsAnError(t *testing.T) {
	rig := newMissingBackendRig(t, routeToEndpointSlice("route", "present"))
	require.NoError(t, rig.upstream.Create(rig.ctx, backendSlice("present")))
	racing := true
	rig.interceptDownstream(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*discoveryv1.EndpointSlice); ok && racing {
				return apierrors.NewAlreadyExists(endpointSlices, obj.GetName())
			}
			return cl.Create(ctx, obj, opts...)
		},
	})

	for range maxConsecutiveRouteWriteRaces - 1 {
		result := rig.reconcileRoutesResult()
		require.NoError(t, result.Err)
		require.Equal(t, conflictRequeueInterval, result.RequeueAfter)
	}

	result := rig.reconcileRoutesResult()
	require.Error(t, result.Err, "a race that never clears surfaces instead of polling forever")
	assert.True(t, apierrors.IsAlreadyExists(result.Err))
	assert.Contains(t, result.Err.Error(), "write races in a row")

	racing = false
	require.NoError(t, rig.reconcileRoutesResult().Err)
	remaining := 0
	rig.reconciler.routeWriteRaces.Range(func(any, any) bool { remaining++; return true })
	assert.Zero(t, remaining, "a clean pass resets the count")
}
