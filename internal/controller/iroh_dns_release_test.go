// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"crypto/ed25519"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"

	networkingv1alpha1 "go.datum.net/network-services-operator/api/v1alpha1"
	"go.datum.net/network-services-operator/internal/connectorbinding"
	"go.datum.net/network-services-operator/internal/iroh"
)

const (
	releaseProject = "release-project"

	downstreamCacheSyncTimeout = 10 * time.Second
	downstreamCacheSyncPoll    = 50 * time.Millisecond
)

type irohReleaseFixture struct {
	t   *testing.T
	ctx context.Context

	scheme     *runtime.Scheme
	project    client.Client
	live       client.WithWatch
	downstream cluster.Cluster
	cached     client.WithWatch

	r         *IrohDNSReconciler
	class     string
	zone      string
	connector client.ObjectKey
	uid       string
}

func newIrohReleaseFixture(t *testing.T, mode connectorbinding.Mode) *irohReleaseFixture {
	t.Helper()
	started := sharedPlanes(t)
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, networkingv1alpha1.AddToScheme(s))
	require.NoError(t, dnsv1alpha1.AddToScheme(s))
	project, err := client.New(started[0].config, client.Options{Scheme: s})
	require.NoError(t, err)
	live, err := client.NewWithWatch(started[1].config, client.Options{Scheme: s})
	require.NoError(t, err)
	downstream, err := cluster.New(started[1].config, func(o *cluster.Options) { o.Scheme = s })
	require.NoError(t, err)
	cached, err := client.NewWithWatch(started[1].config, client.Options{Scheme: s, Cache: &client.CacheOptions{Reader: downstream.GetCache()}})
	require.NoError(t, err)

	suffix := scenarioSuffix(t)
	ctx, cancel := context.WithCancel(context.Background())
	f := &irohReleaseFixture{t: t, ctx: ctx, scheme: s, project: project, live: live, downstream: downstream, cached: cached, class: "iroh-" + suffix, zone: "dns-" + suffix}

	provider := &staticProvider{clusters: map[string]cluster.Cluster{
		releaseProject: &planeCluster{scheme: s, client: project},
	}}
	mgr, err := mcmanager.New(started[0].config, provider, ctrl.Options{
		Scheme:     s,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: ctrlconfig.Controller{SkipNameValidation: ptr.To(true)},
	})
	require.NoError(t, err)
	f.r = newReconciler()
	f.r.Config.Connector.KeyBinding = mode
	f.r.Config.Connector.Iroh.DNSZoneRef.Namespace = f.zone
	f.r.Downstream = downstream
	require.NoError(t, f.r.SetupWithManager(mgr))

	stopped := make(chan error, 1)
	go func() { stopped <- downstream.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-stopped)
	})
	syncCtx, synced := context.WithTimeout(ctx, downstreamCacheSyncTimeout)
	defer synced()
	require.True(t, downstream.GetCache().WaitForCacheSync(syncCtx), "the downstream cache syncs")

	require.NoError(t, live.Create(f.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: f.zone}}))
	require.NoError(t, project.Create(f.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "proj-" + suffix}}))
	require.NoError(t, project.Create(f.ctx, &networkingv1alpha1.ConnectorClass{
		ObjectMeta: metav1.ObjectMeta{Name: f.class},
		Spec:       networkingv1alpha1.ConnectorClassSpec{ControllerName: "networking.datumapis.com/datum-connect"},
	}))
	connector := &networkingv1alpha1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "proj-" + suffix, Finalizers: []string{irohDNSFinalizer}},
		Spec:       networkingv1alpha1.ConnectorSpec{ConnectorClassName: f.class},
	}
	require.NoError(t, project.Create(f.ctx, connector))
	f.connector = client.ObjectKeyFromObject(connector)
	f.uid = string(connector.UID)

	f.report(f.boundKey(1))
	f.reconcile()
	require.Equal(t, []string{f.setOf(1)}, f.claimed(), "the Connector publishes the record set of its key")
	return f
}

func releaseTestKey(seed byte) (string, ed25519.PrivateKey) {
	return endpointTestKey(slices.Repeat([]byte{seed}, ed25519.SeedSize))
}

func (f *irohReleaseFixture) unboundKey(seed byte) *networkingv1alpha1.ConnectorConnectionDetailsPublicKey {
	id, _ := releaseTestKey(seed)
	return &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
		Id:        id,
		HomeRelay: testRelayURL,
		Addresses: []networkingv1alpha1.PublicKeyConnectorAddress{{Address: testPublicIPv4, Port: 4433}},
	}
}

