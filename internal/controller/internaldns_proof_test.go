package controller

import (
	"context"
	"testing"
	"time"

	networking "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestDNSPathProofWithdrawal(t *testing.T) {
	for _, reason := range []string{"expired", "recreated access", "resolver generation", "network lifetime", "wrong placement", "not ready", "old report", "missing proof", "disabled"} {
		t.Run(reason, func(t *testing.T) {
			ctx := context.Background()
			now := time.Unix(1800000000, 0).UTC()
			network, resolver, binding := acceptedDNSAccess(t)
			network.Generation = 1
			resolver.SetGeneration(1)
			binding.SetUID("access-uid")
			ready := map[string]any{"type": "Ready", "status": "True", "observedGeneration": int64(1)}
			resolver.Object["status"].(map[string]any)["conditions"] = []any{ready}
			bindingStatus := binding.Object["status"].(map[string]any)
			bindingStatus["conditions"] = append(bindingStatus["conditions"].([]any), ready)
			bindingStatus["observedGeneration"] = int64(1)
			project := testNetworkContext("context", "project-context")
			project.Generation = 2
			project.Annotations = verifiedDNSIntent()
			project.Annotations[internalDNSSourceRevisionAnnotation] = dnsSourceRevision(project, network, resolver, binding)
			hub := project.DeepCopy()
			hub.UID = "hub"
			hub.Generation = 4
			hub.Status.Conditions = []metav1.Condition{{Type: networking.NetworkContextDNSReady, Status: metav1.ConditionTrue, ObservedGeneration: 4}}
			deadline := earlierDNSDeadline(now.Add(time.Minute), now.Add(15*time.Second))
			if got := earlierDNSDeadline(deadline, now.Add(time.Hour)); !got.Equal(deadline) {
				t.Fatal(got)
			}
			hub.Status.DNSAccess = &networking.NetworkDNSAccessStatus{ContextRef: networking.NetworkDNSObjectReference{Name: "resolver"}, AccessBindingRef: networking.NetworkDNSObjectReference{Name: "access"}, Nameservers: []string{"fd53::53"}, ServiceDestination: testDNSDestination, Proof: newDNSPathProof(hub, "vpc-uid", now, deadline)}
			cl := fake.NewClientBuilder().WithScheme(internalDNSIntentScheme(t)).WithObjects(project, network, resolver, binding).WithStatusSubresource(project).Build()
			r := InternalDNSReadinessReconciler{Config: config.InternalDNSConfig{PublishPathProof: true, Frontend: "fd53::53"}, Now: func() time.Time { return now }}
			publish := func() {
				t.Helper()
				if _, err := r.publish(ctx, cl, project, hub); err != nil {
					t.Fatal(err)
				}
				if err := cl.Get(ctx, client.ObjectKeyFromObject(project), project); err != nil {
					t.Fatal(err)
				}
			}
			publish()
			if project.Status.DNSAccess == nil || project.Status.DNSAccess.Proof == nil || !project.Status.DNSAccess.Proof.ValidUntil.Time.Equal(deadline) {
				t.Fatal("missing current proof")
			}
			switch reason {
			case "expired":
				now = deadline
			case "recreated access":
				if err := cl.Delete(ctx, binding); err != nil {
					t.Fatal(err)
				}
				replacement := binding.DeepCopy()
				replacement.SetResourceVersion("")
				replacement.SetUID("replacement")
				if err := cl.Create(ctx, replacement); err != nil {
					t.Fatal(err)
				}
			case "resolver generation":
				obj := newInternalDNSObject(internalDNSContextGVK, "tenant", "resolver")
				if err := cl.Get(ctx, client.ObjectKeyFromObject(resolver), obj); err != nil {
					t.Fatal(err)
				}
				obj.SetGeneration(2)
				if err := unstructured.SetNestedSlice(obj.Object, []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": int64(2)}}, "status", "conditions"); err != nil {
					t.Fatal(err)
				}
				if err := cl.Update(ctx, obj); err != nil {
					t.Fatal(err)
				}
			case "network lifetime":
				hub.Status.DNSAccess.Proof.NetworkUID = "another"
			case "wrong placement":
				hub.Spec.Location.Name = "elsewhere"
			case "not ready":
				hub.Status.Conditions[0].Status = metav1.ConditionUnknown
			case "old report":
				hub.Generation++
			case "missing proof":
				hub.Status.DNSAccess.Proof = nil
			case "disabled":
				r.Config.PublishPathProof = false
			}
			publish()
			if project.Status.DNSAccess != nil || project.Spec.DNS == nil {
				t.Fatalf("proof not withdrawn or legacy settings lost: %#v", project)
			}
		})
	}
}
