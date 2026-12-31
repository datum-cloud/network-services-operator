// SPDX-License-Identifier: AGPL-3.0-only

package alb

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/cmd/alb/util"
)

func routeTPP(name, proxyName, rule string, mode networkingv1alpha.TrafficProtectionPolicyMode, paranoia int) *networkingv1alpha.TrafficProtectionPolicy {
	ref := gatewayv1alpha2.LocalPolicyTargetReferenceWithSectionName{
		LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{
			Group: gatewayv1.GroupName, Kind: "HTTPRoute", Name: gatewayv1.ObjectName(proxyName),
		},
	}
	if rule != "" {
		ref.SectionName = ptr.To(gatewayv1.SectionName(rule))
	}
	return &networkingv1alpha.TrafficProtectionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: networkingv1alpha.TrafficProtectionPolicySpec{
			Mode:       mode,
			TargetRefs: []gatewayv1alpha2.LocalPolicyTargetReferenceWithSectionName{ref},
			RuleSets: []networkingv1alpha.TrafficProtectionPolicyRuleSet{{
				Type: networkingv1alpha.TrafficProtectionPolicyOWASPCoreRuleSet,
				OWASPCoreRuleSet: networkingv1alpha.OWASPCRS{
					ParanoiaLevels: networkingv1alpha.ParanoiaLevels{Blocking: paranoia, Detection: paranoia},
				},
			}},
		},
	}
}

func newWAFTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme, err := util.NewScheme()
	require.NoError(t, err)
	return fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&networkingv1alpha.HTTPProxy{}).
		WithObjects(objs...).Build()
}

func storedTPPs(t *testing.T, c client.Client) []networkingv1alpha.TrafficProtectionPolicy {
	t.Helper()
	var list networkingv1alpha.TrafficProtectionPolicyList
	require.NoError(t, c.List(context.Background(), &list, client.InNamespace("default")))
	return list.Items
}

func storedTPP(t *testing.T, c client.Client, name string) *networkingv1alpha.TrafficProtectionPolicy {
	t.Helper()
	got := &networkingv1alpha.TrafficProtectionPolicy{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, got))
	return got
}

func myAppGatewayTPP(mode networkingv1alpha.TrafficProtectionPolicyMode) *networkingv1alpha.TrafficProtectionPolicy {
	p := routeTPP("my-app", "my-app", "", mode, 1)
	p.Spec.TargetRefs[0].Kind = "Gateway"
	return p
}

func olderThan(p *networkingv1alpha.TrafficProtectionPolicy, minutes int) *networkingv1alpha.TrafficProtectionPolicy {
	p.CreationTimestamp = metav1.NewTime(time.Date(2026, 1, 1, 0, 60-minutes, 0, 0, time.UTC))
	return p
}

func addRef(p *networkingv1alpha.TrafficProtectionPolicy, kind, name, rule string) *networkingv1alpha.TrafficProtectionPolicy {
	ref := gatewayv1alpha2.LocalPolicyTargetReferenceWithSectionName{
		LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{
			Group: gatewayv1.GroupName, Kind: gatewayv1.Kind(kind), Name: gatewayv1.ObjectName(name),
		},
	}
	if rule != "" {
		ref.SectionName = ptr.To(gatewayv1.SectionName(rule))
	}
	p.Spec.TargetRefs = append(p.Spec.TargetRefs, ref)
	return p
}

