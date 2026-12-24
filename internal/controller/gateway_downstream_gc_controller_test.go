package controller

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"
)

func TestHTTPRouteGC(t *testing.T) {
	forbidden := apierrors.NewForbidden(endpointSlices, "slice", nil)
	for name, tc := range map[string]struct {
		deleteErr error
		wantErr   error
	}{
		"the slice is deleted":                 {},
		"the slice went after it was read":     {deleteErr: apierrors.NewNotFound(endpointSlices, "slice")},
		"a refused delete keeps the finalizer": {deleteErr: forbidden, wantErr: forbidden},
	} {
		t.Run(name, func(t *testing.T) { testHTTPRouteGC(t, tc.deleteErr, tc.wantErr) })
	}
}

func testHTTPRouteGC(t *testing.T, deleteErr, wantErr error) {
	testScheme := runtime.NewScheme()
	assert.NoError(t, scheme.AddToScheme(testScheme))
	assert.NoError(t, gatewayv1.Install(testScheme))
	assert.NoError(t, discoveryv1.AddToScheme(testScheme))

	upstreamNamespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
			UID:  uuid.NewUUID(),
		},
	}

	upstreamHTTPRouteUID := uuid.NewUUID()

	downstreamNamespaceName := fmt.Sprintf("ns-%s", upstreamNamespace.UID)

	downstreamEndpointSlice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: downstreamNamespaceName,
			Name:      fmt.Sprintf("route-%s-rule-%d-backendref-%d", upstreamHTTPRouteUID, 0, 0),
		},
	}

	upstreamHTTPRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test",
			Name:      "test",
			UID:       upstreamHTTPRouteUID,
			Finalizers: []string{
				gatewayControllerGCFinalizer,
			},
			DeletionTimestamp: ptr.To(metav1.Now()),
		},
		Spec: gatewayv1.HTTPRouteSpec{
			Rules: []gatewayv1.HTTPRouteRule{
				{
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Group: ptr.To(gatewayv1.Group(discoveryv1.GroupName)),
									Kind:  ptr.To(gatewayv1.Kind("EndpointSlice")),
									Name:  gatewayv1.ObjectName(downstreamEndpointSlice.Name),
								},
							},
						},
					},
				},
			},
		},
	}

	fakeUpstreamClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(upstreamHTTPRoute, upstreamNamespace).
		Build()

	fakeDownstreamClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(downstreamEndpointSlice).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*discoveryv1.EndpointSlice); ok && deleteErr != nil {
					return deleteErr
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	ctx := context.Background()

	mgr := &fakeMockManager{cl: fakeUpstreamClient}

	reconciler := &GatewayDownstreamGCReconciler{
		mgr:               mgr,
		DownstreamCluster: &fakeCluster{cl: fakeDownstreamClient},
	}

	_, err := reconciler.Reconcile(
		ctx,
		GVKRequest{
			GVK: schema.GroupVersion{Group: gatewayv1.GroupName, Version: "v1"}.WithKind(KindHTTPRoute),
			Request: mcreconcile.Request{
				ClusterName: "test",
				Request: reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(upstreamHTTPRoute),
				},
			},
		},
	)
	if wantErr != nil {
		assert.ErrorIs(t, err, wantErr)
		assert.NoError(t, fakeUpstreamClient.Get(ctx, client.ObjectKeyFromObject(upstreamHTTPRoute), &gatewayv1.HTTPRoute{}))
		return
	}
	assert.NoError(t, err, "reconcile failed")

	err = fakeUpstreamClient.Get(ctx, client.ObjectKeyFromObject(upstreamHTTPRoute), &gatewayv1.HTTPRoute{})
	assert.True(t, apierrors.IsNotFound(err))

	if deleteErr != nil {
		return
	}
	err = fakeDownstreamClient.Get(ctx, client.ObjectKeyFromObject(downstreamEndpointSlice), &discoveryv1.EndpointSlice{})
	assert.True(t, apierrors.IsNotFound(err))
}
