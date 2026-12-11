// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"

	networkingv1alpha1 "go.datum.net/network-services-operator/api/v1alpha1"
	"go.datum.net/network-services-operator/internal/connectorbinding"
)

const handoverProject = "handover-project"

type irohPlanes struct {
	t   *testing.T
	ctx context.Context

	scheme  *runtime.Scheme
	project client.Client
	records client.WithWatch

	namespace string
	class     string
	sharedKey string
	refused   string
	r         *IrohDNSReconciler
}

func newIrohPlanes(t *testing.T, orphanRelease connectorbinding.Mode) *irohPlanes {
	t.Helper()
	started := sharedPlanes(t)
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, networkingv1alpha1.AddToScheme(s))
	require.NoError(t, dnsv1alpha1.AddToScheme(s))
	project, err := client.New(started[0].config, client.Options{Scheme: s})
	require.NoError(t, err)
	records, err := client.NewWithWatch(started[1].config, client.Options{Scheme: s})
	require.NoError(t, err)

	suffix := scenarioSuffix(t)
	sharedKey, _ := bindingTestKey(t)
	h := &irohPlanes{
		t: t, ctx: context.Background(), scheme: s, project: project, records: records,
		namespace: "proj-" + suffix, class: "iroh-" + suffix, sharedKey: sharedKey,
	}
	require.NoError(t, project.Create(h.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: h.namespace}}))
	require.NoError(t, project.Create(h.ctx, &networkingv1alpha1.ConnectorClass{
		ObjectMeta: metav1.ObjectMeta{Name: h.class},
		Spec:       networkingv1alpha1.ConnectorClassSpec{ControllerName: "networking.datumapis.com/datum-connect"},
	}))

	h.r = newReconciler()
	h.r.Config.Connector.Iroh.DNSZoneRef.Namespace = "dns-" + suffix
	h.r.Config.Connector.Iroh.OrphanRelease = orphanRelease
	require.NoError(t, records.Create(h.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: h.r.Config.Connector.Iroh.DNSZoneRef.Namespace}}))
	h.r.Downstream = &planeCluster{scheme: s, client: records}
	h.r.mgr = &replicatorFakeManager{clusters: map[multicluster.ClusterName]cluster.Cluster{
		handoverProject: &planeCluster{scheme: s, client: project},
	}}
	h.r.Projects = h.projects()
	return h
}

func (h *irohPlanes) connector(name string) client.ObjectKey {
	h.t.Helper()
	c := &networkingv1alpha1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.namespace, Finalizers: []string{irohDNSFinalizer}},
		Spec:       networkingv1alpha1.ConnectorSpec{ConnectorClassName: h.class},
	}
	require.NoError(h.t, h.project.Create(h.ctx, c))
	key := client.ObjectKeyFromObject(c)
	h.report(key, h.sharedKey)
	return key
}

func (h *irohPlanes) report(key client.ObjectKey, id string) {
	h.t.Helper()
	var c networkingv1alpha1.Connector
	require.NoError(h.t, h.project.Get(h.ctx, key, &c))
	c.Status.ConnectionDetails = &networkingv1alpha1.ConnectorConnectionDetails{
		Type: networkingv1alpha1.PublicKeyConnectorConnectionType,
		PublicKey: &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{
			Id:        id,
			HomeRelay: testRelayURL,
			Addresses: []networkingv1alpha1.PublicKeyConnectorAddress{{Address: testPublicIPv4, Port: 4433}},
		},
	}
	require.NoError(h.t, h.project.Status().Update(h.ctx, &c))
}

func (h *irohPlanes) bind(key client.ObjectKey) {
	h.t.Helper()
	id, priv := bindingTestKey(h.t)
	var c networkingv1alpha1.Connector
	require.NoError(h.t, h.project.Get(h.ctx, key, &c))
	c.Status.ConnectionDetails.PublicKey.Binding = &networkingv1alpha1.ConnectorKeyBinding{
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, connectorbinding.Message(string(c.UID), id))),
	}
	require.NoError(h.t, h.project.Status().Update(h.ctx, &c))
}

