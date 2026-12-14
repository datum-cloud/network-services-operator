// SPDX-License-Identifier: AGPL-3.0-only

package network

import (
	"bytes"
	"context"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/cmd/alb/util"
	"go.datum.net/network-services-operator/internal/networkagent"
)

func newTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme, err := util.NewScheme()
	require.NoError(t, err)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func withClient(t *testing.T, c client.Client) {
	t.Helper()
	prevClient, prevEnsure := newClient, ensureEntitlement
	newClient = func(string) (client.Client, error) { return c, nil }
	ensureEntitlement = func(context.Context, string, io.Reader, io.Writer) error { return nil }
	t.Cleanup(func() { newClient, ensureEntitlement = prevClient, prevEnsure })
}

func interactive(t *testing.T) {
	t.Helper()
	prev, had := os.LookupEnv("CI")
	require.NoError(t, os.Unsetenv("CI"))
	t.Cleanup(func() {
		if had {
			_ = os.Setenv("CI", prev)
		}
	})
}

type result struct {
	out, err string
	code     int
}

func run(t *testing.T, c client.Client, stdin string, args ...string) result {
	t.Helper()
	withClient(t, c)
	root := Command()
	root.SetArgs(append(args, "--project", "demo"))
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetIn(strings.NewReader(stdin))
	r := result{}
	if err := root.Execute(); err != nil {
		r.code = util.RenderExit(&errOut, err, false)
	}
	r.out, r.err = out.String(), errOut.String()
	return r
}

func meta(name string, labels map[string]string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: util.ResourceNamespace, Labels: labels}
}

func network(name string, conditions ...metav1.Condition) *networkingv1alpha.Network {
	return &networkingv1alpha.Network{
		ObjectMeta: meta(name, nil),
		Spec: networkingv1alpha.NetworkSpec{
			IPAM:       networkingv1alpha.NetworkIPAM{Mode: networkingv1alpha.NetworkIPAMModeAuto},
			IPFamilies: []networkingv1alpha.IPFamily{networkingv1alpha.IPv6Protocol},
			MTU:        1440,
		},
		Status: networkingv1alpha.NetworkStatus{Conditions: conditions},
	}
}

func ready() metav1.Condition {
	return metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready"}
}

func iface(name, network, workload string, phase networkingv1alpha.NetworkInterfacePhase) *networkingv1alpha.NetworkInterface {
	return &networkingv1alpha.NetworkInterface{
		ObjectMeta: meta(name, map[string]string{
			networkagent.WorkloadNameLabel:                  workload,
			networkingv1alpha.NetworkInterfaceLocationLabel: "dfw",
		}),
		Spec: networkingv1alpha.NetworkInterfaceSpec{
			Network:   networkingv1alpha.LocalNetworkRef{Name: network},
			Addresses: []networkingv1alpha.NetworkInterfaceAddress{{Family: "IPv6", Address: "fd20::10", Primary: true}},
		},
		Status: networkingv1alpha.NetworkInterfaceStatus{Phase: phase},
	}
}

func TestCommandTree(t *testing.T) {
	root := Command()
	want := map[string][]string{
		"list": nil, "describe": nil, "create": nil, "update": nil, "delete": nil, "version": nil,
		"service":   {"list", "describe", "create", "update", "delete"},
		"interface": {"list", "release"},
	}
	for name, subs := range want {
		cmd, _, err := root.Find([]string{name})
		require.NoError(t, err, name)
		require.Equal(t, name, cmd.Name())
		for _, sub := range subs {
			c, _, err := root.Find([]string{name, sub})
			require.NoError(t, err)
			assert.Equal(t, sub, c.Name(), "%s %s", name, sub)
		}
	}
}

func TestExitCodesNameThisPlugin(t *testing.T) {
	r := run(t, newTestClient(t), "", "nope")
	assert.Equal(t, util.ExitUsage, r.code)
	assert.Contains(t, r.err, "NETWORK_USAGE")
	assert.Equal(t, "datumctl-network/dev ("+runtime.GOOS+"/"+runtime.GOARCH+")", util.UserAgent())
}

func TestUserAgentCarriesTheStampedVersion(t *testing.T) {
	platform := " (" + runtime.GOOS + "/" + runtime.GOARCH + ")"

	t.Cleanup(func() {
		Version = "dev"
		Command()
	})
	Version = "v0.37.0"
	Command()
	assert.Equal(t, "datumctl-network/v0.37.0"+platform, util.UserAgent())

	Version = "v0.37.0 (dirty)"
	Command()
	assert.Equal(t, "datumctl-network/v0.37.0dirty"+platform, util.UserAgent())

	Version = ""
	Command()
	assert.Equal(t, "datumctl-network/dev"+platform, util.UserAgent())
}

