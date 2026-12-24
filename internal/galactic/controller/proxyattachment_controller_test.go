/*
Copyright © 2026 Datum Technology, Inc. All rights reserved.

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/

package controller

import (
	"context"
	"net/netip"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	cloudv1alpha1 "go.datum.net/galactic/api/cloud/v1alpha1"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	nsocontroller "go.datum.net/network-services-operator/internal/controller"
	"go.datum.net/network-services-operator/internal/downstreamclient"
	"go.datum.net/network-services-operator/internal/galactic/identifier"
)

const (
	proxyTestNamespace = "edge-system"
	proxyTestVPCOne    = "100000001"
	proxyTestVPCTwo    = "100000002"
)

const proxyTestGrace = 30 * time.Second

var proxyTestClock = func() *time.Time {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return &now
}()

func proxyTestReconciler(t *testing.T, enabled bool, objects ...client.Object) (*ProxyAttachmentReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		cloudv1alpha1.AddToScheme, corev1.AddToScheme, discoveryv1.AddToScheme,
		networkingv1alpha.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&cloudv1alpha1.VPCAttachment{}).
		WithObjects(proxyTestWithRoutes(objects)...).Build()
	return &ProxyAttachmentReconciler{
		Client:              cl,
		Enabled:             enabled,
		Namespace:           proxyTestNamespace,
		PodSelector:         map[string]string{"app": "proxy"},
		ProxyName:           "envoy",
		GatewayPrefix:       netip.MustParsePrefix("fd00:db8:1::/64"),
		DeletionGracePeriod: proxyTestGrace,
		Now:                 func() time.Time { return *proxyTestClock },
	}, cl
}

func proxyTestPod(name, node string, created time.Time) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: proxyTestNamespace, Labels: map[string]string{"app": "proxy"},
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: corev1.PodSpec{NodeName: node},
	}
}

func proxyTestSlice(name, vpc string) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "tenant-ns",
			Labels:          map[string]string{nsocontroller.VPCPodTenantIDLabel: vpc + "-abc"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: name, UID: "uid-" + types.UID(name)}},
		},
		AddressType: discoveryv1.AddressTypeIPv6,
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"fd00:db8:2::1"}}},
	}
}

// proxyTestRoute is an HTTPProxy whose one backend is the named slice, the
// route the extension server binds to that slice's VPC.
func proxyTestRoute(slice *discoveryv1.EndpointSlice) *networkingv1alpha.HTTPProxy {
	return &networkingv1alpha.HTTPProxy{
		ObjectMeta: metav1.ObjectMeta{Name: "route-" + slice.Name, Namespace: slice.Namespace},
		Spec: networkingv1alpha.HTTPProxySpec{Rules: []networkingv1alpha.HTTPProxyRule{{
			Backends: []networkingv1alpha.HTTPProxyRuleBackend{{
				Instance: &networkingv1alpha.InstanceBackendRef{Name: slice.Name},
			}},
		}}},
	}
}

// proxyTestWithRoutes adds a route for every slice in objects, except those
// named in proxyTestUnrouted.
func proxyTestWithRoutes(objects []client.Object) []client.Object {
	out := append([]client.Object{}, objects...)
	for _, object := range objects {
		if slice, ok := object.(*discoveryv1.EndpointSlice); ok && slice.Annotations["test/unrouted"] != "true" {
			out = append(out, proxyTestRoute(slice))
		}
	}
	return out
}

func reconcileProxy(t *testing.T, r *ProxyAttachmentReconciler) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
}

func listProxyAttachments(t *testing.T, cl client.Client) []cloudv1alpha1.VPCAttachment {
	t.Helper()
	var list cloudv1alpha1.VPCAttachmentList
	if err := cl.List(context.Background(), &list, client.InNamespace(proxyTestNamespace)); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func TestProxyAttachmentFlagOffCreatesNothing(t *testing.T) {
	r, cl := proxyTestReconciler(t, false,
		proxyTestPod("p1", "node-a", time.Now()), proxyTestSlice("s1", proxyTestVPCOne))
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 0 {
		t.Fatalf("flag off created %d attachments", len(got))
	}
}

func TestProxyAttachmentCreatedForFirstBackendAndDeletedWithLast(t *testing.T) {
	slice := proxyTestSlice("s1", proxyTestVPCOne)
	r, cl := proxyTestReconciler(t, true, proxyTestPod("p1", "node-a", time.Now()), slice)
	reconcileProxy(t, r)

	got := listProxyAttachments(t, cl)
	if len(got) != 1 {
		t.Fatalf("got %d attachments, want 1", len(got))
	}
	attachment := got[0]
	if attachment.Labels[LabelProxy] == "" || len(attachment.Spec.Interface.Addresses) != 1 {
		t.Fatalf("attachment missing proxy label or address: %+v", attachment)
	}
	if attachment.Status.VPC != proxyTestVPCOne || attachment.Status.PodName != "p1" {
		t.Errorf("status vpc/podName = %q/%q", attachment.Status.VPC, attachment.Status.PodName)
	}
	if len(attachment.Spec.VPC.Name) != len("vpc-")+12 {
		t.Errorf("spec.vpc.name = %q", attachment.Spec.VPC.Name)
	}

	if err := cl.Delete(context.Background(), slice); err != nil {
		t.Fatal(err)
	}
	start := *proxyTestClock
	t.Cleanup(func() { *proxyTestClock = start })
	result, err := r.Reconcile(context.Background(), ctrl.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if got := listProxyAttachments(t, cl); len(got) != 1 || result.RequeueAfter != proxyTestGrace {
		t.Fatalf("last backend removed: %d attachments, requeue %s; want 1 kept for the grace period", len(got), result.RequeueAfter)
	}
	*proxyTestClock = start.Add(proxyTestGrace + time.Second)
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 0 {
		t.Fatalf("grace period over but %d attachments remain", len(got))
	}
}

func TestProxyAttachmentSurvivesPodReplacementWithinGracePeriod(t *testing.T) {
	old := proxyTestPod("p-old", "node-a", time.Now().Add(-time.Hour))
	r, cl := proxyTestReconciler(t, true, old, proxyTestSlice("s1", proxyTestVPCOne))
	reconcileProxy(t, r)
	first := listProxyAttachments(t, cl)[0]
	start := *proxyTestClock
	t.Cleanup(func() { *proxyTestClock = start })

	if err := cl.Delete(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 1 || got[0].Annotations[AnnotationPendingDeletion] == "" {
		t.Fatalf("pod gone: want one attachment marked pending deletion, got %+v", got)
	}

	*proxyTestClock = start.Add(proxyTestGrace / 2)
	if err := cl.Create(context.Background(), proxyTestPod("p-new", "node-a", time.Now())); err != nil {
		t.Fatal(err)
	}
	reconcileProxy(t, r)
	got := listProxyAttachments(t, cl)
	if len(got) != 1 || got[0].Name != first.Name {
		t.Fatalf("replacement within grace lost the attachment: %d", len(got))
	}
	if got[0].Annotations[AnnotationPendingDeletion] != "" || got[0].Status.PodName != "p-new" {
		t.Errorf("pending deletion not cleared or podName stale: %+v", got[0])
	}
	if got[0].Status.VPCAttachment != first.Status.VPCAttachment {
		t.Errorf("identifier changed across replacement")
	}
}

func TestProxyAttachmentDeletedAfterGracePeriodWithoutPod(t *testing.T) {
	old := proxyTestPod("p-old", "node-a", time.Now().Add(-time.Hour))
	r, cl := proxyTestReconciler(t, true, old, proxyTestSlice("s1", proxyTestVPCOne))
	reconcileProxy(t, r)
	start := *proxyTestClock
	t.Cleanup(func() { *proxyTestClock = start })

	if err := cl.Delete(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	reconcileProxy(t, r)
	*proxyTestClock = start.Add(proxyTestGrace / 2)
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 1 {
		t.Fatalf("deleted before the grace period: %d", len(got))
	}
	*proxyTestClock = start.Add(proxyTestGrace + time.Second)
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 0 {
		t.Fatalf("grace period over but %d attachments remain", len(got))
	}
}

func TestProxyAttachmentIdentifierSkipsWorkloadHeldBandValue(t *testing.T) {
	r, cl := proxyTestReconciler(t, true)
	name := r.attachmentName(proxyTestVPCOne, "node-a")
	seed := client.ObjectKey{Namespace: proxyTestNamespace, Name: name}.String()
	held, err := identifier.ProxyAttachmentBase62For(seed, 0)
	if err != nil {
		t.Fatal(err)
	}
	workload := &cloudv1alpha1.VPCAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "tenant-ns"},
		Spec: cloudv1alpha1.VPCAttachmentSpec{
			VPC:       cloudv1alpha1.VPCRef{Name: "vpc"},
			Interface: cloudv1alpha1.VPCAttachmentInterface{Name: "eth0"},
		},
	}
	if err := cl.Create(context.Background(), workload); err != nil {
		t.Fatal(err)
	}
	workload.Status.VPC = proxyTestVPCOne
	workload.Status.VPCAttachment = held
	if err := cl.Status().Update(context.Background(), workload); err != nil {
		t.Fatal(err)
	}
	slice := proxyTestSlice("s1", proxyTestVPCOne)
	for _, obj := range []client.Object{
		proxyTestPod("p1", "node-a", time.Now()), slice, proxyTestRoute(slice),
	} {
		if err := cl.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	reconcileProxy(t, r)

	var got *cloudv1alpha1.VPCAttachment
	for _, attachment := range listProxyAttachments(t, cl) {
		if attachment.Name == name {
			got = &attachment
		}
	}
	if got == nil || got.Status.VPCAttachment == "" || got.Status.VPCAttachment == held {
		t.Fatalf("proxy identifier %v must differ from the workload-held %q", got, held)
	}
}

func TestProxyAttachmentReplacementPodKeepsOneAttachment(t *testing.T) {
	old := proxyTestPod("p-old", "node-a", time.Now().Add(-time.Hour))
	r, cl := proxyTestReconciler(t, true, old, proxyTestSlice("s1", proxyTestVPCOne))
	reconcileProxy(t, r)
	first := listProxyAttachments(t, cl)

	if err := cl.Create(context.Background(), proxyTestPod("p-new", "node-a", time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := cl.Delete(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	reconcileProxy(t, r)

	got := listProxyAttachments(t, cl)
	if len(got) != 1 || got[0].Name != first[0].Name {
		t.Fatalf("replacement changed attachments: %d, first %s", len(got), first[0].Name)
	}
	if got[0].Status.PodName != "p-new" {
		t.Errorf("podName = %q, want p-new", got[0].Status.PodName)
	}
	if got[0].Status.VPCAttachment != first[0].Status.VPCAttachment {
		t.Errorf("identifier changed across replacement")
	}
}

func TestProxyAttachmentSeparateNodesAndVPCs(t *testing.T) {
	r, cl := proxyTestReconciler(t, true,
		proxyTestPod("p1", "node-a", time.Now()), proxyTestPod("p2", "node-b", time.Now()),
		proxyTestSlice("s1", proxyTestVPCOne), proxyTestSlice("s2", proxyTestVPCTwo))
	reconcileProxy(t, r)

	got := listProxyAttachments(t, cl)
	if len(got) != 4 {
		t.Fatalf("got %d attachments, want 4", len(got))
	}
	names := map[string]struct{}{}
	addresses := map[string]map[cloudv1alpha1.IPAddress]struct{}{}
	identifiers := map[string]map[string]struct{}{}
	for _, attachment := range got {
		names[attachment.Name] = struct{}{}
		vpc := attachment.Status.VPC
		if addresses[vpc] == nil {
			addresses[vpc] = map[cloudv1alpha1.IPAddress]struct{}{}
			identifiers[vpc] = map[string]struct{}{}
		}
		if _, dup := addresses[vpc][attachment.Spec.Interface.Addresses[0]]; dup {
			t.Errorf("two proxies in VPC %s share an address", vpc)
		}
		if _, dup := identifiers[vpc][attachment.Status.VPCAttachment]; dup {
			t.Errorf("two proxies in VPC %s share identifier %s", vpc, attachment.Status.VPCAttachment)
		}
		addresses[vpc][attachment.Spec.Interface.Addresses[0]] = struct{}{}
		identifiers[vpc][attachment.Status.VPCAttachment] = struct{}{}
	}
	if len(names) != 4 {
		t.Errorf("attachment names are not distinct: %d", len(names))
	}
}

func TestProxyAttachmentNeverWritesStatusNode(t *testing.T) {
	r, cl := proxyTestReconciler(t, true,
		proxyTestPod("p1", "node-a", time.Now()), proxyTestSlice("s1", proxyTestVPCOne))
	reconcileProxy(t, r)

	attachment := listProxyAttachments(t, cl)[0]
	if attachment.Status.Node != "" {
		t.Fatalf("controller wrote status.node = %q", attachment.Status.Node)
	}
	attachment.Status.Node = "dataplane-node"
	if err := cl.Status().Update(context.Background(), &attachment); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(context.Background(), proxyTestPod("p2", "node-a", time.Now().Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	reconcileProxy(t, r)

	got := listProxyAttachments(t, cl)[0]
	if got.Status.Node != "dataplane-node" {
		t.Errorf("status.node = %q, want it untouched", got.Status.Node)
	}
	if got.Status.PodName != "p2" {
		t.Errorf("podName = %q, want p2", got.Status.PodName)
	}
}

func TestProxyAttachmentCountsCopiesFromOtherCells(t *testing.T) {
	copied := proxyTestSlice("s1", proxyTestVPCOne)
	copied.OwnerReferences = nil
	copied.Labels[nsocontroller.VPCEndpointSliceProjectionLabel] = "true"
	copied.Labels[downstreamclient.UpstreamOwnerClusterNameLabel] = "cluster-a"
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "tenant-ns", Labels: map[string]string{downstreamclient.UpstreamOwnerClusterNameLabel: "cluster-a"},
	}}
	r, cl := proxyTestReconciler(t, true, proxyTestPod("p1", "node-a", time.Now()), copied, ns)
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 1 {
		t.Fatalf("a copy bringing a backend from another cell created %d attachments, want 1", len(got))
	}
}

func TestProxyAttachmentIgnoresUntrustedCopies(t *testing.T) {
	copied := proxyTestSlice("s1", proxyTestVPCOne)
	copied.OwnerReferences = nil
	copied.Labels[nsocontroller.VPCEndpointSliceProjectionLabel] = "true"
	copied.Labels[downstreamclient.UpstreamOwnerClusterNameLabel] = "cluster-b"
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "tenant-ns", Labels: map[string]string{downstreamclient.UpstreamOwnerClusterNameLabel: "cluster-a"},
	}}
	r, cl := proxyTestReconciler(t, true, proxyTestPod("p1", "node-a", time.Now()), copied, ns)
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 0 {
		t.Fatalf("a copy from another tenant's cluster created %d attachments", len(got))
	}
}

func TestProxyAttachmentOnlyForVPCsARouteUses(t *testing.T) {
	routed, unrouted := proxyTestSlice("s1", proxyTestVPCOne), proxyTestSlice("s2", proxyTestVPCTwo)
	unrouted.Annotations = map[string]string{"test/unrouted": "true"}
	r, cl := proxyTestReconciler(t, true, proxyTestPod("p1", "node-a", time.Now()), routed, unrouted)
	reconcileProxy(t, r)
	got := listProxyAttachments(t, cl)
	if len(got) != 1 || got[0].Labels[LabelVPC] != proxyTestVPCOne {
		t.Fatalf("attachments = %v, want one for VPC %s only", got, proxyTestVPCOne)
	}
}

func TestProxyAttachmentStaysWithReadyPodDuringSurge(t *testing.T) {
	old := proxyTestPod("old", "node-a", time.Now().Add(-time.Hour))
	old.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	surge := proxyTestPod("surge", "node-a", time.Now())
	r, cl := proxyTestReconciler(t, true, old, surge, proxyTestSlice("s1", proxyTestVPCOne))
	reconcileProxy(t, r)

	got := listProxyAttachments(t, cl)
	if len(got) != 1 || got[0].Status.PodName != "old" {
		t.Fatalf("attachment = %+v, want one held by the ready pod", got)
	}

	surge.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if err := cl.Status().Update(context.Background(), surge); err != nil {
		t.Fatal(err)
	}
	reconcileProxy(t, r)
	got = listProxyAttachments(t, cl)
	if len(got) != 1 || got[0].Status.PodName != "surge" {
		t.Fatalf("attachment = %+v, want it handed to the newest ready pod", got)
	}
}

func TestProxyAttachmentTurnedOffDeletesLeftoversAfterGracePeriod(t *testing.T) {
	pod, slice := proxyTestPod("p1", "node-a", time.Now()), proxyTestSlice("s1", proxyTestVPCOne)
	r, cl := proxyTestReconciler(t, true, pod, slice)
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 1 {
		t.Fatalf("got %d attachments, want 1", len(got))
	}

	r.Enabled = false
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 1 {
		t.Fatalf("attachment deleted inside the grace period: %d left", len(got))
	}

	*proxyTestClock = proxyTestClock.Add(proxyTestGrace + time.Second)
	t.Cleanup(func() { *proxyTestClock = proxyTestClock.Add(-proxyTestGrace - time.Second) })
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 0 {
		t.Fatalf("%d attachments left after the flag was turned off", len(got))
	}
}

func TestProxyAttachmentAddressCollisionGetsDistinctAddress(t *testing.T) {
	prefix := netip.MustParsePrefix("fd00:db8:1::/64")
	taken, err := identifier.ProxyGatewayAddress(prefix, proxyTestVPCOne, "node-a", 0)
	if err != nil {
		t.Fatal(err)
	}
	holder := &cloudv1alpha1.VPCAttachment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other", Namespace: proxyTestNamespace,
			Labels: map[string]string{LabelVPC: proxyTestVPCOne},
		},
		Spec: cloudv1alpha1.VPCAttachmentSpec{
			VPC: cloudv1alpha1.VPCRef{Name: "vpc"},
			Interface: cloudv1alpha1.VPCAttachmentInterface{
				Name:      "eth0",
				Addresses: []cloudv1alpha1.IPAddress{cloudv1alpha1.IPAddress(netip.PrefixFrom(taken, 128).String())},
			},
		},
	}
	r, cl := proxyTestReconciler(t, true)
	holder.Labels[LabelProxy] = r.proxyLabelValue()
	if err := cl.Create(context.Background(), holder); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(context.Background(), proxyTestPod("p1", "node-a", time.Now())); err != nil {
		t.Fatal(err)
	}
	slice := proxyTestSlice("s1", proxyTestVPCOne)
	for _, object := range []client.Object{slice, proxyTestRoute(slice)} {
		if err := cl.Create(context.Background(), object); err != nil {
			t.Fatal(err)
		}
	}
	reconcileProxy(t, r)

	for _, attachment := range listProxyAttachments(t, cl) {
		if attachment.Name == "other" {
			continue
		}
		if string(attachment.Spec.Interface.Addresses[0]) == netip.PrefixFrom(taken, 128).String() {
			t.Fatalf("new proxy took the address another proxy holds")
		}
	}
}

func TestProxyAttachmentGraceDeleteConflictRetriesWithoutDeleting(t *testing.T) {
	r, cl := proxyTestReconciler(t, true)
	attachment := &cloudv1alpha1.VPCAttachment{ObjectMeta: metav1.ObjectMeta{
		Name: "stale", Namespace: proxyTestNamespace,
		Annotations: map[string]string{AnnotationPendingDeletion: proxyTestClock.Add(-time.Hour).UTC().Format(time.RFC3339)},
	}}
	if err := cl.Create(context.Background(), attachment); err != nil {
		t.Fatal(err)
	}
	stale := attachment.DeepCopy()
	live := attachment.DeepCopy()
	delete(live.Annotations, AnnotationPendingDeletion)
	if err := cl.Update(context.Background(), live); err != nil {
		t.Fatal(err)
	}

	remaining, err := r.retire(context.Background(), stale, *proxyTestClock)
	if err != nil {
		t.Fatal(err)
	}
	if remaining <= 0 {
		t.Fatalf("conflict not treated as retry: remaining %v", remaining)
	}
	if got := listProxyAttachments(t, cl); len(got) != 1 {
		t.Fatalf("attachment deleted despite a changed resourceVersion: %d remain", len(got))
	}
}

// proxyTestAdvancePastGrace moves the test clock beyond the deletion grace
// period and restores it when the test ends.
func proxyTestAdvancePastGrace(t *testing.T) {
	t.Helper()
	*proxyTestClock = proxyTestClock.Add(proxyTestGrace + time.Second)
	t.Cleanup(func() { *proxyTestClock = proxyTestClock.Add(-proxyTestGrace - time.Second) })
}

func proxyTestForeignAttachment(name, namespace string, labels map[string]string) *cloudv1alpha1.VPCAttachment {
	return &cloudv1alpha1.VPCAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
		Spec: cloudv1alpha1.VPCAttachmentSpec{
			VPC: cloudv1alpha1.VPCRef{Name: "vpc-000000001"},
			Interface: cloudv1alpha1.VPCAttachmentInterface{
				Name: "eth0", Mode: cloudv1alpha1.VPCAttachmentInterfaceModeNetns,
				Addresses: []cloudv1alpha1.IPAddress{"fd00:db8:9::1/128"},
			},
		},
	}
}

// TestProxyAttachmentNeverTouchesAttachmentsItDoesNotOwn guards the filter that
// keeps the controller from retiring workload attachments, another fleet's
// attachments, or same-labelled attachments outside the proxy namespace.
func TestProxyAttachmentNeverTouchesAttachmentsItDoesNotOwn(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "enabled", false: "disabled"}[enabled], func(t *testing.T) {
			other := (&ProxyAttachmentReconciler{ProxyName: "other-fleet"}).proxyLabelValue()
			mine := (&ProxyAttachmentReconciler{ProxyName: "envoy"}).proxyLabelValue()
			foreign := []client.Object{
				proxyTestForeignAttachment("workload", proxyTestNamespace, map[string]string{LabelVPC: proxyTestVPCOne}),
				proxyTestForeignAttachment("unlabelled", proxyTestNamespace, nil),
				proxyTestForeignAttachment("other-fleet", proxyTestNamespace, map[string]string{LabelProxy: other}),
				proxyTestForeignAttachment("other-namespace", "elsewhere", map[string]string{LabelProxy: mine}),
			}
			objects := append([]client.Object{proxyTestPod("p1", "node-a", time.Now())}, foreign...)
			r, cl := proxyTestReconciler(t, enabled, objects...)

			reconcileProxy(t, r)
			proxyTestAdvancePastGrace(t)
			reconcileProxy(t, r)
			proxyTestAdvancePastGrace(t)
			reconcileProxy(t, r)

			var list cloudv1alpha1.VPCAttachmentList
			if err := cl.List(context.Background(), &list); err != nil {
				t.Fatal(err)
			}
			held := map[string]cloudv1alpha1.VPCAttachment{}
			for _, attachment := range list.Items {
				held[attachment.Name] = attachment
			}
			for _, want := range foreign {
				got, ok := held[want.GetName()]
				if !ok {
					t.Errorf("attachment %s was deleted", want.GetName())
					continue
				}
				if _, marked := got.Annotations[AnnotationPendingDeletion]; marked {
					t.Errorf("attachment %s was marked for deletion", want.GetName())
				}
			}
		})
	}
}

// TestProxyAttachmentOneVPCFailingDoesNotStopTheRest covers a VPC whose
// identifier cannot become an object name: the other VPCs still get their
// attachments and an unwanted attachment is still retired, and the error is
// reported.
func TestProxyAttachmentOneVPCFailingDoesNotStopTheRest(t *testing.T) {
	const oversizedVPC = "zzzzzzzzz"
	bad, good := proxyTestSlice("s-bad", oversizedVPC), proxyTestSlice("s-good", proxyTestVPCTwo)
	r, cl := proxyTestReconciler(t, true, proxyTestPod("p1", "node-a", time.Now()), bad, good)

	stale := proxyTestForeignAttachment("stale", proxyTestNamespace, map[string]string{
		LabelProxy: r.proxyLabelValue(), LabelVPC: proxyTestVPCOne,
	})
	stale.Annotations = map[string]string{
		AnnotationPendingDeletion: proxyTestClock.Add(-time.Hour).UTC().Format(time.RFC3339),
	}
	if err := cl.Create(context.Background(), stale); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err == nil {
		t.Fatal("reconcile reported no error for a VPC identifier that cannot be converted")
	}
	got := listProxyAttachments(t, cl)
	if len(got) != 1 || got[0].Labels[LabelVPC] != proxyTestVPCTwo {
		t.Fatalf("attachments = %v, want only the one for VPC %s", got, proxyTestVPCTwo)
	}
}

func TestProxyAttachmentSkipsFinishedPods(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodSucceeded, corev1.PodFailed} {
		t.Run(string(phase), func(t *testing.T) {
			pod := proxyTestPod("p1", "node-a", time.Now())
			pod.Status.Phase = phase
			r, cl := proxyTestReconciler(t, true, pod, proxyTestSlice("s1", proxyTestVPCOne))
			reconcileProxy(t, r)
			if got := listProxyAttachments(t, cl); len(got) != 0 {
				t.Fatalf("a %s pod got %d attachments", phase, len(got))
			}
		})
	}
}

func TestProxyAttachmentPrefersPodThatIsNotTerminating(t *testing.T) {
	ready := []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	terminating := proxyTestPod("terminating", "node-a", time.Now())
	terminating.Status.Conditions = ready
	terminating.Finalizers = []string{"test/hold"}
	now := metav1.NewTime(time.Now())
	terminating.DeletionTimestamp = &now
	successor := proxyTestPod("successor", "node-a", time.Now().Add(-time.Hour))
	r, cl := proxyTestReconciler(t, true, terminating, successor, proxyTestSlice("s1", proxyTestVPCOne))
	reconcileProxy(t, r)
	got := listProxyAttachments(t, cl)
	if len(got) != 1 || got[0].Status.PodName != "successor" {
		t.Fatalf("attachment = %+v, want it held by the pod that is not terminating", got)
	}
}

func TestProxyAttachmentIgnoresRoutesBeingDeleted(t *testing.T) {
	slice := proxyTestSlice("s1", proxyTestVPCOne)
	slice.Annotations = map[string]string{"test/unrouted": "true"}
	route := proxyTestRoute(slice)
	route.Finalizers = []string{"test/hold"}
	now := metav1.NewTime(time.Now())
	route.DeletionTimestamp = &now
	r, cl := proxyTestReconciler(t, true, proxyTestPod("p1", "node-a", time.Now()), slice, route)
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 0 {
		t.Fatalf("a route being deleted created %d attachments", len(got))
	}
}

// proxyTestNetworkServiceRoute is a route whose one backend is a networkService.
func proxyTestNetworkServiceRoute() *networkingv1alpha.HTTPProxy {
	return &networkingv1alpha.HTTPProxy{
		ObjectMeta: metav1.ObjectMeta{Name: "nsvc-route", Namespace: "tenant-ns"},
		Spec: networkingv1alpha.HTTPProxySpec{Rules: []networkingv1alpha.HTTPProxyRule{{
			Backends: []networkingv1alpha.HTTPProxyRuleBackend{{
				NetworkService: &networkingv1alpha.NetworkServiceBackendRef{Name: "svc", Port: "http"},
			}},
		}}},
	}
}

// proxyTestMemberSlice is the edge copy of the slice built for the
// networkService backend of proxyTestNetworkServiceRoute. It carries the member
// addresses and the upstream-owner label, and no tenant id.
func proxyTestMemberSlice() *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "nsvc-members", Namespace: "tenant-ns",
			Labels:      map[string]string{downstreamclient.UpstreamOwnerNameLabel: "nsvc-route-0-0"},
			Annotations: map[string]string{"test/unrouted": "true"},
		},
		AddressType: discoveryv1.AddressTypeIPv6,
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"fd00:db8:2::1"}}},
	}
}

// TestProxyAttachmentFollowsBackendSliceArrivingAfterMemberSlice replays the
// order that left the controller asleep: the member slice arrives first and
// resolves to nothing, then the slice that carries the tenant arrives. Each
// arrival must pass the watch filter, and the second must produce the
// attachment.
func TestProxyAttachmentFollowsBackendSliceArrivingAfterMemberSlice(t *testing.T) {
	member := proxyTestMemberSlice()
	r, cl := proxyTestReconciler(t, true, proxyTestPod("p1", "node-a", time.Now()), proxyTestNetworkServiceRoute(), member)
	wakes := proxySliceInputPredicate()

	if !wakes.Create(event.CreateEvent{Object: member}) {
		t.Error("the member slice, which carries only the upstream-owner label, does not wake the controller")
	}
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 0 {
		t.Fatalf("member slice alone created %d attachments", len(got))
	}

	backend := proxyTestSlice("backend", proxyTestVPCOne)
	backend.Annotations = map[string]string{"test/unrouted": "true"}
	if !wakes.Create(event.CreateEvent{Object: backend}) {
		t.Error("the slice carrying the tenant id does not wake the controller")
	}
	if err := cl.Create(context.Background(), backend); err != nil {
		t.Fatal(err)
	}
	reconcileProxy(t, r)
	if got := listProxyAttachments(t, cl); len(got) != 1 || got[0].Labels[LabelVPC] != proxyTestVPCOne {
		t.Fatalf("attachments = %v, want one for VPC %s once the backend slice arrived", got, proxyTestVPCOne)
	}
}

func TestProxySliceInputPredicateIgnoresUnrelatedSlices(t *testing.T) {
	unrelated := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{
		Name: "kube-dns", Namespace: "kube-system", Labels: map[string]string{"k8s-app": "kube-dns"},
	}}
	if proxySliceInputPredicate().Create(event.CreateEvent{Object: unrelated}) {
		t.Error("a slice with neither the tenant-id nor the upstream-owner label wakes the controller")
	}
}

func TestProxyNamespacePredicateWakesOnClusterLabelChange(t *testing.T) {
	namespace := func(cluster string) *corev1.Namespace {
		labels := map[string]string{}
		if cluster != "" {
			labels[downstreamclient.UpstreamOwnerClusterNameLabel] = cluster
		}
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-ns", Labels: labels}}
	}
	wakes := proxyNamespacePredicate()
	if !wakes.Update(event.UpdateEvent{ObjectOld: namespace(""), ObjectNew: namespace("cluster-a")}) {
		t.Error("labelling a namespace with its cluster does not wake the controller")
	}
	if !wakes.Update(event.UpdateEvent{ObjectOld: namespace("cluster-a"), ObjectNew: namespace("cluster-b")}) {
		t.Error("changing a namespace's cluster label does not wake the controller")
	}
	if wakes.Update(event.UpdateEvent{ObjectOld: namespace("cluster-a"), ObjectNew: namespace("cluster-a")}) {
		t.Error("an update that leaves the cluster label alone wakes the controller")
	}
}
