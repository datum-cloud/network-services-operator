package controller

import (
	"context"
	"testing"

	envoygatewayv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.datum.net/network-services-operator/internal/config"
)

func TestGatewayDownstreamCertificateSolverReconciler(t *testing.T) {
	testScheme := runtime.NewScheme()
	assert.NoError(t, scheme.AddToScheme(testScheme))
	assert.NoError(t, gatewayv1.Install(testScheme))
	assert.NoError(t, envoygatewayv1alpha1.AddToScheme(testScheme))

	operatorConfig := config.NetworkServicesOperator{
		Gateway: config.GatewayConfig{
			ClusterIssuerMap: map[string]string{
				"auto": "test-issuer",
			},
		},
	}
	config.SetObjectDefaults_NetworkServicesOperator(&operatorConfig)

	testNamespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
			UID:  uuid.NewUUID(),
		},
	}

	testGateway := newGateway(operatorConfig, testNamespace.Name, "test-gateway")

	tests := []struct {
		name            string
		challenge       *unstructured.Unstructured
		existingObjects []client.Object
		assert          func(t *testing.T, cl client.Client, result ctrl.Result)
	}{
		{
			name: "Challenge not found",
			challenge: newUnstructuredGVK(challengeGVK, "nonexistent-challenge", testNamespace.Name, func(u *unstructured.Unstructured) {
				// This challenge won't be added to the client, simulating deletion
			}),
			assert: func(t *testing.T, cl client.Client, result ctrl.Result) {
				// Expect no requeue when challenge is not found
				assert.Equal(t, ctrl.Result{}, result)
			},
		},
		{
			name: "Challenge with no owning Order",
			challenge: newUnstructuredGVK(challengeGVK, "orphan-challenge", testNamespace.Name, func(u *unstructured.Unstructured) {
				spec := map[string]any{
					"key":   "test-key",
					"token": "test-token",
				}
				if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
					t.Fatalf("failed to set spec: %v", err)
				}
				// No owner reference set
			}),
			existingObjects: []client.Object{},
			assert: func(t *testing.T, cl client.Client, result ctrl.Result) {
				// Expect no requeue - challenge has no owner
				assert.Equal(t, ctrl.Result{}, result)
			},
		},
		{
			name: "Irrelevant issuer",
			challenge: func() *unstructured.Unstructured {
				order := newUnstructuredGVK(orderGVK, "test-order-irrelevant", testNamespace.Name, func(u *unstructured.Unstructured) {
					u.SetAnnotations(map[string]string{
						certManagerCertificateNameAnnotation: "test-cert-irrelevant-issuer",
					})
				})

				challenge := newUnstructuredGVK(challengeGVK, "test-challenge-irrelevant", testNamespace.Name, func(u *unstructured.Unstructured) {
					spec := map[string]any{
						"key":   "test-key",
						"token": "test-token",
					}
					if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
						t.Fatalf("failed to set spec on Challenge: %v", err)
					}
				})

				if err := controllerutil.SetControllerReference(order, challenge, testScheme); err != nil {
					t.Fatalf("failed to set owner reference on Challenge: %v", err)
				}

				return challenge
			}(),
			existingObjects: func() []client.Object {
				order := newUnstructuredGVK(orderGVK, "test-order-irrelevant", testNamespace.Name, func(u *unstructured.Unstructured) {
					u.SetAnnotations(map[string]string{
						certManagerCertificateNameAnnotation: "test-cert-irrelevant-issuer",
					})
				})

				certificate := newUnstructuredGVK(certificateGVK, "test-cert-irrelevant-issuer", testNamespace.Name, func(u *unstructured.Unstructured) {
					spec := map[string]any{
						"issuerRef": map[string]any{
							"kind": "ClusterIssuer",
							"name": "some-other-issuer",
						},
					}
					if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
						t.Fatalf("failed to set spec: %v", err)
					}

					if err := controllerutil.SetControllerReference(testGateway, u, testScheme); err != nil {
						t.Fatalf("failed to set owner reference: %v", err)
					}
				})

				return []client.Object{order, certificate, testGateway}
			}(),
			assert: func(t *testing.T, cl client.Client, result ctrl.Result) {
				// Expect no requeue - issuer not in configured list
				assert.Equal(t, ctrl.Result{}, result)
			},
		},
		{
			name: "HTTPRouteFilter and HTTPRoute created",
			challenge: func() *unstructured.Unstructured {
				order := newUnstructuredGVK(orderGVK, "test-order", testNamespace.Name, func(u *unstructured.Unstructured) {
					u.SetAnnotations(map[string]string{
						certManagerCertificateNameAnnotation: "test-cert-create-route",
					})
				})

				challenge := newUnstructuredGVK(challengeGVK, "test-challenge", testNamespace.Name, func(u *unstructured.Unstructured) {
					spec := map[string]any{
						"key":   "test-key",
						"token": "test-token",
					}
					if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
						t.Fatalf("failed to set spec on Challenge: %v", err)
					}
				})

				if err := controllerutil.SetControllerReference(order, challenge, testScheme); err != nil {
					t.Fatalf("failed to set owner reference on Challenge: %v", err)
				}

				return challenge
			}(),
			existingObjects: func() []client.Object {
				order := newUnstructuredGVK(orderGVK, "test-order", testNamespace.Name, func(u *unstructured.Unstructured) {
					u.SetAnnotations(map[string]string{
						certManagerCertificateNameAnnotation: "test-cert-create-route",
					})
				})

				certificate := newUnstructuredGVK(certificateGVK, "test-cert-create-route", testNamespace.Name, func(u *unstructured.Unstructured) {
					spec := map[string]any{
						"issuerRef": map[string]any{
							"kind": "ClusterIssuer",
							"name": "test-issuer",
						},
					}
					if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
						t.Fatalf("failed to set spec: %v", err)
					}

					if err := controllerutil.SetControllerReference(testGateway, u, testScheme); err != nil {
						t.Fatalf("failed to set owner reference: %v", err)
					}
				})

				return []client.Object{order, certificate, testGateway}
			}(),
			assert: func(t *testing.T, cl client.Client, result ctrl.Result) {
				// Expect no requeue
				assert.Equal(t, ctrl.Result{}, result)

				// Check that HTTPRouteFilter and HTTPRoute were created and are owned
				// by the challenge
				httpRouteFilter := &envoygatewayv1alpha1.HTTPRouteFilter{}
				err := cl.Get(context.Background(), client.ObjectKey{
					Namespace: "test",
					Name:      "test-challenge",
				}, httpRouteFilter)
				assert.NoError(t, err, "expected HTTPRouteFilter to be created")

				owner := metav1.GetControllerOf(httpRouteFilter)
				assert.NotNil(t, owner, "expected HTTPRouteFilter to have an owner")
				assert.Equal(t, "test-challenge", owner.Name, "expected HTTPRouteFilter to be owned by the challenge")

				// Confirm that the filter's direct response body matches the key
				assert.Equal(t, "test-key", ptr.Deref(httpRouteFilter.Spec.DirectResponse.Body.Inline, ""), "expected HTTPRouteFilter direct response body to match challenge key")

				httpRoute := &gatewayv1.HTTPRoute{}
				err = cl.Get(context.Background(), client.ObjectKey{
					Namespace: "test",
					Name:      "test-challenge",
				}, httpRoute)
				assert.NoError(t, err, "expected HTTPRoute to be created")

				owner = metav1.GetControllerOf(httpRoute)
				assert.NotNil(t, owner, "expected HTTPRoute to have an owner")
				assert.Equal(t, "test-challenge", owner.Name, "expected HTTPRoute to be owned by the challenge")

				// Confirm that the HTTPRoute has a rule that matches the expected path
				found := false
				for _, rule := range httpRoute.Spec.Rules {
					for _, path := range rule.Matches {
						if path.Path != nil && ptr.Deref(path.Path.Value, "") == "/.well-known/acme-challenge/test-token" {
							found = true
							break
						}
					}
				}

				assert.True(t, found, "expected HTTPRoute to have a rule matching the challenge path")

				for _, rule := range httpRoute.Spec.Rules {
					assert.Empty(t, rule.BackendRefs, "expected the solver route to answer from its filter and reference no Service")
				}
			},
		},
		{
			name: "HTTPRouteFilter and HTTPRoute created for renewal (certificate already Ready)",
			challenge: func() *unstructured.Unstructured {
				order := newUnstructuredGVK(orderGVK, "test-order-renewal", testNamespace.Name, func(u *unstructured.Unstructured) {
					u.SetAnnotations(map[string]string{
						certManagerCertificateNameAnnotation: "test-cert-renewal",
					})
				})

				challenge := newUnstructuredGVK(challengeGVK, "test-challenge-renewal", testNamespace.Name, func(u *unstructured.Unstructured) {
					spec := map[string]any{
						"key":   "renewal-key",
						"token": "renewal-token",
					}
					if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
						t.Fatalf("failed to set spec on Challenge: %v", err)
					}
				})

				if err := controllerutil.SetControllerReference(order, challenge, testScheme); err != nil {
					t.Fatalf("failed to set owner reference on Challenge: %v", err)
				}

				return challenge
			}(),
			existingObjects: func() []client.Object {
				order := newUnstructuredGVK(orderGVK, "test-order-renewal", testNamespace.Name, func(u *unstructured.Unstructured) {
					u.SetAnnotations(map[string]string{
						certManagerCertificateNameAnnotation: "test-cert-renewal",
					})
				})

				// Certificate is Ready (simulating renewal scenario)
				certificate := newUnstructuredGVK(certificateGVK, "test-cert-renewal", testNamespace.Name, func(u *unstructured.Unstructured) {
					spec := map[string]any{
						"issuerRef": map[string]any{
							"kind": "ClusterIssuer",
							"name": "test-issuer",
						},
					}
					if err := unstructured.SetNestedMap(u.Object, spec, "spec"); err != nil {
						t.Fatalf("failed to set spec: %v", err)
					}

					// Set Ready=True to simulate a renewal scenario where the cert is still valid
					status := map[string]any{
						"conditions": []any{
							map[string]any{
								"type":   "Ready",
								"status": "True",
							},
						},
					}
					if err := unstructured.SetNestedMap(u.Object, status, "status"); err != nil {
						t.Fatalf("failed to set status: %v", err)
					}

					if err := controllerutil.SetControllerReference(testGateway, u, testScheme); err != nil {
						t.Fatalf("failed to set owner reference: %v", err)
					}
				})

				return []client.Object{order, certificate, testGateway}
			}(),
			assert: func(t *testing.T, cl client.Client, result ctrl.Result) {
				// Expect no requeue
				assert.Equal(t, ctrl.Result{}, result)

				// Check that HTTPRouteFilter and HTTPRoute were created even though
				// the certificate is already Ready (this is the key renewal fix)
				httpRouteFilter := &envoygatewayv1alpha1.HTTPRouteFilter{}
				err := cl.Get(context.Background(), client.ObjectKey{
					Namespace: "test",
					Name:      "test-challenge-renewal",
				}, httpRouteFilter)
				assert.NoError(t, err, "expected HTTPRouteFilter to be created for renewal")

				owner := metav1.GetControllerOf(httpRouteFilter)
				assert.NotNil(t, owner, "expected HTTPRouteFilter to have an owner")
				assert.Equal(t, "test-challenge-renewal", owner.Name, "expected HTTPRouteFilter to be owned by the challenge")

				// Confirm that the filter's direct response body matches the renewal key
				assert.Equal(t, "renewal-key", ptr.Deref(httpRouteFilter.Spec.DirectResponse.Body.Inline, ""), "expected HTTPRouteFilter direct response body to match renewal challenge key")

				httpRoute := &gatewayv1.HTTPRoute{}
				err = cl.Get(context.Background(), client.ObjectKey{
					Namespace: "test",
					Name:      "test-challenge-renewal",
				}, httpRoute)
				assert.NoError(t, err, "expected HTTPRoute to be created for renewal")

				owner = metav1.GetControllerOf(httpRoute)
				assert.NotNil(t, owner, "expected HTTPRoute to have an owner")
				assert.Equal(t, "test-challenge-renewal", owner.Name, "expected HTTPRoute to be owned by the challenge")

				// Confirm that the HTTPRoute has a rule that matches the expected path
				found := false
				for _, rule := range httpRoute.Spec.Rules {
					for _, path := range rule.Matches {
						if path.Path != nil && ptr.Deref(path.Path.Value, "") == "/.well-known/acme-challenge/renewal-token" {
							found = true
							break
						}
					}
				}

				assert.True(t, found, "expected HTTPRoute to have a rule matching the renewal challenge path")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := []client.Object{testNamespace}

			// Only add challenge to client if it's not the "not found" test case
			if tt.name != "Challenge not found" {
				objects = append(objects, tt.challenge)
			}

			objects = append(objects, tt.existingObjects...)

			fakeDownstreamClient := fake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(objects...).
				Build()

			ctx := context.Background()

			reconciler := &GatewayDownstreamCertificateSolverReconciler{
				Config:            operatorConfig,
				DownstreamCluster: &fakeCluster{cl: fakeDownstreamClient},
			}

			result, err := reconciler.Reconcile(
				ctx,
				ctrl.Request{
					NamespacedName: client.ObjectKeyFromObject(tt.challenge),
				},
			)
			if assert.NoError(t, err) {
				tt.assert(t, fakeDownstreamClient, result)
			}
		})
	}
}

