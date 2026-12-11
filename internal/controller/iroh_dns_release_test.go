// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"

	networkingv1alpha1 "go.datum.net/network-services-operator/api/v1alpha1"
	"go.datum.net/network-services-operator/internal/connectorbinding"
	"go.datum.net/network-services-operator/internal/iroh"
)

const (
	goneProject   = "gone-project"
	orphanName    = "iroh-orphan"
	otherOwnerUID = "bbbbbbbb-0000-0000-0000-000000000002"

	dnsRecordSetFinalizer = "dns.networking.miloapis.com/finalize-dnsrecordset"
)

func newIrohReleaseFixture(t *testing.T, orphanRelease connectorbinding.Mode) *irohBindingFixture {
	t.Helper()
	f := newIrohBindingFixture(t, connectorbinding.Observe, "", nil)
	f.r.Config.Connector.Iroh.OrphanRelease = orphanRelease
	f.reconcile(t)
	require.Equal(t, []string{f.recordKey.Name}, f.claimed(t))
	return f
}

func (f *irohBindingFixture) setPublicKey(t *testing.T, publicKey *networkingv1alpha1.ConnectorConnectionDetailsPublicKey) {
	t.Helper()
	var c networkingv1alpha1.Connector
	require.NoError(t, f.upstream.Get(context.Background(), client.ObjectKeyFromObject(f.connector), &c))
	c.Status.ConnectionDetails = nil
	if publicKey != nil {
		c.Status.ConnectionDetails = &networkingv1alpha1.ConnectorConnectionDetails{
			Type:      networkingv1alpha1.PublicKeyConnectorConnectionType,
			PublicKey: publicKey,
		}
	}
	require.NoError(t, f.upstream.Status().Update(context.Background(), &c))
}

func (f *irohBindingFixture) changeKey(t *testing.T) string {
	t.Helper()
	f.setPublicKey(t, &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{Id: testEndpointHex, HomeRelay: testRelayURL})
	z32, err := iroh.EndpointHexToZ32(testEndpointHex)
	require.NoError(t, err)
	return irohDNSRecordSetName(z32)
}

func (f *irohBindingFixture) loseKey(t *testing.T) {
	t.Helper()
	f.setPublicKey(t, nil)
}

func (f *irohBindingFixture) deleteConnector(t *testing.T) {
	t.Helper()
	require.NoError(t, f.upstream.Delete(context.Background(), f.connector))
}

func (f *irohBindingFixture) claimed(t *testing.T) []string {
	t.Helper()
	var list dnsv1alpha1.DNSRecordSetList
	require.NoError(t, f.downstream.List(context.Background(), &list,
		client.InNamespace(f.recordKey.Namespace), client.MatchingLabels{irohDNSClaimedByUIDLabel: testConnectorUID}))
	names := make([]string, 0, len(list.Items))
	for _, drs := range list.Items {
		names = append(names, drs.Name)
	}
	return names
}

func (f *irohBindingFixture) plant(t *testing.T, change func(*dnsv1alpha1.DNSRecordSet)) client.ObjectKey {
	t.Helper()
	drs := &dnsv1alpha1.DNSRecordSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      orphanName,
			Namespace: f.recordKey.Namespace,
			Labels: map[string]string{
				irohDNSClaimedByUIDLabel:       testConnectorUID,
				irohDNSConnectorClusterLabel:   encodeIrohClusterLabel("/" + bindingTestProject),
				irohDNSConnectorNamespaceLabel: f.connector.Namespace,
				irohDNSConnectorNameLabel:      f.connector.Name,
			},
		},
		Spec: dnsv1alpha1.DNSRecordSetSpec{
			RecordType: dnsv1alpha1.RRTypeTXT,
			Records:    []dnsv1alpha1.RecordEntry{{Name: "_iroh.left", TXT: &dnsv1alpha1.TXTRecordSpec{Content: "relay=" + testRelayURL}}},
		},
	}
	drs.Spec.DNSZoneRef.Name = f.r.Config.Connector.Iroh.DNSZoneRef.Name
	change(drs)
	require.NoError(t, f.downstream.Create(context.Background(), drs))
	return client.ObjectKeyFromObject(drs)
}