func (h *irohPlanes) request(key client.ObjectKey) mcreconcile.Request {
	return mcreconcile.Request{ClusterName: handoverProject, Request: ctrl.Request{NamespacedName: key}}
}

func (h *irohPlanes) reconcile(key client.ObjectKey) {
	h.t.Helper()
	_, err := h.r.Reconcile(h.ctx, h.request(key))
	require.NoError(h.t, err)
}

func (h *irohPlanes) claimants(names ...string) []client.ObjectKey {
	h.t.Helper()
	keys := make([]client.ObjectKey, 0, len(names))
	for _, name := range names {
		key := h.connector(name)
		h.reconcile(key)
		keys = append(keys, key)
	}
	return keys
}

func (h *irohPlanes) uid(key client.ObjectKey) string {
	h.t.Helper()
	var c networkingv1alpha1.Connector
	require.NoError(h.t, h.project.Get(h.ctx, key, &c))
	return string(c.UID)
}

func (h *irohPlanes) published(key client.ObjectKey) string {
	h.t.Helper()
	var c networkingv1alpha1.Connector
	require.NoError(h.t, h.project.Get(h.ctx, key, &c))
	if cond := apimeta.FindStatusCondition(c.Status.Conditions, connectorConditionIrohDNSPublished); cond != nil {
		return cond.Reason
	}
	return ""
}

func (h *irohPlanes) recordSet() (*dnsv1alpha1.DNSRecordSet, bool) {
	h.t.Helper()
	z32, err := connectorEndpointZ32(&networkingv1alpha1.Connector{Status: networkingv1alpha1.ConnectorStatus{
		ConnectionDetails: &networkingv1alpha1.ConnectorConnectionDetails{
			PublicKey: &networkingv1alpha1.ConnectorConnectionDetailsPublicKey{Id: h.sharedKey},
		},
	}})
	require.NoError(h.t, err)
	var drs dnsv1alpha1.DNSRecordSet
	err = h.records.Get(h.ctx, client.ObjectKey{Namespace: h.r.Config.Connector.Iroh.DNSZoneRef.Namespace, Name: irohDNSRecordSetName(z32)}, &drs)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	require.NoError(h.t, err)
	return &drs, true
}

func (h *irohPlanes) existingRecordSet() *dnsv1alpha1.DNSRecordSet {
	h.t.Helper()
	drs, ok := h.recordSet()
	require.True(h.t, ok, "the Connectors' record set exists")
	return drs
}

func (h *irohPlanes) changeKey(key client.ObjectKey) {
	h.t.Helper()
	h.report(key, testEndpointHex)
	h.reconcile(key)
}

func (h *irohPlanes) leave(key client.ObjectKey) {
	h.t.Helper()
	require.NoError(h.t, h.project.Delete(h.ctx, &networkingv1alpha1.Connector{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}))
	h.reconcile(key)
	h.gone(key)
}

func (h *irohPlanes) vanish(key client.ObjectKey) {
	h.t.Helper()
	var c networkingv1alpha1.Connector
	require.NoError(h.t, h.project.Get(h.ctx, key, &c))
	controllerutil.RemoveFinalizer(&c, irohDNSFinalizer)
	require.NoError(h.t, h.project.Update(h.ctx, &c))
	require.NoError(h.t, h.project.Delete(h.ctx, &c))
	h.gone(key)
}

// beginDeletion deletes the Connector, and its reconcile does not run yet, so
// its finalizer holds it.
func (h *irohPlanes) beginDeletion(key client.ObjectKey) {
	h.t.Helper()
	require.NoError(h.t, h.project.Delete(h.ctx, &networkingv1alpha1.Connector{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}))
}

func (h *irohPlanes) gone(key client.ObjectKey) {
	h.t.Helper()
	err := h.project.Get(h.ctx, key, &networkingv1alpha1.Connector{})
	require.True(h.t, apierrors.IsNotFound(err), "the Connector is gone: %v", err)
}