func newUnstructuredGVK(gvk schema.GroupVersionKind, name, namespace string, opts ...func(*unstructured.Unstructured)) *unstructured.Unstructured {
	obj := newUnstructuredForGVK(gvk)
	obj.SetName(name)
	obj.SetNamespace(namespace)
	obj.SetUID(uuid.NewUUID())
	obj.SetCreationTimestamp(metav1.Now())

	for _, opt := range opts {
		opt(obj)
	}

	return obj
}

// The solver's route and filter are hub objects Karmada claims for
// nso-resources by labelling them. A solve converges the solver's own labels
// and leaves Karmada's claim, so Karmada does not have to claim them again.
func TestGatewayDownstreamCertificateSolverKeepsLabelsItDoesNotOwn(t *testing.T) {
	testScheme := runtime.NewScheme()
	assert.NoError(t, scheme.AddToScheme(testScheme))
	assert.NoError(t, gatewayv1.Install(testScheme))
	assert.NoError(t, envoygatewayv1alpha1.AddToScheme(testScheme))

	operatorConfig := config.NetworkServicesOperator{
		Gateway: config.GatewayConfig{ClusterIssuerMap: map[string]string{"auto": "test-issuer"}},
	}
	config.SetObjectDefaults_NetworkServicesOperator(&operatorConfig)

	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test", UID: uuid.NewUUID()}}
	gateway := newGateway(operatorConfig, namespace.Name, "test-gateway")
	order := newUnstructuredGVK(orderGVK, "test-order", namespace.Name, func(u *unstructured.Unstructured) {
		u.SetAnnotations(map[string]string{certManagerCertificateNameAnnotation: "test-cert"})
	})
	certificate := newUnstructuredGVK(certificateGVK, "test-cert", namespace.Name, func(u *unstructured.Unstructured) {
		assert.NoError(t, unstructured.SetNestedMap(u.Object, map[string]any{
			"issuerRef": map[string]any{"kind": "ClusterIssuer", "name": "test-issuer"},
		}, "spec"))
		assert.NoError(t, controllerutil.SetControllerReference(gateway, u, testScheme))
	})
	challenge := newUnstructuredGVK(challengeGVK, "test-challenge", namespace.Name, func(u *unstructured.Unstructured) {
		assert.NoError(t, unstructured.SetNestedMap(u.Object, map[string]any{"key": "test-key", "token": "test-token"}, "spec"))
		assert.NoError(t, controllerutil.SetControllerReference(order, u, testScheme))
	})

	cl := fake.NewClientBuilder().WithScheme(testScheme).
		WithObjects(namespace, gateway, order, certificate, challenge).Build()
	reconciler := &GatewayDownstreamCertificateSolverReconciler{
		Config:            operatorConfig,
		DownstreamCluster: &fakeCluster{cl: cl},
	}
	ctx := context.Background()
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(challenge)}
	key := client.ObjectKey{Namespace: namespace.Name, Name: challenge.GetName()}

	_, err := reconciler.Reconcile(ctx, request)
	assert.NoError(t, err)

	solved := []client.Object{&envoygatewayv1alpha1.HTTPRouteFilter{}, &gatewayv1.HTTPRoute{}}
	claimed := map[client.Object]string{}
	for _, obj := range solved {
		assert.NoError(t, cl.Get(ctx, key, obj))
		labels := obj.GetLabels()
		labels[karmadaClaimLabel] = "nso-resources-id"
		obj.SetLabels(labels)
		assert.NoError(t, cl.Update(ctx, obj))
		claimed[obj] = obj.GetResourceVersion()
	}

	_, err = reconciler.Reconcile(ctx, request)
	assert.NoError(t, err)

	for obj, version := range claimed {
		assert.NoError(t, cl.Get(ctx, key, obj))
		assert.Equal(t, "nso-resources-id", obj.GetLabels()[karmadaClaimLabel], "Karmada's claim stays on %T", obj)
		assert.Equal(t, version, obj.GetResourceVersion(),
			"%T differs from the solve only by a label NSO does not own, so it is not written", obj)

		labels := obj.GetLabels()
		labels["meta.datumapis.com/stale"] = "left-behind"
		obj.SetLabels(labels)
		assert.NoError(t, cl.Update(ctx, obj))
	}

	_, err = reconciler.Reconcile(ctx, request)
	assert.NoError(t, err)

	for obj := range claimed {
		assert.NoError(t, cl.Get(ctx, key, obj))
		assert.NotContains(t, obj.GetLabels(), "meta.datumapis.com/stale", "a key NSO owns and no longer wants goes from %T", obj)
		assert.Equal(t, "nso-resources-id", obj.GetLabels()[karmadaClaimLabel])
	}
}