func (f *irohReleaseFixture) boundKey(seed byte) *networkingv1alpha1.ConnectorConnectionDetailsPublicKey {
	publicKey := f.unboundKey(seed)
	_, priv := releaseTestKey(seed)
	publicKey.Binding = signedKeyBinding(priv, f.uid, publicKey.Id)
	return publicKey
}

func (f *irohReleaseFixture) setOf(seed byte) string {
	f.t.Helper()
	id, _ := releaseTestKey(seed)
	z32, err := iroh.EndpointHexToZ32(id)
	require.NoError(f.t, err)
	return irohDNSRecordSetName(z32)
}

func (f *irohReleaseFixture) report(publicKey *networkingv1alpha1.ConnectorConnectionDetailsPublicKey) {
	f.t.Helper()
	var c networkingv1alpha1.Connector
	require.NoError(f.t, f.project.Get(f.ctx, f.connector, &c))
	c.Status.ConnectionDetails = nil
	if publicKey != nil {
		c.Status.ConnectionDetails = &networkingv1alpha1.ConnectorConnectionDetails{
			Type:      networkingv1alpha1.PublicKeyConnectorConnectionType,
			PublicKey: publicKey,
		}
	}
	require.NoError(f.t, f.project.Status().Update(f.ctx, &c))
}

func (f *irohReleaseFixture) request() mcreconcile.Request {
	return mcreconcile.Request{ClusterName: releaseProject, Request: ctrl.Request{NamespacedName: f.connector}}
}

func (f *irohReleaseFixture) listSets(reader client.Reader, describe func(*dnsv1alpha1.DNSRecordSet) string, opts ...client.ListOption) ([]string, error) {
	var list dnsv1alpha1.DNSRecordSetList
	if err := reader.List(f.ctx, &list, append([]client.ListOption{client.InNamespace(f.zone)}, opts...)...); err != nil {
		return nil, err
	}
	described := make([]string, 0, len(list.Items))
	for i := range list.Items {
		described = append(described, describe(&list.Items[i]))
	}
	slices.Sort(described)
	return described, nil
}

func (f *irohReleaseFixture) versions(reader client.Reader) ([]string, error) {
	return f.listSets(reader, func(drs *dnsv1alpha1.DNSRecordSet) string { return drs.Name + "@" + drs.ResourceVersion })
}

func (f *irohReleaseFixture) settle() {
	f.t.Helper()
	require.Eventually(f.t, func() bool {
		fromAPIServer, err := f.versions(f.live)
		if err != nil {
			return false
		}
		fromCache, err := f.versions(f.cached)
		return err == nil && slices.Equal(fromAPIServer, fromCache)
	}, downstreamCacheSyncTimeout, downstreamCacheSyncPoll, "the downstream cache shows the record sets of the API server")
}

func (f *irohReleaseFixture) tryReconcile() (ctrl.Result, error) {
	f.t.Helper()
	f.settle()
	return f.r.Reconcile(f.ctx, f.request())
}

func (f *irohReleaseFixture) reconcile() {
	f.t.Helper()
	result, err := f.tryReconcile()
	require.NoError(f.t, err)
	require.Zero(f.t, result, "the reconcile finishes")
}

func (f *irohReleaseFixture) claimed() []string {
	f.t.Helper()
	names, err := f.listSets(f.live, func(drs *dnsv1alpha1.DNSRecordSet) string { return drs.Name }, client.MatchingLabels{irohDNSClaimedByUIDLabel: f.uid})
	require.NoError(f.t, err)
	return names
}

func (f *irohReleaseFixture) createSet(name string, labels map[string]string) client.ObjectKey {
	f.t.Helper()
	drs := &dnsv1alpha1.DNSRecordSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.zone, Labels: labels},
		Spec: dnsv1alpha1.DNSRecordSetSpec{
			DNSZoneRef: corev1.LocalObjectReference{Name: f.r.Config.Connector.Iroh.DNSZoneRef.Name},
			RecordType: dnsv1alpha1.RRTypeTXT,
			Records:    []dnsv1alpha1.RecordEntry{{Name: "_iroh." + name, TXT: &dnsv1alpha1.TXTRecordSpec{Content: "relay=" + testRelayURL}}},
		},
	}
	require.NoError(f.t, f.live.Create(f.ctx, drs))
	return client.ObjectKeyFromObject(drs)
}

