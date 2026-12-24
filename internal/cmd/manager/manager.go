// Package managercmd implements the "manager" subcommand entrypoint.
// It is called from cmd/main.go when the first argument is "manager".
package managercmd

import (
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	cmacmev1 "github.com/cert-manager/cert-manager/pkg/apis/acme/v1"
	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	envoygatewayv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"
	gatewayv1alpha3 "sigs.k8s.io/gateway-api/apis/v1alpha3"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/manager/coordinator/sharded"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"
	"go.miloapis.com/instrumentation/logging"
	ipamv1alpha1 "go.miloapis.com/ipam/pkg/apis/ipam/v1alpha1"
	locationsv1alpha1 "go.miloapis.com/locations/api/v1alpha1"
	quotav1alpha1 "go.miloapis.com/milo/pkg/apis/quota/v1alpha1"

	cloudv1alpha1 "go.datum.net/galactic/api/cloud/v1alpha1"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	networkingv1alpha1 "go.datum.net/network-services-operator/api/v1alpha1"
	certificatesv1alpha1 "go.datum.net/network-services-operator/internal/certificates/v1alpha1"
	"go.datum.net/network-services-operator/internal/cmd/clusterdiscovery"
	"go.datum.net/network-services-operator/internal/cmd/manager/secondary"
	"go.datum.net/network-services-operator/internal/config"
	"go.datum.net/network-services-operator/internal/configwatch"
	"go.datum.net/network-services-operator/internal/controller"
	galacticcontroller "go.datum.net/network-services-operator/internal/galactic/controller"
	networkingwebhook "go.datum.net/network-services-operator/internal/webhook"
	networkinggatewayv1webhooks "go.datum.net/network-services-operator/internal/webhook/v1"
	networkingv1alphawebhooks "go.datum.net/network-services-operator/internal/webhook/v1alpha"
	webhookgatewayv1alpha1 "go.datum.net/network-services-operator/internal/webhook/v1alpha1"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
	codecs   = serializer.NewCodecFactory(scheme, serializer.EnableStrict)
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(config.AddToScheme(scheme))
	utilruntime.Must(config.RegisterDefaults(scheme))
	utilruntime.Must(networkingv1alpha.AddToScheme(scheme))
	utilruntime.Must(cloudv1alpha1.AddToScheme(scheme))
	utilruntime.Must(locationsv1alpha1.AddToScheme(scheme))
	utilruntime.Must(gatewayv1.Install(scheme))
	utilruntime.Must(gatewayv1alpha2.Install(scheme))
	utilruntime.Must(gatewayv1alpha3.Install(scheme))
	utilruntime.Must(envoygatewayv1alpha1.AddToScheme(scheme))
	utilruntime.Must(networkingv1alpha1.AddToScheme(scheme))
	utilruntime.Must(cmacmev1.AddToScheme(scheme))
	utilruntime.Must(cmv1.AddToScheme(scheme))
	utilruntime.Must(dnsv1alpha1.AddToScheme(scheme))
	utilruntime.Must(ipamv1alpha1.AddToScheme(scheme))
	utilruntime.Must(certificatesv1alpha1.AddToScheme(scheme))
	utilruntime.Must(quotav1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// BuildInfo holds version metadata injected at link time via ldflags.
type BuildInfo struct {
	Version      string
	GitCommit    string
	GitTreeState string
	BuildDate    string
}

// NewCommand builds the "manager" subcommand, which runs the
// network-services-operator controller manager.
func NewCommand(build BuildInfo) *cobra.Command {
	var enableLeaderElection bool
	var leaderElectionNamespace string
	var probeAddr string
	var enableClusterSharding bool
	var clusterShardingLeaseNamespace string
	var clusterShardingLeasePrefix string
	var clusterShardingPeerWeight uint
	var singletonControllersLeaderElection bool
	var singletonControllersLeaderElectionID string
	var leaderElectionID string

	var serverConfigFile string

	fs := flag.NewFlagSet("manager", flag.ContinueOnError)

	fs.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	fs.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	fs.StringVar(&leaderElectionNamespace, "leader-elect-namespace", "", "The namespace to use for leader election.")
	fs.StringVar(
		&leaderElectionID,
		"leader-election-id",
		"",
		"Leader election ID for the controller manager. When empty, it is derived from the enabled controller sets.",
	)
	fs.BoolVar(
		&enableClusterSharding,
		"cluster-sharding-enabled",
		false,
		"Enable multicluster controller sharding via per-cluster coordination leases.",
	)
	fs.StringVar(
		&clusterShardingLeaseNamespace,
		"cluster-sharding-lease-namespace",
		"kube-system",
		"Namespace for controller cluster sharding leases.",
	)
	fs.StringVar(
		&clusterShardingLeasePrefix,
		"cluster-sharding-lease-prefix",
		"mcr-shard",
		"Lease name prefix for controller cluster sharding.",
	)
	fs.UintVar(
		&clusterShardingPeerWeight,
		"cluster-sharding-peer-weight",
		1,
		"Relative shard weight for this controller instance.",
	)
	fs.BoolVar(
		&singletonControllersLeaderElection,
		"singleton-controllers-leader-elect",
		true,
		"Enable leader election for singleton downstream controllers (Challenge and GatewayDownstreamCertificateSolver).",
	)
	fs.StringVar(
		&singletonControllersLeaderElectionID,
		"singleton-controllers-leader-election-id",
		"",
		"Leader election ID for singleton downstream controllers. When empty, it is derived from the enabled controller sets.",
	)

	opts := zap.Options{}

	fs.StringVar(&serverConfigFile, "server-config", "", "path to the server config file")

	opts.BindFlags(fs)

	cmd := &cobra.Command{
		Use:   "manager",
		Short: "Run the network-services-operator controller manager",
		Args:  cobra.NoArgs,
		// nolint:gocyclo
		RunE: func(_ *cobra.Command, _ []string) error {
			ctrl.SetLogger(logging.New(&opts))

			setupLog.Info("starting network-services-operator",
				"version", build.Version,
				"gitCommit", build.GitCommit,
				"gitTreeState", build.GitTreeState,
				"buildDate", build.BuildDate,
			)

			var configData []byte
			if len(serverConfigFile) > 0 {
				var err error
				configData, err = os.ReadFile(serverConfigFile)
				if err != nil {
					setupLog.Error(fmt.Errorf("unable to read server config from %q", serverConfigFile), "")
					os.Exit(1)
				}
			}

			serverConfig, err := decodeConfig(configData)
			if err != nil {
				setupLog.Error(err, "unable to load server config")
				os.Exit(1)
			}
			if strings.TrimSpace(os.Getenv("REDIS_URL")) != "" {
				setupLog.Info("overriding redis.url from REDIS_URL")
			}

			setupLog.Info("server config", "config", serverConfig)

			if leaderElectionID == "" {
				leaderElectionID = defaultLeaderElectionID
			}
			if singletonControllersLeaderElectionID == "" {
				singletonControllersLeaderElectionID = defaultLeaderElectionID + "-singleton"
			}

			cfg := ctrl.GetConfigOrDie()
			serverConfig.ControlPlaneClient.ApplyTo(cfg)

			deploymentCluster, err := cluster.New(cfg, func(o *cluster.Options) {
				o.Scheme = scheme
			})
			if err != nil {
				setupLog.Error(err, "failed creating local cluster")
				os.Exit(1)
			}

			runnables, provider, setupDiscovery, err := clusterdiscovery.Initialize(serverConfig.Discovery, serverConfig.ProjectClient, deploymentCluster, scheme)
			if err != nil {
				setupLog.Error(err, "unable to initialize cluster discovery")
				os.Exit(1)
			}

			setupLog.Info("cluster discovery mode", "mode", serverConfig.Discovery.Mode)

			shutdown := ctrl.SetupSignalHandler()
			ctx, stopManager := context.WithCancel(context.Background())

			deploymentClusterClient := deploymentCluster.GetClient()

			metricsServerOptions := serverConfig.MetricsServer.Options(ctx, deploymentClusterClient)

			webhookServer := networkingwebhook.NewClusterAwareWebhookServer(
				webhook.NewServer(serverConfig.WebhookServer.Options(ctx, deploymentClusterClient)),
				serverConfig.Discovery.Mode,
			)
			go webhookServer.CloseConnectionsThenStop(shutdown, webhookShutdownDelay, stopManager)

			leaseDuration := serverConfig.LeaderElection.LeaseDuration.Duration
			renewDeadline := serverConfig.LeaderElection.RenewDeadline.Duration
			retryPeriod := serverConfig.LeaderElection.RetryPeriod.Duration
			gracefulShutdownTimeout := managerGracefulShutdownTimeout

			mcManagerOptions := []mcmanager.Option{}
			if enableClusterSharding {
				setupLog.Info(
					"enabling cluster sharding coordinator",
					"leaseNamespace",
					clusterShardingLeaseNamespace,
					"leasePrefix",
					clusterShardingLeasePrefix,
					"peerWeight",
					clusterShardingPeerWeight,
				)

				coordinator, err := newClusterShardingCoordinator(
					cfg,
					clusterShardingLeaseNamespace,
					clusterShardingLeasePrefix,
					clusterShardingPeerWeight,
				)
				if err != nil {
					setupLog.Error(err, "unable to create the cluster sharding coordinator")
					os.Exit(1)
				}

				mcManagerOptions = append(mcManagerOptions, mcmanager.WithCoordinator(coordinator))
			}

			primaryManagerLeaderElection := enableLeaderElection
			if enableClusterSharding && enableLeaderElection {
				setupLog.Info(
					"disabling primary manager leader election while cluster sharding is enabled",
					"singletonControllersLeaderElection",
					singletonControllersLeaderElection,
				)
				primaryManagerLeaderElection = false
			}

			mgr, err := mcmanager.New(cfg, provider, ctrl.Options{
				Scheme:                        scheme,
				Metrics:                       metricsServerOptions,
				WebhookServer:                 webhookServer,
				HealthProbeBindAddress:        probeAddr,
				LeaderElection:                primaryManagerLeaderElection,
				LeaderElectionID:              leaderElectionID,
				LeaderElectionNamespace:       leaderElectionNamespace,
				LeaseDuration:                 &leaseDuration,
				RenewDeadline:                 &renewDeadline,
				RetryPeriod:                   &retryPeriod,
				GracefulShutdownTimeout:       &gracefulShutdownTimeout,
				LeaderElectionReleaseOnCancel: true,
			}, mcManagerOptions...)
			if err != nil {
				setupLog.Error(err, "unable to start manager")
				os.Exit(1)
			}

			if err := setupDiscovery(mgr); err != nil {
				setupLog.Error(err, "unable to set up cluster discovery")
				os.Exit(1)
			}

			var downstreamCluster cluster.Cluster
			downstreamRestConfig, err := serverConfig.DownstreamResourceManagement.RestConfig()
			if err != nil {
				setupLog.Error(err, "unable to load control plane kubeconfig")
				os.Exit(1)
			}
			serverConfig.DownstreamClient.ApplyTo(downstreamRestConfig)

			downstreamCluster, err = cluster.New(downstreamRestConfig, func(o *cluster.Options) {
				o.Scheme = scheme
				o.Client = client.Options{
					Cache: &client.CacheOptions{
						Unstructured: true,
					},
				}
			})
			if err != nil {
				setupLog.Error(err, "failed to construct cluster")
				os.Exit(1)
			}

			var singletonMgr manager.Manager
			singletonControllerMgr := mgr.GetLocalManager()
			if enableClusterSharding {
				singletonMgr, err = manager.New(cfg, manager.Options{
					Scheme:                        scheme,
					Metrics:                       secondary.MetricsServerOptions(),
					WebhookServer:                 webhook.NewServer(webhook.Options{Port: 0}),
					HealthProbeBindAddress:        "0",
					LeaderElection:                singletonControllersLeaderElection,
					LeaderElectionID:              singletonControllersLeaderElectionID,
					LeaderElectionNamespace:       leaderElectionNamespace,
					LeaderElectionReleaseOnCancel: true,
					LeaseDuration:                 &leaseDuration,
					RenewDeadline:                 &renewDeadline,
					RetryPeriod:                   &retryPeriod,
					GracefulShutdownTimeout:       &gracefulShutdownTimeout,
				})
				if err != nil {
					setupLog.Error(err, "unable to create singleton controller manager")
					os.Exit(1)
				}
				singletonControllerMgr = singletonMgr
			}

			var federationMgr manager.Manager
			federationControllerMgr := singletonControllerMgr
			if serverConfig.InternalDNS.Enabled {
				federationConfig, err := federationRESTConfig(serverConfig.Federation, cfg)
				if err != nil {
					setupLog.Error(err, "unable to load federation kubeconfig")
					os.Exit(1)
				}
				federationMgr, err = manager.New(federationConfig, manager.Options{
					Scheme:                        scheme,
					Metrics:                       secondary.MetricsServerOptions(),
					WebhookServer:                 webhook.NewServer(webhook.Options{Port: 0}),
					HealthProbeBindAddress:        "0",
					LeaderElection:                singletonControllersLeaderElection,
					LeaderElectionID:              singletonControllersLeaderElectionID + "-dns-federation",
					LeaderElectionNamespace:       leaderElectionNamespace,
					LeaderElectionReleaseOnCancel: true,
					LeaseDuration:                 &leaseDuration,
					RenewDeadline:                 &renewDeadline,
					RetryPeriod:                   &retryPeriod,
					GracefulShutdownTimeout:       &gracefulShutdownTimeout,
				})
				if err != nil {
					setupLog.Error(err, "unable to create federation controller manager")
					os.Exit(1)
				}

				federationControllerMgr = federationMgr
			}

			var irohDownstream cluster.Cluster
			if serverConfig.Connector.Iroh.DNSEnabled {
				irohRestCfg, err := serverConfig.Connector.Iroh.DownstreamRestConfig()
				if err != nil {
					setupLog.Error(err, "unable to load iroh dns downstream kubeconfig")
					os.Exit(1)
				}
				irohDownstream, err = cluster.New(irohRestCfg, func(o *cluster.Options) {
					o.Scheme = scheme
				})
				if err != nil {
					setupLog.Error(err, "unable to build iroh dns downstream cluster")
					os.Exit(1)
				}
			}

			ipamClients, err := newIPAMClientFactory(serverConfig.IPAM)
			if err != nil {
				setupLog.Error(err, "unable to build IPAM client factory")
				os.Exit(1)
			}

			certificateServiceReader, err := newCertificateServiceReader(serverConfig.Gateway)
			if err != nil {
				setupLog.Error(err, "unable to build certificate service client")
				os.Exit(1)
			}
			certificateServiceRoots, err := serverConfig.Gateway.CertificateService.TrustedRoots()
			if err != nil {
				setupLog.Error(err, "unable to load certificate service trusted roots")
				os.Exit(1)
			}

			wildcardEntitlements, err := newWildcardEntitlementChecker(serverConfig)
			if err != nil {
				setupLog.Error(err, "unable to build wildcard entitlement client")
				os.Exit(1)
			}
			projectIdentities, err := newProjectIdentityResolver(serverConfig)
			if err != nil {
				setupLog.Error(err, "unable to build project identity client")
				os.Exit(1)
			}

			var dnsLocations client.Reader
			if projectIdentities != nil {
				dnsLocations = projectIdentities.Reader
			}
			registeredControllers, err := setupControllers(mgr, serverConfig, controllerDeps{
				downstreamCluster:        downstreamCluster,
				federationManager:        federationControllerMgr,
				singletonManager:         singletonControllerMgr,
				irohDownstream:           irohDownstream,
				ipamClients:              ipamClients,
				certificateServiceReader: certificateServiceReader,
				certificateServiceRoots:  certificateServiceRoots,
				wildcardEntitlements:     wildcardEntitlements,
				projectIdentities:        projectIdentities,
				dnsLocations:             dnsLocations,
			})
			if err != nil {
				setupLog.Error(err, "unable to set up controllers")
				os.Exit(1)
			}
			setupLog.Info("registered controllers", "controllers", registeredControllers)

			if err := controller.AddIndexers(ctx, mgr); err != nil {
				setupLog.Error(err, "unable to add indexers")
				os.Exit(1)
			}

			if serverConfig.Gateway.EnableDNSIntegration {
				if err := controller.AddDNSZoneDomainNameIndexer(ctx, mgr); err != nil {
					setupLog.Error(err, "unable to add DNSZone indexer")
					os.Exit(1)
				}
			}

			registeredWebhooks, err := setupWebhooks(mgr, serverConfig)
			if err != nil {
				setupLog.Error(err, "unable to set up webhooks")
				os.Exit(1)
			}
			setupLog.Info("registered webhooks", "webhooks", registeredWebhooks)

			// +kubebuilder:scaffold:builder

			if err := addProbes(mgr); err != nil {
				setupLog.Error(err, "unable to set up probes")
				os.Exit(1)
			}

			g, ctx := errgroup.WithContext(ctx)
			for _, runnable := range runnables {
				g.Go(func() error {
					return ignoreCanceled(runnable.Start(ctx))
				})
			}

			// Providers that still implement the legacy Run(ctx, mgr) shape (e.g. the
			// Milo provider) must be started by us. Providers that implement upstream's
			// multicluster.ProviderRunnable interface (e.g. mcsingle) are started
			// automatically by mgr.Start, so we skip them here.
			if runner, ok := provider.(legacyRunnableProvider); ok {
				setupLog.Info("starting cluster discovery provider")
				g.Go(func() error {
					return ignoreCanceled(runner.Run(ctx, mgr))
				})
			}

			if downstreamCluster != nil {
				g.Go(func() error {
					return ignoreCanceled(downstreamCluster.Start(ctx))
				})
			}

			if irohDownstream != nil {
				g.Go(func() error {
					return ignoreCanceled(irohDownstream.Start(ctx))
				})
			}

			if serverConfigFile != "" {
				watcher := &configwatch.Watcher{
					Path:   serverConfigFile,
					Loaded: configData,
					Changed: func(data []byte) (bool, error) {
						next, err := decodeConfig(data)
						if err != nil {
							return false, err
						}
						if err := checkConfigFiles(next); err != nil {
							return false, err
						}
						return !equality.Semantic.DeepEqual(next, serverConfig), nil
					},
					Log: setupLog,
				}
				g.Go(func() error { return watcher.Start(ctx) })
			}

			setupLog.Info("starting multicluster manager")
			g.Go(func() error {
				return ignoreCanceled(mgr.Start(ctx))
			})

			if singletonMgr != nil {
				g.Go(func() error { return ignoreCanceled(singletonMgr.Start(ctx)) })
			}
			if federationMgr != nil {
				g.Go(func() error { return ignoreCanceled(federationMgr.Start(ctx)) })
			}

			if err := g.Wait(); err != nil {
				if errors.Is(err, configwatch.ErrChanged) {
					return nil
				}
				setupLog.Error(err, "unable to start")
				os.Exit(1)
			}

			return nil
		},
	}

	cmd.Flags().AddGoFlagSet(fs)
	return cmd
}

// legacyRunnableProvider matches providers that still expose the pre-upstream
// Run(ctx, mgr) shape (notably the Milo provider). Upstream multicluster-runtime
// has moved to multicluster.ProviderRunnable (Start(ctx, Aware)), which the
// manager starts automatically. Once Milo migrates this interface can be
// removed along with the manual goroutine that drives it.
type legacyRunnableProvider interface {
	multicluster.Provider
	Run(context.Context, mcmanager.Manager) error
}

type namedSetup struct {
	name    string
	enabled bool
	setup   func() error
}

func runSetups(kind string, registrations []namedSetup) ([]string, error) {
	registered := make([]string, 0, len(registrations))
	for _, registration := range registrations {
		if !registration.enabled {
			continue
		}
		if err := registration.setup(); err != nil {
			return nil, fmt.Errorf("unable to create %s %s: %w", kind, registration.name, err)
		}
		registered = append(registered, registration.name)
	}
	return registered, nil
}

// webhookRegistrations lists every admission webhook.
func webhookRegistrations(mgr mcmanager.Manager, serverConfig config.NetworkServicesOperator) []namedSetup {
	registrations := []namedSetup{
		{"Gateway", true, func() error {
			return networkinggatewayv1webhooks.SetupGatewayWebhookWithManager(mgr, serverConfig)
		}},
		{"HTTPRoute", true, func() error {
			return networkinggatewayv1webhooks.SetupHTTPRouteWebhookWithManager(mgr, serverConfig)
		}},
		{"BackendTLSPolicy", true, func() error {
			return networkinggatewayv1webhooks.SetupBackendTLSPolicyWebhookWithManager(mgr)
		}},
		{"HTTPProxy", true, func() error {
			return networkingv1alphawebhooks.SetupHTTPProxyWebhookWithManager(mgr, serverConfig.Gateway)
		}},
		{"TrafficProtectionPolicy", true, func() error {
			return networkingv1alphawebhooks.SetupTrafficProtectionPolicyWebhookWithManager(mgr)
		}},
		{"Domain", true, func() error {
			return networkingv1alphawebhooks.SetupDomainWebhookWithManager(mgr)
		}},
		{"Network", true, func() error {
			return networkingv1alphawebhooks.SetupNetworkWebhookWithManager(mgr, serverConfig.NetworkEgress)
		}},
		{"NetworkLoadBalancer", true, func() error {
			return networkingv1alphawebhooks.SetupNetworkLoadBalancerWebhookWithManager(mgr, serverConfig.IPAM.Classes.PublicIPv4 != "", serverConfig.NetworkLoadBalancer)
		}},
		{"NetworkLoadBalancerRoute", true, func() error {
			return networkingv1alphawebhooks.SetupNetworkLoadBalancerRouteWebhookWithManager(mgr)
		}},
		{"BackendTrafficPolicy", true, func() error {
			return webhookgatewayv1alpha1.SetupBackendTrafficPolicyWebhookWithManager(mgr, serverConfig)
		}},
		{"SecurityPolicy", true, func() error {
			return webhookgatewayv1alpha1.SetupSecurityPolicyWebhookWithManager(mgr, serverConfig)
		}},
		{"HTTPRouteFilter", true, func() error {
			return webhookgatewayv1alpha1.SetupHTTPRouteFilterWebhookWithManager(mgr, serverConfig)
		}},
		{"Backend", true, func() error {
			return webhookgatewayv1alpha1.SetupBackendWebhookWithManager(mgr)
		}},
	}

	return registrations
}

// setupWebhooks registers every admission webhook belonging to an enabled set
// and returns the names it registered.
func setupWebhooks(mgr mcmanager.Manager, serverConfig config.NetworkServicesOperator) ([]string, error) {
	return runSetups("webhook", webhookRegistrations(mgr, serverConfig))
}

// controllerDeps carries the clients and managers that controllers are wired
// against. Fields are only populated for the sets that need them.
type controllerDeps struct {
	downstreamCluster        cluster.Cluster
	federationManager        manager.Manager
	singletonManager         manager.Manager
	irohDownstream           cluster.Cluster
	ipamClients              controller.IPAMClientFactory
	certificateServiceReader client.Reader
	certificateServiceRoots  *x509.CertPool
	wildcardEntitlements     controller.WildcardEntitlementChecker
	projectIdentities        controller.ProjectIdentityResolver
	dnsLocations             client.Reader
}

func federationRESTConfig(federation config.FederationConfig, deployment *rest.Config) (*rest.Config, error) {
	if federation.KubeconfigPath == "" {
		return rest.CopyConfig(deployment), nil
	}
	return federation.RestConfig()
}

func newClusterShardingCoordinator(
	cfg *rest.Config,
	leaseNamespace string,
	leasePrefix string,
	peerWeight uint,
) (*sharded.Coordinator, error) {
	uncachedClient, err := newClusterShardingCoordinatorClient(cfg)
	if err != nil {
		return nil, err
	}

	options := []sharded.Option{
		sharded.WithShardLease(leaseNamespace, leasePrefix),
		sharded.WithPerClusterLease(true),
	}
	if peerWeight > 0 {
		options = append(options, sharded.WithPeerWeight(uint32(peerWeight)))
	}

	return sharded.New(uncachedClient, ctrl.Log.WithName("cluster-sharding-coordinator"), options...), nil
}

func newClusterShardingCoordinatorClient(cfg *rest.Config) (client.Client, error) {
	unlimited := rest.CopyConfig(cfg)
	unlimited.QPS = -1
	uncachedClient, err := client.New(unlimited, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("unable to create the coordinator's client: %w", err)
	}
	return uncachedClient, nil
}

func newProjectIdentityResolver(serverConfig config.NetworkServicesOperator) (*controller.APIProjectIdentityResolver, error) {
	if !serverConfig.InternalDNS.Enabled {
		return nil, nil
	}
	restConfig, err := serverConfig.Discovery.DiscoveryRestConfig()
	if err != nil {
		return nil, err
	}
	reader, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	return &controller.APIProjectIdentityResolver{Reader: reader}, nil
}

// newCertificateServiceReader returns an uncached client for the cluster the
// certificate service keeps its issued Secrets on, or nil when the service is
// not consumed. Uncached so the operator never holds an informer over every
// Secret on that cluster.
func newCertificateServiceReader(gatewayConfig config.GatewayConfig) (client.Reader, error) {
	if !gatewayConfig.CertificateService.Enabled {
		return nil, nil
	}
	restConfig, err := gatewayConfig.CertificateService.RestConfig()
	if err != nil {
		return nil, fmt.Errorf("unable to load certificate service kubeconfig: %w", err)
	}
	return client.New(restConfig, client.Options{Scheme: scheme})
}

// newWildcardEntitlementChecker returns an uncached reader over the Milo root
// control plane, where project quota buckets live, or nil when the certificate
// service is not consumed.
func newWildcardEntitlementChecker(serverConfig config.NetworkServicesOperator) (controller.WildcardEntitlementChecker, error) {
	if !serverConfig.Gateway.CertificateService.Enabled {
		return nil, nil
	}
	restConfig, err := serverConfig.Discovery.DiscoveryRestConfig()
	if err != nil {
		return nil, fmt.Errorf("unable to load Milo root kubeconfig: %w", err)
	}
	reader, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	return controller.NewWildcardEntitlementChecker(reader), nil
}

// newIPAMClientFactory returns nil when no IPAM connection is configured. A
// deployment that never named one keeps reconciling everything it reconciled
// before; only the address space a network would have been given goes unclaimed.
func newIPAMClientFactory(ipamConfig config.IPAMConfig) (controller.IPAMClientFactory, error) {
	if ipamConfig.KubeconfigPath == "" && !ipamConfig.InCluster {
		return nil, nil
	}

	restConfig, err := ipamConfig.RestConfig()
	if err != nil {
		return nil, fmt.Errorf("unable to load IPAM kubeconfig: %w", err)
	}

	ipamScheme, err := controller.IPAMScheme()
	if err != nil {
		return nil, fmt.Errorf("unable to build IPAM scheme: %w", err)
	}

	return controller.NewIPAMClientFactory(restConfig, ipamScheme)
}

// controllerRegistrations lists every controller and the set it belongs to.
func controllerRegistrations(
	mgr mcmanager.Manager,
	serverConfig config.NetworkServicesOperator,
	deps controllerDeps,
) []namedSetup {
	registrations := []namedSetup{
		{"network", true, func() error {
			return (&controller.NetworkReconciler{
				IPAM:                      deps.ipamClients,
				PrefixClass:               serverConfig.IPAM.Classes.Network,
				DefaultInternetEgressMode: serverConfig.NetworkEgress.DefaultInternetMode,
			}).SetupWithManager(mgr)
		}},
		{"networkbinding", true, func() error {
			return (&controller.NetworkBindingReconciler{InternalDNSEnabled: serverConfig.InternalDNS.Enabled}).SetupWithManager(mgr)
		}},
		{"networkcontext", true, func() error {
			return (&controller.NetworkContextReconciler{
				IPAM:        deps.ipamClients,
				SubnetClass: serverConfig.IPAM.Classes.Subnet,
			}).SetupWithManager(mgr)
		}},
		// Bindings are authoritative on the federation hub. Project control
		// planes are reached through the multicluster manager in the same process.
		{"networkpresence", true, func() error {
			return (&controller.NetworkPresenceReconciler{
				Projects:             controller.NewProjectClusterResolver(mgr),
				UnclaimedGracePeriod: serverConfig.NetworkPresence.UnclaimedGracePeriod.Duration,
				ResyncPeriod:         serverConfig.NetworkPresence.ResyncPeriod.Duration,

				DefaultInternetEgressMode: serverConfig.NetworkEgress.DefaultInternetMode,
			}).SetupWithManager(deps.federationManager)
		}},
		// Everything the presence controller reads besides the binding lives in a
		// project control plane, which only the multicluster manager watches. The
		// sync controller watches them there and signals the presence controller
		// through an annotation on the hub bindings declaring the presence.
		{"networkpresencesync", true, func() error {
			return (&controller.NetworkPresenceSyncReconciler{
				Projects: controller.NewProjectClusterResolver(mgr),
			}).SetupWithManager(mgr, deps.federationManager)
		}},
		{"internaldns-project", serverConfig.InternalDNS.Enabled, func() error {
			return (&controller.InternalDNSProjectReconciler{
				Config:    serverConfig.InternalDNS,
				Projects:  deps.projectIdentities,
				Locations: deps.dnsLocations,
				IPAM:      deps.ipamClients,
			}).SetupWithManager(mgr)
		}},
		{"internaldns-readiness", serverConfig.InternalDNS.Enabled, func() error {
			return (&controller.InternalDNSReadinessReconciler{
				Config:   serverConfig.InternalDNS,
				Projects: controller.NewProjectClusterResolver(mgr),
			}).SetupWithManager(deps.federationManager)
		}},
		// The interfaces a cell publishes arrive on the federation hub, and the
		// multicluster manager reaches the project control planes they are for.
		{"networkinterfaceprojector", true, func() error {
			return (&controller.NetworkInterfaceProjector{
				Projects: controller.NewProjectClusterResolver(mgr),
			}).SetupWithManager(deps.federationManager)
		}},
		// Removing a copy is the other half, and it has to watch project control
		// planes: a published interface that has gone says nothing about where
		// its copy went.
		{"networkinterfaceprojectiongc", true, func() error {
			return (&controller.NetworkInterfaceProjectionGCReconciler{}).SetupWithManager(mgr)
		}},
		{"networkpolicy", true, func() error {
			return (&controller.NetworkPolicyReconciler{}).SetupWithManager(mgr)
		}},
		{"networkservice", true, func() error {
			return (&controller.NetworkServiceReconciler{}).SetupWithManager(mgr)
		}},
		{"networkloadbalancer", true, func() error {
			return (&controller.NetworkLoadBalancerReconciler{
				IPAM:            deps.ipamClients,
				PublicIPv6Class: serverConfig.IPAM.Classes.PublicIPv6,
				PublicIPv4Class: serverConfig.IPAM.Classes.PublicIPv4,
				ManagedDomain:   serverConfig.Gateway.TargetDomain,
			}).SetupWithManager(mgr)
		}},
		{"networkloadbalancerdns", true, func() error {
			return (&controller.NetworkLoadBalancerDNSReconciler{
				HubCluster:          deps.downstreamCluster,
				Enabled:             serverConfig.NetworkLoadBalancer.DNS.Enabled,
				PublishOnAllocation: serverConfig.NetworkLoadBalancer.DNS.PublishOnAllocation,
			}).SetupWithManager(mgr)
		}},
		{"networkloadbalancerroute", true, func() error {
			return (&controller.NetworkLoadBalancerRouteReconciler{}).SetupWithManager(mgr)
		}},
		{"networkloadbalancercellintent", true, func() error {
			return (&controller.NetworkLoadBalancerCellIntentReconciler{
				HubCluster: deps.downstreamCluster,
			}).SetupWithManager(mgr)
		}},
		{"networkloadbalancerdataplane", true, func() error {
			return (&controller.NetworkLoadBalancerDataPlaneReconciler{
				HubCluster: deps.downstreamCluster,
			}).SetupWithManager(mgr)
		}},
		// Which workloads are behind a proxy is only answerable in a project
		// control plane, and only a cell can act on it. The record this writes to
		// the hub is what carries the answer between them.
		{"edgereachability", true, func() error {
			return (&controller.EdgeReachabilityReconciler{
				DownstreamCluster: deps.downstreamCluster,
			}).SetupWithManager(mgr)
		}},
		{"subnet", true, func() error {
			return (&controller.SubnetReconciler{
				DownstreamCluster: deps.downstreamCluster,
			}).SetupWithManager(mgr)
		}},
		{"subnetclaim", true, func() error {
			return (&controller.SubnetClaimReconciler{}).SetupWithManager(mgr)
		}},
		{"httpproxy", true, func() error {
			return (&controller.HTTPProxyReconciler{
				Config:            serverConfig,
				DownstreamCluster: deps.downstreamCluster,
			}).SetupWithManager(mgr)
		}},
		{"gateway", true, func() error {
			return (&controller.GatewayReconciler{
				Config:                   serverConfig,
				DownstreamCluster:        deps.downstreamCluster,
				CertificateServiceReader: deps.certificateServiceReader,
				CertificateServiceRoots:  deps.certificateServiceRoots,
				WildcardEntitlements:     deps.wildcardEntitlements,
			}).SetupWithManager(mgr)
		}},
		{"gatewayclass", true, func() error {
			return (&controller.GatewayClassReconciler{
				Config: serverConfig,
			}).SetupWithManager(mgr)
		}},
		{"gateway_downstream_resources", true, func() error {
			return (&controller.GatewayDownstreamGCReconciler{
				Config:            serverConfig,
				DownstreamCluster: deps.downstreamCluster,
			}).SetupWithManager(mgr)
		}},
		{"gateway_resource_replicator", true, func() error {
			return (&controller.GatewayResourceReplicatorReconciler{
				Config:            serverConfig,
				DownstreamCluster: deps.downstreamCluster,
				IPAM:              deps.ipamClients,
			}).SetupWithManager(mgr)
		}},
		{"trafficprotectionpolicy", !serverConfig.Gateway.Coraza.Disabled, func() error {
			return (&controller.TrafficProtectionPolicyReconciler{
				Config:            serverConfig,
				DownstreamCluster: deps.downstreamCluster,
			}).SetupWithManager(mgr)
		}},
		{"policy-target-owner", true, func() error {
			return (&controller.PolicyTargetOwnerReconciler{}).SetupWithManager(mgr)
		}},
		{"downstream-certificate-solver", serverConfig.Gateway.EnableDownstreamCertificateSolver, func() error {
			return (&controller.GatewayDownstreamCertificateSolverReconciler{
				Config:            serverConfig,
				DownstreamCluster: deps.downstreamCluster,
			}).SetupWithManager(deps.singletonManager)
		}},
		{"domain", true, func() error {
			return (&controller.DomainReconciler{
				Config: serverConfig,
			}).SetupWithManager(mgr)
		}},
		{"connector", true, func() error {
			return (&controller.ConnectorReconciler{
				Config: serverConfig,
			}).SetupWithManager(mgr)
		}},
		{"connectoradvertisement", true, func() error {
			return (&controller.ConnectorAdvertisementReconciler{}).SetupWithManager(mgr)
		}},
		{"iroh-dns", serverConfig.Connector.Iroh.DNSEnabled, func() error {
			return (&controller.IrohDNSReconciler{
				Config:     serverConfig,
				Downstream: deps.irohDownstream,
			}).SetupWithManager(mgr)
		}},
		{"challenge", serverConfig.Gateway.ShouldDeleteErroredChallenges(), func() error {
			return (&controller.ChallengeReconciler{
				Config:            serverConfig,
				DownstreamCluster: deps.downstreamCluster,
			}).SetupWithManager(deps.singletonManager)
		}},
	}
	if serverConfig.Gateway.ProxyAttachments.Enabled {
		registrations = append(registrations, namedSetup{"galactic-proxyattachment", true, func() error {
			reconciler, err := newProxyAttachmentReconciler(serverConfig.Gateway, deps.downstreamCluster)
			if err != nil {
				return err
			}
			return reconciler.SetupWithManager(deps.singletonManager)
		}})
	}
	return registrations
}

// setupControllers registers every controller belonging to an enabled set and
// returns the names it registered.
func setupControllers(
	mgr mcmanager.Manager,
	serverConfig config.NetworkServicesOperator,
	deps controllerDeps,
) ([]string, error) {
	return runSetups("controller", controllerRegistrations(mgr, serverConfig, deps))
}

const defaultLeaderElectionID = "6a7d51cc.datumapis.com"

const (
	webhookShutdownDelay           = 10 * time.Second
	managerGracefulShutdownTimeout = 30 * time.Second
)

type probeRegistry interface {
	AddHealthzCheck(name string, check healthz.Checker) error
	AddReadyzCheck(name string, check healthz.Checker) error
	GetWebhookServer() webhook.Server
}

func addProbes(mgr probeRegistry) error {
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()); err != nil {
		return fmt.Errorf("ready check: %w", err)
	}
	return nil
}

func ignoreCanceled(err error) error {
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// ControllerNames returns every controller this command registers, including
// those a capability gate would skip.
func ControllerNames() []string {
	registrations := controllerRegistrations(nil, config.NetworkServicesOperator{}, controllerDeps{})
	names := make([]string, 0, len(registrations))
	for _, registration := range registrations {
		names = append(names, registration.name)
	}
	return names
}

func decodeConfig(data []byte) (config.NetworkServicesOperator, error) {
	var serverConfig config.NetworkServicesOperator
	if err := runtime.DecodeInto(codecs.UniversalDecoder(), data, &serverConfig); err != nil {
		return serverConfig, fmt.Errorf("unable to decode server config: %w", err)
	}

	if redisURL := strings.TrimSpace(os.Getenv("REDIS_URL")); redisURL != "" {
		serverConfig.Redis.URL = redisURL
	}

	if err := serverConfig.Validate(); err != nil {
		return serverConfig, fmt.Errorf("invalid server config: %w", err)
	}
	return serverConfig, nil
}

func checkConfigFiles(serverConfig config.NetworkServicesOperator) error {
	if err := clusterdiscovery.CheckRestConfigs(serverConfig.Discovery); err != nil {
		return err
	}
	if _, err := serverConfig.DownstreamResourceManagement.RestConfig(); err != nil {
		return fmt.Errorf("unable to load control plane kubeconfig: %w", err)
	}
	if serverConfig.InternalDNS.Enabled {
		if _, err := federationRESTConfig(serverConfig.Federation, &rest.Config{}); err != nil {
			return fmt.Errorf("unable to load federation kubeconfig: %w", err)
		}
	}
	if serverConfig.Connector.Iroh.DNSEnabled {
		if _, err := serverConfig.Connector.Iroh.DownstreamRestConfig(); err != nil {
			return fmt.Errorf("unable to load iroh dns downstream kubeconfig: %w", err)
		}
	}
	if serverConfig.IPAM.KubeconfigPath != "" || serverConfig.IPAM.InCluster {
		if _, err := serverConfig.IPAM.RestConfig(); err != nil {
			return fmt.Errorf("unable to load IPAM kubeconfig: %w", err)
		}
	}
	if serverConfig.Gateway.CertificateService.Enabled {
		if _, err := serverConfig.Gateway.CertificateService.RestConfig(); err != nil {
			return fmt.Errorf("unable to load certificate service kubeconfig: %w", err)
		}
	}
	if _, err := serverConfig.Gateway.CertificateService.TrustedRoots(); err != nil {
		return fmt.Errorf("unable to load certificate service trusted roots: %w", err)
	}
	if serverConfig.InternalDNS.Enabled || serverConfig.Gateway.CertificateService.Enabled {
		if _, err := serverConfig.Discovery.DiscoveryRestConfig(); err != nil {
			return fmt.Errorf("unable to load Milo root kubeconfig: %w", err)
		}
	}
	return nil
}

func newProxyAttachmentReconciler(
	gateway config.GatewayConfig, downstream cluster.Cluster,
) (*galacticcontroller.ProxyAttachmentReconciler, error) {
	cfg := gateway.ProxyAttachments
	prefix, err := netip.ParsePrefix(cfg.GatewayAddressPrefix)
	if err != nil {
		return nil, fmt.Errorf("proxyAttachments.gatewayAddressPrefix: %w", err)
	}
	reconciler := &galacticcontroller.ProxyAttachmentReconciler{
		DownstreamCluster: downstream,
		Enabled:           cfg.Enabled,
		Namespace:         cfg.Namespace,
		PodSelector:       cfg.PodSelector,
		ProxyName:         cfg.ProxyName,
		GatewayPrefix:     prefix,
	}
	if reconciler.Namespace == "" {
		reconciler.Namespace = gateway.DownstreamGatewayNamespace
	}
	if reconciler.ProxyName == "" {
		reconciler.ProxyName = "envoy"
	}
	if len(reconciler.PodSelector) == 0 {
		reconciler.PodSelector = map[string]string{
			"app.kubernetes.io/name":       "envoy",
			"app.kubernetes.io/managed-by": "envoy-gateway",
		}
	}
	return reconciler, nil
}