func (f *irohBindingFixture) exists(t *testing.T, key client.ObjectKey) bool {
	t.Helper()
	err := f.downstream.Get(context.Background(), key, &dnsv1alpha1.DNSRecordSet{})
	require.NoError(t, client.IgnoreNotFound(err))
	return err == nil
}

func setLabel(key, value string) func(*dnsv1alpha1.DNSRecordSet) {
	return func(drs *dnsv1alpha1.DNSRecordSet) { drs.Labels[key] = value }
}

type fakeProjects struct {
	clusters map[string]cluster.Cluster
	gone     map[string]bool
	err      error
	goneErr  error
}

func (p *fakeProjects) ClusterForProject(_ context.Context, project string) (cluster.Cluster, error) {
	if p.err != nil {
		return nil, p.err
	}
	if cl, ok := p.clusters[project]; ok {
		return cl, nil
	}
	return nil, multicluster.ErrClusterNotFound
}

func (p *fakeProjects) ProjectDeleted(_ context.Context, project string) (bool, error) {
	return p.gone[project], p.goneErr
}

func (f *irohBindingFixture) orphans(mode connectorbinding.Mode) *IrohDNSOrphanSweep {
	return &IrohDNSOrphanSweep{
		Downstream: f.r.Downstream,
		Projects: &fakeProjects{
			clusters: map[string]cluster.Cluster{bindingTestProject: &fakeCluster{cl: f.upstream}},
			gone:     map[string]bool{goneProject: true},
		},
		ZoneRef: f.r.Config.Connector.Iroh.DNSZoneRef,
		Mode:    mode,
	}
}

func orphanedCount() float64 {
	return testutil.ToFloat64(irohDNSOrphanedRecordSets)
}

func TestIrohDNSReconcile_KeyChangeReleasesTheOldRecord(t *testing.T) {
	f := newIrohReleaseFixture(t, connectorbinding.Enforce)

	current := f.changeKey(t)
	f.reconcile(t)

	assert.Equal(t, []string{current}, f.claimed(t))
}

func TestIrohDNSReconcile_KeyChangeKeepsTheOldRecordInObserve(t *testing.T) {
	for _, mode := range []connectorbinding.Mode{"", connectorbinding.Observe} {
		t.Run(string(mode), func(t *testing.T) {
			f := newIrohReleaseFixture(t, mode)

			current := f.changeKey(t)
			f.reconcile(t)

			assert.ElementsMatch(t, []string{f.recordKey.Name, current}, f.claimed(t))
		})
	}
}

func TestIrohDNSReconcile_DeletionReleasesEveryRecordTheConnectorClaims(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *irohBindingFixture){
		"after a key change":           func(t *testing.T, f *irohBindingFixture) { f.changeKey(t) },
		"after its status lost a key":  func(t *testing.T, f *irohBindingFixture) { f.loseKey(t) },
		"with the key it publishes":    func(*testing.T, *irohBindingFixture) {},
		"with a record of another key": func(t *testing.T, f *irohBindingFixture) { f.plant(t, func(*dnsv1alpha1.DNSRecordSet) {}) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newIrohReleaseFixture(t, connectorbinding.Enforce)
			foreign := f.plant(t, func(drs *dnsv1alpha1.DNSRecordSet) {
				drs.Name = "iroh-of-another-connector"
				drs.Labels[irohDNSClaimedByUIDLabel] = otherOwnerUID
			})
			elsewhere := f.plant(t, func(drs *dnsv1alpha1.DNSRecordSet) { drs.Namespace = "another-namespace" })
			change(t, f)

			f.deleteConnector(t)
			f.reconcile(t)

			assert.Empty(t, f.claimed(t))
			assert.True(t, f.exists(t, foreign), "a record set another Connector claims must stay")
			assert.True(t, f.exists(t, elsewhere), "a record set outside the zone's namespace must stay")
			err := f.upstream.Get(context.Background(), client.ObjectKeyFromObject(f.connector), &networkingv1alpha1.Connector{})
			assert.True(t, apierrors.IsNotFound(err), "the finalizer must be removed once the record sets are released")
		})
	}
}