func (f *irohReleaseFixture) claimLabels(uid, connectorName string) map[string]string {
	return irohDNSClaimLabels(releaseProject, &networkingv1alpha1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: connectorName, Namespace: f.connector.Namespace, UID: types.UID(uid)},
	})
}

func (f *irohReleaseFixture) foreignSet() client.ObjectKey {
	f.t.Helper()
	return f.createSet("iroh-of-another-connector", f.claimLabels(holderUID, "another"))
}

func (f *irohReleaseFixture) exists(key client.ObjectKey) bool {
	f.t.Helper()
	err := f.live.Get(f.ctx, key, &dnsv1alpha1.DNSRecordSet{})
	require.NoError(f.t, client.IgnoreNotFound(err))
	return err == nil
}

func TestIrohDNSRelease_AKeyChangeReleasesTheSetOfTheOldKey(t *testing.T) {
	for _, mode := range []connectorbinding.Mode{connectorbinding.Observe, connectorbinding.Enforce} {
		t.Run(string(mode), func(t *testing.T) {
			f := newIrohReleaseFixture(t, mode)
			foreign := f.foreignSet()

			f.report(f.boundKey(2))
			f.reconcile()

			assert.Equal(t, []string{f.setOf(2)}, f.claimed())
			assert.True(t, f.exists(foreign), "a record set another Connector claims must stay")
		})
	}
}

func (f *irohReleaseFixture) deleteConnector() {
	f.t.Helper()
	require.NoError(f.t, f.project.Delete(f.ctx, &networkingv1alpha1.Connector{ObjectMeta: metav1.ObjectMeta{Name: f.connector.Name, Namespace: f.connector.Namespace}}))
}

func (f *irohReleaseFixture) gone() bool {
	f.t.Helper()
	err := f.project.Get(f.ctx, f.connector, &networkingv1alpha1.Connector{})
	require.NoError(f.t, client.IgnoreNotFound(err))
	return apierrors.IsNotFound(err)
}

func TestIrohDNSRelease_ADeletionReleasesEverySetTheConnectorClaims(t *testing.T) {
	for name, change := range map[string]func(*irohReleaseFixture){
		"after a key change": func(f *irohReleaseFixture) { f.report(f.boundKey(2)) },
		"with no key":        func(f *irohReleaseFixture) { f.report(nil) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newIrohReleaseFixture(t, connectorbinding.Observe)
			foreign := f.foreignSet()
			change(f)

			f.deleteConnector()
			f.reconcile()

			assert.Empty(t, f.claimed())
			assert.True(t, f.exists(foreign), "a record set another Connector claims must stay")
			assert.True(t, f.gone(), "the finalizer must go once the record sets are released")
		})
	}
}

func TestIrohDNSRelease_ADeletionReadsTheSetsFromTheAPIServer(t *testing.T) {
	f := newIrohReleaseFixture(t, connectorbinding.Observe)
	foreign := f.foreignSet()
	f.r.Downstream = &planeCluster{scheme: f.scheme, client: staleCacheClient(f.live), reader: f.live}

	f.deleteConnector()
	f.reconcile()

	assert.Empty(t, f.claimed(), "a stale cache must not stop the release")
	assert.True(t, f.exists(foreign), "a record set another Connector claims must stay")
	assert.True(t, f.gone())
}

func (f *irohReleaseFixture) stopIrohRoute() {
	f.t.Helper()
	var class networkingv1alpha1.ConnectorClass
	require.NoError(f.t, f.project.Get(f.ctx, client.ObjectKey{Name: f.class}, &class))
	class.Spec.ControllerName = "networking.datumapis.com/another-controller"
	require.NoError(f.t, f.project.Update(f.ctx, &class))
}

func TestIrohDNSRelease_AConnectorThatPublishesNothingReleasesEverySet(t *testing.T) {
	for name, tc := range map[string]struct {
		mode   connectorbinding.Mode
		change func(*irohReleaseFixture)
	}{
		"its class stops the iroh route after a key change": {connectorbinding.Observe, func(f *irohReleaseFixture) {
			f.report(f.boundKey(2))
			f.stopIrohRoute()
		}},
		"its new key has no binding in enforce mode": {connectorbinding.Enforce, func(f *irohReleaseFixture) { f.report(f.unboundKey(2)) }},
		"it has no key": {connectorbinding.Observe, func(f *irohReleaseFixture) { f.report(nil) }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIrohReleaseFixture(t, tc.mode)
			foreign := f.foreignSet()
			tc.change(f)

			f.reconcile()

			assert.Empty(t, f.claimed())
			assert.True(t, f.exists(foreign), "a record set another Connector claims must stay")
		})
	}
}

