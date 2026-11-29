// SPDX-License-Identifier: AGPL-3.0-only

package spec

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/cmd/alb/util"
	"go.datum.net/network-services-operator/internal/display"
	"go.datum.net/network-services-operator/internal/tppresolve"
)

type WAFInput struct {
	ProxyName   string
	PolicyName  string
	DisplayName string
	Mode        networkingv1alpha.TrafficProtectionPolicyMode
	Paranoia    int
}

func DefaultWAFMode() networkingv1alpha.TrafficProtectionPolicyMode {
	return networkingv1alpha.TrafficProtectionPolicyEnforce
}

func ParseWAFMode(s string) (networkingv1alpha.TrafficProtectionPolicyMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "enforce":
		return networkingv1alpha.TrafficProtectionPolicyEnforce, nil
	case "observe":
		return networkingv1alpha.TrafficProtectionPolicyObserve, nil
	case "disabled":
		return networkingv1alpha.TrafficProtectionPolicyDisabled, nil
	default:
		return "", util.UsageErrorf("invalid WAF mode %q — must be one of: Enforce, Observe, Disabled", s)
	}
}

func BuildTPP(in WAFInput) (*networkingv1alpha.TrafficProtectionPolicy, error) {
	if in.ProxyName == "" {
		return nil, util.UsageErrorf("load balancer name is required")
	}
	mode := in.Mode
	if mode == "" {
		mode = DefaultWAFMode()
	}
	paranoia := in.Paranoia
	if paranoia == 0 {
		paranoia = 1
	}
	if paranoia < 1 || paranoia > 4 {
		return nil, util.UsageErrorf("paranoia must be between 1 and 4")
	}
	name := in.PolicyName
	if name == "" {
		name = in.ProxyName
	}

	policy := &networkingv1alpha.TrafficProtectionPolicy{
		TypeMeta: metav1.TypeMeta{
			APIVersion: networkingv1alpha.GroupVersion.String(),
			Kind:       "TrafficProtectionPolicy",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: util.ResourceNamespace,
		},
		Spec: networkingv1alpha.TrafficProtectionPolicySpec{
			Mode: mode,
			TargetRefs: []gatewayv1alpha2.LocalPolicyTargetReferenceWithSectionName{{
				LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{
					Group: gatewayv1.GroupName,
					Kind:  gatewayv1.Kind(gatewayKind),
					Name:  gatewayv1.ObjectName(in.ProxyName),
				},
			}},
			RuleSets: []networkingv1alpha.TrafficProtectionPolicyRuleSet{{
				Type: networkingv1alpha.TrafficProtectionPolicyOWASPCoreRuleSet,
				OWASPCoreRuleSet: networkingv1alpha.OWASPCRS{
					ParanoiaLevels: networkingv1alpha.ParanoiaLevels{
						Blocking:  paranoia,
						Detection: paranoia,
					},
				},
			}},
		},
	}
	if in.DisplayName != "" {
		policy.Annotations = map[string]string{
			display.AnnotationDisplayName: in.DisplayName,
		}
	}
	return policy, nil
}

func ApplyTPPUpdate(current *networkingv1alpha.TrafficProtectionPolicy, mode networkingv1alpha.TrafficProtectionPolicyMode, paranoia int) (*networkingv1alpha.TrafficProtectionPolicy, error) {
	updated := current.DeepCopy()
	if mode != "" {
		updated.Spec.Mode = mode
	}
	if paranoia != 0 {
		if paranoia < 1 || paranoia > 4 {
			return nil, util.UsageErrorf("paranoia must be between 1 and 4")
		}
		ensureOWASPRuleSet(updated)
		for i := range updated.Spec.RuleSets {
			if updated.Spec.RuleSets[i].Type != networkingv1alpha.TrafficProtectionPolicyOWASPCoreRuleSet {
				continue
			}
			levels := &updated.Spec.RuleSets[i].OWASPCoreRuleSet.ParanoiaLevels
			levels.Blocking = paranoia
			levels.Detection = max(levels.Detection, paranoia)
		}
	}
	return updated, nil
}

func TPPMode(policy *networkingv1alpha.TrafficProtectionPolicy) string {
	if policy == nil {
		return ""
	}
	return string(policy.Spec.Mode)
}

func TPPParanoia(policy *networkingv1alpha.TrafficProtectionPolicy) int {
	if policy == nil {
		return 0
	}
	for i := range policy.Spec.RuleSets {
		if policy.Spec.RuleSets[i].Type == networkingv1alpha.TrafficProtectionPolicyOWASPCoreRuleSet {
			return policy.Spec.RuleSets[i].OWASPCoreRuleSet.ParanoiaLevels.Blocking
		}
	}
	return 0
}

type RuleProtection struct {
	Rule   string
	Policy *networkingv1alpha.TrafficProtectionPolicy
}

