// Package server implements the Envoy Gateway extension-server gRPC contract
// for the NSO production extension server. It applies TrafficProtectionPolicy
// WAF and Connector tunnel mutations to the full post-translation xDS snapshot
// via the PostTranslateModify hook.
package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	pb "github.com/envoyproxy/gateway/proto/extension"
	"go.opentelemetry.io/otel/attribute"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/network-services-operator/internal/connectorbinding"
	extcache "go.datum.net/network-services-operator/internal/extensionserver/cache"
	extmetrics "go.datum.net/network-services-operator/internal/extensionserver/metrics"
	"go.datum.net/network-services-operator/internal/extensionserver/mutate"
	exttracing "go.datum.net/network-services-operator/internal/extensionserver/tracing"
)

// ServerConfig carries the operator configuration needed by the mutation logic.
// Values are sourced from the operator's GatewayConfig at startup.
type ServerConfig struct {
	// Coraza WAF configuration (filter name, library path, plugin settings).
	Coraza mutate.CorazaConfig
	// ConnectorInternalListener is the Envoy internal listener name used for
	// connector tunnel routing. Defaults to "connector-tunnel".
	ConnectorInternalListener string
	// CorazaRouteBaseDirectives are prepended to every per-policy directive
	// list when building Coraza simple_directives. Sourced from
	// GatewayConfig.Coraza.RouteBaseDirectives.
	CorazaRouteBaseDirectives []string
	// LocalReply carries the branded data-plane error-page configuration
	// (branded HTML body, status threshold, runtime key). When disabled or
	// empty, local-reply injection is a no-op. Sourced from
	// GatewayConfig.ErrorPage + the embedded/override HTML body.
	LocalReply mutate.LocalReplyConfig
	// EnableProgrammedSet turns on the read-only /debug/programmed-set endpoint
	// and the per-build recording that backs it. It exists only to let a test
	// confirm the proxy is running exactly the set the build intended, so it is
	// off in production and enabled only in the test environment. When off, the
	// build does no extra work and the endpoint is not served.
	EnableProgrammedSet bool

	UpstreamAddressGuard bool

	ConnectorKeyBinding connectorbinding.Mode

	BackendConnectionDefaults mutate.BackendConnectionDefaultsConfig
}

// Server implements pb.EnvoyGatewayExtensionServer for the NSO production
// extension server. All mutation happens in PostTranslateModify.
// Granular hooks (HTTPListener, HTTPRoute, etc.) are left to the embedded
// Unimplemented base and are not registered in the extensionManager config.
type Server struct {
	pb.UnimplementedEnvoyGatewayExtensionServer
	// client is the cache-backed reader from the local edge cluster's
	// ctrl.Manager. All policy reads (TPP, HTTPProxy, Connector, Namespace)
	// are served from the warm local informer cache — no API server calls
	// during hook processing.
	client client.Client
	cfg    ServerConfig
	log    *slog.Logger
	// programmed records what the last build changed, so a test can ask the proxy
	// to prove it is running exactly that. Always non-nil; capturing it only reads
	// what was already produced.
	programmed *programmedRecorder

	// reporter writes the edge's Programmed report after each successful
	// build; RunProgrammedReporter runs it.
	reporter *programmedReporter
}

// New returns a production extension server backed by the given cache client.
// In production, cl is the ctrl.Manager.GetClient() from NewManager().
// In tests, cl is a fake client pre-populated with the test objects.
func New(cl client.Client, cfg ServerConfig, log *slog.Logger) *Server {
	s := &Server{client: cl, cfg: cfg, log: log, programmed: newProgrammedRecorder()}
	s.reporter = newProgrammedReporter(s.reportProgrammed)
	return s
}

// RunProgrammedReporter writes the edge's Programmed report for each build the
// hook returns successfully, until ctx ends.
func (s *Server) RunProgrammedReporter(ctx context.Context) error {
	return s.reporter.run(ctx)
}

// ProgrammedSetHandler serves what the last build changed, so a test can confirm
// the proxy is running exactly that. Read-only.
func (s *Server) ProgrammedSetHandler() http.HandlerFunc {
	return s.programmed.programmedSetHandler()
}

// ProgrammedSetEndpointPath is exported so the server and the test tooling share
// one definition of where this endpoint lives.
const ProgrammedSetEndpointPath = programmedSetEndpointPath

