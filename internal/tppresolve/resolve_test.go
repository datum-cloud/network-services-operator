// SPDX-License-Identifier: AGPL-3.0-only

package tppresolve

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
)

type policy struct {
	name string
	refs []Ref
}

func policyRefs(p *policy) []Ref { return p.refs }

func ref(kind, name, section string) Ref {
	r := Ref{}
	r.Group = gatewayv1.GroupName
	r.Kind = gatewayv1.Kind(kind)
	r.Name = gatewayv1.ObjectName(name)
	if section != "" {
		r.SectionName = ptr.To(gatewayv1.SectionName(section))
	}
	return r
}

func governing(policies []policy, rule string) string {
	p := Governing(policies, policyRefs, "gw", "route", rule)
	if p == nil {
		return ""
	}
	return p.name
}

func TestGoverning(t *testing.T) {
	t.Parallel()

	gateway := policy{"gateway", []Ref{ref(KindGateway, "gw", "")}}
	listener := policy{"listener", []Ref{ref(KindGateway, "gw", "https")}}
	route := policy{"route", []Ref{ref(KindHTTPRoute, "route", "")}}
	emptySection := policy{"empty-section", []Ref{ref(KindHTTPRoute, "route", "")}}
	emptySection.refs[0].SectionName = ptr.To(gatewayv1.SectionName(""))
	api := policy{"api", []Ref{ref(KindHTTPRoute, "route", "api")}}
	otherRoute := policy{"other", []Ref{ref(KindHTTPRoute, "other", "")}}

	assert.Empty(t, governing(nil, "api"))
	assert.Empty(t, governing([]policy{otherRoute}, "api"))
	assert.Equal(t, "gateway", governing([]policy{gateway}, "api"))
	assert.Equal(t, "listener", governing([]policy{listener}, "api"))
	assert.Equal(t, "route", governing([]policy{gateway, route}, "api"))
	assert.Equal(t, "empty-section", governing([]policy{gateway, emptySection}, "api"))
	assert.Equal(t, "api", governing([]policy{gateway, route, api}, "api"))
	assert.Equal(t, "route", governing([]policy{gateway, route, api}, "web"))
	assert.Equal(t, "route", governing([]policy{gateway, route, api}, ""))
	assert.Equal(t, "gateway", governing([]policy{gateway, api}, "web"))
	assert.Equal(t, "route", governing([]policy{route, emptySection}, "api"))
}

func TestSort(t *testing.T) {
	t.Parallel()

	at := func(name string, minute int) networkingv1alpha.TrafficProtectionPolicy {
		return networkingv1alpha.TrafficProtectionPolicy{ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC)),
		}}
	}
	policies := []networkingv1alpha.TrafficProtectionPolicy{at("c", 1), at("b", 2), at("a", 2), at("d", 0)}
	Sort(policies)

	names := make([]string, 0, len(policies))
	for _, p := range policies {
		names = append(names, p.Name)
	}
	assert.Equal(t, []string{"d", "c", "a", "b"}, names)
}