type Protection struct {
	Rules []RuleProtection
}

func ResolveProtection(proxy *networkingv1alpha.HTTPProxy, policies []networkingv1alpha.TrafficProtectionPolicy) Protection {
	if proxy == nil {
		return Protection{}
	}
	sorted := append([]networkingv1alpha.TrafficProtectionPolicy(nil), policies...)
	tppresolve.Sort(sorted)
	refs := func(p *networkingv1alpha.TrafficProtectionPolicy) []tppresolve.Ref { return p.Spec.TargetRefs }

	var out Protection
	for _, rule := range proxy.Spec.Rules {
		if isForceHTTPSRedirectRule(rule) {
			continue
		}
		ruleName := ""
		if rule.Name != nil {
			ruleName = string(*rule.Name)
		}
		label := ruleName
		if label == "" {
			label, _ = rulePath(rule)
		}
		out.Rules = append(out.Rules, RuleProtection{
			Rule:   label,
			Policy: tppresolve.Governing(sorted, refs, proxy.Name, proxy.Name, ruleName),
		})
	}
	if len(out.Rules) == 0 {
		out.Rules = []RuleProtection{{Policy: tppresolve.Governing(sorted, refs, proxy.Name, proxy.Name, "")}}
	}
	return out
}

func (p Protection) Attached() bool {
	for _, r := range p.Rules {
		if r.Policy != nil {
			return true
		}
	}
	return false
}

func (p Protection) Uniform() *networkingv1alpha.TrafficProtectionPolicy {
	if len(p.Rules) == 0 || p.Rules[0].Policy == nil {
		return nil
	}
	first := p.Rules[0].Policy
	for _, r := range p.Rules[1:] {
		if r.Policy == nil || r.Policy.Name != first.Name {
			return nil
		}
	}
	return first
}

func (p Protection) Mixed() bool {
	return p.Attached() && p.Uniform() == nil
}

func (p Protection) Unprotected() []string {
	var out []string
	for _, r := range p.Rules {
		if r.Policy == nil {
			out = append(out, r.Rule)
		}
	}
	return out
}

func (p Protection) Summary() string {
	if u := p.Uniform(); u != nil {
		return TPPMode(u)
	}
	if p.Attached() {
		return "mixed"
	}
	return ""
}

func (r RuleProtection) Detail() string {
	if r.Policy == nil {
		return "off"
	}
	return fmt.Sprintf("%s (paranoia %d, policy %s)", TPPMode(r.Policy), TPPParanoia(r.Policy), r.Policy.Name)
}

func TPPTargetsProxy(policy *networkingv1alpha.TrafficProtectionPolicy, proxyName string) bool {
	if policy == nil {
		return false
	}
	for _, ref := range policy.Spec.TargetRefs {
		if targetsProxy(ref, proxyName) {
			return true
		}
	}
	return false
}

func TPPOtherTargets(policy *networkingv1alpha.TrafficProtectionPolicy, proxyName string) []string {
	var out []string
	for _, ref := range policy.Spec.TargetRefs {
		if targetsProxy(ref, proxyName) {
			continue
		}
		target := string(ref.Kind) + "/" + string(ref.Name)
		if ref.SectionName != nil && *ref.SectionName != "" {
			target += " rule " + string(*ref.SectionName)
		}
		out = appendUnique(out, target)
	}
	return out
}

func TPPWithoutProxy(policy *networkingv1alpha.TrafficProtectionPolicy, proxyName string) *networkingv1alpha.TrafficProtectionPolicy {
	updated := policy.DeepCopy()
	kept := updated.Spec.TargetRefs[:0]
	for _, ref := range updated.Spec.TargetRefs {
		if !targetsProxy(ref, proxyName) {
			kept = append(kept, ref)
		}
	}
	updated.Spec.TargetRefs = kept
	return updated
}

func targetsProxy(ref tppresolve.Ref, proxyName string) bool {
	if tppresolve.TargetsGateway(ref, proxyName) {
		return true
	}
	return string(ref.Kind) == tppresolve.KindHTTPRoute && string(ref.Name) == proxyName
}

func ensureOWASPRuleSet(policy *networkingv1alpha.TrafficProtectionPolicy) {
	for i := range policy.Spec.RuleSets {
		if policy.Spec.RuleSets[i].Type == networkingv1alpha.TrafficProtectionPolicyOWASPCoreRuleSet {
			return
		}
	}
	policy.Spec.RuleSets = append(policy.Spec.RuleSets, networkingv1alpha.TrafficProtectionPolicyRuleSet{
		Type:             networkingv1alpha.TrafficProtectionPolicyOWASPCoreRuleSet,
		OWASPCoreRuleSet: networkingv1alpha.OWASPCRS{},
	})
}
