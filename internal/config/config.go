package config

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	words "go.datum.net/network-services-operator/internal/words"

	envoygatewayv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	multiclusterproviders "go.miloapis.com/milo/pkg/multicluster-runtime"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/connectorbinding"
	"go.datum.net/network-services-operator/internal/registrydata"
)

const (
	// envoyGatewayGroup is the API group for Envoy Gateway resources.
	envoyGatewayGroup = "gateway.envoyproxy.io"
	// envoyGatewayAlpha1Version is the v1alpha1 API version used by Envoy Gateway resources.
	envoyGatewayAlpha1Version = "v1alpha1"
	// networkingDatumAPIsGroup is the API group for Datum networking resources.
	networkingDatumAPIsGroup = "networking.datumapis.com"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +k8s:defaulter-gen=true

type NetworkServicesOperator struct {
	metav1.TypeMeta

	MetricsServer MetricsServerConfig `json:"metricsServer"`

	WebhookServer WebhookServerConfig `json:"webhookServer"`

	Gateway GatewayConfig `json:"gateway"`

	HTTPProxy HTTPProxyConfig `json:"httpProxy"`

	Connector ConnectorConfig `json:"connector"`

	Discovery DiscoveryConfig `json:"discovery"`

	DownstreamResourceManagement DownstreamResourceManagementConfig `json:"downstreamResourceManagement"`

	// Federation selects the hub for network bindings and cell observations.
	// An empty kubeconfigPath uses the deployment control plane.
	Federation FederationConfig `json:"federation,omitempty"`

	// Redis provides shared Redis connection settings.
	Redis RedisConfig `json:"redis"`

	// LeaderElection configures controller-runtime leader election timings.
	LeaderElection LeaderElectionConfig `json:"leaderElection,omitempty"`

	DomainVerification DomainVerificationConfig `json:"domainVerificationConfig"`

	// DomainRegistration controls RDAP/WHOIS refresh behavior for Domain status.registration
	DomainRegistration DomainRegistrationConfig `json:"domainRegistration"`

	// ControlPlaneClient configures the Kubernetes client connection to the
	// control plane where the operator runs (leader election, multicluster
	// coordination).
	ControlPlaneClient ClientConnectionConfig `json:"controlPlaneClient,omitempty"`

	// DownstreamClient configures the Kubernetes client connection to the
	// downstream cluster where Gateways, HTTPRoutes, Certificates, and other
	// data-plane resources are materialized.
	DownstreamClient ClientConnectionConfig `json:"downstreamClient,omitempty"`

	// ProjectClient configures the Kubernetes client connection used for both
	// project discovery and per-project cluster connections.
	ProjectClient ClientConnectionConfig `json:"projectClient,omitempty"`

	// IPAM is how this manager reaches IPAM to claim a network's address space
	// at creation. The cell controller manager reaches IPAM for interface
	// addresses through its own CellControllerManager config; both are the same
	// connection, configured once per manager that makes requests.
	//
	// Left unset, no address space is claimed and everything else reconciles
	// unchanged.
	IPAM IPAMConfig `json:"ipam,omitempty"`

	// NetworkInterface is read by the cell controller manager, which takes its
	// own CellControllerManager config. It is retained here so a config written
	// before the split still decodes.
	//
	// Deprecated: configure the cell controller manager instead.
	NetworkInterface NetworkInterfaceConfig `json:"networkInterface,omitempty"`

	// NetworkPresence configures how a network's presence in a location is
	// maintained.
	NetworkPresence NetworkPresenceConfig `json:"networkPresence,omitempty"`

	// InternalDNS configures managed resolver access. It is disabled unless
	// explicitly enabled.
	InternalDNS InternalDNSConfig `json:"internalDNS,omitempty"`

	// NetworkLoadBalancer configures network load balancer behavior.
	NetworkLoadBalancer NetworkLoadBalancerConfig `json:"networkLoadBalancer,omitempty"`

	// NetworkEgress configures the platform defaults for what networks reach
	// outside the platform.
	NetworkEgress NetworkEgressConfig `json:"networkEgress,omitempty"`
}

// +k8s:deepcopy-gen=true

// NetworkLoadBalancerConfig configures network load balancer behavior.
type NetworkLoadBalancerConfig struct {
	SharedAddressListeners bool  `json:"sharedAddressListeners,omitempty"`
	UDPPortRanges          bool  `json:"udpPortRanges,omitempty"`
	MaxExposedPorts        int32 `json:"maxExposedPorts,omitempty"`
	// DNS configures how each location's generated hostname is published.
	DNS NetworkLoadBalancerDNSConfig `json:"dns,omitempty"`
}

// +k8s:deepcopy-gen=true

// NetworkLoadBalancerDNSConfig configures publishing each load balancer
// location's generated hostname through external-dns on the hub.
type NetworkLoadBalancerDNSConfig struct {
	// Enabled publishes generated hostnames. Defaults to false.
	Enabled bool `json:"enabled,omitempty"`

	// PublishOnAllocation publishes an address once it is allocated rather than
	// once its location announces it. Use only where serving an unannounced
	// address is acceptable, such as a staging environment. Defaults to false.
	PublishOnAllocation bool `json:"publishOnAllocation,omitempty"`
}

// +k8s:deepcopy-gen=true

// NetworkEgressConfig holds the platform defaults for network egress.
type NetworkEgressConfig struct {
	// DefaultInternetMode is the internet access mode written into a Network
	// created without one, and into any existing Network that has none yet.
	// It is read when a network is stamped, so changing it affects only
	// networks stamped afterwards; a network keeps the mode it was given.
	//
	// It is also the mode enforced for a network that has not been stamped
	// yet, and any update to such a network stamps it. Keep it Enabled until
	// the network controller has stamped every existing network; switching it
	// to Disabled earlier cuts those networks off the internet.
	//
	// Defaults to Enabled.
	DefaultInternetMode networkingv1alpha.NetworkInternetEgressMode `json:"defaultInternetMode,omitempty"`
}

func SetDefaults_NetworkEgressConfig(obj *NetworkEgressConfig) {
	if obj.DefaultInternetMode == "" {
		obj.DefaultInternetMode = networkingv1alpha.NetworkInternetEgressEnabled
	}
}

func (c *NetworkEgressConfig) validate() error {
	switch c.DefaultInternetMode {
	case "", networkingv1alpha.NetworkInternetEgressEnabled, networkingv1alpha.NetworkInternetEgressDisabled:
		return nil
	default:
		return fmt.Errorf("defaultInternetMode must be %s or %s, got %q",
			networkingv1alpha.NetworkInternetEgressEnabled, networkingv1alpha.NetworkInternetEgressDisabled,
			c.DefaultInternetMode)
	}
}

// +k8s:deepcopy-gen=true

// NetworkPresenceConfig configures the controller that keeps one NetworkContext
// per network and location, for as long as any consumer declares it is needed
// there.
type NetworkPresenceConfig struct {
	// UnclaimedGracePeriod is how long a presence nothing declares any more is
	// kept before it is torn down.
	//
	// This is a retention policy, not a race window. A location keeps the
	// address space it was given for a day after the last consumer goes, so
	// redeploying a workload neither loses the network in that location nor
	// changes the prefix it is addressed from. Tearing the presence down and
	// rebuilding it would do both, and would draw a different prefix.
	//
	// The cost is that a location which really is finished holds its prefix
	// until the period expires. Deleting the Network itself is unaffected: the
	// contexts are owned by it and go with it immediately.
	//
	// Defaults to 24 hours. Zero means the default.
	UnclaimedGracePeriod metav1.Duration `json:"unclaimedGracePeriod,omitempty"`

	// ResyncPeriod is how often a network presence is reconciled again after it
	// has settled, so that an edit to a network reaches every location already
	// carrying it. Edits normally arrive through an event, but that event is
	// dropped when cluster sharding runs the controller that sees it in a
	// different replica from the one that applies it, and the resync is then
	// the only way the edit lands.
	//
	// Defaults to 1 minute. Zero means the default.
	ResyncPeriod metav1.Duration `json:"resyncPeriod,omitempty"`
}

func SetDefaults_NetworkPresenceConfig(obj *NetworkPresenceConfig) {
	if obj.UnclaimedGracePeriod.Duration == 0 {
		obj.UnclaimedGracePeriod = metav1.Duration{Duration: 24 * time.Hour}
	}
	if obj.ResyncPeriod.Duration == 0 {
		obj.ResyncPeriod = metav1.Duration{Duration: time.Minute}
	}
}

func (c *NetworkPresenceConfig) validate() error {
	if c.UnclaimedGracePeriod.Duration < 0 {
		return errors.New("unclaimedGracePeriod must not be negative")
	}
	if c.ResyncPeriod.Duration < 0 {
		return errors.New("resyncPeriod must not be negative")
	}
	return nil
}

// +k8s:deepcopy-gen=true

// InternalDNSConfig configures managed resolver access and private service
// programming.
type InternalDNSConfig struct {
	// MASQUEProvider names the trusted Galactic packet provider for DNS. Empty
	// preserves workload-only routing without requiring the Edge APIs.
	MASQUEProvider string `json:"masqueProvider,omitempty"`
	// Enabled activates the alpha Internal DNS integration.
	Enabled bool `json:"enabled,omitempty"`

	// Frontend is the resolver address presented inside every consumer VPC.
	// It configures a single resolver and is mutually exclusive with
	// Resolvers.
	Frontend string `json:"frontend,omitempty"`

	// ServicePrefix allocates a stable service-side destination per DNS context.
	// With an IPAM service class it is only the range existing destinations
	// were derived from, which IPAM adopts.
	ServicePrefix string `json:"servicePrefix,omitempty"`

	// IPAM holds a network's DNS addresses in IPAM when its ServiceClass is set.
	IPAM InternalDNSIPAM `json:"ipam,omitempty"`

	// ProducerAttachmentSelector selects shared DNS service attachments for the
	// single resolver Frontend configures. Mutually exclusive with Resolvers.
	ProducerAttachmentSelector map[string]string `json:"producerAttachmentSelector,omitempty"`

	// Resolvers lists independent resolvers presented inside every consumer
	// VPC, in the order guests receive them as nameservers. Each resolver is
	// served by its own producer attachments, so a rollout of one leaves the
	// others answering. Keep an existing resolver first when adding another:
	// the first resolver's route objects keep the names a single resolver
	// uses. At most three.
	Resolvers []InternalDNSResolver `json:"resolvers,omitempty"`
}

// +k8s:deepcopy-gen=true

// InternalDNSIPAM names the IPAM classes a network's DNS addresses are claimed
// from, in the network's project.
type InternalDNSIPAM struct {
	// ServiceClass hands out the service destination DNS queries are routed to
	// inside the VPC fabric. Unset, destinations are derived from
	// ServicePrefix and nothing is claimed.
	ServiceClass string `json:"serviceClass,omitempty"`

	// ResolverClasses maps a region to the class its regional resolver
	// addresses are claimed from. A region without one keeps the address DNS
	// allocates.
	ResolverClasses map[string]string `json:"resolverClasses,omitempty"`

	// FreshAllocation lets IPAM choose addresses for new networks. Until it is
	// set, every claim adopts the address the network already has: the derived
	// service destination, and the regional address DNS reports. Set it only
	// once every existing network holds its claims, so IPAM cannot hand out an
	// address one of them still uses.
	FreshAllocation bool `json:"freshAllocation,omitempty"`

	// FreshResolverAddresses gives every network a regional resolver address
	// IPAM picks, instead of adopting the one DNS allocated, and moves an
	// existing network to it. Use it when a region's resolver range changes
	// and the old addresses are not in the new pool. The regional address
	// identifies the network at the regional resolver and carries no guest
	// queries, so moving it does not interrupt lookups.
	FreshResolverAddresses bool `json:"freshResolverAddresses,omitempty"`
}

// +k8s:deepcopy-gen=true

// InternalDNSResolver is one resolver frontend and the producer attachments
// that serve it.
type InternalDNSResolver struct {
	// Frontend is the resolver address presented inside every consumer VPC.
	Frontend string `json:"frontend"`

	// ProducerAttachmentSelector selects the shared DNS service attachments
	// that serve this frontend by exact label values. It must not select the
	// attachments of another resolver. Mutually exclusive with
	// ProducerSelector; one of the two is required.
	ProducerAttachmentSelector map[string]string `json:"producerAttachmentSelector,omitempty"`

	// ProducerSelector selects the shared DNS service attachments that serve
	// this frontend with a full label selector, so one resolver can select
	// attachments that differ in a label value, such as two tiers. It must
	// not select the attachments of another resolver. Mutually exclusive with
	// ProducerAttachmentSelector.
	ProducerSelector *metav1.LabelSelector `json:"producerSelector,omitempty"`

	// Distribution says how the producers this resolver selects on one node
	// share its traffic. Single, the default, allows one producer per node.
	// Spread sends new flows to any producer on the consumer's node that its
	// health check has not found unhealthy, and requires HealthCheck.
	Distribution InternalDNSDistribution `json:"distribution,omitempty"`

	// HealthCheck configures the TCP health check that decides which
	// producers receive new flows. Required when Distribution is Spread and
	// refused otherwise.
	HealthCheck *InternalDNSHealthCheck `json:"healthCheck,omitempty"`
}

// InternalDNSDistribution selects how traffic spreads across the producers of
// one resolver on a node.
type InternalDNSDistribution string

const (
	// InternalDNSDistributionSingle sends every consumer on a node to the one
	// producer there.
	InternalDNSDistributionSingle InternalDNSDistribution = "Single"
	// InternalDNSDistributionSpread spreads new flows across the healthy
	// producers on the consumer's node.
	InternalDNSDistributionSpread InternalDNSDistribution = "Spread"
)

// +k8s:deepcopy-gen=true

// InternalDNSHealthCheck configures the TCP health check of a resolver's
// producers. Each producer's own node probes it.
type InternalDNSHealthCheck struct {
	// Port is the TCP port probed on every producer. Required: a resolver
	// also serves UDP, whose endpoint has no TCP port to fall back to.
	Port int32 `json:"port"`

	// IntervalSeconds is the time between two probes of one producer,
	// 1-300. Defaults to 5.
	IntervalSeconds int32 `json:"intervalSeconds,omitempty"`

	// TimeoutSeconds is how long a probe waits for the handshake, 1-60 and
	// no more than IntervalSeconds. Defaults to 2.
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`

	// UnhealthyThreshold is the number of consecutive failed probes that
	// make a producer unhealthy, 1-10. Defaults to 3.
	UnhealthyThreshold int32 `json:"unhealthyThreshold,omitempty"`

	// HealthyThreshold is the number of consecutive successful probes that
	// make a producer healthy again, 1-10. Defaults to 3.
	HealthyThreshold int32 `json:"healthyThreshold,omitempty"`
}

// WithDefaults returns a copy of the health check with every unset field set
// to the default Galactic applies.
func (h InternalDNSHealthCheck) WithDefaults() InternalDNSHealthCheck {
	if h.IntervalSeconds == 0 {
		h.IntervalSeconds = 5
	}
	if h.TimeoutSeconds == 0 {
		h.TimeoutSeconds = 2
	}
	if h.UnhealthyThreshold == 0 {
		h.UnhealthyThreshold = 3
	}
	if h.HealthyThreshold == 0 {
		h.HealthyThreshold = 3
	}
	return h
}

func (h InternalDNSHealthCheck) validate() error {
	h = h.WithDefaults()
	switch {
	case h.Port < 1 || h.Port > 65535:
		return fmt.Errorf("port must be a TCP port between 1 and 65535, got %d", h.Port)
	case h.IntervalSeconds < 1 || h.IntervalSeconds > 300:
		return fmt.Errorf("intervalSeconds must be between 1 and 300, got %d", h.IntervalSeconds)
	case h.TimeoutSeconds < 1 || h.TimeoutSeconds > 60:
		return fmt.Errorf("timeoutSeconds must be between 1 and 60, got %d", h.TimeoutSeconds)
	case h.TimeoutSeconds > h.IntervalSeconds:
		return fmt.Errorf("timeoutSeconds (%d) must not exceed intervalSeconds (%d)", h.TimeoutSeconds, h.IntervalSeconds)
	case h.UnhealthyThreshold < 1 || h.UnhealthyThreshold > 10:
		return fmt.Errorf("unhealthyThreshold must be between 1 and 10, got %d", h.UnhealthyThreshold)
	case h.HealthyThreshold < 1 || h.HealthyThreshold > 10:
		return fmt.Errorf("healthyThreshold must be between 1 and 10, got %d", h.HealthyThreshold)
	}
	return nil
}

// Spread reports whether the resolver spreads traffic across several
// producers on a node.
func (r *InternalDNSResolver) Spread() bool {
	return r.Distribution == InternalDNSDistributionSpread
}

// ProducerLabelSelector returns the label selector for the resolver's
// producer attachments, from whichever of ProducerSelector and
// ProducerAttachmentSelector is set.
func (r *InternalDNSResolver) ProducerLabelSelector() *metav1.LabelSelector {
	if r.ProducerSelector != nil {
		return r.ProducerSelector.DeepCopy()
	}
	return &metav1.LabelSelector{MatchLabels: maps.Clone(r.ProducerAttachmentSelector)}
}

const maxInternalDNSResolvers = 3

func SetDefaults_InternalDNSConfig(obj *InternalDNSConfig) {
	if obj.Frontend == "" && len(obj.Resolvers) == 0 {
		obj.Frontend = "fd53::53"
	}
	if obj.ServicePrefix == "" {
		obj.ServicePrefix = "fd70:100::/64"
	}
	for i := range obj.Resolvers {
		if check := obj.Resolvers[i].HealthCheck; check != nil {
			*check = check.WithDefaults()
		}
	}
}

// EffectiveResolvers returns the configured resolvers in nameserver order. The
// single Frontend and ProducerAttachmentSelector form a one-resolver list.
func (c *InternalDNSConfig) EffectiveResolvers() []InternalDNSResolver {
	if len(c.Resolvers) > 0 {
		return c.Resolvers
	}
	return []InternalDNSResolver{{Frontend: c.Frontend, ProducerAttachmentSelector: c.ProducerAttachmentSelector}}
}

// Nameservers returns every resolver frontend in configuration order.
func (c *InternalDNSConfig) Nameservers() []string {
	resolvers := c.EffectiveResolvers()
	nameservers := make([]string, 0, len(resolvers))
	for _, resolver := range resolvers {
		nameservers = append(nameservers, resolver.Frontend)
	}
	return nameservers
}

func (c *InternalDNSConfig) validate() error {
	if !c.Enabled {
		return nil
	}
	prefix, err := netip.ParsePrefix(c.ServicePrefix)
	if err != nil || !prefix.Addr().Is6() || prefix.Bits() > 64 {
		return fmt.Errorf("servicePrefix must be an IPv6 prefix of /64 or larger, got %q", c.ServicePrefix)
	}
	if len(c.Resolvers) > 0 && (c.Frontend != "" || len(c.ProducerAttachmentSelector) > 0) {
		return errors.New("resolvers is mutually exclusive with frontend and producerAttachmentSelector")
	}
	if len(c.Resolvers) > maxInternalDNSResolvers {
		return fmt.Errorf("resolvers allows at most %d entries, got %d", maxInternalDNSResolvers, len(c.Resolvers))
	}
	resolvers := c.EffectiveResolvers()
	frontends := map[netip.Addr]bool{}
	selectors := make([]labels.Requirements, len(resolvers))
	for i, resolver := range resolvers {
		field := "frontend"
		path := ""
		if len(c.Resolvers) > 0 {
			path = fmt.Sprintf("resolvers[%d].", i)
			field = path + "frontend"
		}
		frontend, err := netip.ParseAddr(resolver.Frontend)
		if err != nil || !frontend.Is6() || frontend.Zone() != "" {
			return fmt.Errorf("%s must be an IPv6 address, got %q", field, resolver.Frontend)
		}
		if frontends[frontend] {
			return fmt.Errorf("%s repeats frontend %s", field, frontend)
		}
		frontends[frontend] = true

		selectorField := path + "producerAttachmentSelector"
		switch {
		case resolver.ProducerSelector != nil && len(resolver.ProducerAttachmentSelector) > 0:
			return fmt.Errorf("%sproducerSelector is mutually exclusive with %s", path, selectorField)
		case resolver.ProducerSelector != nil:
			selectorField = path + "producerSelector"
		case len(resolver.ProducerAttachmentSelector) == 0 && path == "":
			return errors.New("producerAttachmentSelector is required")
		case len(resolver.ProducerAttachmentSelector) == 0:
			return fmt.Errorf("%s or %sproducerSelector is required", selectorField, path)
		}
		selector, err := metav1.LabelSelectorAsSelector(resolver.ProducerLabelSelector())
		if err != nil {
			return fmt.Errorf("%s is invalid: %w", selectorField, err)
		}
		requirements, _ := selector.Requirements()
		if !slices.ContainsFunc(requirements, func(requirement labels.Requirement) bool {
			op := positive(requirement.Operator())
			return op == selection.In || op == selection.Exists
		}) {
			return fmt.Errorf("%s must require a label to be present: one with only negative requirements matches unlabeled attachments", selectorField)
		}
		selectors[i] = requirements
		for j := range i {
			if selectorContains(selectors[i], selectors[j]) || selectorContains(selectors[j], selectors[i]) {
				return fmt.Errorf("%s overlaps resolvers[%d]'s producer selector: one matches every attachment the other does", selectorField, j)
			}
		}

		switch resolver.Distribution {
		case "", InternalDNSDistributionSingle:
			if resolver.HealthCheck != nil {
				return fmt.Errorf("%shealthCheck is only allowed when distribution is Spread", path)
			}
		case InternalDNSDistributionSpread:
			if resolver.HealthCheck == nil {
				return fmt.Errorf("%shealthCheck is required when distribution is Spread", path)
			}
			if err := resolver.HealthCheck.validate(); err != nil {
				return fmt.Errorf("%shealthCheck.%w", path, err)
			}
		default:
			return fmt.Errorf("%sdistribution must be Single or Spread, got %q", path, resolver.Distribution)
		}
	}
	return nil
}

// selectorContains reports whether broader provably matches every label set
// narrower matches: each of broader's requirements is implied by one of
// narrower's. It can miss a containment that only a combination of
// narrower's requirements implies.
func selectorContains(broader, narrower labels.Requirements) bool {
	for _, wide := range broader {
		implied := false
		for _, narrow := range narrower {
			if requirementImplies(narrow, wide) {
				implied = true
				break
			}
		}
		if !implied {
			return false
		}
	}
	return true
}

// requirementImplies reports whether every label set that satisfies narrow
// also satisfies wide.
func requirementImplies(narrow, wide labels.Requirement) bool {
	if narrow.Key() != wide.Key() {
		return false
	}
	narrowValues, wideValues := narrow.Values(), wide.Values()
	switch positive(narrow.Operator()) {
	case selection.In:
		switch positive(wide.Operator()) {
		case selection.In:
			return wideValues.IsSuperset(narrowValues)
		case selection.Exists:
			return true
		case selection.NotIn:
			return !wideValues.HasAny(narrowValues.UnsortedList()...)
		}
	case selection.Exists:
		return wide.Operator() == selection.Exists
	case selection.NotIn:
		return positive(wide.Operator()) == selection.NotIn && narrowValues.IsSuperset(wideValues)
	case selection.DoesNotExist:
		return wide.Operator() == selection.DoesNotExist ||
			positive(wide.Operator()) == selection.NotIn
	}
	return false
}

// positive folds the operators that mean the same set test into one.
func positive(op selection.Operator) selection.Operator {
	switch op {
	case selection.Equals, selection.DoubleEquals, selection.In:
		return selection.In
	case selection.NotEquals, selection.NotIn:
		return selection.NotIn
	}
	return op
}

// +k8s:deepcopy-gen=true

// IPAMConfig describes how the operator reaches the IPAM API server. One
// connection serves every project: each request is addressed to a project's
// control-plane path, so the operator's own identity is authorized against
// that project.
type IPAMConfig struct {
	// KubeconfigPath is the path to a kubeconfig file pointing at the cluster
	// serving the IPAM API. Mutually exclusive with inCluster; one of the two
	// is required.
	KubeconfigPath string `json:"kubeconfigPath,omitempty"`

	// InCluster reaches the IPAM API through the operator's own kube-apiserver,
	// for a deployment colocated with the cluster that aggregates
	// ipam.miloapis.com. Mutually exclusive with kubeconfigPath.
	InCluster bool `json:"inCluster,omitempty"`

	// Client configures the Kubernetes client connection to the IPAM API
	// server.
	Client ClientConnectionConfig `json:"client,omitempty"`

	// Classes names the IPClasses this operator asks IPAM for.
	Classes IPAMClasses `json:"classes,omitempty"`
}

// +k8s:deepcopy-gen=true

// IPAMClasses names the IPClasses the operator asks for by name. They are
// configuration and not constants: the platform's classes and a test
// environment's classes are different objects, and an operator deployed
// against either has to name the ones it is pointed at.
type IPAMClasses struct {
	// PublicIPv6 is the address class used for per-location public load
	// balancer VIPs. Its backing class must share one platform-wide pool with
	// uniqueWithin unset, including when projects use source classes.
	PublicIPv6 string `json:"publicIPv6,omitempty"`

	// PublicIPv4 is the address class used for per-location public IPv4 load
	// balancer VIPs. Unset, load balancers cannot request IPv4 addresses. Like
	// PublicIPv6, its backing class must share one platform-wide pool with
	// uniqueWithin unset.
	PublicIPv4 string `json:"publicIPv4,omitempty"`

	// Network is the class that hands out the range a network is addressed
	// from. Unset, no range is claimed and a network is reconciled with no
	// address space, the same as an unset IPAM connection.
	//
	// The per-endpoint class is not named here. It is reached through the
	// subnet class's own chain, which IPAM resolves, so naming it would be
	// restating something the service already knows.
	Network string `json:"network,omitempty"`

	// Subnet is the class that hands out the range a network is addressed from
	// in one location. Unset, no subnet is claimed and a network context is
	// reconciled with no address space of its own, the same as an unset IPAM
	// connection. The subnet a location's endpoints are drawn from still comes
	// into being under the first of them either way; naming the class is what
	// gives it an owner that can report it and give it back.
	Subnet string `json:"subnet,omitempty"`
}

func (c *IPAMConfig) validate() error {
	switch {
	case c.KubeconfigPath == "" && !c.InCluster:
		return errors.New("one of kubeconfigPath or inCluster is required, otherwise the IPAM client targets the manager's own kube-apiserver, which serves no ipam.miloapis.com API")
	case c.KubeconfigPath != "" && c.InCluster:
		return errors.New("kubeconfigPath and inCluster are mutually exclusive")
	}
	return nil
}

func (c *IPAMConfig) RestConfig() (*rest.Config, error) {
	var (
		cfg *rest.Config
		err error
	)
	if c.KubeconfigPath == "" {
		cfg, err = ctrl.GetConfig()
	} else {
		cfg, err = clientcmd.BuildConfigFromFlags("", c.KubeconfigPath)
	}
	if err != nil {
		return nil, err
	}

	c.Client.ApplyTo(cfg)
	return cfg, nil
}

// +k8s:deepcopy-gen=true

// FederationConfig names the hub shared by cells and project controllers.
type FederationConfig struct {
	// KubeconfigPath is the path to a kubeconfig file pointing at the hub.
	KubeconfigPath string `json:"kubeconfigPath,omitempty"`

	// Client configures the Kubernetes client connection to the hub.
	Client ClientConnectionConfig `json:"client,omitempty"`
}

func (c *FederationConfig) validate() error {
	if c.KubeconfigPath == "" {
		return errors.New("kubeconfigPath is required, otherwise the cell publishes none of its network interfaces and a consumer never sees the interface behind their instance")
	}
	return nil
}

// RestConfig resolves the connection to the hub.
func (c *FederationConfig) RestConfig() (*rest.Config, error) {
	cfg, err := clientcmd.BuildConfigFromFlags("", c.KubeconfigPath)
	if err != nil {
		return nil, err
	}

	c.Client.ApplyTo(cfg)
	return cfg, nil
}

// +k8s:deepcopy-gen=true

// NetworkInterfaceConfig configures the NetworkInterfaceClaim controller.
type NetworkInterfaceConfig struct {
	// Deprecated: run the cell controller manager instead.
	Enabled bool `json:"enabled,omitempty"`

	// Location names the location this control plane serves. Run the cell
	// controller manager instead.
	Location LocationConfig `json:"location,omitempty"`
}

// +k8s:deepcopy-gen=true

// LocationConfig names a Location. On a cell it is a fallback, used only while
// no ServingLocation has been delivered to that cell.
type LocationConfig struct {
	// Name is the name of the Location, such as "us-east-1-iad".
	Name string `json:"name,omitempty"`
}

// +k8s:deepcopy-gen=true

// ClientConnectionConfig holds settings that control how the operator connects
// to a Kubernetes API server.
type ClientConnectionConfig struct {
	// QPS is the maximum sustained queries per second before client-side
	// throttling kicks in.
	//
	// +default=50
	QPS float32 `json:"qps,omitempty"`

	// Burst is the maximum burst size for throttle. Requests above QPS but
	// below Burst are allowed immediately.
	//
	// +default=100
	Burst int `json:"burst,omitempty"`
}

// ApplyTo applies the client connection settings to a rest.Config.
func (c *ClientConnectionConfig) ApplyTo(cfg *rest.Config) {
	if c.QPS > 0 {
		cfg.QPS = c.QPS
	}
	if c.Burst > 0 {
		cfg.Burst = c.Burst
	}
}

func SetDefaults_ClientConnectionConfig(obj *ClientConnectionConfig) {
	if obj.QPS == 0 {
		obj.QPS = 50
	}
	if obj.Burst == 0 {
		obj.Burst = 100
	}
}

// +k8s:deepcopy-gen=true
type LeaderElectionConfig struct {
	// LeaseDuration is the duration that non-leader candidates wait to force
	// acquire leadership.
	//
	LeaseDuration metav1.Duration `json:"leaseDuration,omitempty"`

	// RenewDeadline is the duration that the acting leader will retry renewing
	// leadership before giving up.
	//
	RenewDeadline metav1.Duration `json:"renewDeadline,omitempty"`

	// RetryPeriod is the duration between leader election retries.
	//
	RetryPeriod metav1.Duration `json:"retryPeriod,omitempty"`
}

func SetDefaults_LeaderElectionConfig(obj *LeaderElectionConfig) {
	if obj.LeaseDuration.Duration == 0 {
		obj.LeaseDuration = metav1.Duration{Duration: 15 * time.Second}
	}
	if obj.RenewDeadline.Duration == 0 {
		obj.RenewDeadline = metav1.Duration{Duration: 10 * time.Second}
	}
	if obj.RetryPeriod.Duration == 0 {
		obj.RetryPeriod = metav1.Duration{Duration: 2 * time.Second}
	}
}

// +k8s:deepcopy-gen=true
type ConnectorConfig struct {
	// LeaseDurationSeconds is the number of seconds the connector lease is valid for.
	//
	// Defaults to 30 seconds.
	// +default=30
	LeaseDurationSeconds int32 `json:"leaseDurationSeconds,omitempty"`

	// Iroh contains configuration specific to iroh-tunneled connectors.
	Iroh IrohConnectorConfig `json:"iroh,omitempty"`

	// KeyBinding sets what a Connector not bound to its endpoint key may do.
	// In observe, Connectors are counted by verdict and otherwise behave as
	// before. In enforce, only a Connector bound to its endpoint key may
	// publish that endpoint's iroh DNS record.
	//
	// +default="observe"
	KeyBinding connectorbinding.Mode `json:"keyBinding,omitempty"`
}

// +k8s:deepcopy-gen=true

// IrohConnectorConfig configures the iroh DNS discovery controller, which
// publishes "<recordPrefix>.<z32-endpoint-id>.<baseDomain>" TXT records
// into a downstream DNS cluster for every Connector whose ConnectorClass
// is routed to iroh.
type IrohConnectorConfig struct {
	// DNSEnabled toggles the iroh DNS discovery controller. When false the
	// controller is not registered and the rest of these fields may be
	// omitted.
	//
	// +default=false
	DNSEnabled bool `json:"dnsEnabled,omitempty"`

	// DownstreamKubeconfigPath is the path to a kubeconfig file pointing
	// at the cluster where DNSRecordSet resources are written. When empty,
	// the operator's own in-cluster config is used (single-cluster
	// deployment).
	DownstreamKubeconfigPath string `json:"downstreamKubeconfigPath,omitempty"`

	// DNSZoneRef references the DNSZone (in the downstream cluster) that
	// owns the names this controller manages. The actual DNS origin used
	// for the FQDN is the zone's spec.domainName, not its metadata.name —
	// the two need not agree.
	DNSZoneRef IrohDNSZoneRef `json:"dnsZoneRef,omitempty"`

	// RecordPrefix is the leading DNS label of the discovery name. iroh
	// requires "_iroh" by convention.
	//
	// +default="_iroh"
	RecordPrefix string `json:"recordPrefix,omitempty"`

	// RecordSuffix is appended after the z32 EndpointId, before the zone
	// origin. Use it to nest discovery records under additional labels
	// (e.g. set "connectors" with a zone for "example.com" to publish at
	// "_iroh.<z32>.connectors.example.com"). Empty means the records sit
	// directly under the zone root.
	RecordSuffix string `json:"recordSuffix,omitempty"`

	// TTLSeconds is the TTL written on each TXT record.
	//
	// Restarting a connector before the previous record's TTL expires
	// leaves the gateway's resolver serving the stale answer, which
	// gates how quickly a restart becomes reachable. 5s keeps that
	// floor low while staying well within normal authoritative DNS
	// query rates for the connector zone.
	//
	// +default=5
	TTLSeconds int32 `json:"ttlSeconds,omitempty"`
}

// DownstreamRestConfig builds a rest.Config for the downstream cluster.
// An empty DownstreamKubeconfigPath falls back to the operator's own
// in-cluster config — same convention as DiscoveryConfig.
func (c *IrohConnectorConfig) DownstreamRestConfig() (*rest.Config, error) {
	if c.DownstreamKubeconfigPath == "" {
		return ctrl.GetConfig()
	}
	return clientcmd.BuildConfigFromFlags("", c.DownstreamKubeconfigPath)
}

// +k8s:deepcopy-gen=true

type IrohDNSZoneRef struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
}

// +k8s:deepcopy-gen=true

type WebhookServerConfig struct {
	// Host is the address that the server will listen on.
	// Defaults to "" - all addresses.
	Host string `json:"host"`

	// Port is the port number that the server will serve.
	// It will be defaulted to 9443 if unspecified.
	Port int `json:"port"`

	// TLS is the TLS configuration for the webhook server, allowing configuration
	// of what path to find a certificate and key in, and what file names to use.
	TLS TLSConfig `json:"tls"`

	// ClientCAName is the CA certificate name which server used to verify remote(client)'s certificate.
	// Defaults to "", which means server does not verify client's certificate.
	ClientCAName string `json:"clientCAName"`
}

func (c *WebhookServerConfig) Options(ctx context.Context, secretsClient client.Client) webhook.Options {
	opts := webhook.Options{
		Host:     c.Host,
		Port:     c.Port,
		CertDir:  c.TLS.CertDir,
		CertName: c.TLS.CertName,
		KeyName:  c.TLS.KeyName,
	}

	if secretRef := c.TLS.SecretRef; secretRef != nil {
		opts.TLSOpts = c.TLS.Options(ctx, secretsClient)
	}

	return opts
}

// +k8s:deepcopy-gen=true

type MetricsServerConfig struct {
	// SecureServing enables serving metrics via https.
	// Per default metrics will be served via http.
	SecureServing *bool `json:"secureServing,omitempty"`

	// BindAddress is the bind address for the metrics server.
	// It will be defaulted to "0" if unspecified.
	// Use :8443 for HTTPS or :8080 for HTTP
	//
	// Set this to "0" to disable the metrics server.
	BindAddress string `json:"bindAddress"`

	// TLS is the TLS configuration for the metrics server, allowing configuration
	// of what path to find a certificate and key in, and what file names to use.
	TLS TLSConfig `json:"tls"`
}

func SetDefaults_MetricsServerConfig(obj *MetricsServerConfig) {
	if obj.SecureServing == nil {
		obj.SecureServing = ptr.To(true)
	}

	if obj.BindAddress == "" {
		obj.BindAddress = "0"
	}
}

func (c *MetricsServerConfig) Options(ctx context.Context, secretsClient client.Client) metricsserver.Options {
	opts := metricsserver.Options{
		SecureServing: *c.SecureServing,
		BindAddress:   c.BindAddress,
		CertDir:       c.TLS.CertDir,
		CertName:      c.TLS.CertName,
		KeyName:       c.TLS.KeyName,
	}

	if *c.SecureServing {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.19.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		opts.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	if secretRef := c.TLS.SecretRef; secretRef != nil {
		opts.TLSOpts = c.TLS.Options(ctx, secretsClient)
	}

	return opts
}

// +k8s:deepcopy-gen=true

type TLSConfig struct {
	// SecretRef is a reference to a secret that contains the server key and
	// certificate. If provided, CertDir will be ignored, and CertName and KeyName
	// will be used as key names in the secret data.
	//
	// Note: This option is not currently recommended for production, as the secret
	// will be read from the API on every request.
	SecretRef *corev1.ObjectReference `json:"secretRef,omitempty"`

	// CertDir is the directory that contains the server key and certificate. Defaults to
	// <temp-dir>/k8s-webhook-server/serving-certs.
	CertDir string `json:"certDir"`

	// CertName is the server certificate name. Defaults to tls.crt.
	//
	// Note: This option is only used when TLSOpts does not set GetCertificate.
	CertName string `json:"certName"`

	// KeyName is the server key name. Defaults to tls.key.
	//
	// Note: This option is only used when TLSOpts does not set GetCertificate.
	KeyName string `json:"keyName"`
}

func (c *TLSConfig) Options(ctx context.Context, secretsClient client.Client) []func(*tls.Config) {
	var tlsOpts []func(*tls.Config)

	if secretRef := c.SecretRef; secretRef != nil {
		tlsOpts = append(tlsOpts, func(c *tls.Config) {
			logger := ctrl.Log.WithName("webhook-tls-client")
			c.GetCertificate = func(clientHello *tls.ClientHelloInfo) (*tls.Certificate, error) {
				logger.Info("getting certificate")

				// Look at https://github.com/cert-manager/cert-manager/blob/master/pkg/server/tls/dynamic_source.go

				// TODO(jreese) caching & background refresh

				var secret corev1.Secret
				secretObjectKey := types.NamespacedName{
					Name:      secretRef.Name,
					Namespace: secretRef.Namespace,
				}
				if err := secretsClient.Get(ctx, secretObjectKey, &secret); err != nil {
					return nil, fmt.Errorf("failed to get secret: %w", err)
				}

				cert, err := tls.X509KeyPair(secret.Data["tls.crt"], secret.Data["tls.key"])
				if err != nil {
					return nil, fmt.Errorf("failed to parse certificate: %w", err)
				}

				return &cert, nil
			}
		})
	}

	return tlsOpts
}

func SetDefaults_TLSConfig(obj *TLSConfig) {
	if len(obj.CertDir) == 0 {
		obj.CertDir = filepath.Join(os.TempDir(), "k8s-metrics-server", "serving-certs")
	}

	if len(obj.CertName) == 0 {
		obj.CertName = "tls.crt"
	}

	if len(obj.KeyName) == 0 {
		obj.KeyName = "tls.key"
	}
}

// +k8s:deepcopy-gen=true

type DownstreamResourceManagementConfig struct {
	// KubeconfigPath is the path to the kubeconfig file to use when managing
	// downstream resources. When not provided, the operator will use the
	// in-cluster config.
	KubeconfigPath string `json:"kubeconfigPath"`

	// +default="Disabled"
	EventOwnership EventOwnershipMode `json:"eventOwnership,omitempty"`
}

type EventOwnershipMode string

const (
	EventOwnershipDisabled EventOwnershipMode = "Disabled"
	EventOwnershipShadow   EventOwnershipMode = "Shadow"
	EventOwnershipEnforce  EventOwnershipMode = "Enforce"
)

func (c *DownstreamResourceManagementConfig) validate() error {
	switch c.EventOwnership {
	case "", EventOwnershipDisabled, EventOwnershipShadow, EventOwnershipEnforce:
		return nil
	}
	return fmt.Errorf("eventOwnership must be one of %q, %q or %q, got %q",
		EventOwnershipDisabled, EventOwnershipShadow, EventOwnershipEnforce, c.EventOwnership)
}

func (c *DownstreamResourceManagementConfig) RestConfig() (*rest.Config, error) {
	if c.KubeconfigPath == "" {
		return ctrl.GetConfig()
	}

	return clientcmd.BuildConfigFromFlags("", c.KubeconfigPath)
}

// +k8s:deepcopy-gen=true

type DomainVerificationConfig struct {
	// Intervals to retry verification attempts, processed in the order they are
	// defined.
	//
	// If maxElapsed is not set on an interval, any amount of elapsed time will
	// fall into that interval.
	//
	// +default=[{"interval": "5s", "maxElapsed": "5m"}, {"interval": "1m", "maxElapsed": "15m"}, {"interval": "5m"}]
	RetryIntervals []RetryInterval `json:"retryIntervals"`

	// Maximum jitter factor to apply to retry intervals
	//
	// +default=0.25
	RetryJitterMaxFactor float64 `json:"retryJitterMaxFactor"`

	// Maximum number of domain verifications that can be processed concurrently.
	//
	// +default=20
	MaxConcurrentVerifications int `json:"maxConcurrentVerifications"`

	// Prefix to the DNS record used for verification. Will be suffixed by the
	// value in `spec.domainName` of a Domain resource.
	//
	// +default="datum-custom-hostname"
	DNSVerificationRecordPrefix string `json:"dnsVerificationRecordPrefix"`

	// Path for the HTTP token used for verification. Will be suffixed by the
	// UID of a Domain resource.
	//
	// +default=".well-known/datum-custom-hostname-challenge"
	HTTPVerificationTokenPath string `json:"httpVerificationTokenPath"`
}

// GetRetryInterval returns the interval to retry for a given amount of elapsed
// time. Returns 5 minutes if no matching retry interval was found.
func (c *DomainVerificationConfig) GetRetryInterval(elapsed time.Duration) time.Duration {
	for _, interval := range c.RetryIntervals {
		if interval.MaxElapsed == nil || elapsed <= interval.MaxElapsed.Duration {
			return interval.Interval.Duration
		}
	}

	return 5 * time.Minute
}

// +k8s:deepcopy-gen=true

type DomainRegistrationConfig struct {
	// RefreshInterval controls how often to refresh registration data
	// +default="24h"
	RefreshInterval *metav1.Duration `json:"refreshInterval"`

	// RetryBackoff controls retry delay after failures
	// +default="1h"
	RetryBackoff *metav1.Duration `json:"retryBackoff"`

	// JitterMaxFactor is max jitter factor when scheduling refreshes
	// +default=0.2
	JitterMaxFactor float64 `json:"jitterMaxFactor"`

	// LookupTimeout bounds RDAP/WHOIS single lookup time
	// +default="15s"
	LookupTimeout *metav1.Duration `json:"lookupTimeout"`

	// WhoisBootstrapHost is the WHOIS server used to bootstrap TLD refer hosts
	// +default="whois.iana.org"
	WhoisBootstrapHost string `json:"whoisBootstrapHost"`

	// RegistryData configures caching and rate limiting used by registry lookups.
	RegistryData RegistryDataConfig `json:"registryData"`
}

// +k8s:deepcopy-gen=true
type RedisConfig struct {
	// URL is a full redis connection URL, e.g.:
	// "redis://:password@network-services-operator-redis.datum-system.svc.cluster.local:6379/0"
	//
	// NOTE: This may contain credentials. Prefer referencing a Secret in your deployment
	// and injecting it via an env var instead of embedding secrets in config files.
	//
	// If the env var REDIS_URL is set, it will override this value at runtime.
	URL string `json:"url,omitempty"`

	// DialTimeout controls how long we wait when establishing a Redis connection.
	// +default="5s"
	DialTimeout *metav1.Duration `json:"dialTimeout,omitempty"`

	// ReadTimeout controls how long we wait for Redis reads.
	// +default="3s"
	ReadTimeout *metav1.Duration `json:"readTimeout,omitempty"`

	// WriteTimeout controls how long we wait for Redis writes.
	// +default="3s"
	WriteTimeout *metav1.Duration `json:"writeTimeout,omitempty"`
}

// +k8s:deepcopy-gen=true
type RegistryDataConfig struct {
	Cache      RegistryDataCacheConfig      `json:"cache"`
	CacheTTLs  RegistryDataCacheTTLsConfig  `json:"cacheTTLs"`
	RateLimits RegistryDataRateLimitsConfig `json:"rateLimits"`
}

// +k8s:deepcopy-gen=true
type RegistryDataCacheConfig struct {
	// Backend selects the cache backend for registrydata.
	// +default="memory"
	Backend registrydata.CacheBackend `json:"backend,omitempty"`

	// RedisKeyPrefix is used for keys when backend is "redis".
	// +default="network-services-operator:"
	RedisKeyPrefix string `json:"redisKeyPrefix,omitempty"`
}

// +k8s:deepcopy-gen=true
type RegistryDataCacheTTLsConfig struct {
	// Domain controls how long we cache domain registration results.
	// +default="15m"
	Domain *metav1.Duration `json:"domain,omitempty"`

	// Nameserver controls how long we cache nameserver IP results.
	// +default="5m"
	Nameserver *metav1.Duration `json:"nameserver,omitempty"`

	// IPRegistrant controls how long we cache IP registrant results.
	// +default="6h"
	IPRegistrant *metav1.Duration `json:"ipRegistrant,omitempty"`
}

// +k8s:deepcopy-gen=true
type RegistryDataRateLimitsConfig struct {
	// DefaultRatePerSec controls the default provider token rate.
	// +default=1.0
	DefaultRatePerSec float64 `json:"defaultRatePerSec,omitempty"`

	// DefaultBurst controls the default provider burst size.
	// +default=5
	DefaultBurst float64 `json:"defaultBurst,omitempty"`

	// DefaultBlock is how long we block a provider after a rate limit response.
	// +default="2s"
	DefaultBlock *metav1.Duration `json:"defaultBlock,omitempty"`
}

// +k8s:deepcopy-gen=true

type RetryInterval struct {
	// Interval is how often verification attempts should occur.
	Interval metav1.Duration `json:"interval"`

	// MaxElapsed is the maximum amount of time that has elapsed since the previous
	// verification attempt for this interval to apply. If left empty
	MaxElapsed *metav1.Duration `json:"maxElapsed,omitempty"`
}

// +k8s:deepcopy-gen=true

type GatewayConfig struct {
	// ControllerName is the value that must be present in a GatewayClass for
	// the operator to manage gateways for that class.
	//
	// Defaults to "gateway.networking.datumapis.com/external-global-proxy-controller"
	ControllerName gatewayv1.GatewayController `json:"controllerName"`

	// TargetDomain is the domain that the operator should use when creating
	// DNS endpoints for gateways.
	TargetDomain string `json:"targetDomain"`

	// LegacyTargetDomains are domains that were previously used as the
	// TargetDomain. Hostnames under these domains are still treated as
	// platform managed gateway hostnames so that gateways programmed before a
	// target domain change keep reconciling.
	LegacyTargetDomains []string `json:"legacyTargetDomains,omitempty"`

	// IPFamilies defines the IP families that should be enabled on gateways
	// created by the operator.
	//
	// Defaults to [IPv4, IPv6]
	IPFamilies []networkingv1alpha.IPFamily `json:"ipFamilies,omitempty"`

	// DownstreamGatewayClassName is the name of the GatewayClass that should be
	// used when programming gateways in the downstream cluster.
	DownstreamGatewayClassName string `json:"downstreamGatewayClassName"`

	// DownstreamGatewayNamespace is the namespace in the downstream cluster
	// where resources applicable to Gateways or GatewayClasses should be created.
	DownstreamGatewayNamespace string `json:"downstreamGatewayNamespace"`

	// DownstreamHostnameAccountingNamespace is the name of the namespace which
	// will be used to track which hostnames have been programmed across gateway
	// resources.
	//
	// +default="datum-downstream-gateway-hostnames"
	DownstreamHostnameAccountingNamespace string `json:"downstreamHostnameAccountingNamespace"`

	// Disable verification processing. Only intended for supporting ftw tests.
	DisableHostnameVerification bool `json:"disableHostnameVerification,omitempty"`

	// PermittedTLSOptions is a map of TLS options that are permitted on gateway
	// listeners. The key is the option name and the value is a list of permitted
	// option values. An empty list of values means that any value is permitted for	//
	// Defaults to an empty map.
	PermittedTLSOptions map[string][]string `json:"permittedTLSOptions,omitempty"`

	PermittedInternalUpstreamHostSuffixes []string `json:"permittedInternalUpstreamHostSuffixes,omitempty"`

	// ClusterIssuerMap is a map of external cluster issuer names to internal
	// ClusterIssuer resource names. If no entry is found for a given external
	// issuer name, the operator will use the value as is.
	ClusterIssuerMap map[string]string `json:"clusterIssuerMap,omitempty"`

	// ListenerTLSOptions specifies the TLS options to program on generated
	// TLS listeners.
	// +default={"gateway.networking.datumapis.com/certificate-issuer": "auto"}
	ListenerTLSOptions map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue `json:"listenerTLSOptions"`

	// ConnectorInternalListenerName is the Envoy internal listener name used by
	// connector tunnel routing patches.
	//
	// +default="connector-tunnel"
	ConnectorInternalListenerName string `json:"connectorInternalListenerName,omitempty"`

	// Coraza specifies configuration for the Coraza WAF.
	Coraza CorazaConfig `json:"coraza,omitempty"`

	// ErrorPage specifies configuration for the branded data-plane error page
	// served for edge-generated 5xx responses on the downstream / Connector
	// data plane.
	ErrorPage ErrorPageConfig `json:"errorPage,omitempty"`

	// BackendConnectionDefaults configures the connection lifetime and retry
	// defaults the extension server fills in on clusters and routes that
	// reach a VPC backend (an instance or a NetworkService).
	BackendConnectionDefaults BackendConnectionDefaultsConfig `json:"backendConnectionDefaults,omitempty"`

	// DownstreamClientTraffic is written into a ClientTrafficPolicy on the HTTPS
	// listeners of each downstream gateway, so each estate sets how the edge
	// serves clients. With nothing set, no policy is written, and a policy the
	// operator wrote before is deleted.
	DownstreamClientTraffic DownstreamClientTrafficConfig `json:"downstreamClientTraffic,omitempty"`

	// ValidPortNumbers is a list of port numbers that are permitted on gateway
	// listeners.
	//
	// +default=[80,443]
	ValidPortNumbers []int `json:"validPortNumbers,omitempty"`

	// ValidProtocolTypes is a list of protocol types that are permitted on
	// gateway listeners.
	//
	// +default={"80": ["HTTP"], "443": ["HTTPS"]}
	ValidProtocolTypes map[int][]gatewayv1.ProtocolType `json:"validProtocolTypes,omitempty"`

	// ExtensionAPIValidationOptions provides configuration for validation of
	// extension APIs used by the Gateway.
	ExtensionAPIValidationOptions ExtensionAPIValidationOptions `json:"extensionAPIValidationOptions,omitempty"`

	// HTTPRoutes provides validation configuration for core Gateway API
	// HTTPRoute resources.
	HTTPRoutes HTTPRouteValidationOptions `json:"httpRoutes,omitempty"`

	// ResourceReplicator provides configuration for the Gateway resource
	// replicator.
	ResourceReplicator GatewayResourceReplicatorConfig `json:"resourceReplicator"`

	// EnableDownstreamCertificateSolver enables the downstream certificate
	// solver controller, which inspects certificates and challenges in order to
	// attach routes for HTTP challenges to downstream gateways. This is only
	// needed when the downstream cluster is a federation control plane such as
	// Karmada.
	EnableDownstreamCertificateSolver bool `json:"enableDownstreamCertificateSolver,omitempty"`

	// DeleteErroredChallenges enables automatic deletion of errored ACME challenges
	// for certificates managed by this operator. When enabled, the operator will
	// watch cert-manager Challenge resources and delete any challenge that enters
	// an "errored" state for Gateway-related certificates. This triggers cert-manager
	// to create a new challenge and retry the ACME verification.
	//
	// Defaults to true.
	DeleteErroredChallenges *bool `json:"deleteErroredChallenges,omitempty"`

	// EnableDNSIntegration enables automatic DNS record management for Gateway
	// hostnames via the Datum DNS operator (dns.datumapis.com/v1alpha1). When
	// enabled, the Gateway controller will create DNSRecordSet resources for
	// each hostname whose Domain has VerifiedDNSZone=True.
	//
	// Defaults to false.
	EnableDNSIntegration bool `json:"enableDNSIntegration,omitempty"`

	// DNSAuthorityLossGracePeriod is how long Gateway DNS keeps the record set of
	// a hostname the Gateway still claims after Datum DNS loses authority for the
	// hostname's Domain.
	//
	// A Domain's nameservers are refreshed once a day, so one wrong answer from
	// the registry can take authority away for up to about 29 hours (a day plus
	// jitter). The record set is kept unchanged for this long, counted from the
	// first check that found no authority, and then deleted. Authority coming
	// back ends the wait; a hostname the Gateway no longer claims is deleted at
	// once. Zero deletes at the first check without authority.
	//
	// +default="48h"
	DNSAuthorityLossGracePeriod *metav1.Duration `json:"dnsAuthorityLossGracePeriod,omitempty"`

	// PreciseEndpointSliceMapping maps EndpointSlice changes to only the Gateways that use them.
	PreciseEndpointSliceMapping bool `json:"preciseEndpointSliceMapping,omitempty"`

	// DefaultListenerTLSSecretName, if provided, is the name of a
	// pre-provisioned TLS certificate secret to use for the default HTTPS
	// listener (named "default-https"). When set, this listener references
	// the shared secret instead of requesting an individual certificate
	// via cert-manager.
	//
	// The secret must exist in every downstream gateway namespace.
	DefaultListenerTLSSecretName string `json:"defaultListenerTLSSecretName,omitempty"`

	// MaxConcurrentReconciles is the maximum number of concurrent gateway
	// reconciliations. Higher values allow the controller to process gateways
	// across multiple projects in parallel.
	//
	// +default=5
	MaxConcurrentReconciles int `json:"maxConcurrentReconciles,omitempty"`

	// CertificateReissuance controls how the gateway controller handles
	// failed certificate issuance for custom hostnames. When a Certificate
	// is stuck in a failed state, the controller deletes and recreates it
	// to bypass cert-manager's exponential backoff. Kubernetes GC cascades
	// the deletion through the entire chain (CertificateRequest, Order,
	// Challenge, solver resources).
	CertificateReissuance CertificateReissuanceConfig `json:"certificateReissuance,omitempty"`

	// CertificateService hands certificate issuance for wildcard hostnames to
	// the Milo certificate service. When enabled, the gateway controller
	// requests a DNS-01 TLSCertificate in the project control plane for each
	// single-label wildcard listener and mirrors the issued Secret downstream.
	// Exact hostnames stay on cert-manager either way.
	CertificateService CertificateServiceConfig `json:"certificateService,omitempty"`
}

// +k8s:deepcopy-gen=true

// CertificateServiceConfig controls consumption of the Milo certificate
// service (certificates.miloapis.com).
type CertificateServiceConfig struct {
	// Enabled issues certificates for wildcard hostnames through upstream
	// TLSCertificates.
	//
	// Defaults to false.
	Enabled bool `json:"enabled,omitempty"`

	// KubeconfigPath reaches the cluster the certificate service runs on,
	// where it keeps each issued key pair. Empty means the cluster this
	// operator runs in.
	KubeconfigPath string `json:"kubeconfigPath,omitempty"`

	// SecretNamespace is the namespace on that cluster holding the issued key
	// pairs, each in a Secret named after its TLSCertificate's UID.
	//
	// +default="certificates-system"
	SecretNamespace string `json:"secretNamespace,omitempty"`

	// VerifyChain refuses issued material whose chain does not build to
	// TrustedRootsFile, or to the system roots when that is empty.
	//
	// Defaults to false.
	VerifyChain bool `json:"verifyChain,omitempty"`

	// TrustedRootsFile is a PEM bundle of the roots an issued chain must
	// build to when VerifyChain is set.
	TrustedRootsFile string `json:"trustedRootsFile,omitempty"`
}

// TrustedRoots returns the roots an issued chain must build to, or nil when
// chain verification is off or uses the system roots.
func (c *CertificateServiceConfig) TrustedRoots() (*x509.CertPool, error) {
	if !c.VerifyChain || c.TrustedRootsFile == "" {
		return nil, nil
	}
	data, err := os.ReadFile(c.TrustedRootsFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read trusted roots: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("trusted roots file %s holds no certificates", c.TrustedRootsFile)
	}
	return pool, nil
}

func SetDefaults_CertificateServiceConfig(obj *CertificateServiceConfig) {
	if obj.SecretNamespace == "" {
		obj.SecretNamespace = "certificates-system"
	}
}

// RestConfig returns the connection to the certificate service's cluster.
func (c *CertificateServiceConfig) RestConfig() (*rest.Config, error) {
	cfg, err := c.restConfig()
	if err != nil {
		return nil, err
	}
	cfg.Timeout = certificateServiceRequestTimeout
	return cfg, nil
}

// certificateServiceRequestTimeout bounds each read of the service cluster, so
// a hung connection there cannot stall a gateway reconcile.
const certificateServiceRequestTimeout = 10 * time.Second

func (c *CertificateServiceConfig) restConfig() (*rest.Config, error) {
	if c.KubeconfigPath != "" {
		return clientcmd.BuildConfigFromFlags("", c.KubeconfigPath)
	}
	if cfg, err := rest.InClusterConfig(); err == nil {
		return cfg, nil
	}
	return ctrl.GetConfig()
}

// +k8s:deepcopy-gen=true

// CertificateReissuanceConfig controls automatic recovery of failed certificate
// issuance by deleting and recreating stuck Certificates.
type CertificateReissuanceConfig struct {
	// RetryInterval is the minimum time to wait after a Certificate failure
	// before deleting it and recreating a fresh one. This prevents excessive
	// requests to the ACME provider when the underlying issue persists (e.g.
	// DNS not pointed to the Gateway).
	//
	// Defaults to 5m via GetRetryInterval().
	RetryInterval metav1.Duration `json:"retryInterval,omitempty"`

	// MaxRetries is the maximum number of times the gateway controller will
	// fast-track re-issuance of a failed Certificate before falling back to
	// cert-manager's built-in exponential backoff.
	//
	// +default=3
	MaxRetries int `json:"maxRetries,omitempty"`
}

// HasDefaultListenerTLSSecret returns true when a shared TLS certificate
// secret has been configured for default HTTPS listeners.
func (c *GatewayConfig) HasDefaultListenerTLSSecret() bool {
	return c.DefaultListenerTLSSecretName != ""
}

// AuthorityLossGracePeriod returns DNSAuthorityLossGracePeriod, or zero when it
// is unset, which keeps nothing.
func (c *GatewayConfig) AuthorityLossGracePeriod() time.Duration {
	if c.DNSAuthorityLossGracePeriod == nil {
		return 0
	}
	return c.DNSAuthorityLossGracePeriod.Duration
}

// ShouldDeleteErroredChallenges returns whether the operator should automatically
// delete errored ACME challenges. Defaults to true if not explicitly set.
func (c *GatewayConfig) ShouldDeleteErroredChallenges() bool {
	if c.DeleteErroredChallenges == nil {
		return true // default enabled
	}
	return *c.DeleteErroredChallenges
}

// GetRetryInterval returns the configured retry interval for certificate
// re-issuance, defaulting to 5 minutes.
func (c *CertificateReissuanceConfig) GetRetryInterval() time.Duration {
	if c.RetryInterval.Duration > 0 {
		return c.RetryInterval.Duration
	}
	return 5 * time.Minute
}

// GetMaxRetries returns the configured maximum number of fast-track
// re-issuance attempts, defaulting to 3.
func (c *CertificateReissuanceConfig) GetMaxRetries() int {
	if c.MaxRetries > 0 {
		return c.MaxRetries
	}
	return 3
}

func (c *GatewayConfig) GatewayDNSAddress(gateway *gatewayv1.Gateway) string {
	return c.GatewayDNSAddressForDomain(gateway, c.TargetDomain)
}

func (c *GatewayConfig) GatewayDNSAddressForDomain(gateway *gatewayv1.Gateway, domain string) string {
	seed := string(gateway.UID)
	suffix := fmt.Sprintf(".%s", domain)
	return words.WordsAndEntropy(suffix, seed)
}

// ManagedTargetDomains returns the current target domain followed by any
// legacy target domains, with empty and duplicate entries removed.
func (c *GatewayConfig) ManagedTargetDomains() []string {
	domains := make([]string, 0, len(c.LegacyTargetDomains)+1)
	for _, domain := range append([]string{c.TargetDomain}, c.LegacyTargetDomains...) {
		if domain == "" || slices.Contains(domains, domain) {
			continue
		}
		domains = append(domains, domain)
	}
	return domains
}

func (c *GatewayConfig) ConnectorTunnelListenerName() string {
	if c.ConnectorInternalListenerName == "" {
		return "connector-tunnel"
	}
	return c.ConnectorInternalListenerName
}

// +k8s:deepcopy-gen=true

type CorazaConfig struct {
	// Disable TrafficProtectionPolicy programming for Coraza.
	Disabled bool `json:"disabled"`

	// Globally unique ID for a dynamic library file.
	//
	// +default="coraza-waf"
	LibraryID string `json:"libraryID,omitempty"`

	// Path to the Coraza dynamic library file.
	//
	// +default="/opt/coraza-waf/coraza-waf.so"
	LibraryPath string `json:"libraryPath,omitempty"`

	// Name of the filter to use in Envoy listener configurations
	//
	// +default="coraza-waf"
	FilterName string `json:"filterName,omitempty"`

	// Globally unique name of the Coraza plugin.
	//
	// +default="coraza-waf"
	PluginName string `json:"pluginName,omitempty"`

	// Directives to define on listener filters.
	//
	// +default=[]
	ListenerDirectives []string `json:"listenerDirectives,omitempty"`

	// Base directives to define on route filter configs.
	//
	// +default=["Include @crs-setup-conf", "Include @recommended-conf"]
	RouteBaseDirectives []string `json:"routeBaseDirectives,omitempty"`

	// TraceRouteMetadataExtractor is a CEL expression used to extract metadata
	// stored in Envoy routes to inject into trace span attributes. MUST return
	// a map of string keys to values.
	TraceRouteMetadataExtractor string `json:"traceRouteMetadataExtractor,omitempty"`
}

// +k8s:deepcopy-gen=true

// DownstreamClientTrafficConfig holds the ClientTrafficPolicy fields the
// operator sets on each downstream gateway's HTTPS listeners.
//
// It carries settings of a listener's own connection manager only. Merged
// gateways share one socket per port, and a socket-wide setting such as a
// buffer limit or TCP keepalive takes one value for all of them, so a
// per-gateway value would be dropped without a status.
type DownstreamClientTrafficConfig struct {
	// HTTP2 sets the HTTP/2 windows and stream limits the edge offers clients.
	// Envoy Gateway's defaults apply when it is unset.
	// +optional
	HTTP2 *envoygatewayv1alpha1.HTTP2Settings `json:"http2,omitempty"`

	// HTTP3 turns on HTTP/3 for the listeners.
	// +optional
	HTTP3 *envoygatewayv1alpha1.HTTP3Settings `json:"http3,omitempty"`

	// ALPNProtocols lists the protocols offered in the TLS handshake. Listing h2
	// offers HTTP/2 on managed hostnames, where Envoy Gateway otherwise offers
	// only http/1.1.
	// +optional
	ALPNProtocols []envoygatewayv1alpha1.ALPNProtocol `json:"alpnProtocols,omitempty"`

	// ECDHCurves lists the key exchange groups the edge accepts, most preferred
	// first. Envoy picks the first one the client also supports. The list
	// replaces Envoy's default of X25519 and P-256, so a group left off it is
	// refused. Unset leaves the default.
	// +optional
	ECDHCurves []string `json:"ecdhCurves,omitempty"`
}

// IsEmpty reports whether nothing is set, so no policy is written.
func (c DownstreamClientTrafficConfig) IsEmpty() bool {
	return c.HTTP2 == nil && c.HTTP3 == nil && len(c.ALPNProtocols) == 0 && len(c.ECDHCurves) == 0
}

// knownECDHCurves are the group names Envoy's BoringSSL accepts. Envoy refuses
// a listener that names any other, and every tenant's HTTPS listener carries
// this list, so a typo would take all of them down.
var knownECDHCurves = []string{"X25519MLKEM768", "X25519", "P-256", "P-384", "P-521"}

// http2WindowMin and http2WindowMax bound an HTTP/2 window [bytes] as Envoy
// validates it (HTTP2ProtocolOptions, config/core/v3/protocol.proto). Envoy
// Gateway refuses a window outside them into the policy's status, which the
// operator does not read, and the edge keeps its defaults.
const (
	http2WindowMin = 65535
	http2WindowMax = 2147483647
)

// validate refuses an HTTP/2 window or ALPN protocol the edge would ignore
// without saying so, and an ECDH curve Envoy would refuse the listener for.
func (c DownstreamClientTrafficConfig) validate() error {
	tlsErr := errors.Join(validateALPNProtocols(c.ALPNProtocols), validateECDHCurves(c.ECDHCurves))
	if c.HTTP2 == nil {
		return tlsErr
	}
	return errors.Join(
		tlsErr,
		validateHTTP2Window("initialStreamWindowSize", c.HTTP2.InitialStreamWindowSize),
		validateHTTP2Window("initialConnectionWindowSize", c.HTTP2.InitialConnectionWindowSize),
	)
}

func validateALPNProtocols(protocols []envoygatewayv1alpha1.ALPNProtocol) error {
	for _, p := range protocols {
		switch p {
		case envoygatewayv1alpha1.HTTPProtocolVersion2,
			envoygatewayv1alpha1.HTTPProtocolVersion1_1,
			envoygatewayv1alpha1.HTTPProtocolVersion1_0:
		default:
			return fmt.Errorf("downstreamClientTraffic.alpnProtocols must each be h2, http/1.1 or http/1.0, got %q", p)
		}
	}
	return nil
}

func validateECDHCurves(curves []string) error {
	for i, curve := range curves {
		if !slices.Contains(knownECDHCurves, curve) {
			return fmt.Errorf("downstreamClientTraffic.ecdhCurves must each be one of %s, got %q",
				strings.Join(knownECDHCurves, ", "), curve)
		}
		if slices.Contains(curves[:i], curve) {
			return fmt.Errorf("downstreamClientTraffic.ecdhCurves lists %q twice", curve)
		}
	}
	return nil
}

func validateHTTP2Window(field string, size *resource.Quantity) error {
	if size == nil {
		return nil
	}
	if v, ok := size.AsInt64(); !ok || v < http2WindowMin || v > http2WindowMax {
		return fmt.Errorf("downstreamClientTraffic.http2.%s must be a whole number of bytes from %d to %d, got %s",
			field, http2WindowMin, http2WindowMax, size.String())
	}
	return nil
}

// BackendConnectionDefaultsConfig sets keepalive, idle timeout and retry
// defaults on VPC backends so an instance restart does not leave stale pooled
// connections returning 503s. Only fields nothing else set are filled in, and a
// zero value uses the default named on the field.
type BackendConnectionDefaultsConfig struct {
	// Enabled toggles the defaults. Off by default.
	Enabled bool `json:"enabled,omitempty"`

	// KeepaliveIdleTime is the idle time before the first probe. Defaults to 10s.
	KeepaliveIdleTime metav1.Duration `json:"keepaliveIdleTime,omitempty"`

	// KeepaliveInterval is the time between probes. Defaults to 5s.
	KeepaliveInterval metav1.Duration `json:"keepaliveInterval,omitempty"`

	// KeepaliveProbes is how many unanswered probes close a connection. Defaults to 3.
	KeepaliveProbes uint32 `json:"keepaliveProbes,omitempty"`

	// UpstreamIdleTimeout closes a pooled upstream connection idle this long.
	// Defaults to 60s.
	UpstreamIdleTimeout metav1.Duration `json:"upstreamIdleTimeout,omitempty"`

	// RetryCount is how many times a GET, HEAD or OPTIONS request is retried
	// after a reset, a connect failure or a 408. Defaults to 1.
	RetryCount uint32 `json:"retryCount,omitempty"`
}

// +k8s:deepcopy-gen=true

// ErrorPageConfig configures the branded data-plane error page. When enabled,
// the extension server attaches an Envoy local_reply_config to every
// customer-facing HCM so edge-generated 5xx responses render a branded HTML
// page instead of a raw body like "no healthy upstream".
//
// The page content is sourced from BodyPath (a mounted ConfigMap) when present
// and readable, otherwise from the page compiled into the operator image. A
// missing or unreadable override never fails startup and never blocks xDS — it
// falls back to the embedded default.
type ErrorPageConfig struct {
	// Enabled toggles branded error-page injection. Defaults to false; the
	// extension server only attaches local_reply_config when this is true.
	Enabled bool `json:"enabled,omitempty"`

	// BodyPath is an optional path to a file (typically a mounted ConfigMap key)
	// containing the branded HTML. When empty, unreadable, or empty-on-disk, the
	// embedded default page is used instead.
	BodyPath string `json:"bodyPath,omitempty"`

	// OfflineBodyPath is an optional path to a file containing the HTML served
	// when the edge had no healthy upstream to send the request to — a
	// NetworkService with no serving members, for example. Same sourcing rules
	// as BodyPath: empty, unreadable, or empty-on-disk falls back to the
	// embedded offline page, which in turn falls back to the generic page.
	OfflineBodyPath string `json:"offlineBodyPath,omitempty"`

	// MinStatusCode is the inclusive lower bound for response status codes that
	// receive the branded body. The original status code is always preserved.
	//
	// +default=500
	MinStatusCode uint32 `json:"minStatusCode,omitempty"`

	// RuntimeKey is the Envoy runtime key gating the branded reply, allowing it
	// to be disabled at runtime without a redeploy.
	//
	// +default="local_reply_5xx"
	RuntimeKey string `json:"runtimeKey,omitempty"`

	// ContentType is the Content-Type set on the branded response body.
	//
	// +default="text/html; charset=UTF-8"
	ContentType string `json:"contentType,omitempty"`
}

// +k8s:deepcopy-gen=true

type ExtensionAPIValidationOptions struct {
	// BackendTrafficPolicies specifies validation options for BackendTrafficPolicy resources.
	BackendTrafficPolicies BackendTrafficPolicyValidationOptions `json:"backendTrafficPolicies"`

	// HTTPRouteFilters specifies validation options for HTTPRouteFilter resources.
	HTTPRouteFilters HTTPRouteFilterValidationOptions `json:"httpRouteFilters"`

	// SecurityPolicies specifies validation options for SecurityPolicy resources.
	SecurityPolicies SecurityPolicyValidationOptions `json:"securityPolicies"`
}

// +k8s:deepcopy-gen=true

type HTTPRouteValidationOptions struct {
	// AllowServiceBackends enables referencing core/v1 Services directly from
	// HTTPRoute backendRefs. This is disabled by default as the operator is
	// typically deployed against a Datum control plane, which does not have the
	// Service type registered. Primarily useful for conformance-style testing
	// where upstream manifests rely on Services.
	AllowServiceBackends bool `json:"allowServiceBackends,omitempty"`
}

// +k8s:deepcopy-gen=true

type BackendTrafficPolicyValidationOptions struct {
	ClusterSettings ClusterSettingsValidationOptions
}

// +k8s:deepcopy-gen=true

type ClusterSettingsValidationOptions struct {
	// Minimum amount for the total number of unacknowledged probes to send before
	// deciding the connection is dead.
	//
	// +default=9
	TCPKeepaliveMinProbes uint32

	// Minimum amount for the duration a connection needs to be idle before
	// keep-alive probes start being sent.
	//
	// +default="5m"
	TCPKeepaliveMinIdleTime *metav1.Duration

	// Minimum amount for the duration between keep-alive probes.
	//
	// +default="30s"
	TCPKeepaliveMinInterval *metav1.Duration

	// Maximum time allowed for a connection timeout
	//
	// +default="10s"
	TCPMaxConnectionTimeout *metav1.Duration

	// Maximum amount for the duration a connection can be idle.
	//
	// +default="1h"
	HTTPMaxConnectionIdleTimeout *metav1.Duration

	// Maximum amount for the duration of a connection.
	//
	// +default="1h"
	HTTPMaxConnectionDuration *metav1.Duration

	// Maximum amount for the duration until an entire request is received by the
	// upstream. It also caps the request and backendRequest timeouts on
	// HTTPProxy rules.
	//
	// It must be at least the HTTPProxy default request timeout of one hour, or
	// the operator refuses to start. Lowering it marks every stored HTTPProxy
	// with a rule timeout above the new value Accepted=False with reason
	// Invalid on its next reconcile, and that proxy is not programmed until its
	// timeout is lowered.
	//
	// +default="1h"
	HTTPMaxRequestTimeout *metav1.Duration

	// Maximum size for upstream connection buffers
	//
	// +default="512Ki"
	ConnectionMaxBufferLimit *resource.Quantity

	// Minimum amount for the duration between DNS refreshes.
	//
	// +default="30s"
	DNSMinRefreshRate *metav1.Duration

	// Maximum size for the initial stream window size for HTTP/2 connections.
	//
	// +default="64Ki"
	HTTP2MaxInitialStreamWindowSize *resource.Quantity

	// Maximum size for the initial connection window size for HTTP/2 connections.
	//
	// +default="1Mi"
	HTTP2MaxInitialConnectionWindowSize *resource.Quantity

	// Maximum number of concurrent streams for HTTP/2 connections.
	//
	// +default=1024
	HTTP2MaxConcurrentStreams uint32

	// Minimum duration a host must stay ejected under passive health checks.
	//
	// +default="1s"
	HealthCheckMinBaseEjectionTime *metav1.Duration

	// Minimum interval between passive health check evaluations.
	//
	// +default="1s"
	HealthCheckMinInterval *metav1.Duration
}

type HTTPRouteFilterValidationOptions struct {
	// MaxInlineBodySize is the maximum allowed size for an inline body in a
	// direct response filter.
	//
	// +default=1024
	MaxInlineBodySize int
}

// +k8s:deepcopy-gen=true

type SecurityPolicyValidationOptions struct {
	// APIKeyAuth specifies validation options for API key authentication
	APIKeyAuth APIKeyAuthValidationOptions

	// CORS specifies validation options for CORS
	CORS CORSValidationOptions

	// JWTProvider specifies validation options for JWT providers
	JWTProvider JWTProviderValidationOptions

	// OIDC specifies validation options for OIDC
	OIDC OIDCValidationOptions

	// Authorization specifies validation options for authorization
	Authorization AuthorizationValidationOptions

	// ClusterSettings specifies validation options for cluster settings used
	// within security policies.
	ClusterSettings ClusterSettingsValidationOptions
}

type APIKeyAuthValidationOptions struct {
	// MaxCredentialRefs is the maximum number of credential references per
	// SecurityPolicy.
	//
	// +default=5
	MaxCredentialRefs int

	// MaxExtractFrom is the maximum number of extractFrom entries per SecurityPolicy
	//
	// +default=5
	MaxExtractFrom int

	// MaxExtractFromFieldLength is the maximum length of each field in an
	// extractFrom entry.
	//
	// +default=10
	MaxExtractFromFieldLength int

	// MaxForwardClientIDHeaderLength is the maximum length for the name of the
	// header to use when forwarding the client identity to the upstream service.
	//
	// +default=256
	MaxForwardClientIDHeaderLength int
}

type CORSValidationOptions struct {
	// MaxFieldLength is the maximum length for each field in a CORS policy.
	//
	// +default=10
	MaxFieldLength int
}

type JWTProviderValidationOptions struct {
	// MaxClaimToHeaders is the maximum number of claim to header mappings per
	// JWT provider.
	//
	// +default=5
	MaxClaimToHeaders int

	// MaxExtractorLength is the maximum length of each extractor field.
	//
	// +default=5
	MaxExtractorLength int
}

// +k8s:deepcopy-gen=true

type OIDCValidationOptions struct {
	// MaxScopes is the maximum number of scopes per OIDC configuration.
	//
	// +default=5
	MaxScopes int

	// MaxResources is the maximum number of resources per OIDC configuration.
	//
	// +default=5
	MaxResources int

	// MinRefreshTokenTTL is the minimum allowed TTL for refresh tokens.
	//
	// +default="5m"
	MinRefreshTokenTTL *metav1.Duration
}

type AuthorizationValidationOptions struct {
	// MaxRules is the maximum number of authorization rules per SecurityPolicy.
	//
	// +default=20
	MaxRules int

	// MaxClientCIDRs is the maximum number of client CIDRs per authorization rule.
	//
	// +default=5
	MaxClientCIDRs int
}

// +k8s:deepcopy-gen=true

type GatewayResourceReplicatorConfig struct {
	// Resources lists the upstream resource types that should be mirrored into
	// the downstream control plane.
	Resources []ReplicatedResourceConfig `json:"resources"`
}

// +k8s:deepcopy-gen=true

type ReplicatedResourceConfig struct {
	// Group is the API group of the upstream resource to replicate.
	Group string `json:"group"`

	// Version is the API version of the upstream resource to replicate.
	Version string `json:"version"`

	// Kind is the API kind of the upstream resource to replicate.
	Kind string `json:"kind"`

	// LabelSelector limits which upstream objects are replicated in the
	// downstream control plane.
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`
}

// +k8s:deepcopy-gen=true

type HTTPProxyConfig struct {
	// GatewayClassName specifies which GatewayClass to use when programming the
	// underlying Gateway for an HTTPProxy.
	// +default="datum-external-global-proxy"
	GatewayClassName gatewayv1.ObjectName `json:"gatewayClassName"`

	// MaxConcurrentReconciles is the maximum number of concurrent HTTPProxy
	// reconciliations. Higher values allow the controller to process
	// HTTPProxies across multiple projects in parallel.
	//
	// +default=5
	MaxConcurrentReconciles int `json:"maxConcurrentReconciles,omitempty"`

	// RecentUnprogrammedWindow is how long after an HTTPProxy stops being
	// Programmed it still counts in the recent unprogrammed metrics. A proxy
	// that stays unprogrammed longer drops out of those series and remains in
	// the all-time unprogrammed series.
	//
	// +default="24h"
	RecentUnprogrammedWindow *metav1.Duration `json:"recentUnprogrammedWindow"`
}

// +k8s:deepcopy-gen=true

type CustomHostnameAllowListEntry struct {
	// ClusterName is the name of the cluster that the hostname suffixes apply to.
	ClusterName string `json:"clusterName"`

	// Suffixes is a list of allowed hostname suffixes for the cluster.
	Suffixes []string `json:"suffixes"`
}

func SetDefaults_GatewayConfig(obj *GatewayConfig) {
	if obj.ControllerName == "" {
		obj.ControllerName = gatewayv1.GatewayController("gateway.networking.datumapis.com/external-global-proxy-controller")
	}

	if obj.IPFamilies == nil {
		obj.IPFamilies = []networkingv1alpha.IPFamily{
			networkingv1alpha.IPv4Protocol,
			networkingv1alpha.IPv6Protocol,
		}
	}
}

func SetDefaults_GatewayResourceReplicatorConfig(obj *GatewayResourceReplicatorConfig) {
	if len(obj.Resources) > 0 {
		return
	}

	obj.Resources = []ReplicatedResourceConfig{
		{Group: "", Version: "v1", Kind: "ConfigMap", LabelSelector: &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      "networking.datumapis.com/gateway-sync",
					Operator: metav1.LabelSelectorOpExists,
				},
			},
		}},
		{Group: "", Version: "v1", Kind: "Secret", LabelSelector: &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      "networking.datumapis.com/gateway-sync",
					Operator: metav1.LabelSelectorOpExists,
				},
			},
		}},
		{Group: envoyGatewayGroup, Version: envoyGatewayAlpha1Version, Kind: "Backend"},
		{Group: envoyGatewayGroup, Version: envoyGatewayAlpha1Version, Kind: "BackendTrafficPolicy"},
		{Group: envoyGatewayGroup, Version: envoyGatewayAlpha1Version, Kind: "SecurityPolicy"},
		{Group: envoyGatewayGroup, Version: envoyGatewayAlpha1Version, Kind: "HTTPRouteFilter"},
		// Propagate v1alpha3 until v1 is supported by Envoy Gateway
		{Group: "gateway.networking.k8s.io", Version: "v1alpha3", Kind: "BackendTLSPolicy"},
		// Policy types propagated to the downstream edge cluster so the
		// extension server can read them without reaching into upstream project
		// control planes.
		{Group: networkingDatumAPIsGroup, Version: "v1alpha", Kind: "TrafficProtectionPolicy"},
		{Group: networkingDatumAPIsGroup, Version: "v1alpha", Kind: "HTTPProxy"},
		// Connector is propagated with status mirrored downstream so the
		// extension server can check tunnel liveness (Status.Conditions[Ready]).
		{Group: networkingDatumAPIsGroup, Version: "v1alpha1", Kind: "Connector"},
		// A network's presence in a location and the range that location is
		// addressed from. Written in the project control plane, read at the cell
		// serving the location.
		{Group: networkingDatumAPIsGroup, Version: "v1alpha", Kind: "NetworkContext"},
		{Group: networkingDatumAPIsGroup, Version: "v1alpha", Kind: "Subnet"},
		// The network itself, so what allocates its identity on the fabric can
		// be driven by the network and tell a deleted one from one required
		// nowhere. Read on the hub; not carried on to a cell.
		{Group: networkingDatumAPIsGroup, Version: "v1alpha", Kind: "Network"},
	}
}