func TestIrohDNSReconcile_KeepsTheRecordOfALiveConnectorWithNoKey(t *testing.T) {
	f := newIrohReleaseFixture(t, connectorbinding.Enforce)

	f.loseKey(t)
	f.reconcile(t)

	assert.Equal(t, []string{f.recordKey.Name}, f.claimed(t))
}

func TestIrohDNSReconcile_KeepsARecordTakenOverSinceTheList(t *testing.T) {
	f := newIrohReleaseFixture(t, connectorbinding.Enforce)
	f.changeKey(t)
	f.r.Downstream = &fakeCluster{cl: &changedAfterRead{Client: f.downstream, change: setLabel(irohDNSClaimedByUIDLabel, otherOwnerUID)}}

	_, err := f.r.Reconcile(context.Background(), f.request())

	require.Error(t, err)
	assert.True(t, f.exists(t, f.recordKey), "a record set another Connector took over must stay")
}

func TestIrohDNSReconcile_KeepsTheOldRecordUntilTheNewOneIsWritten(t *testing.T) {
	f := newIrohReleaseFixture(t, connectorbinding.Enforce)
	f.changeKey(t)
	f.r.Downstream = &fakeCluster{cl: refusedCreate{Client: f.downstream}}

	_, err := f.r.Reconcile(context.Background(), f.request())

	require.Error(t, err)
	assert.True(t, f.exists(t, f.recordKey), "the old record set stays while the new one cannot be written")
}

type refusedCreate struct {
	client.Client
}

func (refusedCreate) Create(context.Context, client.Object, ...client.CreateOption) error {
	return errors.New("create refused")
}

func TestIrohDNSReconcile_LeavesARecordBeingDeletedAlone(t *testing.T) {
	f := newIrohReleaseFixture(t, connectorbinding.Enforce)
	orphan := f.plant(t, func(drs *dnsv1alpha1.DNSRecordSet) { drs.Finalizers = []string{dnsRecordSetFinalizer} })
	f.reconcile(t)
	require.True(t, f.exists(t, orphan), "the DNS finalizer holds the record set")
	f.r.Downstream = &fakeCluster{cl: &changedAfterRead{Client: f.downstream, change: setLabel("example.test/written", "again")}}

	_, err := f.r.Reconcile(context.Background(), f.request())

	require.NoError(t, err, "a record set that is being deleted is not deleted again")
}

func TestIrohDNSOrphans_CountsThenReleases(t *testing.T) {
	for reason, change := range map[string]func(*dnsv1alpha1.DNSRecordSet){
		"project gone":       setLabel(irohDNSConnectorClusterLabel, encodeIrohClusterLabel(goneProject)),
		"connector gone":     setLabel(irohDNSConnectorNameLabel, "gone-connector"),
		"connector replaced": setLabel(irohDNSClaimedByUIDLabel, otherOwnerUID),
		"key changed":        func(*dnsv1alpha1.DNSRecordSet) {},
	} {
		t.Run(reason, func(t *testing.T) {
			f := newIrohReleaseFixture(t, connectorbinding.Observe)
			orphan := f.plant(t, change)

			r := f.orphans(connectorbinding.Observe)
			err := r.sweep(context.Background())
			require.NoError(t, err)
			assert.True(t, f.exists(t, orphan), "observe must not delete")
			assert.Equal(t, 1.0, orphanedCount())

			r.Mode = connectorbinding.Enforce
			err = r.sweep(context.Background())
			require.NoError(t, err)
			assert.False(t, f.exists(t, orphan), "enforce must delete")
			assert.Equal(t, 1.0, orphanedCount(), "a sweep counts what it found")

			err = r.sweep(context.Background())
			require.NoError(t, err)
			assert.Equal(t, 0.0, orphanedCount(), "a record set that is gone must not count")
			assert.True(t, f.exists(t, f.recordKey), "the live Connector's record set must stay")
		})
	}
}

