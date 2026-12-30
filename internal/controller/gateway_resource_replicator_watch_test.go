// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	envoygatewayv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	networkingv1alpha1 "go.datum.net/network-services-operator/api/v1alpha1"
	"go.datum.net/network-services-operator/internal/config"
)

func TestReplicatorSharesTheTypedInformerOfAProject(t *testing.T) {
	httpProxyGVK := networkingv1alpha.GroupVersion.WithKind(KindHTTPProxy)

	project := startReplicatorOnAProject(t, httpProxyGVK, func(mgr mcmanager.Manager) error {
		return mcbuilder.ControllerManagedBy(mgr).
			For(&networkingv1alpha.HTTPProxy{}).
			Named("typed-httpproxy").
			Complete(mcreconcile.Func(func(context.Context, mcreconcile.Request) (reconcile.Result, error) {
				return reconcile.Result{}, nil
			}))
	})

	informers := map[cache.Informer][]string{}
	for _, request := range project.waitForInformers(t, httpProxyGVK, 2) {
		informers[request.informer] = append(informers[request.informer], fmt.Sprintf("%T", request.obj))
	}
	assert.Len(t, informers, 1,
		"the project's cache gave the typed controller and the replicator %d HTTPProxy informers, by the types they asked with: %v",
		len(informers), informers)
}

func TestReplicatorWatchesAKindNoControllerTypesAsUnstructured(t *testing.T) {
	configMapGVK := corev1.SchemeGroupVersion.WithKind("ConfigMap")

	project := startReplicatorOnAProject(t, configMapGVK)

	for _, request := range project.waitForInformers(t, configMapGVK, 1) {
		assert.IsType(t, &unstructured.Unstructured{}, request.obj,
			"the replicator asked the project for a ConfigMap informer of another type")
	}
}

func TestALateSecretGetsTheSyncLabelOfItsSecurityPolicy(t *testing.T) {
	plane := sharedPlanes(t)[0]
	crd := filepath.Join(envoyGatewayCRDDir, "gateway.envoyproxy.io_securitypolicies.yaml")
	_, err := envtest.InstallCRDs(plane.config, envtest.CRDInstallOptions{Paths: []string{crd}, ErrorIfPathMissing: true})
	require.NoError(t, err)
	project := startReplicatorOnAProject(t, testGVK)
	for _, request := range project.waitForInformers(t, secretGVK, 1) {
		assert.IsType(t, &corev1.Secret{}, request.obj, "the replicator reads the Secret from another informer than it watches")
	}

	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: scenarioSuffix(t)}}
	require.NoError(t, plane.client.Create(ctx, ns))
	require.NoError(t, plane.client.Create(ctx, newUnstructuredObject(ns.Name, "login", nil, map[string]any{
		"targetRefs": []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "name": "web"}},
		"basicAuth":  map[string]any{"users": map[string]any{"name": "login"}},
	})))
	require.Eventually(t, func() bool {
		return plane.client.Get(ctx, client.ObjectKey{Namespace: "ns-" + string(ns.UID), Name: "login"}, newUnstructuredForGVK(testGVK)) == nil
	}, 30*time.Second, 250*time.Millisecond, "the policy was not written downstream")

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "login"}}
	require.NoError(t, plane.client.Create(ctx, secret))
	require.Eventually(t, func() bool {
		return plane.client.Get(ctx, client.ObjectKeyFromObject(secret), secret) == nil && metav1.HasLabel(secret.ObjectMeta, gatewaySyncLabel)
	}, 10*time.Second, 250*time.Millisecond, "the Secret did not get the gateway-sync label")
}

