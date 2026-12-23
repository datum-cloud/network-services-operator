// SPDX-License-Identifier: AGPL-3.0-only

package workloadidentityissuer

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	issuerGroup = "iam.miloapis.com"
	netGroup    = "networking.datumapis.com"
	policyName  = "workloadidentityissuer-network-use"
	crdFile     = "testdata/iam.miloapis.com_workloadidentityissuers.yaml"
	policyFile  = "../../config/iam/admission/workloadidentityissuer-network-use.yaml"
	elsewhere   = "project-b"
	keySetA     = `{"keys":[{"kty":"EC","crv":"P-256","kid":"a",` +
		`"x":"f83OJ3D2xF1Bg8vub9tLe1gHMzV76e8Tus9uPHvRVEU","y":"x_FEzRu9m36HLN_tue659LNpXW6pCyStikYjKIWI5a0"}]}`
	keySetB = `{"keys":[{"kty":"EC","crv":"P-256","kid":"b",` +
		`"x":"MKBCTNIcKUSDii11ySs3526iDZ8AiTo7Tu6KPAqv7D4","y":"4Etl6SRW2YiLUrN5vfvVHuhp7x8PxltmWWlbbM4IFyM"}]}`
)

var (
	env      *envtest.Environment
	admin    client.Client
	scheme   = runtime.NewScheme()
	users    map[string]client.Client
	issuerGV = schema.GroupVersion{Group: issuerGroup, Version: "v1alpha1"}
)

func TestMain(m *testing.M) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		os.Exit(m.Run())
	}
	env = &envtest.Environment{
		CRDInstallOptions:     envtest.CRDInstallOptions{Paths: []string{crdFile}},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "envtest start: %v\n", err)
		os.Exit(1)
	}
	code := 1
	if err := setup(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "setup: %v\n", err)
	} else {
		code = m.Run()
	}
	_ = env.Stop()
	os.Exit(code)
}

func setup(cfg *rest.Config) error {
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	var err error
	if admin, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: elsewhere}}); err != nil {
		return err
	}
	objs, err := readObjects(policyFile)
	if err != nil {
		return err
	}
	for _, o := range objs {
		if err := admin.Create(ctx, o); err != nil {
			return fmt.Errorf("policy object %s: %w", o.GetName(), err)
		}
	}
	for _, i := range []*unstructured.Unstructured{
		issuer("ci", "https://ci.example.com", "Inline", false),
		issuer("off", "https://off.example.com", "Inline", true),
		issuer("url", "https://url.example.com", "Discovery", false),
		issuer("explicit", "https://explicit.example.com", "ExplicitURL", false),
	} {
		if err := admin.Create(ctx, i); err != nil {
			return fmt.Errorf("issuer %s: %w", i.GetName(), err)
		}
	}

	editor := []rbacv1.PolicyRule{{APIGroups: []string{issuerGroup}, Resources: []string{"workloadidentityissuers"},
		Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete"}}}
	use := rbacv1.PolicyRule{APIGroups: []string{netGroup}, Resources: []string{"networks"}, Verbs: []string{"use"}}
	status := []rbacv1.PolicyRule{{APIGroups: []string{issuerGroup}, Resources: []string{"workloadidentityissuers/status"},
		Verbs: []string{"get", "update", "patch"}}}
	identities := []struct {
		name      string
		cluster   []rbacv1.PolicyRule
		namespace []rbacv1.PolicyRule
	}{
		{name: "editor", cluster: editor},
		{name: "holder", cluster: append(append([]rbacv1.PolicyRule{}, editor...), use)},
		{name: "elsewhere", cluster: editor, namespace: []rbacv1.PolicyRule{use}},
		{name: "status", cluster: status},
	}
	users = map[string]client.Client{}
	for _, id := range identities {
		if users[id.name], err = identity(id.name, id.cluster, id.namespace); err != nil {
			return err
		}
	}
	if err := waitForGrants(ctx); err != nil {
		return err
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := patch(users["editor"], "ci", newKeys())
		if err != nil && strings.Contains(err.Error(), "ValidatingAdmissionPolicy '"+policyName+"'") {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the policy never denied the probe; last result: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func identity(name string, cluster, namespace []rbacv1.PolicyRule) (client.Client, error) {
	ctx := context.Background()
	subject := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}}
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: cluster}
	if err := admin.Create(ctx, role); err != nil {
		return nil, err
	}
	if err := admin.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
		Subjects:   subject,
	}); err != nil {
		return nil, err
	}
	if len(namespace) > 0 {
		if err := admin.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: elsewhere},
			Rules: namespace}); err != nil {
			return nil, err
		}
		if err := admin.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: elsewhere},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
			Subjects:   subject,
		}); err != nil {
			return nil, err
		}
	}
	u, err := env.AddUser(envtest.User{Name: name}, nil)
	if err != nil {
		return nil, err
	}
	return client.New(u.Config(), client.Options{Scheme: scheme})
}