// PostTranslateModify applies the TPP/WAF and Connector mutation families to
// the full xDS snapshot and returns the complete (mutated) resource set.
// Secrets are passed through unchanged — the response replaces EG's entire
// resource set, so every list must be present in the response.
//
// Mutation ordering:
//  1. InjectCorazaListenerFilters — inject disabled Coraza into ALL HCMs.
//  2. ApplyTPPRouteConfig         — per-route WAF config for governed routes.
//  3. ReplaceConnectorClusters    — replace online-connector clusters with
//     STATIC internal-upstream clusters.
//  4. ApplyConnectorRoutes        — prepend CONNECT routes, append target domains.
//  5. GuardMisdirectedRequests    — answer 421 for requests on another site's connection.
func (s *Server) PostTranslateModify(
	ctx context.Context,
	req *pb.PostTranslateModifyRequest,
) (*pb.PostTranslateModifyResponse, error) {
	start := time.Now()
	outcome := outcomeSuccess
	defer func() {
		elapsed := time.Since(start).Seconds()
		extmetrics.HookDuration.WithLabelValues(outcome).Observe(elapsed)
		extmetrics.HookCallsTotal.WithLabelValues(outcome).Inc()
	}()

	// "handler" span: child of the otelgrpc RPC server span opened by
	// otelgrpc.NewServerHandler() (registered in cmd/run.go). The gap between
	// the otelgrpc RPC span and this span in the Tempo waterfall is the gRPC
	// request unmarshal (before) and response marshal (after). When tracing is
	// disabled (OTEL_TRACES_ENABLED unset), exttracing.Tracer() returns OTel's
	// global noop tracer — span operations compile and run with no export cost.
	tr := exttracing.Tracer()
	ctx, hspan := tr.Start(ctx, "handler")
	defer hspan.End()

	clusters := req.GetClusters()
	listeners := req.GetListeners()
	routes := req.GetRoutes()

	totalRoutes := 0
	for _, rc := range routes {
		for _, vh := range rc.GetVirtualHosts() {
			totalRoutes += len(vh.GetRoutes())
		}
	}
	// Size attributes so a tail trace is self-explaining: "this build had N
	// clusters / M routes".
	hspan.SetAttributes(
		attribute.Int("xds.clusters", len(clusters)),
		attribute.Int("xds.listeners", len(listeners)),
		attribute.Int("xds.route_configs", len(routes)),
		attribute.Int("xds.routes_total", totalRoutes),
	)

	// --- index_build phase ---
	// Build the per-call policy index from the warm local informer cache.
	// All reads are in-memory — no API server round-trips.
	// Timed separately from the mutation loops so regression in cache or
	// protobuf template construction is attributable independently.
	ibStart := time.Now()
	ctx, ibspan := tr.Start(ctx, "index_build")
	idx, err := extcache.BuildPolicyIndexFromClient(ctx, s.client, s.cfg.CorazaRouteBaseDirectives, extcache.WithConnectorKeyBinding(s.cfg.ConnectorKeyBinding))
	ibspan.End()
	extmetrics.PhaseDuration.WithLabelValues("index_build").Observe(time.Since(ibStart).Seconds())
	if err != nil {
		s.log.Error("build policy index", "err", err)
		hspan.RecordError(err)
		outcome = outcomeError
		return nil, err
	}

	var (
		hcmCount        int
		localReplyCount int
		tppCount        int
		vhCount         int
		offlineRtCount  int
		replaced        map[string]*extcache.ConnectorInfo
		connOffline     map[string]*extcache.ConnectorInfo
	)

	// --- mutate phase ---
	// All xDS iteration: WAF HCM injection + per-route TPP config + connector
	// cluster/route rewiring. Timed as a single phase.
	//
	// NOTE: proto pack/unpack cost accumulated inside the mutation loops
	// (phase="anypb" in the perf prototype) is NOT separately isolatable here
	// because the production mutate package functions do not expose a Timers
	// accumulator. The full mutate duration subsumes anypb cost. To separate
	// it, the mutate package would need to be refactored to thread through
	// timing hooks (matching the prototype's InjectCorazaListenerFiltersT API).
	mutStart := time.Now()
	mctx, mspan := tr.Start(ctx, "mutate")

	// --- TPP / WAF family ---
	_, tppListenersSpan := tr.Start(mctx, "tpp.listeners")
	for _, l := range listeners {
		n, mutErr := mutate.InjectCorazaListenerFilters(l, &s.cfg.Coraza)
		if mutErr != nil {
			s.log.Error("inject coraza listener filter", "listener", l.GetName(), "err", mutErr)
			tppListenersSpan.RecordError(mutErr)
			tppListenersSpan.End()
			mspan.RecordError(mutErr)
			mspan.End()
			extmetrics.PhaseDuration.WithLabelValues("mutate").Observe(time.Since(mutStart).Seconds())
			hspan.RecordError(mutErr)
			outcome = outcomeError
			return nil, mutErr
		}
		hcmCount += n

		// Attach the branded error page (local_reply_config) to the same
		// RDS-based HCMs. No-op when disabled or no body is configured. Like the
		// Coraza injector, this only errors on a genuinely malformed HCM — with
		// failOpen:false on the downstream EG a returned error blocks the xDS
		// update, so the injector is fail-safe by construction (missing/empty
		// content is a no-op, not an error).
		lr, lrErr := mutate.InjectLocalReplyConfig(l, &s.cfg.LocalReply)
		if lrErr != nil {
			s.log.Error("inject local reply config", "listener", l.GetName(), "err", lrErr)
			tppListenersSpan.RecordError(lrErr)
			tppListenersSpan.End()
			mspan.RecordError(lrErr)
			mspan.End()
			extmetrics.PhaseDuration.WithLabelValues("mutate").Observe(time.Since(mutStart).Seconds())
			hspan.RecordError(lrErr)
			outcome = outcomeError
			return nil, lrErr
		}
		localReplyCount += lr
	}
	tppListenersSpan.SetAttributes(
		attribute.Int("hcm.injected", hcmCount),
		attribute.Int("hcm.local_reply_applied", localReplyCount),
	)
	tppListenersSpan.End()

	_, tppRoutesSpan := tr.Start(mctx, "tpp.routes")
	built := mutate.BuiltTPPs{}
	for _, rc := range routes {
		n, mutErr := mutate.ApplyTPPRouteConfig(rc, idx, &s.cfg.Coraza, built)
		if mutErr != nil {
			s.log.Error("apply tpp route config", "route_config", rc.GetName(), "err", mutErr)
			tppRoutesSpan.RecordError(mutErr)
			tppRoutesSpan.End()
			mspan.RecordError(mutErr)
			mspan.End()
			extmetrics.PhaseDuration.WithLabelValues("mutate").Observe(time.Since(mutStart).Seconds())
			hspan.RecordError(mutErr)
			outcome = outcomeError
			return nil, mutErr
		}
		tppCount += n
	}
	tppRoutesSpan.SetAttributes(attribute.Int("routes.tpp_applied", tppCount))
	tppRoutesSpan.End()

	// --- Connector family ---
	// Replace clusters BEFORE adding CONNECT routes so route wiring sees the
	// final cluster set. Apply connector routes AFTER TPP so CONNECT routes
	// do not receive Coraza per-route config.
	_, connClustersSpan := tr.Start(mctx, "connector.clusters")
	replaced, connOffline, err = mutate.ReplaceConnectorClusters(
		clusters, idx, s.cfg.ConnectorInternalListener,
	)
	connClustersSpan.SetAttributes(attribute.Int("clusters.replaced", len(replaced)))
	connClustersSpan.End()
	if err != nil {
		s.log.Error("replace connector clusters", "err", err)
		mspan.RecordError(err)
		mspan.End()
		extmetrics.PhaseDuration.WithLabelValues("mutate").Observe(time.Since(mutStart).Seconds())
		hspan.RecordError(err)
		outcome = outcomeError
		return nil, err
	}

	_, connRoutesSpan := tr.Start(mctx, "connector.routes")
	for _, rc := range routes {
		n, offlineRt, mutErr := mutate.ApplyConnectorRoutes(rc, idx, replaced, connOffline)
		if mutErr != nil {
			s.log.Error("apply connector routes", "route_config", rc.GetName(), "err", mutErr)
			connRoutesSpan.RecordError(mutErr)
			connRoutesSpan.End()
			mspan.RecordError(mutErr)
			mspan.End()
			extmetrics.PhaseDuration.WithLabelValues("mutate").Observe(time.Since(mutStart).Seconds())
			hspan.RecordError(mutErr)
			outcome = outcomeError
			return nil, mutErr
		}
		vhCount += n
		offlineRtCount += offlineRt
	}
	connRoutesSpan.SetAttributes(
		attribute.Int("vhosts.connector_applied", vhCount),
		attribute.Int("routes.connector_offline", offlineRtCount),
	)
	connRoutesSpan.End()

	_, misdirectedSpan := tr.Start(mctx, "misdirected.routes")
	misdirectedCount := mutate.GuardMisdirectedRequests(listeners, routes)
	misdirectedSpan.SetAttributes(attribute.Int("route_configs.misdirected_guarded", misdirectedCount))
	misdirectedSpan.End()

	_, absoluteSpan := tr.Start(mctx, "upstream.absolute_names")
	absoluteCount := mutate.ResolveUpstreamNamesAbsolute(clusters, idx)
	absoluteSpan.SetAttributes(attribute.Int("clusters.absolute_names", absoluteCount))
	absoluteSpan.End()

	// --- VPC pod family (#856) ---
	// Binds a vpcPod backend's cluster to its tenant's VRF device
	// (SO_BINDTODEVICE) so the shared multi-tenant Envoy fleet resolves the
	// right tenant's address space for that backend. Independent of the TPP
	// and Connector families above — a cluster is at most one of the three.
	_, vpcPodSpan := tr.Start(mctx, "vpcpod.clusters")
	vpcPodCount, vpcRefused, err := mutate.ApplyVPCPodSocketBind(clusters, idx)
	vpcPodSpan.SetAttributes(attribute.Int("clusters.vpcpod_bound", vpcPodCount))
	vpcPodSpan.End()
	if err != nil {
		s.log.Error("apply vpcPod socket bind", "err", err)
		mspan.RecordError(err)
		mspan.End()
		extmetrics.PhaseDuration.WithLabelValues("mutate").Observe(time.Since(mutStart).Seconds())
		hspan.RecordError(err)
		outcome = outcomeError
		return nil, err
	}
	extmetrics.VPCPodSocketBindTotal.Add(float64(vpcPodCount))
	for _, refusal := range vpcRefused {
		extmetrics.VPCBindingRefusedTotal.WithLabelValues(refusal.Reason).Inc()
		if refusal.Reason == extcache.VPCBindingRefusalUnresolved {
			s.log.Info("left VPC backend cluster unbound", "cluster", refusal.Cluster, "reason", refusal.Reason)
			continue
		}
		s.log.Warn("left VPC backend cluster unbound", "cluster", refusal.Cluster, "reason", refusal.Reason)
	}

	_, connDefaultsSpan := tr.Start(mctx, "vpcpod.connection_defaults")
	connClusters, connRoutes, err := mutate.ApplyBackendConnectionDefaults(clusters, routes, idx, s.cfg.BackendConnectionDefaults)
	connDefaultsSpan.SetAttributes(
		attribute.Int("clusters.connection_defaults", connClusters),
		attribute.Int("routes.retry_defaults", connRoutes),
	)
	connDefaultsSpan.End()
	if err != nil {
		s.log.Error("apply backend connection defaults", "err", err)
		mspan.RecordError(err)
		mspan.End()
		extmetrics.PhaseDuration.WithLabelValues("mutate").Observe(time.Since(mutStart).Seconds())
		hspan.RecordError(err)
		outcome = outcomeError
		return nil, err
	}

	var guardedCount, signInGuardedCount int
	if s.cfg.UpstreamAddressGuard {
		guardedCount, err = mutate.ApplyUpstreamAddressGuard(clusters, idx)
		if err == nil {
			listeners, clusters, signInGuardedCount, err = mutate.ApplySignInUpstreamGuard(listeners, routes, clusters, idx)
		}
		if err != nil {
			s.log.Error("apply upstream address guard", "err", err)
			mspan.RecordError(err)
			mspan.End()
			extmetrics.PhaseDuration.WithLabelValues("mutate").Observe(time.Since(mutStart).Seconds())
			hspan.RecordError(err)
			outcome = outcomeError
			return nil, err
		}
	}

	mspan.End()

	extmetrics.PhaseDuration.WithLabelValues("mutate").Observe(time.Since(mutStart).Seconds())

	// Last line of defence (issue #212): drop only the parts of a listener that
	// use a broken certificate, so one bad certificate can't take HTTPS down for
	// every other hostname sharing the listener. This only removes things it can
	// prove are broken and never empties a listener, so it cannot make things
	// worse.
	_, tlsSpan := tr.Start(ctx, "tls.prune")
	keptSecrets, prunedChains, prunedSecrets, listenersLeftIntact, droppedTLSNames :=
		mutate.PruneInvalidTLSSecrets(listeners, req.GetSecrets(), time.Now())

	// Collect the Envoy listener names that had chains pruned or were left
	// intact so they appear in the trace and the log alongside the SNI hostnames.
	var affectedListenerNames []string
	if prunedChains > 0 || listenersLeftIntact > 0 {
		for _, l := range listeners {
			if n := l.GetName(); n != "" {
				affectedListenerNames = append(affectedListenerNames, n)
			}
		}
	}

	tlsSpan.SetAttributes(
		attribute.Int("tls.pruned_chains", prunedChains),
		attribute.Int("tls.pruned_secrets", prunedSecrets),
		attribute.Int("tls.listeners_left_intact", listenersLeftIntact),
		attribute.StringSlice("tls.dropped_names", droppedTLSNames),
	)
	tlsSpan.End()

	// Counters accumulate across all hook invocations; use rate() for trending.
	extmetrics.TLSPrunedChainsTotal.Add(float64(prunedChains))
	extmetrics.TLSPrunedSecretsTotal.Add(float64(prunedSecrets))
	extmetrics.TLSListenersLeftIntactTotal.Add(float64(listenersLeftIntact))
	// Active gauges reflect the current state after each invocation so operators
	// can alert on "is the backstop firing right now" without needing rate().
	extmetrics.TLSPrunedChainsActive.Set(float64(prunedChains))
	extmetrics.TLSListenersLeftIntactActive.Set(float64(listenersLeftIntact))

	if prunedChains > 0 || listenersLeftIntact > 0 {
		s.log.Warn("PostTranslateModify pruned invalid TLS chains",
			"pruned_chains", prunedChains,
			"pruned_secrets", prunedSecrets,
			"listeners_left_intact", listenersLeftIntact,
			"dropped_hostnames", droppedTLSNames,
			"affected_listeners", affectedListenerNames,
		)
	}

	// Record per-mutation-family counters. These accumulate across builds; use
	// rate() in Prometheus / PromQL to derive per-build averages.
	extmetrics.WAFHCMMutationsTotal.Add(float64(hcmCount))
	extmetrics.LocalReplyMutationsTotal.Add(float64(localReplyCount))
	extmetrics.MisdirectedGuardsTotal.Add(float64(misdirectedCount))
	extmetrics.WAFRouteMutationsTotal.Add(float64(tppCount))
	extmetrics.ConnectorClustersTotal.Add(float64(len(replaced)))
	extmetrics.ConnectorRoutesTotal.Add(float64(vhCount))
	extmetrics.ConnectorOfflineRoutesTotal.Add(float64(offlineRtCount))

	// In the test environment, record what this build changed so a test can later
	// confirm the proxy is running exactly that. This only reads the configuration
	// just produced; it changes nothing. Off in production, where it does no work.
	if s.cfg.EnableProgrammedSet {
		s.programmed.record(
			listeners, routes, clusters, s.cfg.Coraza.FilterName,
			prunedChains, prunedSecrets, listenersLeftIntact,
		)
	}

	s.log.Info("PostTranslateModify",
		"clusters", len(clusters),
		"listeners", len(listeners),
		"route_configs", len(routes),
		"hcm_filters_injected", hcmCount,
		"local_reply_applied", localReplyCount,
		"routes_tpp_applied", tppCount,
		"clusters_replaced", len(replaced),
		"clusters_offline", len(connOffline),
		"vhosts_connector_applied", vhCount,
		"connector_offline_routes", offlineRtCount,
		"clusters_vpcpod_bound", vpcPodCount,
		"clusters_absolute_names", absoluteCount,
		"clusters_upstream_guarded", guardedCount,
		"clusters_signin_guarded", signInGuardedCount,
	)

	// Envoy Gateway gave up on this call (a deadline or a cancel), so it will
	// not receive the build: return the error and report nothing.
	if err := ctx.Err(); err != nil {
		hspan.RecordError(err)
		outcome = outcomeError
		return nil, err
	}

	// Every error path has returned by now, so the build goes back to Envoy
	// Gateway: report it as programmed on this edge.
	s.reporter.submit(built)

	return &pb.PostTranslateModifyResponse{
		Clusters:  clusters,
		Secrets:   keptSecrets, // invalid-cert secrets pruned (issue #212); see TLS prune phase
		Listeners: listeners,
		Routes:    routes,
	}, nil
}