func TestCreateMakesAnIPv6OnlyNetwork(t *testing.T) {
	c := newTestClient(t)
	r := run(t, c, "", "create", "backend", "--mtu", "1400")
	require.Zero(t, r.code, r.err)
	assert.Contains(t, r.out, `Network "backend" created.`)
	assert.Contains(t, r.err, "datumctl compute deploy")

	var n networkingv1alpha.Network
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "backend"}, &n))
	assert.Equal(t, []networkingv1alpha.IPFamily{networkingv1alpha.IPv6Protocol}, n.Spec.IPFamilies)
	assert.Equal(t, networkingv1alpha.NetworkIPAMModeAuto, n.Spec.IPAM.Mode)
	assert.Equal(t, int32(1400), n.Spec.MTU)
}

func TestCreateRefusesWhatAdmissionWouldBeforeCallingIt(t *testing.T) {
	for _, args := range [][]string{
		{"create", "Bad_Name"},
		{"create", "ok", "--mtu", "9000"},
	} {
		r := run(t, newTestClient(t), "", args...)
		assert.Equal(t, util.ExitUsage, r.code, "%v: %s", args, r.err)
	}
}

func TestUpdateChangesOnlyTheMTU(t *testing.T) {
	c := newTestClient(t, network("backend", ready()))

	r := run(t, c, "", "update", "backend")
	assert.Equal(t, util.ExitUsage, r.code)

	r = run(t, c, "", "update", "backend", "--mtu", "1200")
	assert.Equal(t, util.ExitUsage, r.code)

	r = run(t, c, "", "update", "backend", "--mtu", "1400", "--yes")
	require.Zero(t, r.code, r.err)
	var n networkingv1alpha.Network
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "backend"}, &n))
	assert.Equal(t, int32(1400), n.Spec.MTU)
	assert.Equal(t, []networkingv1alpha.IPFamily{networkingv1alpha.IPv6Protocol}, n.Spec.IPFamilies)
}

func TestDeleteNamesWhatLosesItsNetworkBeforeAsking(t *testing.T) {
	interactive(t)
	c := newTestClient(t, network("backend", ready()),
		iface("api-0", "backend", "api", networkingv1alpha.NetworkInterfacePhaseBound),
		iface("old-0", "backend", "old", networkingv1alpha.NetworkInterfacePhaseAvailable))

	r := run(t, c, "nope\n", "delete", "backend")
	assert.Equal(t, util.ExitAborted, r.code)
	assert.Contains(t, r.err, "Workloads that lose their network: api")
	assert.Contains(t, r.err, "Kept interfaces whose addresses are given up: old-0")

	r = run(t, c, "backend\n", "delete", "backend")
	require.Zero(t, r.code, r.err)
	assert.Contains(t, r.out, "removed once the instances and kept interfaces")
}

func TestDeleteOfAMissingNetworkIsNotFound(t *testing.T) {
	r := run(t, newTestClient(t), "", "delete", "ghost", "--yes")
	assert.Equal(t, util.ExitNotFound, r.code)
	assert.Contains(t, r.err, "datumctl network list")
}

func TestThereIsNoDiagnoseCommand(t *testing.T) {
	r := run(t, newTestClient(t), "", "diagnose", "default")
	assert.Equal(t, util.ExitUsage, r.code)
	r = run(t, newTestClient(t), "", "service", "diagnose", "api")
	assert.Equal(t, util.ExitUsage, r.code)
}

func TestServiceDescribeListsInstancesNotServing(t *testing.T) {
	svc := service("api")
	svc.Status.Conditions = []metav1.Condition{
		{Type: "MembersResolved", Status: metav1.ConditionTrue, Reason: "Resolved"},
		{Type: "Ready", Status: metav1.ConditionFalse, Reason: "NoServingLocations"},
	}
	down := iface("api-0", "default", "api", networkingv1alpha.NetworkInterfacePhaseBound)
	down.Status.Conditions = []metav1.Condition{{Type: "HolderAvailable", Status: metav1.ConditionFalse, Reason: "HolderUnavailable"}}

	r := run(t, newTestClient(t, svc, down), "", "service", "describe", "api")
	require.Zero(t, r.code, r.err)
	assert.Contains(t, r.out, "Instances not serving:")
	assert.Contains(t, r.out, "HolderUnavailable")
}