func (c *GatewayConfig) IPv4Enabled() bool {
	return slices.Contains(c.IPFamilies, networkingv1alpha.IPv4Protocol)
}

func (c *GatewayConfig) IPv6Enabled() bool {
	return slices.Contains(c.IPFamilies, networkingv1alpha.IPv6Protocol)
}

// +k8s:deepcopy-gen=true

type DiscoveryConfig struct {
	// Mode is the mode that the operator should use to discover clusters.
	//
	// Defaults to "single"
	Mode multiclusterproviders.Provider `json:"mode"`

	// InternalServiceDiscovery will result in the operator to connect to internal
	// service addresses for projects.
	InternalServiceDiscovery bool `json:"internalServiceDiscovery"`

	// DiscoveryKubeconfigPath is the path to the kubeconfig file to use for
	// project discovery. When not provided, the operator will use the in-cluster
	// config.
	DiscoveryKubeconfigPath string `json:"discoveryKubeconfigPath"`

	// ProjectKubeconfigPath is the path to the kubeconfig file to use as a
	// template when connecting to project control planes. When not provided,
	// the operator will use the in-cluster config.
	ProjectKubeconfigPath string `json:"projectKubeconfigPath"`
}

func SetDefaults_DiscoveryConfig(obj *DiscoveryConfig) {
	if obj.Mode == "" {
		obj.Mode = multiclusterproviders.ProviderSingle
	}
}

