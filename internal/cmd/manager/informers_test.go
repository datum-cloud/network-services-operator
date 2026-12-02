// SPDX-License-Identifier: AGPL-3.0-only

package managercmd

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"go.datum.net/network-services-operator/internal/config"
	"go.datum.net/network-services-operator/internal/controller"
)

func TestEachReplicatedKindHasOneInformerInAProject(t *testing.T) {
	var serverConfig config.NetworkServicesOperator
	config.SetObjectDefaults_NetworkServicesOperator(&serverConfig)
	serverConfig.Gateway.Coraza.Disabled = false
	serverConfig.Gateway.EnableDownstreamCertificateSolver = true
	serverConfig.Gateway.DeleteErroredChallenges = ptr.To(true)
	serverConfig.Connector.Iroh.DNSEnabled = true
	serverConfig.InternalDNS.Enabled = true

	project := &recordingCache{}
	requested := startControllersOnAProject(t, serverConfig, project)

	for _, resource := range serverConfig.Gateway.ResourceReplicator.Resources {
		gvk := schema.GroupVersionKind{Group: resource.Group, Version: resource.Version, Kind: resource.Kind}
		switch types := requested[gvk]; len(types) {
		case 0:
			t.Errorf("no controller asked a project for a %s informer", gvk.Kind)
		case 1:
		default:
			t.Errorf("%s has %d informers in a project, one for each type it is watched as: %v", gvk.Kind, len(types), types)
		}
	}
}

func startControllersOnAProject(
	t *testing.T,
	serverConfig config.NetworkServicesOperator,
	project *recordingCache,
) map[schema.GroupVersionKind][]string {
	t.Helper()
	cfg := &rest.Config{Host: "https://127.0.0.1:1"}
	options := ctrl.Options{
		Scheme:                 scheme,
		NewCache:               newFakeCacheFor,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: ptr.To(true)},
	}
	newCluster := func() cluster.Cluster {
		cl, err := cluster.New(cfg, func(o *cluster.Options) {
			o.Scheme = scheme
			o.NewCache = newFakeCacheFor
		})
		if err != nil {
			t.Fatal(err)
		}
		return cl
	}
	newManager := func() manager.Manager {
		mgr, err := manager.New(cfg, options)
		if err != nil {
			t.Fatal(err)
		}
		return mgr
	}

	projectCluster, err := cluster.New(cfg, func(o *cluster.Options) {
		o.Scheme = scheme
		o.NewCache = func(*rest.Config, cache.Options) (cache.Cache, error) {
			project.Cache = newFakeCache()
			return project, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	mgr, err := mcmanager.New(cfg, &oneProject{cluster: projectCluster}, options)
	if err != nil {
		t.Fatal(err)
	}
	deps := controllerDeps{
		downstreamCluster: newCluster(),
		federationManager: newManager(),
		singletonManager:  newManager(),
		irohDownstream:    newCluster(),
		projectIdentities: &controller.APIProjectIdentityResolver{},
	}
	if _, err := setupControllers(mgr, serverConfig, deps); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := mgr.Engage(ctx, "project", projectCluster); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()

	return project.settled(t, stopped)
}

type oneProject struct {
	cluster cluster.Cluster
}

func (p *oneProject) Get(_ context.Context, name multicluster.ClusterName) (cluster.Cluster, error) {
	if name == "project" {
		return p.cluster, nil
	}
	return nil, fmt.Errorf("cluster %q not found", name)
}

func (p *oneProject) IndexField(context.Context, client.Object, string, client.IndexerFunc) error {
	return nil
}

type fakeCache struct {
	*informertest.FakeInformers

	mu sync.Mutex
}

func newFakeCache() *fakeCache {
	return &fakeCache{FakeInformers: &informertest.FakeInformers{Scheme: scheme}}
}

var newFakeCacheFor cache.NewCacheFunc = func(*rest.Config, cache.Options) (cache.Cache, error) {
	return newFakeCache(), nil
}

func (c *fakeCache) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.FakeInformers.GetInformer(ctx, obj, opts...)
}

func (c *fakeCache) GetInformerForKind(ctx context.Context, gvk schema.GroupVersionKind, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.FakeInformers.GetInformerForKind(ctx, gvk, opts...)
}

type recordingCache struct {
	cache.Cache

	mu        sync.Mutex
	requested map[schema.GroupVersionKind][]string
}

func (c *recordingCache) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gvk, err := apiutil.GVKForObject(obj, scheme); err == nil {
		if c.requested == nil {
			c.requested = map[schema.GroupVersionKind][]string{}
		}
		if typeName := fmt.Sprintf("%T", obj); !slices.Contains(c.requested[gvk], typeName) {
			c.requested[gvk] = append(c.requested[gvk], typeName)
		}
	}
	return c.Cache.GetInformer(ctx, obj, opts...)
}

func (c *recordingCache) snapshot() (map[schema.GroupVersionKind][]string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[schema.GroupVersionKind][]string{}
	count := 0
	for gvk, types := range c.requested {
		out[gvk] = slices.Clone(types)
		count += len(types)
	}
	return out, count
}

func (c *recordingCache) settled(t *testing.T, stopped <-chan error) map[schema.GroupVersionKind][]string {
	t.Helper()
	deadline := time.After(time.Minute)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	last := -1
	for {
		select {
		case err := <-stopped:
			t.Fatalf("the manager stopped: %v", err)
		case <-deadline:
			t.Fatal("the informers asked for in a project did not settle in a minute")
		case <-tick.C:
			requested, count := c.snapshot()
			if count > 0 && count == last {
				return requested
			}
			last = count
		}
	}
}
