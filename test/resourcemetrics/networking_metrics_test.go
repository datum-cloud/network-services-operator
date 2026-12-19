package resourcemetrics_test

import (
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	envoygatewayv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
	"github.com/google/cel-go/ext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	resourcemetricsv1alpha1 "go.datum.net/resource-metrics/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"
	"sigs.k8s.io/yaml"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
)

const (
	policyFile      = "../../config/components/resource-metrics/networking-metrics.yaml"
	sampleNamespace = "project-namespace"
	networkName     = "network"
)

var sampleTime = metav1.NewTime(time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC))

type envs struct {
	object *cel.Env
	item   *cel.Env
}

func TestEveryFamilyBuildsWithNoStatusAndNoOwner(t *testing.T) {
	p := loadPolicy(t)
	e := newEnvs(t)
	objects := samples(t)

	for _, g := range p.Spec.Generators {
		t.Run(g.Name, func(t *testing.T) {
			object := withNoStatusAndNoOwner(sampleFor(t, objects, g))
			for _, f := range g.Families {
				_, err := buildFamily(e, f, object)
				assert.NoError(t, err, "family %s", f.Name)
			}
		})
	}
}

func TestEveryFamilyEmitsSeriesWithOneItemInEachList(t *testing.T) {
	p := loadPolicy(t)
	e := newEnvs(t)
	objects := samples(t)
	familiesWithNoSource := map[string]bool{
		"datum_cloud_network_policy_status_condition": true,
	}

	for _, g := range p.Spec.Generators {
		t.Run(g.Name, func(t *testing.T) {
			object := sampleFor(t, objects, g)
			for _, f := range g.Families {
				got, err := buildFamily(e, f, object)
				require.NoError(t, err, "family %s", f.Name)
				if familiesWithNoSource[f.Name] {
					assert.Empty(t, got, "family %s", f.Name)
					continue
				}
				assert.NotEmpty(t, got, "family %s emits no series", f.Name)
			}
		})
	}
}

func TestNetworkLabels(t *testing.T) {
	p := loadPolicy(t)
	e := newEnvs(t)
	networkLabel := map[string]string{networkingv1alpha.NetworkLabel: networkName}
	otherLabel := map[string]string{"app": "web"}

	for _, tc := range []struct {
		name          string
		resource      string
		object        runtime.Object
		wantName      string
		wantNamespace string
	}{
		{"binding with no network namespace", "networkbindings", networkBinding(""), networkName, sampleNamespace},
		{"binding with a network namespace", "networkbindings", networkBinding("other"), networkName, "other"},
		{"subnet with the network label", "subnets", subnet(networkLabel), networkName, sampleNamespace},
		{"subnet with no labels", "subnets", subnet(nil), "", ""},
		{"subnet with other labels", "subnets", subnet(otherLabel), "", ""},
		{"subnet claim with the network label", "subnetclaims", subnetClaim(networkLabel), networkName, sampleNamespace},
		{"subnet claim with no labels", "subnetclaims", subnetClaim(nil), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			object := toObject(t, tc.object)
			families := familiesWithLabel(p, tc.resource, "network_name")
			require.NotEmpty(t, families, "no family of %s has a network_name label", tc.resource)
			for _, f := range families {
				got, err := buildFamily(e, f, object)
				require.NoError(t, err, "family %s", f.Name)
				require.NotEmpty(t, got, "family %s", f.Name)
				for _, labels := range got {
					assert.Equal(t, tc.wantName, labels["network_name"], "family %s", f.Name)
					assert.Equal(t, tc.wantNamespace, labels["network_namespace"], "family %s", f.Name)
				}
			}
		})
	}
}

func familiesWithLabel(
	p resourcemetricsv1alpha1.ResourceMetricsPolicy, resource, name string,
) []resourcemetricsv1alpha1.MetricFamilySpec {
	var out []resourcemetricsv1alpha1.MetricFamilySpec
	for _, g := range p.Spec.Generators {
		if g.Resource.Resource != resource {
			continue
		}
		for _, f := range g.Families {
			if hasLabel(f, name) {
				out = append(out, f)
			}
		}
	}
	return out
}

