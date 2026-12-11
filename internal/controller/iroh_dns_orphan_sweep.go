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
		"With connector.iroh.orphanRelease enforce the sweep hands each one to a waiting Connector or deletes it, so a value that stays across sweeps means the write fails.",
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
		orphan, err := s.settle(ctx, &claimed.Items[i])
		if err != nil {
			errs = append(errs, err)
		}
		if orphan {
			orphans++
		}
	}
	irohDNSOrphanedRecordSets.Set(float64(orphans))
	return errors.Join(errs...)
}

func (s *IrohDNSOrphanSweep) settle(ctx context.Context, drs *dnsv1alpha1.DNSRecordSet) (bool, error) {
	owner := irohClaimOf(drs)
	if !s.isOurRecordSet(drs, owner) {
		return false, nil
	}
	reason, err := s.orphanReason(ctx, drs, owner)
	if err != nil {
		return false, fmt.Errorf("DNSRecordSet %s: %w", drs.Name, err)
	}
	alive, gone, err := readIrohClaims(ctx, drs, s.connectorOf)
	if err != nil {
		return reason != "", fmt.Errorf("DNSRecordSet %s: %w", drs.Name, err)
	}
	if reason == "" {
		return false, s.enforce(func(c client.Client) error { return dropIrohClaims(ctx, c, drs, gone) })
	}
	log.FromContext(ctx).WithValues(owner.keysAndValues()...).Info("no Connector publishes this iroh DNS record set",
		"dnsRecordSet", drs.Name, "reason", reason, "waitingConnectors", len(alive))
	return true, s.enforce(func(c client.Client) error { return releaseIrohRecordSet(ctx, c, drs, alive, gone) })
}

func (s *IrohDNSOrphanSweep) enforce(write func(client.Client) error) error {
	if !s.Mode.Enforcing() {
		return nil
	}
	return write(s.Downstream.GetClient())
}

type irohConnectorRead func(context.Context, irohClaim) (*networkingv1alpha1.Connector, string, error)

func readIrohClaims(ctx context.Context, drs *dnsv1alpha1.DNSRecordSet, read irohConnectorRead) ([]irohClaim, []irohClaim, error) {
	var alive, gone []irohClaim
	var errs []error
	for _, claim := range irohClaimantsOf(drs) {
		connector, reason, err := read(ctx, claim)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("claimant %s/%s: %w", claim.namespace, claim.name, err))
		case connector != nil && claim.heldBy(connector, drs.Name):
			alive = append(alive, claim)
		case connector != nil || reason != "":
			gone = append(gone, claim)
		default:
			errs = append(errs, fmt.Errorf("claimant %s/%s: project %s is not ready", claim.namespace, claim.name, claim.cluster))
		}
	}
	return alive, gone, errors.Join(errs...)
}

func readIrohConnector(ctx context.Context, reader client.Reader, claim irohClaim) (*networkingv1alpha1.Connector, string, error) {
	var connector networkingv1alpha1.Connector
	err := reader.Get(ctx, types.NamespacedName{Namespace: claim.namespace, Name: claim.name}, &connector)
	if notfound.About(err, networkingv1alpha1.GroupVersion.WithResource("connectors").GroupResource(), claim.name) {
		return nil, "connector_gone", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("get Connector: %w", err)
	}
	return &connector, "", nil
}

func (s *IrohDNSOrphanSweep) orphanReason(ctx context.Context, drs *dnsv1alpha1.DNSRecordSet, owner irohClaim) (string, error) {
	connector, reason, err := s.connectorOf(ctx, owner)
	if connector == nil {
		return reason, err
	}
	z32, err := connectorEndpointZ32(connector)
	keyless := err != nil || z32 == ""
	switch {
	case !keyless && irohDNSRecordSetName(z32) == drs.Name:
		return "", nil
	case string(connector.UID) != owner.uid:
		return "connector_replaced", nil
	case keyless:
		return "", nil
	}
	return "key_changed", nil
}

func (s *IrohDNSOrphanSweep) isOurRecordSet(drs *dnsv1alpha1.DNSRecordSet, owner irohClaim) bool {
	return drs.Spec.DNSZoneRef.Name == s.ZoneRef.Name &&
		owner.uid != "" && owner.cluster != "" && owner.namespace != "" && owner.name != ""
}

func (s *IrohDNSOrphanSweep) connectorOf(ctx context.Context, claim irohClaim) (*networkingv1alpha1.Connector, string, error) {
	return readProjectConnector(ctx, s.Projects, claim)
}

// readProjectConnector reads the Connector of a claim from its project. A
// project or a Connector that is gone gives a reason. A project that exists
// but is not ready gives neither a Connector nor a reason.
func readProjectConnector(ctx context.Context, projects ProjectDirectory, claim irohClaim) (*networkingv1alpha1.Connector, string, error) {
	cl, err := projects.ClusterForProject(ctx, claim.cluster)
	if errors.Is(err, multicluster.ErrClusterNotFound) {
		deleted, err := projects.ProjectDeleted(ctx, claim.cluster)
		if err != nil || !deleted {
			return nil, "", err
		}
		return nil, "project_gone", nil
	}
	if err != nil {
		return nil, "", err
	}
	return readIrohConnector(ctx, cl.GetAPIReader(), claim)
}