func TestListAndDescribe(t *testing.T) {
	c := newTestClient(t, network("default", ready()),
		iface("api-0", "default", "api", networkingv1alpha.NetworkInterfacePhaseBound))

	r := run(t, c, "", "list")
	require.Zero(t, r.code, r.err)
	assert.Contains(t, r.out, "NAME")
	assert.Contains(t, r.out, "default")

	r = run(t, c, "", "describe", "default")
	require.Zero(t, r.code, r.err)
	assert.Contains(t, r.out, "Workloads:\n  api")
	assert.Contains(t, r.out, "dfw")

	r = run(t, c, "", "describe", "default", "-o", "json")
	require.Zero(t, r.code, r.err)
	assert.Contains(t, r.out, `"name": "default"`)
}

func TestServiceCreateSelectsTheWorkload(t *testing.T) {
	c := newTestClient(t)
	r := run(t, c, "", "service", "create", "api", "--workload", "api-backend", "--port", "http:8080")
	require.Zero(t, r.code, r.err)
	assert.Contains(t, r.err, "--network-service api --port http")

	var s networkingv1alpha.NetworkService
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "api"}, &s))
	assert.Equal(t, map[string]string{networkagent.WorkloadNameLabel: "api-backend"}, s.Spec.NetworkInterfaces.Selector.MatchLabels)
	assert.Equal(t, []networkingv1alpha.NetworkServicePort{{Name: "http", Port: 8080}}, s.Spec.Ports)
}

func TestServiceCreateRefusesIncompleteInput(t *testing.T) {
	for _, args := range [][]string{
		{"service", "create", "api", "--port", "http:8080"},
		{"service", "create", "api", "--workload", "w"},
		{"service", "create", "api", "--workload", "w", "--port", "8080"},
		{"service", "create", "api", "--workload", "w", "--port", "HTTP:8080"},
	} {
		r := run(t, newTestClient(t), "", args...)
		assert.Equal(t, util.ExitUsage, r.code, "%v: %s", args, r.err)
	}
}

func TestServiceCreateTakesTheLongPortForm(t *testing.T) {
	c := newTestClient(t)
	r := run(t, c, "", "service", "create", "api", "--workload", "api-backend",
		"--port", "http:8080", "--port", "name=grpc,port=9090,app-protocol=h2c")
	require.Zero(t, r.code, r.err)

	var s networkingv1alpha.NetworkService
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "api"}, &s))
	assert.Equal(t, []networkingv1alpha.NetworkServicePort{
		{Name: "http", Port: 8080},
		{Name: "grpc", Port: 9090, AppProtocol: ptr.To(networkingv1alpha.NetworkServiceAppProtocolH2C)},
	}, s.Spec.Ports)
}

func TestServiceCreateRefusesMalformedLongPorts(t *testing.T) {
	for _, port := range []string{
		"name=grpc,port=9090,app-protocol=http2",
		"name=grpc,port=9090,proto=h2c",
		"name=grpc,app-protocol=h2c",
		"port=9090,app-protocol=h2c",
		"name=grpc,port=9090,port=9091",
		"name=grpc,port=,app-protocol=h2c",
		"name=grpc,port=x",
	} {
		r := run(t, newTestClient(t), "", "service", "create", "api", "--workload", "w", "--port", port)
		assert.Equal(t, util.ExitUsage, r.code, "%s: %s", port, r.err)
	}
}

func TestServiceUpdateKeepsAppProtocolUnlessPortsAreReplaced(t *testing.T) {
	svc := service("api")
	svc.Spec.Ports[0].AppProtocol = ptr.To(networkingv1alpha.NetworkServiceAppProtocolH2C)
	c := newTestClient(t, svc)

	r := run(t, c, "", "service", "update", "api", "--workload", "api-v2")
	require.Zero(t, r.code, r.err)
	var s networkingv1alpha.NetworkService
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "api"}, &s))
	assert.Equal(t, networkingv1alpha.NetworkServiceAppProtocolH2C, ptr.Deref(s.Spec.Ports[0].AppProtocol, ""),
		"changing the selector must not move a gRPC port back to HTTP/1.1")

	r = run(t, c, "", "service", "update", "api", "--port", "http:8080")
	require.Zero(t, r.code, r.err)
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "api"}, &s))
	assert.Nil(t, s.Spec.Ports[0].AppProtocol, "--port replaces the whole list, protocol included")
}