func (f *irohReleaseFixture) intercept(funcs interceptor.Funcs) {
	f.r.Downstream = &fakeCluster{Cluster: f.downstream, cl: interceptor.NewClient(f.cached, funcs), reader: interceptor.NewClient(f.live, funcs)}
}

func TestIrohDNSRelease_AFailedWriteOfTheNewSetKeepsTheOldSet(t *testing.T) {
	f := newIrohReleaseFixture(t, connectorbinding.Observe)
	f.report(f.boundKey(2))
	refused := errors.New("create refused")
	f.intercept(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return refused },
	})

	_, err := f.tryReconcile()

	require.ErrorIs(t, err, refused)
	assert.Equal(t, []string{f.setOf(1)}, f.claimed(), "the old set stays while the new one cannot be written")

	f.intercept(interceptor.Funcs{})
	f.reconcile()

	assert.Equal(t, []string{f.setOf(2)}, f.claimed(), "the old set goes once the new one is written")
}

func TestIrohDNSRelease_AKeyChangeThatDefersReleasesTheOldSet(t *testing.T) {
	for name, hold := range map[string]func(*irohReleaseFixture){
		"another Connector holds the set of the new key": func(f *irohReleaseFixture) {
			f.createSet(f.setOf(2), f.claimLabels(holderUID, "another"))
		},
		"another Connector creates the set of the new key first": func(f *irohReleaseFixture) {
			f.intercept(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					f.createSet(obj.GetName(), f.claimLabels(holderUID, "another"))
					return c.Create(ctx, obj, opts...)
				},
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIrohReleaseFixture(t, connectorbinding.Observe)
			hold(f)
			f.report(f.boundKey(2))

			f.reconcile()

			assert.Empty(t, f.claimed(), "the set of the old key goes")
			var held dnsv1alpha1.DNSRecordSet
			require.NoError(t, f.live.Get(f.ctx, client.ObjectKey{Namespace: f.zone, Name: f.setOf(2)}, &held), "the set of the new key stays")
			assert.Equal(t, holderUID, held.Labels[irohDNSClaimedByUIDLabel], "the set of the new key stays with its holder")
		})
	}
}

type releaseCase struct {
	deleted bool
	want    func(*irohReleaseFixture) []string
}

var afterAKeyChange = map[string]releaseCase{
	"at a key change":                  {false, func(f *irohReleaseFixture) []string { return []string{f.setOf(2)} }},
	"at a deletion after a key change": {true, func(*irohReleaseFixture) []string { return []string{} }},
}

func (f *irohReleaseFixture) changeKey(at releaseCase) {
	f.t.Helper()
	f.report(f.boundKey(2))
	if at.deleted {
		f.deleteConnector()
	}
}

type setWrite func(context.Context, client.WithWatch, *dnsv1alpha1.DNSRecordSet) error

func takeOverSet(ctx context.Context, c client.WithWatch, drs *dnsv1alpha1.DNSRecordSet) error {
	drs.Labels[irohDNSClaimedByUIDLabel] = holderUID
	return c.Update(ctx, drs)
}

