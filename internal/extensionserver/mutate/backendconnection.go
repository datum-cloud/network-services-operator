package mutate

import (
	"fmt"
	"time"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	httpv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"
	matcherv3 "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	extcache "go.datum.net/network-services-operator/internal/extensionserver/cache"
)

const (
	defaultKeepaliveIdleTime   = 10 * time.Second
	defaultKeepaliveInterval   = 5 * time.Second
	defaultKeepaliveProbes     = 3
	defaultUpstreamIdleTimeout = 60 * time.Second
	defaultRetryCount          = 1

	idempotentMethodsRegex = "^(GET|HEAD|OPTIONS)$"
	retryOn                = "reset,connect-failure,retriable-status-codes"
	statusRequestTimeout   = 408
)

type BackendConnectionDefaultsConfig struct {
	Enabled             bool
	KeepaliveIdleTime   time.Duration
	KeepaliveInterval   time.Duration
	KeepaliveProbes     uint32
	UpstreamIdleTimeout time.Duration
	RetryCount          uint32
}

func (c BackendConnectionDefaultsConfig) withDefaults() BackendConnectionDefaultsConfig {
	if c.KeepaliveIdleTime <= 0 {
		c.KeepaliveIdleTime = defaultKeepaliveIdleTime
	}
	if c.KeepaliveInterval <= 0 {
		c.KeepaliveInterval = defaultKeepaliveInterval
	}
	if c.KeepaliveProbes == 0 {
		c.KeepaliveProbes = defaultKeepaliveProbes
	}
	if c.UpstreamIdleTimeout <= 0 {
		c.UpstreamIdleTimeout = defaultUpstreamIdleTimeout
	}
	if c.RetryCount == 0 {
		c.RetryCount = defaultRetryCount
	}
	return c
}

func ceilSeconds(d time.Duration) uint32 {
	return uint32((d + time.Second - 1) / time.Second)
}

func ApplyBackendConnectionDefaults(
	clusters []*clusterv3.Cluster,
	routes []*routev3.RouteConfiguration,
	idx *extcache.PolicyIndex,
	cfg BackendConnectionDefaultsConfig,
) (clustersMutated, routesMutated int, err error) {
	if !cfg.Enabled {
		return 0, 0, nil
	}
	cfg = cfg.withDefaults()

	vpcClusters := map[string]struct{}{}
	for _, cl := range clusters {
		dsNS, proxyName, ruleIndex, backendIndex, ok := parseRouteClusterName(cl.GetName())
		if !ok {
			continue
		}
		if _, ok := vpcPodInfoFor(dsNS, proxyName, ruleIndex, backendIndex, idx); !ok {
			continue
		}
		vpcClusters[cl.GetName()] = struct{}{}
		changed, err := applyClusterConnectionDefaults(cl, cfg)
		if err != nil {
			return clustersMutated, routesMutated, fmt.Errorf("apply connection defaults for cluster %q: %w", cl.GetName(), err)
		}
		if changed {
			clustersMutated++
		}
	}
	if len(vpcClusters) == 0 {
		return clustersMutated, 0, nil
	}

	for _, rc := range routes {
		for _, vh := range rc.GetVirtualHosts() {
			if vh.GetRetryPolicy() != nil {
				continue
			}
			for _, rt := range vh.GetRoutes() {
				action := rt.GetRoute()
				if action == nil || action.GetRetryPolicy() != nil || !routeTargetsOnly(action, vpcClusters) {
					continue
				}
				action.RetryPolicy = idempotentRetryPolicy(cfg.RetryCount)
				routesMutated++
			}
		}
	}
	return clustersMutated, routesMutated, nil
}

func applyClusterConnectionDefaults(cl *clusterv3.Cluster, cfg BackendConnectionDefaultsConfig) (bool, error) {
	changed := false

	if cl.GetUpstreamConnectionOptions().GetTcpKeepalive() == nil {
		if cl.UpstreamConnectionOptions == nil {
			cl.UpstreamConnectionOptions = &clusterv3.UpstreamConnectionOptions{}
		}
		cl.UpstreamConnectionOptions.TcpKeepalive = &corev3.TcpKeepalive{
			KeepaliveProbes:   wrapperspb.UInt32(cfg.KeepaliveProbes),
			KeepaliveTime:     wrapperspb.UInt32(ceilSeconds(cfg.KeepaliveIdleTime)),
			KeepaliveInterval: wrapperspb.UInt32(ceilSeconds(cfg.KeepaliveInterval)),
		}
		changed = true
	}

	opts := &httpv3.HttpProtocolOptions{}
	if existing, ok := cl.GetTypedExtensionProtocolOptions()[httpProtocolOptionsKey]; ok {
		if err := existing.UnmarshalTo(opts); err != nil {
			return changed, fmt.Errorf("unmarshal http protocol options: %w", err)
		}
	}
	if opts.GetCommonHttpProtocolOptions().GetIdleTimeout() == nil {
		if opts.CommonHttpProtocolOptions == nil {
			opts.CommonHttpProtocolOptions = &corev3.HttpProtocolOptions{}
		}
		opts.CommonHttpProtocolOptions.IdleTimeout = durationpb.New(cfg.UpstreamIdleTimeout)
		if opts.GetUpstreamProtocolOptions() == nil {
			opts.UpstreamProtocolOptions = &httpv3.HttpProtocolOptions_ExplicitHttpConfig_{
				ExplicitHttpConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig{
					ProtocolConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig_HttpProtocolOptions{
						HttpProtocolOptions: &corev3.Http1ProtocolOptions{},
					},
				},
			}
		}
		packed, err := anypb.New(opts)
		if err != nil {
			return changed, fmt.Errorf("marshal http protocol options: %w", err)
		}
		if cl.TypedExtensionProtocolOptions == nil {
			cl.TypedExtensionProtocolOptions = map[string]*anypb.Any{}
		}
		cl.TypedExtensionProtocolOptions[httpProtocolOptionsKey] = packed
		changed = true
	}
	return changed, nil
}

func routeTargetsOnly(action *routev3.RouteAction, vpcClusters map[string]struct{}) bool {
	if name := action.GetCluster(); name != "" {
		_, ok := vpcClusters[name]
		return ok
	}
	weighted := action.GetWeightedClusters().GetClusters()
	if len(weighted) == 0 {
		return false
	}
	for _, wc := range weighted {
		if _, ok := vpcClusters[wc.GetName()]; !ok {
			return false
		}
	}
	return true
}

func idempotentRetryPolicy(count uint32) *routev3.RetryPolicy {
	return &routev3.RetryPolicy{
		RetryOn:              retryOn,
		NumRetries:           wrapperspb.UInt32(count),
		RetriableStatusCodes: []uint32{statusRequestTimeout},
		RetriableRequestHeaders: []*routev3.HeaderMatcher{{
			Name: ":method",
			HeaderMatchSpecifier: &routev3.HeaderMatcher_StringMatch{
				StringMatch: &matcherv3.StringMatcher{
					MatchPattern: &matcherv3.StringMatcher_SafeRegex{
						SafeRegex: &matcherv3.RegexMatcher{Regex: idempotentMethodsRegex},
					},
				},
			},
		}},
	}
}