func TestIrohDNSOrphans_CountsARecordUntilItIsGone(t *testing.T) {
	f := newIrohReleaseFixture(t, connectorbinding.Observe)
	orphan := f.plant(t, func(drs *dnsv1alpha1.DNSRecordSet) {
		setLabel(irohDNSConnectorNameLabel, "gone-connector")(drs)
		drs.Finalizers = []string{dnsRecordSetFinalizer}
	})
	r := f.orphans(connectorbinding.Enforce)

	for range 2 {
		err := r.sweep(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1.0, orphanedCount())
	}
	assert.True(t, f.exists(t, orphan), "the DNS finalizer holds the record set")

	var drs dnsv1alpha1.DNSRecordSet
	require.NoError(t, f.downstream.Get(context.Background(), orphan, &drs))
	controllerutil.RemoveFinalizer(&drs, dnsRecordSetFinalizer)
	require.NoError(t, f.downstream.Update(context.Background(), &drs))
	err := r.sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0.0, orphanedCount())
}

func TestIrohDNSOrphans_KeepsWhatItCannotProveOrphaned(t *testing.T) {
	inUnreadyProject := setLabel(irohDNSConnectorClusterLabel, encodeIrohClusterLabel("not-ready-project"))
	inGoneProject := setLabel(irohDNSConnectorClusterLabel, encodeIrohClusterLabel(goneProject))
	ofGoneConnector := setLabel(irohDNSConnectorNameLabel, "gone-connector")
	unchanged := func(*dnsv1alpha1.DNSRecordSet) {}
	noSetup := func(*testing.T, *irohBindingFixture, *IrohDNSOrphanSweep) {}
	readFails := func(readErr error) func(*testing.T, *irohBindingFixture, *IrohDNSOrphanSweep) {
		return func(_ *testing.T, f *irohBindingFixture, r *IrohDNSOrphanSweep) {
			r.Projects = &fakeProjects{clusters: map[string]cluster.Cluster{
				bindingTestProject: &fakeCluster{cl: f.upstream, reader: failingReader{err: readErr}},
			}}
		}
	}

	for name, tc := range map[string]struct {
		plant   func(*dnsv1alpha1.DNSRecordSet)
		setup   func(*testing.T, *irohBindingFixture, *IrohDNSOrphanSweep)
		wantErr bool
	}{
		"a project that exists and is not Ready": {plant: inUnreadyProject, setup: noSetup},
		"a project that is not registered yet": {plant: inGoneProject, wantErr: true, setup: func(_ *testing.T, _ *irohBindingFixture, r *IrohDNSOrphanSweep) {
			r.Projects = &fakeProjects{err: errors.New("project is not registered yet"), gone: map[string]bool{goneProject: true}}
		}},
		"a project whose existence cannot be read": {plant: inGoneProject, wantErr: true, setup: func(_ *testing.T, _ *irohBindingFixture, r *IrohDNSOrphanSweep) {
			r.Projects = &fakeProjects{goneErr: errors.New("connection refused")}
		}},
		"a Connector that cannot be read": {plant: ofGoneConnector, wantErr: true, setup: readFails(
			apierrors.NewForbidden(networkingv1alpha1.GroupVersion.WithResource("connectors").GroupResource(), "edge-1", errors.New("denied")))},
		"a control plane that does not serve Connectors": {plant: ofGoneConnector, wantErr: true, setup: readFails(
			apierrors.NewGenericServerResponse(http.StatusNotFound, "get", networkingv1alpha1.GroupVersion.WithResource("connectors").GroupResource(), "edge-1", "404 page not found", 0, true))},
		"a control plane whose project is not found": {plant: ofGoneConnector, wantErr: true, setup: readFails(
			apierrors.NewNotFound(schema.GroupResource{Group: "resourcemanager.miloapis.com", Resource: "projects"}, bindingTestProject))},
		"a not found about another Connector": {plant: ofGoneConnector, wantErr: true, setup: readFails(
			apierrors.NewNotFound(networkingv1alpha1.GroupVersion.WithResource("connectors").GroupResource(), "edge-2"))},
		"a not found with no details": {plant: ofGoneConnector, wantErr: true, setup: readFails(&apierrors.StatusError{ErrStatus: metav1.Status{
			Status: metav1.StatusFailure, Code: http.StatusNotFound, Reason: metav1.StatusReasonNotFound}})},
		"a Connector with no key": {plant: unchanged, setup: func(t *testing.T, f *irohBindingFixture, _ *IrohDNSOrphanSweep) { f.loseKey(t) }},
		"a Connector with a key that does not decode": {plant: unchanged, setup: func(t *testing.T, f *irohBindingFixture, _ *IrohDNSOrphanSweep) {
			f.setPublicKey(t, &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{Id: "not-a-key"})
		}},
		"no claim":                          {plant: setLabel(irohDNSClaimedByUIDLabel, ""), setup: noSetup},
		"no owner project":                  {plant: setLabel(irohDNSConnectorClusterLabel, ""), setup: emptyProjectIsTheLocalCluster},
		"an owner project of no characters": {plant: setLabel(irohDNSConnectorClusterLabel, "cluster-"), setup: emptyProjectIsTheLocalCluster},
		"no owner namespace":                {plant: setLabel(irohDNSConnectorNamespaceLabel, ""), setup: noSetup},
		"no owner name":                     {plant: setLabel(irohDNSConnectorNameLabel, ""), setup: noSetup},
		"another zone":                      {plant: func(drs *dnsv1alpha1.DNSRecordSet) { drs.Spec.DNSZoneRef.Name = "another-zone" }, setup: noSetup},
		"another namespace":                 {plant: func(drs *dnsv1alpha1.DNSRecordSet) { drs.Namespace = "another-namespace" }, setup: noSetup},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIrohReleaseFixture(t, connectorbinding.Observe)
			kept := f.plant(t, tc.plant)
			r := f.orphans(connectorbinding.Enforce)
			tc.setup(t, f, r)

			err := r.sweep(context.Background())

			assert.Equal(t, tc.wantErr, err != nil, "error: %v", err)
			assert.True(t, f.exists(t, kept))
			assert.Equal(t, 0.0, orphanedCount())
		})
	}
}