func loadPolicy(t *testing.T) resourcemetricsv1alpha1.ResourceMetricsPolicy {
	t.Helper()
	data, err := os.ReadFile(policyFile)
	require.NoError(t, err)
	var p resourcemetricsv1alpha1.ResourceMetricsPolicy
	require.NoError(t, yaml.UnmarshalStrict(data, &p))
	require.Equal(t, resourcemetricsv1alpha1.GroupVersion.String(), p.APIVersion)
	require.Equal(t, "ResourceMetricsPolicy", p.Kind)
	require.NotEmpty(t, p.Spec.Generators)
	return p
}

func newEnvs(t *testing.T) envs {
	t.Helper()
	object, err := cel.NewEnv(
		cel.Variable("object", cel.DynType),
		ext.Strings(),
		ext.Encoders(),
		ext.Math(),
		ext.Lists(),
	)
	require.NoError(t, err)
	item, err := object.Extend(cel.Variable("item", cel.DynType))
	require.NoError(t, err)
	return envs{object: object, item: item}
}

func buildFamily(
	e envs, f resourcemetricsv1alpha1.MetricFamilySpec, object map[string]any,
) ([]map[string]string, error) {
	var out []map[string]string
	for _, m := range f.Metrics {
		got, err := buildMetric(e, m, object)
		if err != nil {
			return nil, err
		}
		out = append(out, got...)
	}
	return out, nil
}

func buildMetric(
	e envs, m resourcemetricsv1alpha1.MetricSpec, object map[string]any,
) ([]map[string]string, error) {
	if m.ForEach == nil {
		labels, err := measure(e.object, m, map[string]any{"object": object})
		if err != nil {
			return nil, err
		}
		return []map[string]string{labels}, nil
	}
	val, err := eval(e.object, *m.ForEach, map[string]any{"object": object})
	if err != nil {
		return nil, fmt.Errorf("forEach: %w", err)
	}
	list, ok := val.(traits.Lister)
	if !ok {
		return nil, fmt.Errorf("forEach %q gives %T, not a list", *m.ForEach, val)
	}
	var out []map[string]string
	for it := list.Iterator(); it.HasNext() == types.True; {
		labels, err := measure(e.item, m, map[string]any{"object": object, "item": it.Next()})
		if err != nil {
			return nil, err
		}
		out = append(out, labels)
	}
	return out, nil
}

func measure(
	env *cel.Env, m resourcemetricsv1alpha1.MetricSpec, activation map[string]any,
) (map[string]string, error) {
	labels := map[string]string{}
	for _, l := range m.Labels {
		val, err := eval(env, l.Value, activation)
		if err != nil {
			return nil, fmt.Errorf("label %s: %w", l.Name, err)
		}
		str, err := labelString(val)
		if err != nil {
			return nil, fmt.Errorf("label %s: %w", l.Name, err)
		}
		labels[l.Name] = str
	}
	if m.Value == nil {
		return labels, nil
	}
	val, err := eval(env, *m.Value, activation)
	if err != nil {
		return nil, fmt.Errorf("value: %w", err)
	}
	if err := number(val); err != nil {
		return nil, fmt.Errorf("value: %w", err)
	}
	return labels, nil
}