func acceptSet(ctx context.Context, c client.WithWatch, drs *dnsv1alpha1.DNSRecordSet) error {
	apimeta.SetStatusCondition(&drs.Status.Conditions, metav1.Condition{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted"})
	return c.Status().Update(ctx, drs)
}

func (f *irohReleaseFixture) writeBeforeTheFirstDelete(write setWrite) {
	written := false
	f.intercept(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if !written {
				written = true
				var drs dnsv1alpha1.DNSRecordSet
				require.NoError(f.t, c.Get(ctx, client.ObjectKeyFromObject(obj), &drs))
				require.NoError(f.t, write(ctx, c, &drs))
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
}

func TestIrohDNSRelease_ADeleteThatLosesARaceRequeues(t *testing.T) {
	for race, tc := range map[string]struct {
		write    setWrite
		oldStays bool
	}{
		"another Connector takes the set":  {takeOverSet, true},
		"the DNS operator accepts the set": {acceptSet, false},
	} {
		for name, at := range afterAKeyChange {
			t.Run(race+" "+name, func(t *testing.T) {
				f := newIrohReleaseFixture(t, connectorbinding.Observe)
				old := client.ObjectKey{Namespace: f.zone, Name: f.setOf(1)}
				f.changeKey(at)
				f.writeBeforeTheFirstDelete(tc.write)

				result, err := f.tryReconcile()

				require.NoError(t, err, "a lost race is no reconcile error")
				assert.Equal(t, ctrl.Result{RequeueAfter: conflictRequeueInterval}, result)
				assert.False(t, f.gone(), "the finalizer stays after a lost race")

				f.reconcile()

				assert.Equal(t, at.want(f), f.claimed())
				assert.Equal(t, at.deleted, f.gone())
				assert.Equal(t, tc.oldStays, f.exists(old))
			})
		}
	}
}

func TestIrohDNSRelease_AFailedDeleteKeepsTheSet(t *testing.T) {
	for name, at := range afterAKeyChange {
		t.Run(name, func(t *testing.T) {
			f := newIrohReleaseFixture(t, connectorbinding.Observe)
			f.changeKey(at)
			timedOut := apierrors.NewTimeoutError("request did not complete within requested timeout - context deadline exceeded", 0)
			f.intercept(interceptor.Funcs{
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return timedOut },
			})

			result, err := f.tryReconcile()

			require.ErrorIs(t, err, timedOut)
			assert.Zero(t, result)
			assert.Contains(t, f.claimed(), f.setOf(1), "the set stays while it cannot be deleted")
			assert.False(t, f.gone(), "the finalizer stays while a set cannot be deleted")
		})
	}
}

func TestIrohDNSRelease_ASetAlreadyGoneCountsAsReleased(t *testing.T) {
	for name, at := range afterAKeyChange {
		t.Run(name, func(t *testing.T) {
			f := newIrohReleaseFixture(t, connectorbinding.Observe)
			f.changeKey(at)
			f.intercept(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					require.NoError(t, c.Delete(ctx, obj))
					return c.Delete(ctx, obj, opts...)
				},
			})

			f.reconcile()

			assert.Equal(t, at.want(f), f.claimed())
			assert.Equal(t, at.deleted, f.gone())
		})
	}
}

func TestIrohDNSRelease_AnUnlabelledSetStays(t *testing.T) {
	for name, change := range map[string]func(*irohReleaseFixture){
		"at a key change": func(f *irohReleaseFixture) { f.report(f.boundKey(2)) },
		"at a deletion":   func(f *irohReleaseFixture) { f.deleteConnector() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newIrohReleaseFixture(t, connectorbinding.Observe)
			unlabelled := f.createSet("unlabelled", nil)
			change(f)

			f.reconcile()

			assert.True(t, f.exists(unlabelled), "a record set with no claim label must stay")
		})
	}
}

func TestIrohDNSRelease_AConnectorReleasesEachOfItsSets(t *testing.T) {
	for name, tc := range map[string]releaseCase{
		"while it publishes": {false, func(f *irohReleaseFixture) []string { return []string{f.setOf(1)} }},
		"at its deletion":    {true, func(*irohReleaseFixture) []string { return []string{} }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIrohReleaseFixture(t, connectorbinding.Observe)
			f.createSet(f.setOf(3), f.claimLabels(f.uid, f.connector.Name))
			f.createSet(f.setOf(4), f.claimLabels(f.uid, f.connector.Name))
			if tc.deleted {
				f.deleteConnector()
			}

			f.reconcile()

			assert.Equal(t, tc.want(f), f.claimed())
			assert.Equal(t, tc.deleted, f.gone())
		})
	}
}

func TestIrohDNSRelease_AFailedListKeepsEverySet(t *testing.T) {
	for name, at := range afterAKeyChange {
		t.Run(name, func(t *testing.T) {
			f := newIrohReleaseFixture(t, connectorbinding.Observe)
			foreign := f.foreignSet()
			f.changeKey(at)
			refused := errors.New("list refused")
			f.intercept(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*dnsv1alpha1.DNSRecordSetList); ok {
						return refused
					}
					return c.List(ctx, list, opts...)
				},
			})

			_, err := f.tryReconcile()

			require.ErrorIs(t, err, refused)
			assert.ElementsMatch(t, append(at.want(f), f.setOf(1)), f.claimed())
			assert.True(t, f.exists(foreign), "a record set another Connector claims must stay")
			assert.False(t, f.gone(), "the finalizer must stay while the record sets cannot be listed")
		})
	}
}
