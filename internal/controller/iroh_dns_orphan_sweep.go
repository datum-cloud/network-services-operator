// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.miloapis.com/instrumentation/metrics"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"

	networkingv1alpha1 "go.datum.net/network-services-operator/api/v1alpha1"
	"go.datum.net/network-services-operator/internal/config"
	"go.datum.net/network-services-operator/internal/connectorbinding"
	"go.datum.net/network-services-operator/internal/util/notfound"
)

const (
	irohOrphanSweepInterval = time.Hour
	irohOrphanRetryInterval = 10 * time.Second
)

var irohDNSOrphanedRecordSets = metrics.NewGauge(prometheus.GaugeOpts{
	Name: "nso_iroh_dns_orphaned_record_sets",
	Help: "iroh DNS record sets that the last sweep found with no Connector to publish them. " +
		"With connector.iroh.orphanRelease enforce the sweep deletes them, so a value that stays across sweeps means the deletion fails.",
})

type IrohDNSOrphanSweep struct {
	Downstream cluster.Cluster
	Projects   ProjectDirectory
	ZoneRef    config.IrohDNSZoneRef
	Mode       connectorbinding.Mode
}

func (s *IrohDNSOrphanSweep) SetupWithManager(mgr manager.Manager) error {
	if s.Projects == nil || s.Downstream == nil {
		return errors.New("a project directory and the iroh DNS downstream cluster are required")
	}
	start := source.Func(func(_ context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		q.Add(reconcile.Request{})
		return nil
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("iroh-dns-orphans").
		WatchesRawSource(start).
		WithOptions(controller.Options{RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](
			irohOrphanRetryInterval, irohOrphanSweepInterval)}).
		Complete(s)
}

func (s *IrohDNSOrphanSweep) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	if err := s.sweep(ctx); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: irohOrphanSweepInterval}, nil
}

func (s *IrohDNSOrphanSweep) sweep(ctx context.Context) error {
	var claimed dnsv1alpha1.DNSRecordSetList
	if err := s.Downstream.GetAPIReader().List(ctx, &claimed,
		client.InNamespace(s.ZoneRef.Namespace), client.HasLabels{irohDNSClaimedByUIDLabel}); err != nil {
		return fmt.Errorf("list iroh DNS record sets: %w", err)
	}

	var errs []error
	orphans := 0
	for i := range claimed.Items {
		drs := &claimed.Items[i]
		owner := irohRecordOwnerOf(drs)
		reason, err := s.orphanReason(ctx, drs, owner)
		if err != nil {
			errs = append(errs, fmt.Errorf("DNSRecordSet %s: %w", drs.Name, err))
		}
		if reason == "" {
			continue
		}
		orphans++
		log.FromContext(ctx).WithValues(owner.keysAndValues()...).Info(
			"no Connector publishes this iroh DNS record set", "dnsRecordSet", drs.Name, "reason", reason)
		if s.Mode.Enforcing() {
			if err := releaseIrohRecordSet(ctx, s.Downstream.GetClient(), drs); err != nil {
				errs = append(errs, err)
			}
		}
	}
	irohDNSOrphanedRecordSets.Set(float64(orphans))
	return errors.Join(errs...)
}

func (s *IrohDNSOrphanSweep) orphanReason(ctx context.Context, drs *dnsv1alpha1.DNSRecordSet, owner irohRecordOwner) (string, error) {
	if !s.isOurRecordSet(drs, owner) {
		return "", nil
	}
	connector, reason, err := s.connectorOf(ctx, owner)
	if connector == nil {
		return reason, err
	}
	if string(connector.UID) != owner.uid {
		return "connector_replaced", nil
	}
	z32, err := connectorEndpointZ32(connector)
	if err != nil || z32 == "" || irohDNSRecordSetName(z32) == drs.Name {
		return "", nil
	}
	return "key_changed", nil
}

func (s *IrohDNSOrphanSweep) isOurRecordSet(drs *dnsv1alpha1.DNSRecordSet, owner irohRecordOwner) bool {
	return drs.Spec.DNSZoneRef.Name == s.ZoneRef.Name &&
		owner.uid != "" && owner.cluster != "" && owner.namespace != "" && owner.name != ""
}

func (s *IrohDNSOrphanSweep) connectorOf(ctx context.Context, owner irohRecordOwner) (*networkingv1alpha1.Connector, string, error) {
	cl, err := s.Projects.ClusterForProject(ctx, owner.cluster)
	if errors.Is(err, multicluster.ErrClusterNotFound) {
		deleted, err := s.Projects.ProjectDeleted(ctx, owner.cluster)
		if err != nil || !deleted {
			return nil, "", err
		}
		return nil, "project_gone", nil
	}
	if err != nil {
		return nil, "", err
	}

	var connector networkingv1alpha1.Connector
	err = cl.GetAPIReader().Get(ctx, types.NamespacedName{Namespace: owner.namespace, Name: owner.name}, &connector)
	if notfound.About(err, networkingv1alpha1.GroupVersion.WithResource("connectors").GroupResource(), owner.name) {
		return nil, "connector_gone", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("get Connector: %w", err)
	}
	return &connector, "", nil
}