func (h *irohPlanes) handedTo(before *dnsv1alpha1.DNSRecordSet, to client.ObjectKey) {
	h.t.Helper()
	after, ok := h.recordSet()
	require.True(h.t, ok, "the record set must never be deleted")
	assert.Equal(h.t, before.UID, after.UID, "the record set must never be deleted")
	assert.Nil(h.t, after.DeletionTimestamp, "the record set must never be deleted")
	assert.Equal(h.t, h.uid(to), after.Labels[irohDNSClaimedByUIDLabel], "the record set passes to %s", to.Name)
	assert.Equal(h.t, to.Name, after.Labels[irohDNSConnectorNameLabel])

	h.reconcile(to)
	assert.Equal(h.t, connectorReasonIrohOwner, h.published(to))
}

func TestIrohDNSHandover_TheOwnersKeyChangeHandsTheSetToTheWaitingConnector(t *testing.T) {
	h := newIrohPlanes(t, connectorbinding.Enforce)
	claimants := h.claimants("owner", "waiting")
	before := h.existingRecordSet()

	h.changeKey(claimants[0])

	h.handedTo(before, claimants[1])
}

func TestIrohDNSHandover_TheOwnersDeletionHandsTheSetToTheWaitingConnector(t *testing.T) {
	for _, mode := range []connectorbinding.Mode{connectorbinding.Observe, connectorbinding.Enforce} {
		t.Run(string(mode), func(t *testing.T) {
			h := newIrohPlanes(t, mode)
			claimants := h.claimants("owner", "waiting")
			before := h.existingRecordSet()

			h.leave(claimants[0])

			h.handedTo(before, claimants[1])
		})
	}
}

func TestIrohDNSHandover_AConnectorCreatedAgainByNameTakesItsSetBack(t *testing.T) {
	for _, mode := range []connectorbinding.Mode{connectorbinding.Observe, connectorbinding.Enforce} {
		t.Run(string(mode), func(t *testing.T) {
			h := newIrohPlanes(t, mode)
			first := h.claimants("edge")[0]
			before := h.existingRecordSet()
			h.vanish(first)

			again := h.claimants("edge")[0]

			h.handedTo(before, again)
		})
	}
}

func TestIrohDNSHandover_TheLastClaimantsLeaveDeletesTheSetAtOnce(t *testing.T) {
	for _, mode := range []connectorbinding.Mode{connectorbinding.Observe, connectorbinding.Enforce} {
		for way, leaveEarly := range map[string]func(*irohPlanes, client.ObjectKey){
			"by its deletion": (*irohPlanes).leave,
			"by a key change": (*irohPlanes).changeKey,
		} {
			t.Run(string(mode)+" "+way, func(t *testing.T) {
				h := newIrohPlanes(t, mode)
				claimants := h.claimants("owner", "last", "left-early")
				leaveEarly(h, claimants[2])
				h.leave(claimants[0])
				require.Equal(t, h.uid(claimants[1]), h.existingRecordSet().Labels[irohDNSClaimedByUIDLabel],
					"the record set passes to the one claimant left")

				h.leave(claimants[1])

				_, exists := h.recordSet()
				assert.False(t, exists, "the last claimant's leave deletes the record set at once")
			})
		}
	}
}

func TestIrohDNSHandover_AClaimantsWriteThatRacesTheDeleteKeepsTheSet(t *testing.T) {
	for _, mode := range []connectorbinding.Mode{connectorbinding.Observe, connectorbinding.Enforce} {
		t.Run(string(mode), func(t *testing.T) {
			h := newIrohPlanes(t, mode)
			owner := h.claimants("owner")[0]
			before := h.existingRecordSet()
			late := h.connector("late")
			raced := false
			h.r.Downstream = &planeCluster{scheme: h.scheme, client: interceptor.NewClient(h.records, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if !raced {
						raced = true
						h.reconcile(late)
					}
					return c.Delete(ctx, obj, opts...)
				},
			})}
			require.NoError(t, h.project.Delete(h.ctx, &networkingv1alpha1.Connector{ObjectMeta: metav1.ObjectMeta{Name: owner.Name, Namespace: owner.Namespace}}))

			_, err := h.r.Reconcile(h.ctx, h.request(owner))

			require.True(t, raced, "the owner's release deletes the record set")
			assert.True(t, apierrors.IsConflict(err), "the delete must answer Conflict: %v", err)
			h.reconcile(owner)
			h.gone(owner)
			h.handedTo(before, late)
		})
	}
}

