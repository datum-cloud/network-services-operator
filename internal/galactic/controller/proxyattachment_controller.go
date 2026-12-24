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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cloudv1alpha1 "go.datum.net/galactic/api/cloud/v1alpha1"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	nsocontroller "go.datum.net/network-services-operator/internal/controller"
	extcache "go.datum.net/network-services-operator/internal/extensionserver/cache"
	"go.datum.net/network-services-operator/internal/galactic/identifier"
)

const (
	LabelProxy = "galactic.datumapis.com/proxy"

	AnnotationProxyNode = "galactic.datumapis.com/proxy-node"

	AnnotationPendingDeletion = "galactic.datumapis.com/proxy-pending-deletion"

	proxyAttachmentRequestName = "proxy-attachments"
	maxProxyAllocationAttempts = 64
)

// ProxyAttachmentReconciler keeps one VPCAttachment per proxy node and VPC
// that has a backend. It runs in the cell process, so the proxy pods, the
// workload backends and the attachments all live on the one cluster the
// manager's client points at. Desired state is global to that cluster, so every
// event maps to one request.
//
// With Enabled false the reconciler wants no attachments, so it deletes the
// ones an earlier run created, after the grace period.
type ProxyAttachmentReconciler struct {
	Client client.Client

	Enabled             bool
	Namespace           string
	PodSelector         map[string]string
	ProxyName           string
	GatewayPrefix       netip.Prefix
	DeletionGracePeriod time.Duration

	Now func() time.Time
}

// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=httpproxies,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
//
// VPCAttachment access is the grant the NetworkInterface reconciler already
// declares for this role.

