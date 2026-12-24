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

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cloudv1alpha1 "go.datum.net/galactic/api/cloud/v1alpha1"
	nsocontroller "go.datum.net/network-services-operator/internal/controller"
	"go.datum.net/network-services-operator/internal/galactic/identifier"
)

const (
	// LabelProxy marks a VPCAttachment created for a proxy and carries the
	// proxy fleet it belongs to.
	LabelProxy = "galactic.datumapis.com/proxy"

	// AnnotationProxyNode records the node a proxy attachment was created for.
	// It is the controller's own record: status.node belongs to the data plane.
	AnnotationProxyNode = "galactic.datumapis.com/proxy-node"

	proxyAttachmentRequestName = "proxy-attachments"
	karmadaManagedLabel        = "karmada.io/managed"
	maxProxyAllocationAttempts = 64
)

// ProxyAttachmentReconciler keeps one VPCAttachment per proxy node and VPC
// that has a backend, in the namespace of the proxy pod on the cluster the
// proxy runs on. Desired state is global to the fleet, so every event maps to
// one request.
type ProxyAttachmentReconciler struct {
	Client client.Client

	// DownstreamCluster supplies the watches. Its client is used when Client
	// is nil.
	DownstreamCluster cluster.Cluster

	Enabled       bool
	Namespace     string
	PodSelector   map[string]string
	ProxyName     string
	GatewayPrefix netip.Prefix
}

// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch
// +kubebuilder:rbac:groups=galactic.datumapis.com,resources=vpcattachments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=galactic.datumapis.com,resources=vpcattachments/status,verbs=get;update;patch

func (r *ProxyAttachmentReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	if !r.Enabled {
		return ctrl.Result{}, nil
	}
	logger := log.FromContext(ctx)

	nodes, err := r.proxyPods(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	vpcs, err := r.backendVPCs(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	var existing cloudv1alpha1.VPCAttachmentList
	if err := r.Client.List(ctx, &existing, client.InNamespace(r.Namespace),
		client.MatchingLabels{LabelProxy: r.proxyLabelValue()}); err != nil {
		return ctrl.Result{}, fmt.Errorf("list proxy attachments: %w", err)
	}
	byName := make(map[string]*cloudv1alpha1.VPCAttachment, len(existing.Items))
	takenIdentifiers := map[string]map[string]struct{}{}
	takenAddresses := map[string]map[netip.Addr]struct{}{}
	for i := range existing.Items {
		attachment := &existing.Items[i]
		byName[attachment.Name] = attachment
		vpc := attachment.Labels[LabelVPC]
		if id := attachment.Status.VPCAttachment; id != "" {
			markTaken(takenIdentifiers, vpc, id)
		}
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
			if err := r.publishStatus(ctx, attachment, vpc, nodes[node].Name, takenIdentifiers); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	for name, attachment := range byName {
		if _, keep := desired[name]; keep {
			continue
		}
		if err := r.Client.Delete(ctx, attachment); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, fmt.Errorf("delete proxy attachment %s: %w", name, err)
		}
		logger.V(1).Info("deleted proxy attachment", "attachment", name)
	}
	return ctrl.Result{}, nil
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
		return nil, fmt.Errorf("create proxy attachment %s: %w", attachment.Name, err)
	}
	takenAddresses[vpc][address] = struct{}{}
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

// proxyPods returns the pod to report for each node a proxy runs on. A pod
// that is not terminating wins over one that is, and the newest wins among
// equals, so a replacement takes over the attachment of the pod it replaces.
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

func preferPod(candidate, current *corev1.Pod) bool {
	if candidate.DeletionTimestamp.IsZero() != current.DeletionTimestamp.IsZero() {
		return candidate.DeletionTimestamp.IsZero()
	}
	if !candidate.CreationTimestamp.Equal(&current.CreationTimestamp) {
		return current.CreationTimestamp.Before(&candidate.CreationTimestamp)
	}
	return candidate.Name > current.Name
}

// backendVPCs returns the VPCs the relayed EndpointSlices put at least one
// backend in.
func (r *ProxyAttachmentReconciler) backendVPCs(ctx context.Context) (map[string]struct{}, error) {
	var slices discoveryv1.EndpointSliceList
	if err := r.Client.List(ctx, &slices, client.HasLabels{nsocontroller.VPCPodTenantIDLabel}); err != nil {
		return nil, fmt.Errorf("list vpc endpointslices: %w", err)
	}
	vpcs := map[string]struct{}{}
	for i := range slices.Items {
		slice := &slices.Items[i]
		if !isRelayedBackend(slice) {
			continue
		}
		vpc, _, ok := identifier.ParseTenantIdentifier(slice.Labels[nsocontroller.VPCPodTenantIDLabel])
		if !ok {
			continue
		}
		vpcs[vpc] = struct{}{}
	}
	return vpcs, nil
}

func isRelayedBackend(slice *discoveryv1.EndpointSlice) bool {
	if !slice.DeletionTimestamp.IsZero() || len(slice.Endpoints) == 0 {
		return false
	}
	return slice.Labels[nsocontroller.VPCEndpointSliceProjectionLabel] == "true" ||
		slice.Labels[karmadaManagedLabel] == "true"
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
	value, err := identifier.Base62ToHex(vpc)
	if err != nil {
		return "", fmt.Errorf("convert VPC identifier %q: %w", vpc, err)
	}
	return "vpc-" + value, nil
}

func (r *ProxyAttachmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Client == nil {
		r.Client = r.DownstreamCluster.GetClient()
	}
	enqueue := handler.TypedEnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: proxyAttachmentRequestName}}}
	})
	cache := r.DownstreamCluster.GetCache()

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
	attachmentSelector := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetLabels()[LabelProxy] == r.proxyLabelValue()
	})

	return builder.ControllerManagedBy(mgr).
		Named("galactic-proxyattachment").
		WatchesRawSource(source.Kind(cache, client.Object(&corev1.Pod{}), enqueue, podSelector)).
		WatchesRawSource(source.Kind(cache, client.Object(&discoveryv1.EndpointSlice{}), enqueue, sliceSelector)).
		WatchesRawSource(source.Kind(cache, client.Object(&cloudv1alpha1.VPCAttachment{}), enqueue, attachmentSelector)).
		Complete(r)
}