func waitForGrants(ctx context.Context) error {
	checks := map[string]authorizationv1.ResourceAttributes{
		"editor":    {Group: issuerGroup, Resource: "workloadidentityissuers", Verb: "patch"},
		"holder":    {Group: netGroup, Resource: "networks", Verb: "use"},
		"elsewhere": {Group: netGroup, Resource: "networks", Verb: "use", Namespace: elsewhere},
		"status":    {Group: issuerGroup, Resource: "workloadidentityissuers", Subresource: "status", Verb: "patch"},
	}
	for name, attrs := range checks {
		deadline := time.Now().Add(15 * time.Second)
		for !allowed(ctx, users[name], attrs) {
			if time.Now().After(deadline) {
				return fmt.Errorf("RBAC never granted %s %s %s", name, attrs.Verb, attrs.Resource)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	return nil
}

func allowed(ctx context.Context, c client.Client, attrs authorizationv1.ResourceAttributes) bool {
	r := &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attrs}}
	return c.Create(ctx, r) == nil && r.Status.Allowed
}

func readObjects(file string) ([]*unstructured.Unstructured, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	dec := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
	var objs []*unstructured.Unstructured
	for {
		o := &unstructured.Unstructured{}
		if err := dec.Decode(&o.Object); err != nil {
			if err.Error() == "EOF" {
				return objs, nil
			}
			return nil, err
		}
		if len(o.Object) > 0 {
			objs = append(objs, o)
		}
	}
}

func issuer(name, uri, source string, disabled bool) *unstructured.Unstructured {
	jwks := map[string]any{"source": source}
	switch source {
	case "Inline":
		jwks["inline"] = keySetA
	case "ExplicitURL":
		jwks["explicitUrl"] = uri + "/keys"
	}
	spec := map[string]any{
		"oidc":             map[string]any{"issuerUri": uri, "jwks": jwks},
		"requiredClaims":   map[string]any{"team": "build"},
		"maxTokenLifetime": "1h0m0s",
	}
	if disabled {
		spec["disabled"] = true
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(issuerGV.WithKind("WorkloadIdentityIssuer"))
	u.SetName(name)
	return u
}

func ref(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(issuerGV.WithKind("WorkloadIdentityIssuer"))
	u.SetName(name)
	return u
}

func patch(c client.Client, name, body string) error {
	return c.Patch(context.Background(), ref(name), client.RawPatch(types.MergePatchType, []byte(body)), client.DryRunAll)
}

func patchStatus(c client.Client, name, body string) error {
	return c.Status().Patch(context.Background(), ref(name), client.RawPatch(types.MergePatchType, []byte(body)),
		client.DryRunAll)
}

func newKeys() string {
	return fmt.Sprintf(`{"spec":{"oidc":{"jwks":{"inline":%q}}}}`, keySetB)
}

func requireEnv(t *testing.T) {
	t.Helper()
	if admin == nil {
		t.Skip("KUBEBUILDER_ASSETS unset; run via `make test` to exercise envtest")
	}
}