func (c *DiscoveryConfig) DiscoveryRestConfig() (*rest.Config, error) {
	if c.DiscoveryKubeconfigPath == "" {
		return ctrl.GetConfig()
	}

	return clientcmd.BuildConfigFromFlags("", c.DiscoveryKubeconfigPath)
}

func (c *DiscoveryConfig) ProjectRestConfig() (*rest.Config, error) {
	if c.ProjectKubeconfigPath == "" {
		return ctrl.GetConfig()
	}

	return clientcmd.BuildConfigFromFlags("", c.ProjectKubeconfigPath)
}

// Validate returns a non-nil error if the loaded configuration violates a
// known invariant. New cross-field rules should land here as the
// codebase grows; today only Connector.Iroh is checked.
func (c *NetworkServicesOperator) Validate() error {
	if err := c.Connector.Iroh.validate(); err != nil {
		return fmt.Errorf("connector.iroh: %w", err)
	}
	if _, err := connectorbinding.ParseMode(string(c.Connector.KeyBinding)); err != nil {
		return fmt.Errorf("connector.keyBinding: %w", err)
	}
	if err := c.Gateway.validate(); err != nil {
		return fmt.Errorf("gateway: %w", err)
	}
	if err := c.NetworkPresence.validate(); err != nil {
		return fmt.Errorf("networkPresence: %w", err)
	}
	if err := c.InternalDNS.validate(); err != nil {
		return fmt.Errorf("internalDNS: %w", err)
	}
	if err := c.NetworkEgress.validate(); err != nil {
		return fmt.Errorf("networkEgress: %w", err)
	}
	if err := c.DownstreamResourceManagement.validate(); err != nil {
		return fmt.Errorf("downstreamResourceManagement: %w", err)
	}
	if err := c.HTTPProxy.validate(); err != nil {
		return fmt.Errorf("httpProxy: %w", err)
	}
	return nil
}