func emptyProjectIsTheLocalCluster(_ *testing.T, f *irohBindingFixture, r *IrohDNSOrphanSweep) {
	r.Projects = &fakeProjects{clusters: map[string]cluster.Cluster{
		"": &fakeCluster{cl: f.upstream}, bindingTestProject: &fakeCluster{cl: f.upstream},
	}}
}

func TestIrohDNSOrphans_KeepsTheRecordOfALiveConnector(t *testing.T) {
	f := newIrohReleaseFixture(t, connectorbinding.Observe)

	res, err := f.orphans(connectorbinding.Enforce).Reconcile(context.Background(), reconcile.Request{})

	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{RequeueAfter: irohOrphanSweepInterval}, res, "the next sweep is in an hour")
	assert.True(t, f.exists(t, f.recordKey))
	assert.Equal(t, 0.0, orphanedCount())
}

func TestIrohDNSOrphans_HandsAPredecessorsRecordToTheConnectorCreatedAgain(t *testing.T) {
	f := newIrohReleaseFixture(t, connectorbinding.Observe)
	var drs dnsv1alpha1.DNSRecordSet
	require.NoError(t, f.downstream.Get(context.Background(), f.recordKey, &drs))
	drs.Labels[irohDNSClaimedByUIDLabel] = otherOwnerUID
	require.NoError(t, f.downstream.Update(context.Background(), &drs))

	require.NoError(t, f.orphans(connectorbinding.Enforce).sweep(context.Background()))
	require.True(t, f.exists(t, f.recordKey), "the sweep keeps the record set that the predecessor claims")
	f.reconcile(t)

	assert.Equal(t, []string{f.recordKey.Name}, f.claimed(t), "the Connector takes the record set of its key over")
}

