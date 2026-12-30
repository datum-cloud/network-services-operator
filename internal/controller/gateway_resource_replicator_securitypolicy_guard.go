// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	mchandler "sigs.k8s.io/multicluster-runtime/pkg/handler"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	downstreamclient "go.datum.net/network-services-operator/internal/downstreamclient"
)

var secretGVK = schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Secret"}

type securityPolicySecretRef struct {
	namespace string
	name      string
}

func isSecurityPolicyGVK(gvk schema.GroupVersionKind) bool {
	return gvk.Group == groupEnvoyGateway && gvk.Kind == "SecurityPolicy"
}

// securityPolicySecretRefs enumerates every Secret a SecurityPolicy spec can
// reference: the OIDC client secret and optional client-ID secret, the
// BasicAuth users secret, and the API-key credential secrets.
func securityPolicySecretRefs(obj *unstructured.Unstructured) []securityPolicySecretRef {
	spec, ok := obj.Object["spec"].(map[string]any)
	if !ok {
		return nil
	}

	policyNamespace := obj.GetNamespace()
	var refs []securityPolicySecretRef

	add := func(ref map[string]any) {
		if ref == nil {
			return
		}
		name, _ := ref[jsonKeyName].(string)
		if name == "" {
			return
		}
		namespace := policyNamespace
		if ns, ok := ref[jsonKeyNamespace].(string); ok && ns != "" {
			namespace = ns
		}
		refs = append(refs, securityPolicySecretRef{namespace: namespace, name: name})
	}

	if oidc, ok := spec["oidc"].(map[string]any); ok {
		add(mapField(oidc, "clientSecret"))
		add(mapField(oidc, "clientIDRef"))
	}
	if basicAuth, ok := spec["basicAuth"].(map[string]any); ok {
		add(mapField(basicAuth, "users"))
	}
	if apiKeyAuth, ok := spec["apiKeyAuth"].(map[string]any); ok {
		if credentialRefs, ok := apiKeyAuth["credentialRefs"].([]any); ok {
			for _, item := range credentialRefs {
				if ref, ok := item.(map[string]any); ok {
					add(ref)
				}
			}
		}
	}

	return refs
}

func mapField(obj map[string]any, key string) map[string]any {
	field, _ := obj[key].(map[string]any)
	return field
}

func securityPolicyReferencesSecret(obj *unstructured.Unstructured, namespace, name string) bool {
	for _, ref := range securityPolicySecretRefs(obj) {
		if ref.namespace == namespace && ref.name == name {
			return true
		}
	}
	return false
}

// enqueueSecurityPoliciesForDownstreamSecret re-enqueues the SecurityPolicies
// that reference a Secret once that Secret becomes available in the downstream
// control plane, so a held policy is projected as soon as it is safe.
func (r *GatewayResourceReplicatorReconciler) enqueueSecurityPoliciesForDownstreamSecret(
	securityPolicyGVK schema.GroupVersionKind,
) mchandler.TypedEventHandlerFunc[*unstructured.Unstructured, GVKRequest] {
	return func(_ multicluster.ClusterName, _ cluster.Cluster) handler.TypedEventHandler[*unstructured.Unstructured, GVKRequest] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, downstreamSecret *unstructured.Unstructured) []GVKRequest {
			labels := downstreamSecret.GetLabels()
			if labels == nil {
				return nil
			}

			upstreamNamespace := labels[downstreamclient.UpstreamOwnerNamespaceLabel]
			secretName := labels[downstreamclient.UpstreamOwnerNameLabel]
			if upstreamNamespace == "" || secretName == "" {
				return nil
			}

			clusterName := multicluster.ClusterName(
				downstreamclient.UpstreamClusterNameFromLabel(labels[downstreamclient.UpstreamOwnerClusterNameLabel]),
			)

			upstreamCluster, err := r.mgr.GetCluster(ctx, clusterName)
			if err != nil {
				return nil
			}

			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(schema.GroupVersionKind{
				Group:   securityPolicyGVK.Group,
				Version: securityPolicyGVK.Version,
				Kind:    securityPolicyGVK.Kind + "List",
			})
			if err := upstreamCluster.GetClient().List(ctx, list, client.InNamespace(upstreamNamespace)); err != nil {
				return nil
			}

			var requests []GVKRequest
			for i := range list.Items {
				policy := &list.Items[i]
				if !securityPolicyReferencesSecret(policy, upstreamNamespace, secretName) {
					continue
				}
				requests = append(requests, GVKRequest{
					GVK: securityPolicyGVK,
					Request: mcreconcile.Request{
						ClusterName: clusterName,
						Request: reconcile.Request{
							NamespacedName: types.NamespacedName{
								Namespace: policy.GetNamespace(),
								Name:      policy.GetName(),
							},
						},
					},
				})
			}

			return requests
		})
	}
}