func (c *HTTPProxyConfig) validate() error {
	if c.RecentUnprogrammedWindow != nil && c.RecentUnprogrammedWindow.Duration <= 0 {
		return fmt.Errorf("recentUnprogrammedWindow must be positive, got %s", c.RecentUnprogrammedWindow.Duration)
	}
	return nil
}

func (c *GatewayConfig) validate() error {
	errs := c.legacyTargetDomainErrors()
	if c.CertificateService.Enabled && c.DisableHostnameVerification {
		errs = append(errs, errors.New("certificateService.enabled requires hostname verification: the certificate service issues for any hostname it is handed"))
	}
	if c.CertificateService.Enabled && strings.TrimSpace(c.CertificateService.SecretNamespace) == "" {
		errs = append(errs, errors.New("certificateService.secretNamespace is required when certificateService.enabled"))
	}
	if c.CertificateService.TrustedRootsFile != "" && !c.CertificateService.VerifyChain {
		errs = append(errs, errors.New("certificateService.trustedRootsFile requires certificateService.verifyChain"))
	}
	errs = append(errs, c.validateAuthorityLossGracePeriod())
	errs = append(errs, c.DownstreamClientTraffic.validate())
	errs = append(errs, c.validateHTTPMaxRequestTimeout())
	return errors.Join(errs...)
}