func TestIrohDNSRelease_HandsTheOwnersOldRecordToASecondConnectorWithTheSameKey(t *testing.T) {
	for name, release := range map[string]func(*testing.T, *irohBindingFixture){
		"at the owner's key change": func(t *testing.T, f *irohBindingFixture) {
			f.r.Config.Connector.Iroh.OrphanRelease = connectorbinding.Enforce
			f.changeKey(t)
			f.reconcile(t)
		},
		"at the sweep": func(t *testing.T, f *irohBindingFixture) {
			f.changeKey(t)
			f.reconcile(t)
			require.NoError(t, f.orphans(connectorbinding.Enforce).sweep(context.Background()))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIrohReleaseFixture(t, connectorbinding.Observe)
			second := f.addConnectorWithTheSameKey(t, "edge-2", otherOwnerUID)
			f.reconcileConnector(t, second)

			release(t, f)
			require.True(t, f.exists(t, f.recordKey), "the record set of the owner's old key stays")
			f.reconcileConnector(t, second)

			assert.Equal(t, otherOwnerUID, f.claimOf(t, f.recordKey), "it passes to the second Connector")
		})
	}
}

func TestIrohDNSRelease_HandsTheRecordToASecondConnectorWhenTheOwnerHasNoPublishableAddress(t *testing.T) {
	f := newIrohReleaseFixture(t, connectorbinding.Observe)
	second := f.addConnectorWithTheSameKey(t, "edge-2", otherOwnerUID)
	f.reconcileConnector(t, second)
	id, _ := bindingTestKey(t)
	f.setPublicKey(t, &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
		Id:        id,
		Addresses: []networkingv1alpha1.PublicKeyConnectorAddress{{Address: "10.0.0.1", Port: 4433}},
	})

	f.reconcile(t)

	require.True(t, f.exists(t, f.recordKey), "the record set stays")
	assert.Equal(t, otherOwnerUID, f.claimOf(t, f.recordKey), "it passes to the second Connector")
}

func (f *irohBindingFixture) addConnectorWithTheSameKey(t *testing.T, name, uid string) client.ObjectKey {
	t.Helper()
	c := f.connector.DeepCopy()
	c.Name, c.UID, c.ResourceVersion = name, types.UID(uid), ""
	require.NoError(t, f.upstream.Create(context.Background(), c))
	return client.ObjectKeyFromObject(c)
}

func (f *irohBindingFixture) reconcileConnector(t *testing.T, key client.ObjectKey) {
	t.Helper()
	request := f.request()
	request.NamespacedName = key
	_, err := f.r.Reconcile(context.Background(), request)
	require.NoError(t, err)
}

func (f *irohBindingFixture) claimOf(t *testing.T, key client.ObjectKey) string {
	t.Helper()
	var drs dnsv1alpha1.DNSRecordSet
	require.NoError(t, f.downstream.Get(context.Background(), key, &drs))
	return drs.Labels[irohDNSClaimedByUIDLabel]
}

func TestIrohDNSOrphans_KeepsARecordWrittenAgainSinceTheRead(t *testing.T) {
	f := newIrohReleaseFixture(t, connectorbinding.Observe)
	orphan := f.plant(t, setLabel(irohDNSConnectorNameLabel, "gone-connector"))
	r := f.orphans(connectorbinding.Enforce)
	r.Downstream = &fakeCluster{cl: &changedAfterRead{Client: f.downstream, change: setLabel(irohDNSClaimedByUIDLabel, otherOwnerUID)}}

	res, err := r.Reconcile(context.Background(), reconcile.Request{})

	require.Error(t, err)
	assert.Zero(t, res, "a failed sweep is retried with a backoff")
	assert.True(t, f.exists(t, orphan))
}

type failingReader struct {
	client.Reader
	err error
}

func (r failingReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.err
}

type changedAfterRead struct {
	client.Client
	change func(*dnsv1alpha1.DNSRecordSet)
}

func (c *changedAfterRead) write(ctx context.Context, key client.ObjectKey) error {
	var drs dnsv1alpha1.DNSRecordSet
	if err := c.Client.Get(ctx, key, &drs); err != nil {
		return client.IgnoreNotFound(err)
	}
	c.change(&drs)
	return c.Update(ctx, &drs)
}

func (c *changedAfterRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	return c.write(ctx, key)
}

func (c *changedAfterRead) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	for _, drs := range list.(*dnsv1alpha1.DNSRecordSetList).Items {
		if err := c.write(ctx, types.NamespacedName{Namespace: drs.Namespace, Name: drs.Name}); err != nil {
			return err
		}
	}
	return nil
}
