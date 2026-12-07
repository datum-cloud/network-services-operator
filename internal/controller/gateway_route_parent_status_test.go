// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func sectionRef(section string) gatewayv1.ParentReference {
	return gatewayv1.ParentReference{Name: "test", SectionName: ptr.To(gatewayv1.SectionName(section))}
}

func ownStaleStatus(ref gatewayv1.ParentReference) gatewayv1.RouteParentStatus {
	return gatewayv1.RouteParentStatus{
		ControllerName: "test",
		ParentRef:      ref,
		Conditions: []metav1.Condition{{
			Type:   string(gatewayv1.RouteConditionResolvedRefs),
			Status: metav1.ConditionFalse,
			Reason: routeReasonPortNotFound,
		}},
	}
}

func (r *missingBackendRig) routeStatus(route *gatewayv1.HTTPRoute) []gatewayv1.RouteParentStatus {
	r.t.Helper()
	var got gatewayv1.HTTPRoute
	require.NoError(r.t, r.upstream.Get(r.ctx, client.ObjectKeyFromObject(route), &got))
	return got.Status.Parents
}

func resolvedRefsOf(parent gatewayv1.RouteParentStatus) *metav1.Condition {
	return apimeta.FindStatusCondition(parent.Conditions, string(gatewayv1.RouteConditionResolvedRefs))
}

func TestOurNameOnlyEntryIsPrunedOnceTheSpecRefNamesASection(t *testing.T) {
	foreign := foreignParentStatus(gatewayv1.ParentReference{Name: "test"})
	route := routeToEndpointSlice("route", "gone")
	route.Spec.ParentRefs = []gatewayv1.ParentReference{sectionRef("default-https")}
	route.Status.Parents = []gatewayv1.RouteParentStatus{ownStaleStatus(gatewayv1.ParentReference{Name: "test"}), foreign}
	rig := newMissingBackendRig(t, route)

	rig.reconcileRoutes()

	parents := rig.routeStatus(route)
	require.Len(t, parents, 2)
	assert.Equal(t, foreign, parents[0])
	assert.Equal(t, sectionRef("default-https"), parents[1].ParentRef)
	assert.Equal(t, gatewayv1.GatewayController("test"), parents[1].ControllerName)
}

func TestOurEntryForAnEditedSectionIsPrunedOnRecovery(t *testing.T) {
	foreign := foreignParentStatus(sectionRef("legacy"))
	route := routeToEndpointSlice("route", "present")
	route.Spec.ParentRefs = []gatewayv1.ParentReference{sectionRef("default-https")}
	route.Status.Parents = []gatewayv1.RouteParentStatus{ownStaleStatus(sectionRef("legacy")), foreign}
	rig := newMissingBackendRig(t, route)
	require.NoError(t, rig.upstream.Create(rig.ctx, backendSlice("present")))

	rig.reconcileRoutes()

	parents := rig.routeStatus(route)
	for _, parent := range parents {
		if parent.ControllerName == "test" {
			assert.NotEqual(t, sectionRef("legacy"), parent.ParentRef, "our entry for the old section is gone")
		}
	}
	assert.Contains(t, parents, foreign, "the other controller's entry survives")
}

func TestOurEntryForAnEditedSectionIsPrunedOnTheErrorPath(t *testing.T) {
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "test"}}
	foreign := foreignParentStatus(sectionRef("legacy"))
	route := routeToEndpointSlice("route", "present")
	route.Spec.ParentRefs = []gatewayv1.ParentReference{sectionRef("default-https")}
	route.Status.Parents = []gatewayv1.RouteParentStatus{ownStaleStatus(sectionRef("legacy")), foreign}
	var result Result

	reportRouteConfigError(&result, nil, gw, "test", route, &routeConfigError{reason: routeReasonPortNotFound, message: "m"})

	require.Len(t, route.Status.Parents, 2)
	assert.Equal(t, foreign, route.Status.Parents[0])
	assert.Equal(t, sectionRef("default-https"), route.Status.Parents[1].ParentRef)
}

func TestEveryRefToTheGatewayGetsItsOwnStatusOnTheErrorPath(t *testing.T) {
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "test"}}
	route := routeToEndpointSlice("route", "present")
	route.Spec.ParentRefs = []gatewayv1.ParentReference{sectionRef("default-http"), sectionRef("default-https")}
	var result Result

	reportRouteConfigError(&result, nil, gw, "test", route, &routeConfigError{reason: routeReasonPortNotFound, message: "m"})

	require.Len(t, route.Status.Parents, 2)
	for i, section := range []string{"default-http", "default-https"} {
		assert.Equal(t, sectionRef(section), route.Status.Parents[i].ParentRef)
		require.NotNil(t, resolvedRefsOf(route.Status.Parents[i]))
		assert.Equal(t, routeReasonPortNotFound, resolvedRefsOf(route.Status.Parents[i]).Reason)
	}
}

func TestEveryRefToTheGatewayIsReportedAndClearedOnTheMainPath(t *testing.T) {
	foreign := foreignParentStatus(sectionRef("default-http"))
	route := routeToEndpointSlice("route", "gone")
	route.Spec.ParentRefs = []gatewayv1.ParentReference{sectionRef("default-http"), sectionRef("default-https")}
	route.Status.Parents = []gatewayv1.RouteParentStatus{foreign}
	rig := newMissingBackendRig(t, route)

	rig.reconcileRoutes()

	parents := rig.routeStatus(route)
	require.Len(t, parents, 3)
	assert.Equal(t, foreign, parents[0])
	for i, section := range []string{"default-http", "default-https"} {
		assert.Equal(t, sectionRef(section), parents[i+1].ParentRef)
		require.NotNil(t, resolvedRefsOf(parents[i+1]))
		assert.Equal(t, "BackendNotFound", resolvedRefsOf(parents[i+1]).Reason)
	}

	require.NoError(t, rig.upstream.Create(rig.ctx, backendSlice("gone")))

	rig.reconcileRoutes()

	parents = rig.routeStatus(route)
	assert.Contains(t, parents, foreign, "the other controller's entry survives the clear")
	for _, parent := range parents {
		if parent.ControllerName == "test" {
			assert.Nil(t, resolvedRefsOf(parent), "our condition is cleared on %v", parent.ParentRef.SectionName)
		}
	}
}