func (h *irohPlanes) sweep(mode connectorbinding.Mode) error {
	return (&IrohDNSOrphanSweep{
		Downstream: &planeCluster{scheme: h.scheme, client: h.records},
		Projects:   h.projects(),
		ZoneRef:    h.r.Config.Connector.Iroh.DNSZoneRef,
		Mode:       mode,
	}).sweep(h.ctx)
}

func (h *irohPlanes) projectCluster() *planeCluster {
	project := &planeCluster{scheme: h.scheme, client: h.project}
	if h.refused != "" {
		project.reader = refusedRead{Reader: h.project, name: h.refused}
	}
	return project
}

// projects is the project directory of the scenario: its one project, and
// goneProject, which is gone.
func (h *irohPlanes) projects() *fakeProjects {
	return &fakeProjects{
		clusters: map[string]cluster.Cluster{handoverProject: h.projectCluster()},
		gone:     map[string]bool{goneProject: true},
	}
}

func (h *irohPlanes) refuseRead(key client.ObjectKey) {
	h.refused = key.Name
	h.r.mgr = &replicatorFakeManager{clusters: map[multicluster.ClusterName]cluster.Cluster{handoverProject: h.projectCluster()}}
	h.r.Projects = h.projects()
}

func (h *irohPlanes) readAgain(client.ObjectKey) {
	h.refuseRead(client.ObjectKey{})
}

type refusedRead struct {
	client.Reader
	name string
}