func (c *GatewayConfig) validateHTTPMaxRequestTimeout() error {
	max := c.ExtensionAPIValidationOptions.BackendTrafficPolicies.ClusterSettings.HTTPMaxRequestTimeout
	if max == nil {
		return nil
	}
	floor, err := time.ParseDuration(networkingv1alpha.HTTPProxyDefaultRequestTimeout)
	if err != nil {
		return err
	}
	if max.Duration < floor {
		return fmt.Errorf("extensionAPIValidationOptions.backendTrafficPolicies.clusterSettings.httpMaxRequestTimeout %s is below the HTTPProxy request timeout default of %s, which every proxy without a timeout of its own carries", max.Duration, networkingv1alpha.HTTPProxyDefaultRequestTimeout)
	}
	return nil
}

// validateAuthorityLossGracePeriod refuses a negative period, which would turn the hold off without saying so;
// zero is the documented way to turn it off.
func (c *GatewayConfig) validateAuthorityLossGracePeriod() error {
	if c.DNSAuthorityLossGracePeriod != nil && c.DNSAuthorityLossGracePeriod.Duration < 0 {
		return errors.New("dnsAuthorityLossGracePeriod must not be negative")
	}
	return nil
}

// legacyTargetDomainErrors names each legacyTargetDomains entry that is empty,
// not a bare domain, the targetDomain itself, or a duplicate.
func (c *GatewayConfig) legacyTargetDomainErrors() []error {
	var errs []error
	seen := make([]string, 0, len(c.LegacyTargetDomains))
	for i, domain := range c.LegacyTargetDomains {
		switch {
		case strings.TrimSpace(domain) == "":
			errs = append(errs, fmt.Errorf("legacyTargetDomains[%d] must not be empty", i))
		case domain != strings.TrimSpace(domain) || strings.HasPrefix(domain, "."):
			errs = append(errs, fmt.Errorf("legacyTargetDomains[%d] must be a bare domain, got %q", i, domain))
		case domain == c.TargetDomain:
			errs = append(errs, fmt.Errorf("legacyTargetDomains[%d] must not repeat targetDomain %q", i, domain))
		case slices.Contains(seen, domain):
			errs = append(errs, fmt.Errorf("legacyTargetDomains[%d] is a duplicate entry %q", i, domain))
		}
		seen = append(seen, domain)
	}
	return errs
}

func (c *IrohConnectorConfig) validate() error {
	if !c.DNSEnabled {
		return nil
	}
	var errs []error
	if c.DNSZoneRef.Name == "" {
		errs = append(errs, errors.New("dnsZoneRef.name is required when dnsEnabled is true"))
	}
	if c.DNSZoneRef.Namespace == "" {
		errs = append(errs, errors.New("dnsZoneRef.namespace is required when dnsEnabled is true"))
	}
	return errors.Join(errs...)
}