func (r *ProxyAttachmentReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	now := r.now()

	nodes := map[string]*corev1.Pod{}
	vpcs := map[string]struct{}{}
	if r.Enabled {
		var err error
		if nodes, err = r.proxyPods(ctx); err != nil {
			return ctrl.Result{}, err
		}
		if vpcs, err = r.backendVPCs(ctx); err != nil {
			return ctrl.Result{}, err
		}
	}

	var existing cloudv1alpha1.VPCAttachmentList
	if err := r.Client.List(ctx, &existing); err != nil {
		return ctrl.Result{}, fmt.Errorf("list vpc attachments: %w", err)
	}
	byName := map[string]*cloudv1alpha1.VPCAttachment{}
	takenIdentifiers := map[string]map[string]struct{}{}
	takenAddresses := map[string]map[netip.Addr]struct{}{}
	for i := range existing.Items {
		attachment := &existing.Items[i]
		if id := attachment.Status.VPCAttachment; id != "" {
			markTaken(takenIdentifiers, attachmentVPC(attachment), id)
		}
		if !r.owns(attachment) {
			continue
		}
		byName[attachment.Name] = attachment
		vpc := attachment.Labels[LabelVPC]
		for _, address := range attachment.Spec.Interface.Addresses {
			if prefix, err := netip.ParsePrefix(string(address)); err == nil {
				if takenAddresses[vpc] == nil {
					takenAddresses[vpc] = map[netip.Addr]struct{}{}
				}
				takenAddresses[vpc][prefix.Addr()] = struct{}{}
			}
		}
	}

	desired := map[string]struct{}{}
	nodeNames := slices.Sorted(maps.Keys(nodes))
	for _, vpc := range slices.Sorted(maps.Keys(vpcs)) {
		for _, node := range nodeNames {
			name := r.attachmentName(vpc, node)
			desired[name] = struct{}{}
			attachment, found := byName[name]
			if !found {
				created, err := r.create(ctx, vpc, node, takenAddresses)
				if err != nil {
					return ctrl.Result{}, err
				}
				attachment = created
			}
			if err := r.clearPendingDeletion(ctx, attachment); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.publishStatus(ctx, attachment, vpc, nodes[node].Name, takenIdentifiers); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	var requeue time.Duration
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		if _, keep := desired[name]; keep {
			continue
		}
		remaining, err := r.retire(ctx, byName[name], now)
		if err != nil {
			return ctrl.Result{}, err
		}
		if remaining > 0 && (requeue == 0 || remaining < requeue) {
			requeue = remaining
		}
		if remaining == 0 {
			logger.V(1).Info("deleted proxy attachment", "attachment", name)
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func (r *ProxyAttachmentReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *ProxyAttachmentReconciler) owns(attachment *cloudv1alpha1.VPCAttachment) bool {
	return attachment.Namespace == r.Namespace && attachment.Labels[LabelProxy] == r.proxyLabelValue()
}

func attachmentVPC(attachment *cloudv1alpha1.VPCAttachment) string {
	if attachment.Status.VPC != "" {
		return attachment.Status.VPC
	}
	return attachment.Labels[LabelVPC]
}

func (r *ProxyAttachmentReconciler) clearPendingDeletion(
	ctx context.Context, attachment *cloudv1alpha1.VPCAttachment,
) error {
	if _, pending := attachment.Annotations[AnnotationPendingDeletion]; !pending {
		return nil
	}
	base := attachment.DeepCopy()
	delete(attachment.Annotations, AnnotationPendingDeletion)
	if err := r.Client.Patch(ctx, attachment, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("clear pending deletion on %s: %w", attachment.Name, err)
	}
	return nil
}

func (r *ProxyAttachmentReconciler) retire(
	ctx context.Context, attachment *cloudv1alpha1.VPCAttachment, now time.Time,
) (time.Duration, error) {
	if !attachment.DeletionTimestamp.IsZero() {
		return 0, nil
	}
	if r.DeletionGracePeriod > 0 {
		since, err := time.Parse(time.RFC3339, attachment.Annotations[AnnotationPendingDeletion])
		if err != nil {
			base := attachment.DeepCopy()
			if attachment.Annotations == nil {
				attachment.Annotations = map[string]string{}
			}
			attachment.Annotations[AnnotationPendingDeletion] = now.UTC().Format(time.RFC3339)
			if err := r.Client.Patch(ctx, attachment, client.MergeFrom(base)); err != nil {
				return 0, fmt.Errorf("mark %s for deletion: %w", attachment.Name, err)
			}
			return r.DeletionGracePeriod, nil
		}
		if remaining := since.Add(r.DeletionGracePeriod).Sub(now); remaining > 0 {
			return remaining, nil
		}
	}
	uid, resourceVersion := attachment.UID, attachment.ResourceVersion
	err := r.Client.Delete(ctx, attachment, client.Preconditions{UID: &uid, ResourceVersion: &resourceVersion})
	if apierrors.IsConflict(err) {
		return time.Second, nil
	}
	if client.IgnoreNotFound(err) != nil {
		return 0, fmt.Errorf("delete proxy attachment %s: %w", attachment.Name, err)
	}
	return 0, nil
}

func (r *ProxyAttachmentReconciler) create(
	ctx context.Context, vpc, node string, takenAddresses map[string]map[netip.Addr]struct{},
) (*cloudv1alpha1.VPCAttachment, error) {
	vpcName, err := vpcObjectName(vpc)
	if err != nil {
		return nil, err
	}
	if takenAddresses[vpc] == nil {
		takenAddresses[vpc] = map[netip.Addr]struct{}{}
	}
	address, err := identifier.AllocateProxyGatewayAddress(
		r.GatewayPrefix, vpc, node, takenAddresses[vpc], maxProxyAllocationAttempts)
	if err != nil {
		return nil, err
	}
	attachment := &cloudv1alpha1.VPCAttachment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        r.attachmentName(vpc, node),
			Namespace:   r.Namespace,
			Labels:      map[string]string{LabelProxy: r.proxyLabelValue(), LabelVPC: vpc},
			Annotations: map[string]string{AnnotationProxyNode: node},
		},
		Spec: cloudv1alpha1.VPCAttachmentSpec{
			VPC: cloudv1alpha1.VPCRef{Name: vpcName},
			Interface: cloudv1alpha1.VPCAttachmentInterface{
				Name:      "eth0",
				Mode:      cloudv1alpha1.VPCAttachmentInterfaceModeNetns,
				Addresses: []cloudv1alpha1.IPAddress{cloudv1alpha1.IPAddress(netip.PrefixFrom(address, 128).String())},
			},
		},
	}
	if err := r.Client.Create(ctx, attachment); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("create proxy attachment %s: %w", attachment.Name, err)
		}
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(attachment), attachment); err != nil {
			return nil, fmt.Errorf("get proxy attachment %s: %w", attachment.Name, err)
		}
	}
	takenAddresses[vpc][address] = struct{}{}
	for _, held := range attachment.Spec.Interface.Addresses {
		if prefix, err := netip.ParsePrefix(string(held)); err == nil {
			takenAddresses[vpc][prefix.Addr()] = struct{}{}
		}
	}
	return attachment, nil
}

