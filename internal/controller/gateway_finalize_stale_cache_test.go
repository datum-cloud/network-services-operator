package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.datum.net/network-services-operator/internal/config"
	"go.datum.net/network-services-operator/internal/downstreamclient"
)

func staleCacheClient(cl client.WithWatch) client.WithWatch {
	return interceptor.NewClient(cl, interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			gvk, _ := cl.GroupVersionKindFor(obj)
			return apierrors.NewNotFound(gvk.GroupVersion().WithResource(gvk.Kind).GroupResource(), key.Name)
		},
		List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return nil
		},
	})
}

func TestFinalizeGatewayDeletesDownstreamObjectsMissingFromCache(t *testing.T) {
	const (
		upstreamClusterName = "test-cluster"
		upstreamNamespace   = "default"
		accountingNamespace = "hostname-accounting"
		gatewayName         = "gw"
	)
	ctx := log.IntoContext(context.Background(), zap.New())

	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, gatewayv1.Install(testScheme))

	upstreamNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: upstreamNamespace, UID: types.UID("upstream-ns-uid")}}
	downstreamNamespace := "ns-" + string(upstreamNS.UID)

	now := metav1.Now()
	upstreamGateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         upstreamNamespace,
			Name:              gatewayName,
			UID:               types.UID("gateway-uid"),
			DeletionTimestamp: &now,
			Finalizers:        []string{gatewayControllerFinalizer},
		},
	}

	anchor := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: downstreamNamespace,
		Name:      "anchor-" + string(upstreamGateway.UID),
	}}
	downstreamGateway := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{
		Namespace: downstreamNamespace,
		Name:      gatewayName,
	}}
	hostnameClaim := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: accountingNamespace,
		Name:      "claim-example-com",
		Labels: map[string]string{
			downstreamclient.UpstreamOwnerClusterNameLabel: downstreamclient.UpstreamClusterNameLabelValue(upstreamClusterName),
			downstreamclient.UpstreamOwnerNamespaceLabel:   upstreamNamespace,
			downstreamclient.UpstreamOwnerNameLabel:        gatewayName,
		},
	}}

	downstreamRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: downstreamNamespace, Name: "route"},
		Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{
			ParentRefs: []gatewayv1.ParentReference{{Name: gatewayName}},
		}},
	}

	upstreamClient := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(upstreamNS, upstreamGateway).Build()
	downstreamStore := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(anchor, downstreamGateway, hostnameClaim, downstreamRoute).Build()
	staleCache := staleCacheClient(downstreamStore)

	reconciler := &GatewayReconciler{
		mgr: &fakeMockManager{cl: upstreamClient},
		Config: config.NetworkServicesOperator{
			Gateway: config.GatewayConfig{DownstreamHostnameAccountingNamespace: accountingNamespace},
		},
		DownstreamCluster: &fakeCluster{cl: staleCache, reader: downstreamStore},
	}

	result := reconciler.finalizeGateway(
		ctx,
		upstreamClusterName,
		upstreamClient,
		upstreamGateway,
		downstreamclient.NewMappedNamespaceResourceStrategy(upstreamClusterName, upstreamClient, staleCache),
	)
	require.NoError(t, result.Err)

	err := downstreamStore.Get(ctx, client.ObjectKeyFromObject(anchor), &corev1.ConfigMap{})
	assert.True(t, apierrors.IsNotFound(err), "anchor must be deleted even when the cache cannot see it; got %v", err)

	err = downstreamStore.Get(ctx, client.ObjectKeyFromObject(hostnameClaim), &corev1.ConfigMap{})
	assert.True(t, apierrors.IsNotFound(err), "hostname claim must be deleted even when the cache cannot see it; got %v", err)

	err = downstreamStore.Get(ctx, client.ObjectKeyFromObject(downstreamRoute), &gatewayv1.HTTPRoute{})
	assert.True(t, apierrors.IsNotFound(err), "route attached only to the deleted gateway must be deleted even when the cache cannot see it; got %v", err)
}