func eval(env *cel.Env, expr string, activation map[string]any) (ref.Val, error) {
	ast, issues := env.Compile(expr)
	if issues.Err() != nil {
		return nil, fmt.Errorf("compile %q: %w", expr, issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		return nil, fmt.Errorf("program %q: %w", expr, err)
	}
	out, _, err := program.Eval(activation)
	if err != nil {
		return nil, fmt.Errorf("eval %q: %w", expr, err)
	}
	return out, nil
}

func labelString(val ref.Val) (string, error) {
	switch v := val.(type) {
	case types.String:
		return string(v), nil
	case types.Null:
		return "", nil
	}
	converted := val.ConvertToType(types.StringType)
	if err, ok := converted.(*types.Err); ok {
		return "", err
	}
	return string(converted.(types.String)), nil
}

func number(val ref.Val) error {
	switch v := val.(type) {
	case types.Double, types.Int, types.Uint, types.Bool:
		return nil
	case types.String:
		_, err := strconv.ParseFloat(string(v), 64)
		return err
	}
	return fmt.Errorf("value of type %s is not a number", val.Type().TypeName())
}

func hasLabel(f resourcemetricsv1alpha1.MetricFamilySpec, name string) bool {
	for _, m := range f.Metrics {
		for _, l := range m.Labels {
			if l.Name == name {
				return true
			}
		}
	}
	return false
}

func sampleFor(
	t *testing.T, objects map[string]map[string]any, g resourcemetricsv1alpha1.GeneratorSpec,
) map[string]any {
	t.Helper()
	key := g.Resource.Group + "/" + g.Resource.Version + "/" + g.Resource.Resource
	object, ok := objects[key]
	require.True(t, ok, "no sample object for %s", key)
	return object
}

func withNoStatusAndNoOwner(object map[string]any) map[string]any {
	out := runtime.DeepCopyJSON(object)
	delete(out, "status")
	unstructured.RemoveNestedField(out, "metadata", "ownerReferences")
	return out
}

func samples(t *testing.T) map[string]map[string]any {
	t.Helper()
	ancestors := []gatewayv1.PolicyAncestorStatus{{
		AncestorRef:    gatewayv1.ParentReference{Name: "gateway"},
		ControllerName: "gateway.networking.datumapis.com/controller",
		Conditions:     conditions(),
	}}
	objects := map[string]runtime.Object{
		"networking.datumapis.com/v1alpha/networks": &networkingv1alpha.Network{
			ObjectMeta: objectMeta("network"),
			Status:     networkingv1alpha.NetworkStatus{Conditions: conditions()},
		},
		"networking.datumapis.com/v1alpha/networkbindings": networkBinding(""),
		"networking.datumapis.com/v1alpha/networkcontexts": &networkingv1alpha.NetworkContext{
			ObjectMeta: objectMeta("context"),
			Spec:       networkingv1alpha.NetworkContextSpec{Network: networkingv1alpha.LocalNetworkRef{Name: networkName}},
			Status:     networkingv1alpha.NetworkContextStatus{Conditions: conditions()},
		},
		"networking.datumapis.com/v1alpha/networkpolicies": &networkingv1alpha.NetworkPolicy{
			ObjectMeta: objectMeta("policy"),
		},
		"networking.datumapis.com/v1alpha/subnets":      subnet(nil),
		"networking.datumapis.com/v1alpha/subnetclaims": subnetClaim(nil),
		"networking.datumapis.com/v1alpha/domains": &networkingv1alpha.Domain{
			ObjectMeta: objectMeta("domain"),
			Spec:       networkingv1alpha.DomainSpec{DomainName: "example.com"},
			Status:     networkingv1alpha.DomainStatus{Conditions: conditions()},
		},
		"networking.datumapis.com/v1alpha/httpproxies": &networkingv1alpha.HTTPProxy{
			ObjectMeta: objectMeta("proxy"),
			Spec:       networkingv1alpha.HTTPProxySpec{Hostnames: []gatewayv1.Hostname{"www.example.com"}},
			Status:     networkingv1alpha.HTTPProxyStatus{Conditions: conditions()},
		},
		"networking.datumapis.com/v1alpha/trafficprotectionpolicies": &networkingv1alpha.TrafficProtectionPolicy{
			ObjectMeta: objectMeta("protection"),
			Status: networkingv1alpha.TrafficProtectionPolicyStatus{
				PolicyStatus: gatewayv1alpha2.PolicyStatus{Ancestors: ancestors},
			},
		},
		"gateway.networking.k8s.io/v1beta1/gateways": &gatewayv1.Gateway{
			ObjectMeta: objectMeta("gateway"),
			Spec: gatewayv1.GatewaySpec{
				GatewayClassName: "datum",
				Listeners:        []gatewayv1.Listener{{Name: "default-https", Port: 443, Protocol: gatewayv1.HTTPSProtocolType}},
			},
			Status: gatewayv1.GatewayStatus{Conditions: conditions()},
		},
		"gateway.networking.k8s.io/v1beta1/httproutes": &gatewayv1.HTTPRoute{
			ObjectMeta: objectMeta("route"),
			Spec: gatewayv1.HTTPRouteSpec{
				CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Name: "gateway"}}},
			},
			Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{
				ParentRef:      gatewayv1.ParentReference{Name: "gateway"},
				ControllerName: "gateway.networking.datumapis.com/controller",
				Conditions:     conditions(),
			}}}},
		},
		"gateway.envoyproxy.io/v1alpha1/backends": &envoygatewayv1alpha1.Backend{
			ObjectMeta: objectMeta("backend"),
			Status:     envoygatewayv1alpha1.BackendStatus{Conditions: conditions()},
		},
		"gateway.envoyproxy.io/v1alpha1/httproutefilters": &envoygatewayv1alpha1.HTTPRouteFilter{
			ObjectMeta: objectMeta("filter"),
		},
		"gateway.envoyproxy.io/v1alpha1/backendtrafficpolicies": &envoygatewayv1alpha1.BackendTrafficPolicy{
			ObjectMeta: objectMeta("traffic"),
			Status:     gatewayv1.PolicyStatus{Ancestors: ancestors},
		},
		"gateway.envoyproxy.io/v1alpha1/securitypolicies": &envoygatewayv1alpha1.SecurityPolicy{
			ObjectMeta: objectMeta("security"),
			Status:     gatewayv1.PolicyStatus{Ancestors: ancestors},
		},
	}
	out := make(map[string]map[string]any, len(objects))
	for key, obj := range objects {
		out[key] = toObject(t, obj)
	}
	return out
}