func (r *ProxyAttachmentReconciler) publishStatus(
	ctx context.Context, attachment *cloudv1alpha1.VPCAttachment, vpc, podName string,
	takenIdentifiers map[string]map[string]struct{},
) error {
	desired := attachment.DeepCopy()
	desired.Status.VPC = vpc
	desired.Status.PodName = podName
	if desired.Status.VPCAttachment == "" {
		id, err := r.allocateIdentifier(vpc, attachment.Name, takenIdentifiers)
		if err != nil {
			return err
		}
		desired.Status.VPCAttachment = id
	}
	if desired.Status.VPC == attachment.Status.VPC &&
		desired.Status.PodName == attachment.Status.PodName &&
		desired.Status.VPCAttachment == attachment.Status.VPCAttachment {
		return nil
	}
	if err := r.Client.Status().Patch(ctx, desired, client.MergeFrom(attachment)); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("patch proxy attachment %s status: %w", attachment.Name, err)
	}
	markTaken(takenIdentifiers, vpc, desired.Status.VPCAttachment)
	return nil
}

func (r *ProxyAttachmentReconciler) allocateIdentifier(
	vpc, name string, taken map[string]map[string]struct{},
) (string, error) {
	seed := client.ObjectKey{Namespace: r.Namespace, Name: name}.String()
	for attempt := range int(identifier.ProxyAttachmentBandSize) {
		candidate, err := identifier.ProxyAttachmentBase62For(seed, attempt)
		if err != nil {
			return "", err
		}
		if _, used := taken[vpc][candidate]; !used {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("proxy attachment identifier band is exhausted in VPC %s", vpc)
}

func markTaken(taken map[string]map[string]struct{}, vpc, id string) {
	if taken[vpc] == nil {
		taken[vpc] = map[string]struct{}{}
	}
	taken[vpc][id] = struct{}{}
}

func (r *ProxyAttachmentReconciler) proxyPods(ctx context.Context) (map[string]*corev1.Pod, error) {
	var pods corev1.PodList
	if err := r.Client.List(ctx, &pods, client.InNamespace(r.Namespace),
		client.MatchingLabels(r.PodSelector)); err != nil {
		return nil, fmt.Errorf("list proxy pods: %w", err)
	}
	nodes := map[string]*corev1.Pod{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName == "" {
			continue
		}
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		if current, ok := nodes[pod.Spec.NodeName]; !ok || preferPod(pod, current) {
			nodes[pod.Spec.NodeName] = pod
		}
	}
	return nodes, nil
}

// preferPod reports whether candidate should hold a node's attachment instead
// of current. A pod that is going away loses to one that is not, and a pod that
// is not Ready loses to one that is, so a surge rollout leaves the attachment
// on the pod still serving until its replacement passes readiness.
func preferPod(candidate, current *corev1.Pod) bool {
	if candidate.DeletionTimestamp.IsZero() != current.DeletionTimestamp.IsZero() {
		return candidate.DeletionTimestamp.IsZero()
	}
	if ready, currentReady := podReady(candidate), podReady(current); ready != currentReady {
		return ready
	}
	if !candidate.CreationTimestamp.Equal(&current.CreationTimestamp) {
		return current.CreationTimestamp.Before(&candidate.CreationTimestamp)
	}
	return candidate.Name > current.Name
}

func podReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// backendVPCs returns the VPCs the HTTPProxy routes on this cluster reach.
// It resolves each VPC backend with the extension server's own resolver, so
// an attachment exists exactly where the extension server will bind a route to
// a VPC. That includes backends in other cells, whose slices reach this
// cluster as copies the write-back published, and excludes VPCs no route here
// uses.
func (r *ProxyAttachmentReconciler) backendVPCs(ctx context.Context) (map[string]struct{}, error) {
	var proxies networkingv1alpha.HTTPProxyList
	if err := r.Client.List(ctx, &proxies); err != nil {
		return nil, fmt.Errorf("list httpproxies: %w", err)
	}
	vpcs := map[string]struct{}{}
	for i := range proxies.Items {
		proxy := &proxies.Items[i]
		if !proxy.DeletionTimestamp.IsZero() || !extcache.HasVPCBackend(proxy) {
			continue
		}
		tenants, err := extcache.VPCBackendTenants(ctx, r.Client, proxy)
		if err != nil {
			return nil, fmt.Errorf("resolve backends of httpproxy %s/%s: %w", proxy.Namespace, proxy.Name, err)
		}
		for _, tenant := range tenants {
			if vpc, ok := extcache.TenantVPC(tenant); ok {
				vpcs[vpc] = struct{}{}
			}
		}
	}
	return vpcs, nil
}

func (r *ProxyAttachmentReconciler) proxyLabelValue() string {
	sum := sha256.Sum256([]byte(r.ProxyName))
	return "proxy-" + hex.EncodeToString(sum[:])[:16]
}

func (r *ProxyAttachmentReconciler) attachmentName(vpc, node string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s", r.ProxyName, node, vpc))
	return "proxy-" + hex.EncodeToString(sum[:])[:20]
}

func vpcObjectName(vpc string) (string, error) {
	raw, err := identifier.Base62ToHex(vpc)
	if err != nil {
		return "", fmt.Errorf("convert VPC identifier %q: %w", vpc, err)
	}
	number, err := strconv.ParseUint(raw, 16, 64)
	if err != nil {
		return "", fmt.Errorf("convert VPC identifier %q: %w", vpc, err)
	}
	value, err := identifier.Hex(number, identifier.MaxVPC)
	if err != nil {
		return "", fmt.Errorf("convert VPC identifier %q: %w", vpc, err)
	}
	return "vpc-" + value, nil
}

// SetupWithManager registers the controller on mgr's cluster. When the
// reconciler is disabled it watches only its own attachments, so leftovers from
// an earlier run are removed without watching pods or endpoint slices.
func (r *ProxyAttachmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Client == nil {
		r.Client = mgr.GetClient()
	}
	enqueue := handler.TypedEnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: proxyAttachmentRequestName}}}
	})
	cache := mgr.GetCache()

	attachmentSelector := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetLabels()[LabelProxy] == r.proxyLabelValue()
	})
	b := builder.ControllerManagedBy(mgr).
		Named("galactic-proxyattachment").
		WatchesRawSource(source.Kind(cache, client.Object(&cloudv1alpha1.VPCAttachment{}), enqueue, attachmentSelector))

	if r.Enabled {
		podSelector := predicate.NewPredicateFuncs(func(obj client.Object) bool {
			if obj.GetNamespace() != r.Namespace {
				return false
			}
			for key, value := range r.PodSelector {
				if obj.GetLabels()[key] != value {
					return false
				}
			}
			return true
		})
		sliceSelector := predicate.NewPredicateFuncs(func(obj client.Object) bool {
			_, ok := obj.GetLabels()[nsocontroller.VPCPodTenantIDLabel]
			return ok
		})
		b = b.
			WatchesRawSource(source.Kind(cache, client.Object(&networkingv1alpha.HTTPProxy{}), enqueue)).
			WatchesRawSource(source.Kind(cache, client.Object(&corev1.Pod{}), enqueue, podSelector)).
			WatchesRawSource(source.Kind(cache, client.Object(&discoveryv1.EndpointSlice{}), enqueue, sliceSelector))
	}
	return b.Complete(r)
}
