// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/config"
	"go.datum.net/network-services-operator/internal/downstreamclient"
)

type readinessRace struct {
	live         client.Client
	cached       *networkingv1alpha.NetworkContext
	key          client.ObjectKey
	reconciler   *InternalDNSReadinessReconciler
	liveReads    int
	statusWrites int
	beforeWrite  func(attempt int) error
}

func newReadinessRace(t *testing.T) *readinessRace {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, networkingv1alpha.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	projectContext := testNetworkContext("race", "race-uid")
	projectContext.Annotations = testDNSIntent(metav1.Now().Time)
	race := &readinessRace{key: client.ObjectKeyFromObject(projectContext)}
	race.live = fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&networkingv1alpha.NetworkContext{}).
		WithObjects(projectContext).Build()
	race.cached = race.current(t)

	projectClient := interceptor.NewClient(race.live.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if out, ok := obj.(*networkingv1alpha.NetworkContext); ok {
				race.cached.DeepCopyInto(out)
				return nil
			}
			return cl.Get(ctx, key, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, cl client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			race.statusWrites++
			if race.beforeWrite != nil {
				if err := race.beforeWrite(race.statusWrites); err != nil {
					return err
				}
			}
			return cl.SubResource(subresource).Update(ctx, obj, opts...)
		},
	})
	liveReader := interceptor.NewClient(race.live.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			race.liveReads++
			return cl.Get(ctx, key, obj, opts...)
		},
	})

	hubContext := projectContext.DeepCopy()
	hubContext.Namespace = "hub-tenant"
	hubContext.Status.DNSAccess = &networkingv1alpha.NetworkDNSAccessStatus{
		ContextRef:         networkingv1alpha.NetworkDNSObjectReference{Name: "resolver"},
		AccessBindingRef:   networkingv1alpha.NetworkDNSObjectReference{Name: "access"},
		ServiceDestination: projectContext.Annotations[InternalDNSServiceDestinationAnnotation],
		Nameservers:        []string{"fd53::53"},
	}
	hubContext.Status.Conditions = []metav1.Condition{{
		Type: networkingv1alpha.NetworkContextDNSReady, Status: metav1.ConditionTrue,
		Reason: networkingv1alpha.NetworkContextDNSReadyReasonReady,
	}}
	hub := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&networkingv1alpha.NetworkContext{}).
		WithObjects(hubContext, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: hubContext.Namespace,
			Labels: map[string]string{
				downstreamclient.UpstreamOwnerClusterNameLabel: "cluster-" + testProject,
				downstreamclient.UpstreamOwnerNamespaceLabel:   projectContext.Namespace,
			},
		}}).Build()
	race.reconciler = &InternalDNSReadinessReconciler{
		Config: config.InternalDNSConfig{Frontend: "fd53::53"},
		Projects: &staticProjectResolver{
			clients: map[string]client.Client{testProject: projectClient},
			readers: map[string]client.Reader{testProject: liveReader},
		},
		hub: hub,
	}
	return race
}

func (r *readinessRace) reconcile() (ctrl.Result, error) {
	return r.reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKey{Namespace: "hub-tenant", Name: r.key.Name},
	})
}

func (r *readinessRace) current(t *testing.T) *networkingv1alpha.NetworkContext {
	t.Helper()
	current := &networkingv1alpha.NetworkContext{}
	require.NoError(t, r.live.Get(context.Background(), r.key, current))
	return current
}

func (r *readinessRace) writeReady(t *testing.T, message string) {
	t.Helper()
	current := r.current(t)
	apimeta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
		Type: networkingv1alpha.NetworkContextReady, Status: metav1.ConditionTrue,
		Reason: networkingv1alpha.NetworkContextReadyReasonReady, Message: message,
	})
	require.NoError(t, r.live.Status().Update(context.Background(), current))
}

func TestReadinessRetriesAStatusRaceAndKeepsTheOtherCondition(t *testing.T) {
	t.Parallel()
	race := newReadinessRace(t)
	race.beforeWrite = func(attempt int) error {
		if attempt == 1 {
			race.writeReady(t, "written during the reconcile")
		}
		return nil
	}

	result, err := race.reconcile()
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{RequeueAfter: internalDNSRetryInterval}, result)
	require.Equal(t, 2, race.statusWrites)

	current := race.current(t)
	ready := apimeta.FindStatusCondition(current.Status.Conditions, networkingv1alpha.NetworkContextReady)
	require.NotNil(t, ready, "the other writer's condition was lost")
	require.Equal(t, "written during the reconcile", ready.Message)
	require.True(t, apimeta.IsStatusConditionTrue(current.Status.Conditions, networkingv1alpha.NetworkContextDNSReady))
	require.NotNil(t, current.Spec.DNS)
}

func TestReadinessReadsPastALaggingCache(t *testing.T) {
	t.Parallel()
	race := newReadinessRace(t)
	var beforeStatus *networkingv1alpha.NetworkContext
	race.beforeWrite = func(int) error {
		beforeStatus = race.current(t)
		return nil
	}
	_, err := race.reconcile()
	require.NoError(t, err)
	settled := race.current(t).ResourceVersion

	race.cached, race.beforeWrite = beforeStatus, nil
	for range 3 {
		race.statusWrites, race.liveReads = 0, 0
		result, err := race.reconcile()
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{RequeueAfter: internalDNSRetryInterval}, result)
		require.Equal(t, 1, race.statusWrites)
		require.Equal(t, 1, race.liveReads)
	}
	require.Equal(t, settled, race.current(t).ResourceVersion)
}

func TestReadinessSurfacesWriteFailuresWithoutARequeue(t *testing.T) {
	t.Parallel()
	resource := schema.GroupResource{Group: networkingv1alpha.GroupVersion.Group, Resource: "networkcontexts"}
	for name, tc := range map[string]struct {
		err    error
		writes int
	}{
		"forbidden write":     {err: apierrors.NewForbidden(resource, "race", nil), writes: 1},
		"conflict that stays": {err: apierrors.NewConflict(resource, "race", nil), writes: 5},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			race := newReadinessRace(t)
			race.beforeWrite = func(int) error { return tc.err }
			result, err := race.reconcile()
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, ctrl.Result{}, result)
			require.Equal(t, tc.writes, race.statusWrites)
		})
	}
}
