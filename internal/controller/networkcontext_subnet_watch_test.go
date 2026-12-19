// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
)

func (s *networkContextScenario) runContexts() {
	s.t.Helper()
	provider := &staticProvider{clusters: map[string]cluster.Cluster{}}
	options := processOptions(s.client.Scheme())
	options.Cache = cache.Options{DefaultNamespaces: map[string]cache.Config{s.namespace: {}}}
	mgr, err := mcmanager.New(sharedPlanes(s.t)[0].config, provider, options)
	require.NoError(s.t, err)
	const clusterName = "project"
	provider.clusters[clusterName] = mgr.GetLocalManager()

	require.NoError(s.t, s.reconciler.SetupWithManager(mgr))
	runProcess(s.t, s.ctx, func(ctx context.Context) error {
		if err := mgr.Engage(ctx, clusterName, mgr.GetLocalManager()); err != nil {
			return err
		}
		return mgr.Start(ctx)
	})
}

func (s *networkContextScenario) conditions() []metav1.Condition {
	var networkContext networkingv1alpha.NetworkContext
	if err := s.client.Get(s.ctx, client.ObjectKey{Namespace: s.namespace, Name: s.name}, &networkContext); err != nil {
		return nil
	}
	return networkContext.Status.Conditions
}

func TestNetworkContextHearsItsSubnetReport(t *testing.T) {
	s := newNetworkContextScenario(t, newFakeIPAM(t))
	s.runContexts()

	s.createContext(networkingv1alpha.IPv6Protocol)
	heard(t, "the context waits for its Subnet", func() bool {
		conditions := s.conditions()
		return apimeta.IsStatusConditionTrue(conditions, networkingv1alpha.NetworkContextIPAMAllocated) &&
			apimeta.IsStatusConditionFalse(conditions, networkingv1alpha.NetworkContextReady)
	})

	s.subnetIsReady()
	heard(t, "the context hears its Subnet report ready", func() bool {
		return apimeta.IsStatusConditionTrue(s.conditions(), networkingv1alpha.NetworkContextReady)
	})
}