func (r refusedRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key.Name == r.name {
		return apierrors.NewServiceUnavailable("the project's control plane does not answer")
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func (h *irohPlanes) loseKey(key client.ObjectKey) {
	h.t.Helper()
	var c networkingv1alpha1.Connector
	require.NoError(h.t, h.project.Get(h.ctx, key, &c))
	c.Status.ConnectionDetails = nil
	require.NoError(h.t, h.project.Status().Update(h.ctx, &c))
}

func (h *irohPlanes) byUID(a, b client.ObjectKey) (client.ObjectKey, client.ObjectKey) {
	if h.uid(a) < h.uid(b) {
		return a, b
	}
	return b, a
}

func (h *irohPlanes) listed(uid string) bool {
	h.t.Helper()
	drs := h.existingRecordSet()
	for _, written := range []map[string]string{drs.Labels, drs.Annotations} {
		for key, value := range written {
			if strings.Contains(key+"="+value, uid) && value != uid {
				return true
			}
		}
	}
	return false
}

func (h *irohPlanes) notListed(uid string) {
	h.t.Helper()
	assert.False(h.t, h.listed(uid), "the record set no longer lists the Connector %s", uid)
}

func TestIrohDNSHandover_TheSweepDropsAClaimantThatIsGoneAndDeletesTheSetWhenNoneIsAlive(t *testing.T) {
	h := newIrohPlanes(t, connectorbinding.Enforce)
	claimants := h.claimants("owner", "gone", "alive")
	before := h.existingRecordSet()
	goneUID := h.uid(claimants[1])
	h.vanish(claimants[1])

	require.NoError(t, h.sweep(connectorbinding.Enforce))

	h.notListed(goneUID)
	h.vanish(claimants[0])

	require.NoError(t, h.sweep(connectorbinding.Enforce))

	after := h.existingRecordSet()
	assert.Equal(t, before.UID, after.UID, "the record set must never be deleted while a claimant is alive")
	assert.Equal(t, h.uid(claimants[2]), after.Labels[irohDNSClaimedByUIDLabel], "the record set passes to the claimant that is alive")
	h.notListed(goneUID)

	h.vanish(claimants[2])
	require.NoError(t, h.sweep(connectorbinding.Enforce))

	_, exists := h.recordSet()
	assert.False(t, exists, "the sweep deletes the record set when no claimant is alive")
}

func TestIrohDNSHandover_AConnectorThatTookTheSetByItsKeyBindingDeletesItWhenItLeaves(t *testing.T) {
	h := newIrohPlanes(t, connectorbinding.Enforce)
	h.r.Config.Connector.KeyBinding = connectorbinding.Observe
	claimants := h.claimants("holder", "taker")
	h.bind(claimants[1])
	h.r.Config.Connector.KeyBinding = connectorbinding.Enforce
	h.reconcile(claimants[1])
	require.Equal(t, h.uid(claimants[1]), h.existingRecordSet().Labels[irohDNSClaimedByUIDLabel],
		"the Connector with a verified key binding takes the record set over")

	h.leave(claimants[1])

	_, exists := h.recordSet()
	assert.False(t, exists, "no other Connector waits for the record set, so it goes")
}

func (h *irohPlanes) changeClass(key client.ObjectKey) {
	h.t.Helper()
	other := &networkingv1alpha1.ConnectorClass{
		ObjectMeta: metav1.ObjectMeta{Name: "other-" + strings.TrimPrefix(h.class, "iroh-")},
		Spec:       networkingv1alpha1.ConnectorClassSpec{ControllerName: "networking.datumapis.com/other"},
	}
	require.NoError(h.t, client.IgnoreAlreadyExists(h.project.Create(h.ctx, other)))
	var c networkingv1alpha1.Connector
	require.NoError(h.t, h.project.Get(h.ctx, key, &c))
	c.Spec.ConnectorClassName = other.Name
	require.NoError(h.t, h.project.Update(h.ctx, &c))
	h.reconcile(key)
}

func irohDisqualifiers() map[string]func(*irohPlanes, client.ObjectKey) {
	return map[string]func(*irohPlanes, client.ObjectKey){
		"gone":              (*irohPlanes).vanish,
		"being deleted":     (*irohPlanes).beginDeletion,
		"keyless":           (*irohPlanes).loseKey,
		"in a gone project": func(h *irohPlanes, key client.ObjectKey) { h.moveTo(goneProject, key) },
	}
}

var irohModes = []connectorbinding.Mode{connectorbinding.Observe, connectorbinding.Enforce}

func TestIrohDNSHandover_TheReleaseHandsTheSetOnlyToALiveClaimantWithTheKey(t *testing.T) {
	passedOver := irohDisqualifiers()
	passedOver["unreadable"] = (*irohPlanes).refuseRead
	for _, mode := range irohModes {
		for name, disqualify := range passedOver {
			t.Run(string(mode)+" "+name, func(t *testing.T) {
				h := newIrohPlanes(t, mode)
				claimants := h.claimants("owner", "first", "second")
				disqualified, qualified := h.byUID(claimants[1], claimants[2])
				disqualifiedUID := h.uid(disqualified)
				before := h.existingRecordSet()
				disqualify(h, disqualified)

				h.leave(claimants[0])

				h.handedTo(before, qualified)
				assert.Equal(t, name == "unreadable", h.listed(disqualifiedUID),
					"the release drops a claimant that cannot take the set, and keeps one that it cannot read")
			})
		}
	}
}

func TestIrohDNSHandover_TheReleaseDeletesTheSetWhenNoClaimantQualifies(t *testing.T) {
	for _, mode := range irohModes {
		for name, disqualify := range irohDisqualifiers() {
			t.Run(string(mode)+" "+name, func(t *testing.T) {
				h := newIrohPlanes(t, mode)
				claimants := h.claimants("owner", "waiting")
				disqualify(h, claimants[1])

				h.leave(claimants[0])

				_, exists := h.recordSet()
				assert.False(t, exists, "no listed Connector is alive with the key, so the record set goes")
			})
		}
	}
}

func TestIrohDNSHandover_TheReleaseKeepsTheSetAndTriesAgainWhileItCannotReadTheWaitingConnector(t *testing.T) {
	for _, mode := range irohModes {
		for name, hide := range map[string][2]func(*irohPlanes, client.ObjectKey){
			"unreadable":                     {(*irohPlanes).refuseRead, (*irohPlanes).readAgain},
			"in a project that is not ready": {func(h *irohPlanes, key client.ObjectKey) { h.moveTo("not-ready", key) }, func(h *irohPlanes, key client.ObjectKey) { h.moveTo(handoverProject, key) }},
		} {
			t.Run(string(mode)+" "+name, func(t *testing.T) {
				h := newIrohPlanes(t, mode)
				claimants := h.claimants("owner", "waiting")
				owner := claimants[0]
				ownerUID := h.uid(owner)
				before := h.existingRecordSet()
				hide[0](h, claimants[1])
				require.NoError(t, h.project.Delete(h.ctx, &networkingv1alpha1.Connector{ObjectMeta: metav1.ObjectMeta{Name: owner.Name, Namespace: owner.Namespace}}))

				_, err := h.r.Reconcile(h.ctx, h.request(owner))

				assert.Error(t, err, "a read that fails proves nothing, so the release tries again")
				after := h.existingRecordSet()
				assert.Equal(t, before.UID, after.UID, "the record set must never be deleted")
				assert.Equal(t, ownerUID, after.Labels[irohDNSClaimedByUIDLabel], "the record set stays as it is")
				require.NoError(t, h.project.Get(h.ctx, owner, &networkingv1alpha1.Connector{}), "the owner's finalizer holds it")

				hide[1](h, claimants[1])
				h.reconcile(owner)

				h.gone(owner)
				h.handedTo(before, claimants[1])
			})
		}
	}
}

func TestIrohDNSHandover_AWaitingConnectorThatLosesItsKeyLeavesTheList(t *testing.T) {
	for _, mode := range irohModes {
		t.Run(string(mode), func(t *testing.T) {
			h := newIrohPlanes(t, mode)
			claimants := h.claimants("owner", "waiting")
			waitingUID := h.uid(claimants[1])
			require.True(t, h.listed(waitingUID), "the waiting Connector is on the list")

			h.loseKey(claimants[1])
			h.reconcile(claimants[1])

			h.notListed(waitingUID)
		})
	}
}

func TestIrohDNSHandover_TheSweepHandsTheSetOnlyToAClaimantWithTheKey(t *testing.T) {
	h := newIrohPlanes(t, connectorbinding.Enforce)
	claimants := h.claimants("owner", "first", "second")
	keyless, keyed := h.byUID(claimants[1], claimants[2])
	keylessUID := h.uid(keyless)
	before := h.existingRecordSet()
	h.loseKey(keyless)
	h.vanish(claimants[0])

	require.NoError(t, h.sweep(connectorbinding.Enforce))

	after := h.existingRecordSet()
	assert.Equal(t, before.UID, after.UID, "the record set must never be deleted while a claimant with the key is alive")
	assert.Equal(t, h.uid(keyed), after.Labels[irohDNSClaimedByUIDLabel], "the record set passes to the claimant with the key")
	h.notListed(keylessUID)
}

func TestIrohDNSHandover_TheSweepKeepsTheSetWhenAWaitingConnectorCannotBeRead(t *testing.T) {
	h := newIrohPlanes(t, connectorbinding.Enforce)
	claimants := h.claimants("owner", "waiting")
	before := h.existingRecordSet()
	ownerUID, waitingUID := h.uid(claimants[0]), h.uid(claimants[1])
	h.vanish(claimants[0])
	h.refuseRead(claimants[1])

	err := h.sweep(connectorbinding.Enforce)

	assert.Error(t, err, "a read that fails proves nothing, so the sweep tries again")
	assert.Equal(t, 1.0, orphanedCount(), "the owner is gone, so the sweep counts the set")
	after := h.existingRecordSet()
	assert.Equal(t, before.UID, after.UID, "the record set must never be deleted")
	assert.Equal(t, ownerUID, after.Labels[irohDNSClaimedByUIDLabel], "the record set stays as it is")
	assert.True(t, h.listed(waitingUID), "the Connector that cannot be read stays on the list")
}

func TestIrohDNSHandover_TheSweepInObserveCountsASetThatAWaitingConnectorCanTakeAndWritesNothing(t *testing.T) {
	h := newIrohPlanes(t, connectorbinding.Observe)
	claimants := h.claimants("owner", "gone", "alive")
	goneUID := h.uid(claimants[1])
	h.vanish(claimants[1])
	h.vanish(claimants[0])
	before := h.existingRecordSet()

	require.NoError(t, h.sweep(connectorbinding.Observe))

	assert.Equal(t, 1.0, orphanedCount(), "no Connector publishes the record set, so the sweep counts it")
	assert.Equal(t, before.ResourceVersion, h.existingRecordSet().ResourceVersion, "the sweep writes nothing in observe")

	require.NoError(t, h.sweep(connectorbinding.Enforce))

	assert.Equal(t, 1.0, orphanedCount(), "a sweep counts what it found")
	assert.Equal(t, h.uid(claimants[2]), h.existingRecordSet().Labels[irohDNSClaimedByUIDLabel], "enforce hands the record set over")
	h.notListed(goneUID)
}

func TestIrohDNSHandover_TheOwnersClassChangeHandsTheSetToTheWaitingConnector(t *testing.T) {
	for _, mode := range irohModes {
		t.Run(string(mode), func(t *testing.T) {
			h := newIrohPlanes(t, mode)
			claimants := h.claimants("owner", "waiting")
			before := h.existingRecordSet()

			h.changeClass(claimants[0])

			h.handedTo(before, claimants[1])
		})
	}
}

func TestIrohDNSHandover_AWaitingConnectorsClassChangeTakesItOffTheList(t *testing.T) {
	for _, mode := range irohModes {
		t.Run(string(mode), func(t *testing.T) {
			h := newIrohPlanes(t, mode)
			claimants := h.claimants("owner", "waiting")
			waitingUID := h.uid(claimants[1])
			require.True(t, h.listed(waitingUID), "the waiting Connector is on the list")

			h.changeClass(claimants[1])

			h.notListed(waitingUID)
		})
	}
}

func TestIrohDNSHandover_AnOwnersReconcileInObserveListsNoRecordSets(t *testing.T) {
	h := newIrohPlanes(t, connectorbinding.Observe)
	owner := h.claimants("owner")[0]
	lists := 0
	h.r.Downstream = &planeCluster{scheme: h.scheme, client: interceptor.NewClient(h.records, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			lists++
			return c.List(ctx, list, opts...)
		},
	})}

	h.reconcile(owner)

	assert.Equal(t, connectorReasonIrohOwner, h.published(owner))
	assert.Zero(t, lists, "in observe, the owner's reconcile lists no record sets")
}