func TestDescribeReportsWAFOnTheRoute(t *testing.T) {
	c := newWAFTestClient(t, twoRuleProxy(),
		routeTPP("edge-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyEnforce, 2))

	out, err := run(t, c, "describe", "my-app")
	require.NoError(t, err)

	assert.Contains(t, out, "Traffic protection: Enforce (paranoia 2)\n")
}

func TestDescribeReportsTheRoutePolicyOverTheGatewayPolicy(t *testing.T) {
	c := newWAFTestClient(t, twoRuleProxy(),
		olderThan(myAppGatewayTPP(networkingv1alpha.TrafficProtectionPolicyObserve), 30),
		routeTPP("edge-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyEnforce, 2))

	out, err := run(t, c, "describe", "my-app")
	require.NoError(t, err)
	assert.Contains(t, out, "Traffic protection: Enforce (paranoia 2)\n")

	out, err = run(t, c, "waf", "describe", "my-app")
	require.NoError(t, err)
	assert.Contains(t, out, "Policy:             edge-waf\n")
}

func TestDescribeReportsWAFPerRuleWhenMixed(t *testing.T) {
	c := newWAFTestClient(t, twoRuleProxy(),
		routeTPP("api-waf", "my-app", "api", networkingv1alpha.TrafficProtectionPolicyObserve, 1))

	out, err := run(t, c, "describe", "my-app")
	require.NoError(t, err)

	assert.Contains(t, out, "Traffic protection: mixed\n  api: Observe (paranoia 1, policy api-waf)\n  web: off\n")
}

func TestDescribeIgnoresWAFOnAnotherLoadBalancersRoute(t *testing.T) {
	c := newWAFTestClient(t, twoRuleProxy(),
		routeTPP("other-waf", "other-app", "", networkingv1alpha.TrafficProtectionPolicyEnforce, 1),
		routeTPP("other-rule-waf", "other-app", "api", networkingv1alpha.TrafficProtectionPolicyEnforce, 1))

	out, err := run(t, c, "describe", "my-app")
	require.NoError(t, err)

	assert.Contains(t, out, "Traffic protection: off")
}

func TestListReportsRouteAndMixedWAF(t *testing.T) {
	other := twoRuleProxy()
	other.Name = "other-app"
	third := twoRuleProxy()
	third.Name = "third-app"
	c := newWAFTestClient(t, twoRuleProxy(), other, third,
		routeTPP("edge-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyEnforce, 1),
		routeTPP("api-waf", "other-app", "api", networkingv1alpha.TrafficProtectionPolicyObserve, 1))

	out, err := run(t, c, "list", "--no-headers")
	require.NoError(t, err)

	assert.Regexp(t, `(?m)^my-app\s.*\sEnforce\s`, out)
	assert.Regexp(t, `(?m)^other-app\s.*\smixed\s`, out)
	assert.Regexp(t, `(?m)^third-app\s.*\s—\s+Pending\s`, out)
}

func TestWAFDescribeReportsEachRuleWhenMixed(t *testing.T) {
	c := newWAFTestClient(t, twoRuleProxy(),
		routeTPP("edge-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyObserve, 1),
		routeTPP("api-waf", "my-app", "api", networkingv1alpha.TrafficProtectionPolicyEnforce, 3))

	out, err := run(t, c, "waf", "describe", "my-app")
	require.NoError(t, err)
	assert.Equal(t, "Traffic protection: mixed\n  api: Enforce (paranoia 3, policy api-waf)\n  web: Observe (paranoia 1, policy edge-waf)\n", out)

	out, err = run(t, c, "waf", "describe", "my-app", "-o", "json")
	require.NoError(t, err)
	assert.Contains(t, out, `"mixed": true`)
	assert.Contains(t, out, `"policy": "api-waf"`)
}

func TestWAFSetUpdatesRouteTargetedPolicyInPlace(t *testing.T) {
	c := newWAFTestClient(t, twoRuleProxy(),
		routeTPP("edge-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyObserve, 1))

	out, err := run(t, c, "waf", "set", "my-app", "--mode", "Enforce", "--paranoia", "3")
	require.NoError(t, err)
	assert.Contains(t, out, `Traffic protection on "my-app" set to Enforce (paranoia 3, policy edge-waf).`)

	policies := storedTPPs(t, c)
	require.Len(t, policies, 1)
	got := policies[0]
	assert.Equal(t, "edge-waf", got.Name)
	assert.Equal(t, networkingv1alpha.TrafficProtectionPolicyEnforce, got.Spec.Mode)
	assert.Equal(t, 3, got.Spec.RuleSets[0].OWASPCoreRuleSet.ParanoiaLevels.Blocking)
	require.Len(t, got.Spec.TargetRefs, 1)
	assert.Equal(t, gatewayv1.Kind("HTTPRoute"), got.Spec.TargetRefs[0].Kind)
	assert.Nil(t, got.Spec.TargetRefs[0].SectionName)
}

func TestWAFSetUpdatesTheRoutePolicyNotTheGatewayPolicy(t *testing.T) {
	c := newWAFTestClient(t, twoRuleProxy(),
		olderThan(myAppGatewayTPP(networkingv1alpha.TrafficProtectionPolicyObserve), 30),
		routeTPP("edge-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyObserve, 1))

	_, err := run(t, c, "waf", "set", "my-app", "--mode", "Enforce")
	require.NoError(t, err)

	assert.Equal(t, networkingv1alpha.TrafficProtectionPolicyEnforce, storedTPP(t, c, "edge-waf").Spec.Mode)
	assert.Equal(t, networkingv1alpha.TrafficProtectionPolicyObserve, storedTPP(t, c, "my-app").Spec.Mode)
}

func TestWAFSetRefusesWhenRulesDiffer(t *testing.T) {
	c := newWAFTestClient(t, twoRuleProxy(),
		olderThan(routeTPP("edge-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyObserve, 1), 30),
		routeTPP("api-waf", "my-app", "api", networkingv1alpha.TrafficProtectionPolicyObserve, 1))

	_, err := run(t, c, "waf", "set", "my-app", "--mode", "Enforce")
	require.Error(t, err)
	assert.Equal(t, util.ExitConflict, exitCode(t, err))
	assert.Contains(t, err.Error(), "api: Observe (paranoia 1, policy api-waf)")
	assert.Contains(t, err.Error(), "web: Observe (paranoia 1, policy edge-waf)")

	for _, p := range storedTPPs(t, c) {
		assert.Equal(t, networkingv1alpha.TrafficProtectionPolicyObserve, p.Spec.Mode, p.Name)
	}
}

func TestWAFSetRefusesWhenOnlySomeRulesAreProtected(t *testing.T) {
	c := newWAFTestClient(t, twoRuleProxy(),
		routeTPP("api-waf", "my-app", "api", networkingv1alpha.TrafficProtectionPolicyObserve, 1))

	_, err := run(t, c, "waf", "set", "my-app", "--mode", "Enforce")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "web: off")
	assert.Len(t, storedTPPs(t, c), 1)
}

func TestWAFSetRefusesAPolicySharedWithAnotherLoadBalancer(t *testing.T) {
	shared := addRef(routeTPP("shared-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyObserve, 1), "Gateway", "other-app", "")
	c := newWAFTestClient(t, twoRuleProxy(), shared)

	_, err := run(t, c, "waf", "set", "my-app", "--mode", "Enforce")
	require.Error(t, err)
	assert.Equal(t, util.ExitConflict, exitCode(t, err))
	assert.Contains(t, err.Error(), "Gateway/other-app")
	assert.Equal(t, networkingv1alpha.TrafficProtectionPolicyObserve, storedTPP(t, c, "shared-waf").Spec.Mode)
}

func TestWAFSetChangesOnlyTheFlagsGiven(t *testing.T) {
	policy := routeTPP("edge-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyObserve, 1)
	policy.Spec.RuleSets[0].OWASPCoreRuleSet.ParanoiaLevels = networkingv1alpha.ParanoiaLevels{Blocking: 1, Detection: 2}
	c := newWAFTestClient(t, twoRuleProxy(), policy)

	_, err := run(t, c, "waf", "set", "my-app", "--paranoia", "3")
	require.NoError(t, err)
	got := storedTPP(t, c, "edge-waf")
	assert.Equal(t, networkingv1alpha.TrafficProtectionPolicyObserve, got.Spec.Mode)
	assert.Equal(t, networkingv1alpha.ParanoiaLevels{Blocking: 3, Detection: 3}, got.Spec.RuleSets[0].OWASPCoreRuleSet.ParanoiaLevels)

	_, err = run(t, c, "waf", "set", "my-app", "--mode", "Enforce")
	require.NoError(t, err)
	got = storedTPP(t, c, "edge-waf")
	assert.Equal(t, networkingv1alpha.TrafficProtectionPolicyEnforce, got.Spec.Mode)
	assert.Equal(t, networkingv1alpha.ParanoiaLevels{Blocking: 3, Detection: 3}, got.Spec.RuleSets[0].OWASPCoreRuleSet.ParanoiaLevels)
}

func TestWAFSetKeepsAHigherDetectionLevel(t *testing.T) {
	policy := routeTPP("edge-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyObserve, 1)
	policy.Spec.RuleSets[0].OWASPCoreRuleSet.ParanoiaLevels = networkingv1alpha.ParanoiaLevels{Blocking: 1, Detection: 4}
	c := newWAFTestClient(t, twoRuleProxy(), policy)

	_, err := run(t, c, "waf", "set", "my-app", "--paranoia", "2")
	require.NoError(t, err)
	got := storedTPP(t, c, "edge-waf")
	assert.Equal(t, networkingv1alpha.ParanoiaLevels{Blocking: 2, Detection: 4}, got.Spec.RuleSets[0].OWASPCoreRuleSet.ParanoiaLevels)
}

func TestWAFSetCreatesGatewayPolicyWhenOnlyAnotherLoadBalancerHasOne(t *testing.T) {
	c := newWAFTestClient(t, twoRuleProxy(),
		routeTPP("other-waf", "other-app", "", networkingv1alpha.TrafficProtectionPolicyObserve, 1))

	_, err := run(t, c, "waf", "set", "my-app", "--mode", "Enforce")
	require.NoError(t, err)

	require.Len(t, storedTPPs(t, c), 2)
	got := storedTPP(t, c, "my-app")
	assert.Equal(t, gatewayv1.Kind("Gateway"), got.Spec.TargetRefs[0].Kind)
	assert.Equal(t, gatewayv1.ObjectName("my-app"), got.Spec.TargetRefs[0].Name)
	assert.Equal(t, networkingv1alpha.ParanoiaLevels{Blocking: 1, Detection: 1}, got.Spec.RuleSets[0].OWASPCoreRuleSet.ParanoiaLevels)
}

func TestWAFDisableRemovesEveryPolicyOnTheLoadBalancer(t *testing.T) {
	c := newWAFTestClient(t, twoRuleProxy(),
		myAppGatewayTPP(networkingv1alpha.TrafficProtectionPolicyEnforce),
		routeTPP("edge-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyEnforce, 1),
		routeTPP("api-waf", "my-app", "api", networkingv1alpha.TrafficProtectionPolicyEnforce, 1),
		routeTPP("other-waf", "other-app", "", networkingv1alpha.TrafficProtectionPolicyEnforce, 1))

	out, err := run(t, c, "waf", "disable", "my-app")
	require.NoError(t, err)
	assert.Contains(t, out, `Deleted traffic protection policy "my-app".`)
	assert.Contains(t, out, `Deleted traffic protection policy "edge-waf".`)
	assert.Contains(t, out, `Deleted traffic protection policy "api-waf".`)
	assert.Contains(t, out, `Traffic protection removed from "my-app".`)

	policies := storedTPPs(t, c)
	require.Len(t, policies, 1)
	assert.Equal(t, "other-waf", policies[0].Name)

	out, err = run(t, c, "describe", "my-app")
	require.NoError(t, err)
	assert.Contains(t, out, "Traffic protection: off")
}

func TestWAFDisableDetachesASharedPolicy(t *testing.T) {
	shared := addRef(addRef(routeTPP("shared-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyEnforce, 1),
		"HTTPRoute", "my-app", "api"), "Gateway", "other-app", "")
	c := newWAFTestClient(t, twoRuleProxy(), shared)

	out, err := run(t, c, "waf", "disable", "my-app")
	require.NoError(t, err)
	assert.Contains(t, out, `Detached traffic protection policy "shared-waf"; it still protects Gateway/other-app.`)

	got := storedTPP(t, c, "shared-waf")
	require.Len(t, got.Spec.TargetRefs, 1)
	assert.Equal(t, gatewayv1.ObjectName("other-app"), got.Spec.TargetRefs[0].Name)
}

func TestWAFDisableWhenAlreadyOff(t *testing.T) {
	c := newWAFTestClient(t, twoRuleProxy(),
		routeTPP("other-waf", "other-app", "", networkingv1alpha.TrafficProtectionPolicyEnforce, 1))

	out, err := run(t, c, "waf", "disable", "my-app")
	require.NoError(t, err)
	assert.Contains(t, out, `Traffic protection is already off on "my-app".`)
	assert.Len(t, storedTPPs(t, c), 1)
}

func TestDeleteCleansUpEveryPolicyOnTheLoadBalancer(t *testing.T) {
	shared := addRef(routeTPP("shared-waf", "my-app", "api", networkingv1alpha.TrafficProtectionPolicyEnforce, 1), "HTTPRoute", "other-app", "")
	c := newWAFTestClient(t, twoRuleProxy(),
		myAppGatewayTPP(networkingv1alpha.TrafficProtectionPolicyEnforce),
		routeTPP("edge-waf", "my-app", "", networkingv1alpha.TrafficProtectionPolicyEnforce, 1),
		shared)

	out, err := run(t, c, "delete", "my-app")
	require.NoError(t, err)
	assert.Contains(t, out, `Deleted traffic protection policy "my-app".`)
	assert.Contains(t, out, `Deleted traffic protection policy "edge-waf".`)
	assert.Contains(t, out, `Detached traffic protection policy "shared-waf"; it still protects HTTPRoute/other-app.`)

	policies := storedTPPs(t, c)
	require.Len(t, policies, 1)
	assert.Equal(t, "shared-waf", policies[0].Name)
	require.Len(t, policies[0].Spec.TargetRefs, 1)
	assert.Equal(t, gatewayv1.ObjectName("other-app"), policies[0].Spec.TargetRefs[0].Name)
}

func TestWAFSetAfterDetachingASharedPolicyNamedAfterTheLoadBalancer(t *testing.T) {
	shared := addRef(myAppGatewayTPP(networkingv1alpha.TrafficProtectionPolicyObserve), "Gateway", "other-app", "")
	c := newWAFTestClient(t, twoRuleProxy(), shared)

	_, err := run(t, c, "waf", "set", "my-app", "--mode", "Enforce")
	require.Error(t, err)
	assert.NotContains(t, fixOf(t, err), "waf set")

	_, err = run(t, c, "waf", "disable", "my-app")
	require.NoError(t, err)

	out, err := run(t, c, "waf", "set", "my-app", "--mode", "Enforce")
	require.Error(t, err, out)
	assert.Equal(t, util.ExitConflict, exitCode(t, err))
	assert.Contains(t, err.Error(), `"my-app"`)
	assert.Contains(t, err.Error(), "Gateway/other-app")
	assert.NotContains(t, out, "set to Enforce")

	got := storedTPP(t, c, "my-app")
	assert.Equal(t, networkingv1alpha.TrafficProtectionPolicyObserve, got.Spec.Mode)
	require.Len(t, got.Spec.TargetRefs, 1)
	assert.Equal(t, gatewayv1.ObjectName("other-app"), got.Spec.TargetRefs[0].Name)
}

func TestWAFSetRefusalAdviceWhenRulesDifferAndTheNameIsTaken(t *testing.T) {
	shared := addRef(routeTPP("my-app", "my-app", "api", networkingv1alpha.TrafficProtectionPolicyObserve, 1), "Gateway", "other-app", "")
	c := newWAFTestClient(t, twoRuleProxy(), shared)

	_, err := run(t, c, "waf", "set", "my-app", "--mode", "Enforce")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "web: off")
	assert.NotContains(t, fixOf(t, err), "waf set")
}

func TestWAFSetWhenThePolicyNamedAfterTheLoadBalancerGovernsNoRule(t *testing.T) {
	ghost := routeTPP("my-app", "my-app", "gone", networkingv1alpha.TrafficProtectionPolicyObserve, 1)
	c := newWAFTestClient(t, twoRuleProxy(), ghost)

	out, err := run(t, c, "waf", "set", "my-app", "--mode", "Enforce")
	require.Error(t, err, out)
	assert.Equal(t, util.ExitConflict, exitCode(t, err))
	assert.Contains(t, err.Error(), "governs none of its rules")
	assert.Contains(t, fixOf(t, err), "datumctl alb waf disable my-app")

	_, err = run(t, c, "waf", "disable", "my-app")
	require.NoError(t, err)
	out, err = run(t, c, "waf", "set", "my-app", "--mode", "Enforce")
	require.NoError(t, err)
	assert.Contains(t, out, "set to Enforce")
}

func fixOf(t *testing.T, err error) string {
	t.Helper()
	var cliErr *util.CLIError
	require.ErrorAs(t, err, &cliErr)
	require.NotEmpty(t, cliErr.Fix())
	return cliErr.Fix()
}