func TestSharedTypedInformersAreDefaultReplicatedKindsOfTheirOwnType(t *testing.T) {
	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, networkingv1alpha.AddToScheme(testScheme))
	require.NoError(t, networkingv1alpha1.AddToScheme(testScheme))
	require.NoError(t, envoygatewayv1alpha1.AddToScheme(testScheme))

	var defaults config.GatewayResourceReplicatorConfig
	config.SetDefaults_GatewayResourceReplicatorConfig(&defaults)
	replicated := map[schema.GroupVersionKind]bool{}
	for _, resource := range defaults.Resources {
		replicated[schema.GroupVersionKind{Group: resource.Group, Version: resource.Version, Kind: resource.Kind}] = true
	}

	for gvk, newTyped := range sharedTypedInformers {
		assert.True(t, replicated[gvk], "%s is not a kind the replicator replicates by default", gvk)
		got, err := apiutil.GVKForObject(newTyped(), testScheme)
		require.NoError(t, err)
		assert.Equal(t, gvk, got)
	}
}

func startReplicatorOnAProject(
	t *testing.T,
	gvk schema.GroupVersionKind,
	setups ...func(mcmanager.Manager) error,
) *clusterRecordingInformers {
	t.Helper()
	cfg := sharedPlanes(t)[0].config

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, networkingv1alpha.AddToScheme(testScheme))

	provider := &staticProvider{clusters: map[string]cluster.Cluster{}}
	mgr, err := mcmanager.New(cfg, provider, ctrl.Options{
		Scheme:     testScheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: ctrlconfig.Controller{SkipNameValidation: ptr.To(true)},
	})
	require.NoError(t, err)

	project := &clusterRecordingInformers{Cluster: mgr.GetLocalManager(), stopped: make(chan error, 1)}
	provider.clusters["project"] = project

	replicator := &GatewayResourceReplicatorReconciler{
		Config: config.NetworkServicesOperator{
			Gateway: config.GatewayConfig{
				ControllerName: testControllerName,
				ResourceReplicator: config.GatewayResourceReplicatorConfig{
					Resources: []config.ReplicatedResourceConfig{
						{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind},
					},
				},
			},
		},
		DownstreamCluster: mgr.GetLocalManager(),
	}
	require.NoError(t, replicator.SetupWithManager(mgr))
	for _, setup := range setups {
		require.NoError(t, setup(mgr))
	}
	require.NoError(t, mgr.Engage(ctx, "project", project))

	go func() { project.stopped <- mgr.Start(ctx) }()

	return project
}

type informerRequest struct {
	obj      client.Object
	gvk      schema.GroupVersionKind
	informer cache.Informer
}

type clusterRecordingInformers struct {
	cluster.Cluster

	stopped chan error

	mu       sync.Mutex
	requests []informerRequest
}

func (c *clusterRecordingInformers) GetCache() cache.Cache {
	return &cacheRecordingInformers{Cache: c.Cluster.GetCache(), cluster: c}
}

func (c *clusterRecordingInformers) requested(gvk schema.GroupVersionKind) []informerRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []informerRequest
	for _, request := range c.requests {
		if request.gvk == gvk {
			out = append(out, request)
		}
	}
	return out
}

func (c *clusterRecordingInformers) waitForInformers(t *testing.T, gvk schema.GroupVersionKind, n int) []informerRequest {
	t.Helper()
	deadline := time.After(60 * time.Second)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		if requests := c.requested(gvk); len(requests) >= n {
			return requests
		}
		select {
		case err := <-c.stopped:
			t.Fatalf("the manager stopped before %d %s informers were asked for: %v", n, gvk.Kind, err)
		case <-deadline:
			t.Fatalf("%d of %d %s informers asked for in a minute", len(c.requested(gvk)), n, gvk.Kind)
		case <-tick.C:
		}
	}
}

type cacheRecordingInformers struct {
	cache.Cache
	cluster *clusterRecordingInformers
}

func (c *cacheRecordingInformers) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	informer, err := c.Cache.GetInformer(ctx, obj, opts...)
	if err != nil {
		return informer, err
	}
	if gvk, gvkErr := apiutil.GVKForObject(obj, c.cluster.GetScheme()); gvkErr == nil {
		c.cluster.mu.Lock()
		c.cluster.requests = append(c.cluster.requests, informerRequest{obj: obj, gvk: gvk, informer: informer})
		c.cluster.mu.Unlock()
	}
	return informer, nil
}