func networkBinding(networkNamespace string) *networkingv1alpha.NetworkBinding {
	return &networkingv1alpha.NetworkBinding{
		ObjectMeta: objectMeta("binding"),
		Spec: networkingv1alpha.NetworkBindingSpec{
			Network: networkingv1alpha.NetworkRef{Name: networkName, Namespace: networkNamespace},
		},
		Status: networkingv1alpha.NetworkBindingStatus{Conditions: conditions()},
	}
}

func subnet(labels map[string]string) *networkingv1alpha.Subnet {
	s := &networkingv1alpha.Subnet{
		ObjectMeta: objectMeta("subnet"),
		Spec:       networkingv1alpha.SubnetSpec{NetworkContext: networkingv1alpha.LocalNetworkContextRef{Name: "context"}},
		Status:     networkingv1alpha.SubnetStatus{Conditions: conditions()},
	}
	s.Labels = labels
	return s
}

func subnetClaim(labels map[string]string) *networkingv1alpha.SubnetClaim {
	c := &networkingv1alpha.SubnetClaim{
		ObjectMeta: objectMeta("claim"),
		Spec: networkingv1alpha.SubnetClaimSpec{
			NetworkContext: networkingv1alpha.LocalNetworkContextRef{Name: "context"},
		},
		Status: networkingv1alpha.SubnetClaimStatus{Conditions: conditions()},
	}
	c.Labels = labels
	return c
}

func objectMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:              name,
		Namespace:         sampleNamespace,
		UID:               "00000000-0000-0000-0000-000000000001",
		CreationTimestamp: sampleTime,
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "networking.datumapis.com/v1alpha",
			Kind:       "Network",
			Name:       "owner",
			UID:        "00000000-0000-0000-0000-000000000002",
		}},
	}
}

func conditions() []metav1.Condition {
	return []metav1.Condition{{
		Type:               "Ready",
		Status:             metav1.ConditionTrue,
		Reason:             "Ready",
		LastTransitionTime: sampleTime,
	}}
}

func toObject(t *testing.T, obj runtime.Object) map[string]any {
	t.Helper()
	out, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	require.NoError(t, err)
	return out
}