// listAs lists a claimant on the record set, with the place of its Connector.
func (h *irohPlanes) listAs(uid, project, name string) {
	h.t.Helper()
	drs := h.existingRecordSet()
	patch := client.MergeFrom(drs.DeepCopy())
	metav1.SetMetaDataLabel(&drs.ObjectMeta, irohDNSClaimantPrefix+uid, "")
	metav1.SetMetaDataAnnotation(&drs.ObjectMeta, irohDNSClaimantPrefix+uid, encodeIrohClusterLabel(project)+"/"+h.namespace+"/"+name)
	require.NoError(h.t, h.records.Patch(h.ctx, drs, patch))
}

// moveTo lists the waiting Connector as one of the project.
func (h *irohPlanes) moveTo(project string, key client.ObjectKey) {
	h.t.Helper()
	h.listAs(h.uid(key), project, key.Name)
}

func TestIrohDNSHandover_TheSweepKeepsTheSetWhileAWaitingConnectorsProjectIsNotReady(t *testing.T) {
	h := newIrohPlanes(t, connectorbinding.Enforce)
	owner := h.claimants("owner")[0]
	ownerUID := h.uid(owner)
	h.listAs("0-not-ready", "not-ready", "elsewhere")
	before := h.existingRecordSet()
	h.vanish(owner)

	err := h.sweep(connectorbinding.Enforce)

	assert.Error(t, err, "a project that is not ready proves nothing, so the sweep tries again")
	after := h.existingRecordSet()
	assert.Equal(t, before.UID, after.UID, "the record set must never be deleted")
	assert.Equal(t, ownerUID, after.Labels[irohDNSClaimedByUIDLabel], "the record set stays as it is")
	assert.True(t, h.listed("0-not-ready"), "the Connector in the project that is not ready stays on the list")
}