func TestServiceDescribeAndListShowAppProtocol(t *testing.T) {
	svc := service("payments")
	svc.Spec.Ports = append(svc.Spec.Ports, networkingv1alpha.NetworkServicePort{
		Name: "grpc", Port: 9090, Protocol: networkingv1alpha.NetworkServiceProtocolTCP,
		AppProtocol: ptr.To(networkingv1alpha.NetworkServiceAppProtocolH2C),
	})
	c := newTestClient(t, svc)

	r := run(t, c, "", "service", "describe", "payments")
	require.Zero(t, r.code, r.err)
	assert.Contains(t, r.out, "grpc → 9090/TCP (h2c)")

	r = run(t, c, "", "service", "list")
	require.Zero(t, r.code, r.err)
	assert.Contains(t, r.out, "http:8080, grpc:9090 (h2c)")

	r = run(t, c, "", "service", "describe", "payments", "-o", "json")
	require.Zero(t, r.code, r.err)
	assert.Contains(t, r.out, `"appProtocol": "kubernetes.io/h2c"`)
}

func service(name string) *networkingv1alpha.NetworkService {
	return &networkingv1alpha.NetworkService{
		ObjectMeta: meta(name, nil),
		Spec: networkingv1alpha.NetworkServiceSpec{
			NetworkInterfaces: networkingv1alpha.NetworkServiceInterfaceSelector{
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{networkagent.WorkloadNameLabel: "api"}},
			},
			Ports: []networkingv1alpha.NetworkServicePort{{Name: "http", Port: 8080}},
		},
	}
}

func TestServiceUpdateReplacesPortsAndKeepsTheSelector(t *testing.T) {
	c := newTestClient(t, service("api"))
	r := run(t, c, "", "service", "update", "api", "--port", "http:8081", "--port", "metrics:9100")
	require.Zero(t, r.code, r.err)

	var s networkingv1alpha.NetworkService
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "api"}, &s))
	assert.Equal(t, map[string]string{networkagent.WorkloadNameLabel: "api"}, s.Spec.NetworkInterfaces.Selector.MatchLabels)
	assert.Len(t, s.Spec.Ports, 2)

	r = run(t, c, "", "service", "update", "api", "--workload", "api-v2")
	require.Zero(t, r.code, r.err)
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "api"}, &s))
	assert.Equal(t, map[string]string{networkagent.WorkloadNameLabel: "api-v2"}, s.Spec.NetworkInterfaces.Selector.MatchLabels)
	assert.Len(t, s.Spec.Ports, 2, "changing the selector keeps the ports")
}

func TestServiceDeleteNamesTheLoadBalancersUsingIt(t *testing.T) {
	interactive(t)
	proxy := &networkingv1alpha.HTTPProxy{
		ObjectMeta: meta("shop", nil),
		Spec: networkingv1alpha.HTTPProxySpec{Rules: []networkingv1alpha.HTTPProxyRule{{
			Backends: []networkingv1alpha.HTTPProxyRuleBackend{{
				NetworkService: &networkingv1alpha.NetworkServiceBackendRef{Name: "api", Port: "http"},
			}},
		}}},
	}
	c := newTestClient(t, service("api"), proxy)
	r := run(t, c, "no\n", "service", "delete", "api")
	assert.Equal(t, util.ExitAborted, r.code)
	assert.Contains(t, r.err, "Load balancers that stop reaching it: shop")
}

func TestInterfaceReleaseRefusesAndKeepsTheInterface(t *testing.T) {
	c := newTestClient(t,
		iface("api-0", "default", "api", networkingv1alpha.NetworkInterfacePhaseBound),
		iface("old-0", "default", "old", networkingv1alpha.NetworkInterfacePhaseAvailable))

	r := run(t, c, "", "interface", "list", "--kept", "-o", "name")
	require.Zero(t, r.code, r.err)
	assert.Equal(t, "old-0\n", r.out)

	for _, name := range []string{"old-0", "api-0"} {
		r = run(t, c, "", "interface", "release", name, "--yes")
		assert.Equal(t, util.ExitUnavailable, r.code, name)
		assert.Contains(t, r.err, "cannot be released", name)
		assert.Contains(t, r.err, "until an instance of the same name comes back, or until its network is deleted", name)
		err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, &networkingv1alpha.NetworkInterface{})
		assert.NoError(t, err, "%s should still exist", name)
	}
}

func TestInterfaceHelpOffersNoRelease(t *testing.T) {
	r := run(t, newTestClient(t), "", "interface", "--help")
	require.Zero(t, r.code, r.err)
	assert.NotContains(t, r.out, "release")
}
