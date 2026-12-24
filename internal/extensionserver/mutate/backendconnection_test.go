package mutate

import (
	"testing"
	"time"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	httpv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func connDefaultsOn() BackendConnectionDefaultsConfig {
	return BackendConnectionDefaultsConfig{Enabled: true}
}

func clusterNamed(name string) *clusterv3.Cluster {
	return &clusterv3.Cluster{Name: name}
}

func routeConfigTo(clusterNames ...string) *routev3.RouteConfiguration {
	vh := &routev3.VirtualHost{Name: "vh"}
	for _, n := range clusterNames {
		vh.Routes = append(vh.Routes, &routev3.Route{
			Action: &routev3.Route_Route{Route: &routev3.RouteAction{
				ClusterSpecifier: &routev3.RouteAction_Cluster{Cluster: n},
			}},
		})
	}
	return &routev3.RouteConfiguration{VirtualHosts: []*routev3.VirtualHost{vh}}
}

func idleTimeoutOf(t *testing.T, cl *clusterv3.Cluster) *durationpb.Duration {
	t.Helper()
	raw, ok := cl.GetTypedExtensionProtocolOptions()[httpProtocolOptionsKey]
	if !ok {
		return nil
	}
	opts := &httpv3.HttpProtocolOptions{}
	require.NoError(t, raw.UnmarshalTo(opts))
	return opts.GetCommonHttpProtocolOptions().GetIdleTimeout()
}

func TestApplyBackendConnectionDefaults_FillsVPCClusterAndRoute(t *testing.T) {
	cl := clusterNamed(testClusterName())
	rc := routeConfigTo(testClusterName())

	nc, nr, err := ApplyBackendConnectionDefaults([]*clusterv3.Cluster{cl}, []*routev3.RouteConfiguration{rc}, vpcPodPolicyIndex(testTenantID), connDefaultsOn())
	require.NoError(t, err)
	assert.Equal(t, 1, nc)
	assert.Equal(t, 1, nr)

	ka := cl.GetUpstreamConnectionOptions().GetTcpKeepalive()
	require.NotNil(t, ka)
	assert.EqualValues(t, 10, ka.GetKeepaliveTime().GetValue())
	assert.EqualValues(t, 5, ka.GetKeepaliveInterval().GetValue())
	assert.EqualValues(t, 3, ka.GetKeepaliveProbes().GetValue())
	assert.Equal(t, 60*time.Second, idleTimeoutOf(t, cl).AsDuration())

	rp := rc.GetVirtualHosts()[0].GetRoutes()[0].GetRoute().GetRetryPolicy()
	require.NotNil(t, rp)
	assert.Equal(t, "reset,connect-failure,retriable-status-codes", rp.GetRetryOn())
	assert.EqualValues(t, 1, rp.GetNumRetries().GetValue())
	assert.Equal(t, []uint32{408}, rp.GetRetriableStatusCodes())
	require.Len(t, rp.GetRetriableRequestHeaders(), 1)
	assert.Equal(t, ":method", rp.GetRetriableRequestHeaders()[0].GetName())
	assert.Equal(t, "^(GET|HEAD|OPTIONS)$", rp.GetRetriableRequestHeaders()[0].GetStringMatch().GetSafeRegex().GetRegex())
}

func TestApplyBackendConnectionDefaults_Disabled(t *testing.T) {
	cl := clusterNamed(testClusterName())
	rc := routeConfigTo(testClusterName())

	nc, nr, err := ApplyBackendConnectionDefaults([]*clusterv3.Cluster{cl}, []*routev3.RouteConfiguration{rc}, vpcPodPolicyIndex(testTenantID), BackendConnectionDefaultsConfig{})
	require.NoError(t, err)
	assert.Zero(t, nc)
	assert.Zero(t, nr)
	assert.Nil(t, cl.GetUpstreamConnectionOptions())
	assert.Nil(t, cl.GetTypedExtensionProtocolOptions())
	assert.Nil(t, rc.GetVirtualHosts()[0].GetRoutes()[0].GetRoute().GetRetryPolicy())
}

func TestApplyBackendConnectionDefaults_NonVPCUntouched(t *testing.T) {
	other := clusterNamed("some-other-cluster")
	notInIndex := clusterNamed("httproute/" + testDSNS + "/" + testProxyName + "/rule/7")
	rc := routeConfigTo(other.Name, notInIndex.Name)

	nc, nr, err := ApplyBackendConnectionDefaults([]*clusterv3.Cluster{other, notInIndex}, []*routev3.RouteConfiguration{rc}, vpcPodPolicyIndex(testTenantID), connDefaultsOn())
	require.NoError(t, err)
	assert.Zero(t, nc)
	assert.Zero(t, nr)
	for _, cl := range []*clusterv3.Cluster{other, notInIndex} {
		assert.Nil(t, cl.GetUpstreamConnectionOptions())
		assert.Nil(t, cl.GetTypedExtensionProtocolOptions())
	}
	for _, rt := range rc.GetVirtualHosts()[0].GetRoutes() {
		assert.Nil(t, rt.GetRoute().GetRetryPolicy())
	}
}

func TestApplyBackendConnectionDefaults_KeepsCustomerValues(t *testing.T) {
	customKeepalive := &corev3.TcpKeepalive{KeepaliveTime: wrapperspb.UInt32(99)}
	customIdle := durationpb.New(7 * time.Minute)
	packed, err := anypb.New(&httpv3.HttpProtocolOptions{
		CommonHttpProtocolOptions: &corev3.HttpProtocolOptions{IdleTimeout: customIdle},
	})
	require.NoError(t, err)

	cl := clusterNamed(testClusterName())
	cl.UpstreamConnectionOptions = &clusterv3.UpstreamConnectionOptions{TcpKeepalive: customKeepalive}
	cl.TypedExtensionProtocolOptions = map[string]*anypb.Any{httpProtocolOptionsKey: packed}

	routeLevel := &routev3.RetryPolicy{RetryOn: "5xx"}
	rcRoute := routeConfigTo(testClusterName())
	rcRoute.VirtualHosts[0].Routes[0].GetRoute().RetryPolicy = routeLevel

	rcVhost := routeConfigTo(testClusterName())
	vhostLevel := &routev3.RetryPolicy{RetryOn: "gateway-error"}
	rcVhost.VirtualHosts[0].RetryPolicy = vhostLevel

	nc, nr, err := ApplyBackendConnectionDefaults([]*clusterv3.Cluster{cl}, []*routev3.RouteConfiguration{rcRoute, rcVhost}, vpcPodPolicyIndex(testTenantID), connDefaultsOn())
	require.NoError(t, err)
	assert.Zero(t, nc)
	assert.Zero(t, nr)
	assert.Same(t, customKeepalive, cl.GetUpstreamConnectionOptions().GetTcpKeepalive())
	assert.Equal(t, 7*time.Minute, idleTimeoutOf(t, cl).AsDuration())
	assert.Same(t, routeLevel, rcRoute.VirtualHosts[0].Routes[0].GetRoute().GetRetryPolicy())
	assert.Nil(t, rcVhost.VirtualHosts[0].Routes[0].GetRoute().GetRetryPolicy())
	assert.Same(t, vhostLevel, rcVhost.VirtualHosts[0].GetRetryPolicy())
}

func TestApplyBackendConnectionDefaults_BuildsValidOptionsWhenAbsent(t *testing.T) {
	cl := clusterNamed(testClusterName())

	nc, _, err := ApplyBackendConnectionDefaults([]*clusterv3.Cluster{cl}, nil, vpcPodPolicyIndex(testTenantID), connDefaultsOn())
	require.NoError(t, err)
	assert.Equal(t, 1, nc)

	opts := &httpv3.HttpProtocolOptions{}
	require.NoError(t, cl.GetTypedExtensionProtocolOptions()[httpProtocolOptionsKey].UnmarshalTo(opts))
	require.NoError(t, opts.ValidateAll())
	assert.NotNil(t, opts.GetExplicitHttpConfig().GetHttpProtocolOptions())
	assert.Equal(t, 60*time.Second, opts.GetCommonHttpProtocolOptions().GetIdleTimeout().AsDuration())
}

func TestApplyBackendConnectionDefaults_FillsMissingUpstreamProtocolOptions(t *testing.T) {
	packed, err := anypb.New(&httpv3.HttpProtocolOptions{
		CommonHttpProtocolOptions: &corev3.HttpProtocolOptions{MaxRequestsPerConnection: wrapperspb.UInt32(100)},
	})
	require.NoError(t, err)
	cl := clusterNamed(testClusterName())
	cl.TypedExtensionProtocolOptions = map[string]*anypb.Any{httpProtocolOptionsKey: packed}

	_, _, err = ApplyBackendConnectionDefaults([]*clusterv3.Cluster{cl}, nil, vpcPodPolicyIndex(testTenantID), connDefaultsOn())
	require.NoError(t, err)

	opts := &httpv3.HttpProtocolOptions{}
	require.NoError(t, cl.GetTypedExtensionProtocolOptions()[httpProtocolOptionsKey].UnmarshalTo(opts))
	require.NoError(t, opts.ValidateAll())
	assert.EqualValues(t, 100, opts.GetCommonHttpProtocolOptions().GetMaxRequestsPerConnection().GetValue())
}

func TestApplyBackendConnectionDefaults_PreservesExistingHTTPProtocolOptions(t *testing.T) {
	packed, err := anypb.New(&httpv3.HttpProtocolOptions{
		CommonHttpProtocolOptions: &corev3.HttpProtocolOptions{MaxRequestsPerConnection: wrapperspb.UInt32(100)},
		UpstreamProtocolOptions: &httpv3.HttpProtocolOptions_ExplicitHttpConfig_{
			ExplicitHttpConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig{
				ProtocolConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig_HttpProtocolOptions{
					HttpProtocolOptions: &corev3.Http1ProtocolOptions{},
				},
			},
		},
	})
	require.NoError(t, err)
	cl := clusterNamed(testClusterName())
	cl.TypedExtensionProtocolOptions = map[string]*anypb.Any{httpProtocolOptionsKey: packed}

	nc, _, err := ApplyBackendConnectionDefaults([]*clusterv3.Cluster{cl}, nil, vpcPodPolicyIndex(testTenantID), connDefaultsOn())
	require.NoError(t, err)
	assert.Equal(t, 1, nc)

	opts := &httpv3.HttpProtocolOptions{}
	require.NoError(t, cl.GetTypedExtensionProtocolOptions()[httpProtocolOptionsKey].UnmarshalTo(opts))
	assert.EqualValues(t, 100, opts.GetCommonHttpProtocolOptions().GetMaxRequestsPerConnection().GetValue())
	assert.NotNil(t, opts.GetExplicitHttpConfig().GetHttpProtocolOptions())
	assert.Equal(t, 60*time.Second, opts.GetCommonHttpProtocolOptions().GetIdleTimeout().AsDuration())
}

func TestApplyBackendConnectionDefaults_ConfiguredValues(t *testing.T) {
	cl := clusterNamed(testClusterName())
	rc := routeConfigTo(testClusterName())
	cfg := BackendConnectionDefaultsConfig{
		Enabled:             true,
		KeepaliveIdleTime:   20 * time.Second,
		KeepaliveInterval:   2 * time.Second,
		KeepaliveProbes:     5,
		UpstreamIdleTimeout: 30 * time.Second,
		RetryCount:          2,
	}

	_, _, err := ApplyBackendConnectionDefaults([]*clusterv3.Cluster{cl}, []*routev3.RouteConfiguration{rc}, vpcPodPolicyIndex(testTenantID), cfg)
	require.NoError(t, err)

	ka := cl.GetUpstreamConnectionOptions().GetTcpKeepalive()
	assert.EqualValues(t, 20, ka.GetKeepaliveTime().GetValue())
	assert.EqualValues(t, 2, ka.GetKeepaliveInterval().GetValue())
	assert.EqualValues(t, 5, ka.GetKeepaliveProbes().GetValue())
	assert.Equal(t, 30*time.Second, idleTimeoutOf(t, cl).AsDuration())
	assert.EqualValues(t, 2, rc.VirtualHosts[0].Routes[0].GetRoute().GetRetryPolicy().GetNumRetries().GetValue())
}

func TestApplyBackendConnectionDefaults_WeightedClusters(t *testing.T) {
	cl := clusterNamed(testClusterName())
	weighted := func(names ...string) *routev3.RouteConfiguration {
		wc := &routev3.WeightedCluster{}
		for _, n := range names {
			wc.Clusters = append(wc.Clusters, &routev3.WeightedCluster_ClusterWeight{Name: n})
		}
		return &routev3.RouteConfiguration{VirtualHosts: []*routev3.VirtualHost{{Routes: []*routev3.Route{{
			Action: &routev3.Route_Route{Route: &routev3.RouteAction{
				ClusterSpecifier: &routev3.RouteAction_WeightedClusters{WeightedClusters: wc},
			}},
		}}}}}
	}
	allVPC := weighted(testClusterName())
	mixed := weighted(testClusterName(), "outside")

	_, nr, err := ApplyBackendConnectionDefaults([]*clusterv3.Cluster{cl}, []*routev3.RouteConfiguration{allVPC, mixed}, vpcPodPolicyIndex(testTenantID), connDefaultsOn())
	require.NoError(t, err)
	assert.Equal(t, 1, nr)
	assert.NotNil(t, allVPC.VirtualHosts[0].Routes[0].GetRoute().GetRetryPolicy())
	assert.Nil(t, mixed.VirtualHosts[0].Routes[0].GetRoute().GetRetryPolicy())
}

func TestApplyBackendConnectionDefaults_Idempotent(t *testing.T) {
	cl := clusterNamed(testClusterName())
	rc := routeConfigTo(testClusterName())
	idx := vpcPodPolicyIndex(testTenantID)

	_, _, err := ApplyBackendConnectionDefaults([]*clusterv3.Cluster{cl}, []*routev3.RouteConfiguration{rc}, idx, connDefaultsOn())
	require.NoError(t, err)
	nc, nr, err := ApplyBackendConnectionDefaults([]*clusterv3.Cluster{cl}, []*routev3.RouteConfiguration{rc}, idx, connDefaultsOn())
	require.NoError(t, err)
	assert.Zero(t, nc)
	assert.Zero(t, nr)
}
