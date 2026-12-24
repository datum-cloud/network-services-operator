// SPDX-License-Identifier: AGPL-3.0-only

package tppresolve

import (
	"sort"

	"sigs.k8s.io/gateway-api/apis/v1alpha2"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
)

const (
	KindGateway   = "Gateway"
	KindHTTPRoute = "HTTPRoute"
)

type Ref = v1alpha2.LocalPolicyTargetReferenceWithSectionName

func Sort(policies []networkingv1alpha.TrafficProtectionPolicy) {
	sort.SliceStable(policies, func(i, j int) bool {
		ti := policies[i].CreationTimestamp
		tj := policies[j].CreationTimestamp
		if !ti.Equal(&tj) {
			return ti.Before(&tj)
		}
		return policies[i].Name < policies[j].Name
	})
}

func TargetsGateway(ref Ref, gatewayName string) bool {
	return string(ref.Kind) == KindGateway && string(ref.Name) == gatewayName
}

func TargetsRoute(ref Ref, routeName, ruleName string) bool {
	if routeName == "" || string(ref.Kind) != KindHTTPRoute || string(ref.Name) != routeName {
		return false
	}
	if isWholeRoute(ref) {
		return true
	}
	return ruleName != "" && string(*ref.SectionName) == ruleName
}

func GatewayPolicy[T any](policies []T, refs func(*T) []Ref, gatewayName string) *T {
	for i := range policies {
		for _, ref := range refs(&policies[i]) {
			if TargetsGateway(ref, gatewayName) {
				return &policies[i]
			}
		}
	}
	return nil
}

func RoutePolicy[T any](policies []T, refs func(*T) []Ref, routeName, ruleName string) *T {
	if routeName == "" {
		return nil
	}
	var routeLevel *T
	for i := range policies {
		for _, ref := range refs(&policies[i]) {
			if string(ref.Kind) != KindHTTPRoute || string(ref.Name) != routeName {
				continue
			}
			if isWholeRoute(ref) {
				if routeLevel == nil {
					routeLevel = &policies[i]
				}
				continue
			}
			if ruleName != "" && string(*ref.SectionName) == ruleName {
				return &policies[i]
			}
		}
	}
	return routeLevel
}

func Governing[T any](policies []T, refs func(*T) []Ref, gatewayName, routeName, ruleName string) *T {
	if p := RoutePolicy(policies, refs, routeName, ruleName); p != nil {
		return p
	}
	return GatewayPolicy(policies, refs, gatewayName)
}

func isWholeRoute(ref Ref) bool {
	return ref.SectionName == nil || *ref.SectionName == ""
}
