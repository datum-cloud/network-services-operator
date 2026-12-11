// SPDX-License-Identifier: AGPL-3.0-only

package clusterdiscovery

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infrastructurev1alpha1 "go.miloapis.com/milo/pkg/apis/infrastructure/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

type fakeSyncedProvider struct{ synced bool }

func (p *fakeSyncedProvider) HasSynced() bool { return p.synced }

func TestProjectsRegisteredFollowsTheProvider(t *testing.T) {
	provider := &fakeSyncedProvider{}
	check := projectsRegistered(provider)
	request := httptest.NewRequest("GET", "/readyz/projects", nil)

	assert.Error(t, check(request), "not ready while projects are still registering")

	provider.synced = true
	assert.NoError(t, check(request), "ready once every project found at start is registered")
}

func TestProjectReadyReadsAProjectAsTheProviderDoes(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, resourcemanagerv1alpha1.AddToScheme(scheme))
	require.NoError(t, infrastructurev1alpha1.AddToScheme(scheme))
	condition := func(conditionType string, status metav1.ConditionStatus) []metav1.Condition {
		return []metav1.Condition{{Type: conditionType, Status: status, Reason: "Test", LastTransitionTime: metav1.Now()}}
	}
	project := func(name string, conditions []metav1.Condition) *resourcemanagerv1alpha1.Project {
		return &resourcemanagerv1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: resourcemanagerv1alpha1.ProjectStatus{Conditions: conditions}}
	}
	controlPlane := func(name string, conditions []metav1.Condition) *infrastructurev1alpha1.ProjectControlPlane {
		return &infrastructurev1alpha1.ProjectControlPlane{ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: infrastructurev1alpha1.ProjectControlPlaneStatus{Conditions: conditions}}
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		project("ready", condition("Ready", metav1.ConditionTrue)),
		project("provisioning", condition("Ready", metav1.ConditionFalse)),
		controlPlane("ready", condition("ControlPlaneReady", metav1.ConditionTrue)),
		controlPlane("ready-but-not-its-control-plane", condition("Ready", metav1.ConditionTrue)),
	).Build()

	for _, tc := range []struct {
		name                     string
		internalServiceDiscovery bool
		project                  string
		want                     bool
	}{
		{"a Ready project", false, "ready", true},
		{"a project not Ready yet", false, "provisioning", false},
		{"a project that is gone", false, "gone", false},
		{"a control plane that is ready", true, "ready", true},
		{"a control plane read by the condition the provider reads", true, "ready-but-not-its-control-plane", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := newProjectProvider(nil, reader, nil, tc.internalServiceDiscovery).ProjectReady(context.Background(), tc.project)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("a failed read is an error, not a project that is gone", func(t *testing.T) {
		failing := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("cache not started")
			},
		}).Build()
		_, err := newProjectProvider(nil, failing, nil, false).ProjectReady(context.Background(), "ready")
		assert.Error(t, err)
	})
}

func TestProjectExistsWhetherItIsReadyOrNot(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, resourcemanagerv1alpha1.AddToScheme(scheme))
	require.NoError(t, infrastructurev1alpha1.AddToScheme(scheme))
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&resourcemanagerv1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: "not-ready"}},
		&infrastructurev1alpha1.ProjectControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "not-ready-control-plane"}},
	).Build()
	failing := func(err error) client.Reader {
		return fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return err
			},
		}).Build()
	}
	notServed := apierrors.NewGenericServerResponse(http.StatusNotFound, "get",
		schema.GroupResource{Group: resourcemanagerv1alpha1.GroupVersion.Group, Resource: "projects"}, "p", "404 page not found", 0, true)
	noDetails := &apierrors.StatusError{ErrStatus: metav1.Status{
		Status: metav1.StatusFailure, Code: http.StatusNotFound, Reason: metav1.StatusReasonNotFound}}
	aboutAnotherResource := apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "not-ready")

	for _, tc := range []struct {
		name                     string
		reader                   client.Reader
		internalServiceDiscovery bool
		project                  string
		want                     bool
		wantErr                  bool
	}{
		{"a project that is not Ready", reader, false, "not-ready", true, false},
		{"a project that is gone", reader, false, "gone", false, false},
		{"a control plane that is not ready", reader, true, "not-ready-control-plane", true, false},
		{"a control plane that is gone", reader, true, "not-ready", false, false},
		{"a failed read", failing(errors.New("connection refused")), false, "not-ready", false, true},
		{"a platform that does not serve projects", failing(notServed), false, "not-ready", false, true},
		{"a not found with no details", failing(noDetails), false, "not-ready", false, true},
		{"a not found about another resource", failing(aboutAnotherResource), false, "not-ready", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := newProjectProvider(nil, nil, tc.reader, tc.internalServiceDiscovery).ProjectExists(context.Background(), tc.project)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantErr, err != nil, "error: %v", err)
		})
	}
}