func TestFinalizeGatewayDeletesAnchorWhenDownstreamGatewayIsGone(t *testing.T) {
	const upstreamClusterName = "test-cluster"
	ctx := log.IntoContext(context.Background(), zap.New())

	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, gatewayv1.Install(testScheme))

	upstreamNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: types.UID("upstream-ns-uid")}}
	now := metav1.Now()
	upstreamGateway := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{
		Namespace:         "default",
		Name:              "gw",
		UID:               types.UID("gateway-uid"),
		DeletionTimestamp: &now,
		Finalizers:        []string{gatewayControllerFinalizer},
	}}
	downstreamNamespace := "ns-" + string(upstreamNS.UID)
	anchor := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: downstreamNamespace,
		Name:      "anchor-" + string(upstreamGateway.UID),
	}}
	soleParentRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: downstreamNamespace, Name: "sole-parent"},
		Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{
			ParentRefs: []gatewayv1.ParentReference{{Name: "gw"}},
		}},
	}
	multiParentRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: downstreamNamespace, Name: "multi-parent"},
		Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{
			ParentRefs: []gatewayv1.ParentReference{{Name: "gw"}, {Name: "other-gw"}},
		}},
	}

	upstreamClient := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(upstreamNS, upstreamGateway).Build()
	downstreamStore := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(anchor, soleParentRoute, multiParentRoute).Build()

	reconciler := &GatewayReconciler{
		mgr:               &fakeMockManager{cl: upstreamClient},
		DownstreamCluster: &fakeCluster{cl: downstreamStore},
	}

	result := reconciler.finalizeGateway(
		ctx,
		upstreamClusterName,
		upstreamClient,
		upstreamGateway,
		downstreamclient.NewMappedNamespaceResourceStrategy(upstreamClusterName, upstreamClient, downstreamStore),
	)
	require.NoError(t, result.Err)

	err := downstreamStore.Get(ctx, client.ObjectKeyFromObject(anchor), &corev1.ConfigMap{})
	assert.True(t, apierrors.IsNotFound(err), "anchor must be deleted when the downstream gateway is already gone; got %v", err)

	err = downstreamStore.Get(ctx, client.ObjectKeyFromObject(soleParentRoute), &gatewayv1.HTTPRoute{})
	assert.True(t, apierrors.IsNotFound(err), "route attached only to the missing gateway must be deleted; got %v", err)

	var remaining gatewayv1.HTTPRoute
	require.NoError(t, downstreamStore.Get(ctx, client.ObjectKeyFromObject(multiParentRoute), &remaining))
	assert.Equal(t, []gatewayv1.ParentReference{{Name: "other-gw"}}, remaining.Spec.ParentRefs)
}

func TestFinalizeGatewayPropagatesDownstreamGatewayReadError(t *testing.T) {
	const upstreamClusterName = "test-cluster"
	ctx := log.IntoContext(context.Background(), zap.New())

	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, gatewayv1.Install(testScheme))

	upstreamNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: types.UID("upstream-ns-uid")}}
	now := metav1.Now()
	upstreamGateway := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{
		Namespace:         "default",
		Name:              "gw",
		UID:               types.UID("gateway-uid"),
		DeletionTimestamp: &now,
		Finalizers:        []string{gatewayControllerFinalizer},
	}}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-" + string(upstreamNS.UID), Name: "route"},
		Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{
			ParentRefs: []gatewayv1.ParentReference{{Name: "gw"}},
		}},
	}

	upstreamClient := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(upstreamNS, upstreamGateway).Build()
	downstreamStore := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(route).Build()
	readErr := apierrors.NewServiceUnavailable("downstream unavailable")
	failingReader := interceptor.NewClient(downstreamStore, interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return readErr
		},
	})

	reconciler := &GatewayReconciler{
		mgr:               &fakeMockManager{cl: upstreamClient},
		DownstreamCluster: &fakeCluster{cl: downstreamStore, reader: failingReader},
	}

	result := reconciler.finalizeGateway(
		ctx,
		upstreamClusterName,
		upstreamClient,
		upstreamGateway,
		downstreamclient.NewMappedNamespaceResourceStrategy(upstreamClusterName, upstreamClient, downstreamStore),
	)
	require.ErrorIs(t, result.Err, readErr)

	require.NoError(t, downstreamStore.Get(ctx, client.ObjectKeyFromObject(route), &gatewayv1.HTTPRoute{}))
}
