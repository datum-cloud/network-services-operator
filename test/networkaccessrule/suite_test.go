// SPDX-License-Identifier: AGPL-3.0-only

package networkaccessrule

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
)

const (
	group      = "networking.datumapis.com"
	policyName = "networkaccessrule-network-use"
	crdFile    = "../../config/crd/bases/networking.datumapis.com_networkaccessrules.yaml"
	policyFile = "../../config/iam/admission/networkaccessrule-network-use.yaml"
	rolesDir   = "../../config/iam/roles"
	projectA   = "project-a"
	projectB   = "project-b"
)

var (
	env    *envtest.Environment
	admin  client.Client
	scheme = runtime.NewScheme()
	users  map[string]client.Client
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
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, networkingv1alpha.AddToScheme} {
		if err := add(scheme); err != nil {
			return err
		}
	}
	var err error
	if admin, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	ctx := context.Background()
	for _, ns := range []string{"probe", projectA, projectB, "schema"} {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			return err
		}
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

	adminRules, viewerRules := miloRules("networking-admin.yaml"), miloRules("networking-viewer.yaml")
	if len(adminRules) == 0 || len(viewerRules) == 0 {
		return fmt.Errorf("no networkaccessrules grants found in the shipped roles")
	}
	all := append(append([]rbacv1.PolicyRule{}, adminRules...), viewerRules...)
	writer := withoutUse(all)
	probe, err := identity("probe", map[string][]rbacv1.PolicyRule{"probe": writer})
	if err != nil {
		return err
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := probe.Create(ctx, rule("probe", "probe", "net-a"), client.DryRunAll)
		if err != nil && strings.Contains(err.Error(), "ValidatingAdmissionPolicy '"+policyName+"'") {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the policy never denied the probe; last result: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}

	useNetB := grant("networks", "use")
	useNetB.ResourceNames = []string{"net-b"}
	netOnly := append(append([]rbacv1.PolicyRule{}, writer...), useNetB)
	connect := []rbacv1.PolicyRule{
		grant("networkaccessrules", "get", "list", "watch"),
		grant("networkaccessrules/status", "get", "update", "patch"),
	}
	grants := map[string]map[string][]rbacv1.PolicyRule{
		"both":    {projectA: all, projectB: writer},
		"writer":  {projectA: writer, projectB: all},
		"viewer":  {projectA: viewerRules},
		"netonly": {projectA: netOnly},
		"connect": {projectA: connect},
	}
	users = map[string]client.Client{}
	for name, g := range grants {
		if users[name], err = identity(name, g); err != nil {
			return err
		}
	}
	return waitForGrants(ctx)
}

func identity(name string, grants map[string][]rbacv1.PolicyRule) (client.Client, error) {
	ctx := context.Background()
	for ns, rules := range grants {
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Rules: rules}
		if err := admin.Create(ctx, role); err != nil {
			return nil, err
		}
		if err := admin.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}},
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
	for _, name := range []string{"both", "writer", "viewer", "netonly", "connect"} {
		ns := projectA
		verb := "get"
		deadline := time.Now().Add(15 * time.Second)
		for {
			attrs := &authorizationv1.ResourceAttributes{Group: group, Resource: "networkaccessrules", Verb: verb, Namespace: ns}
			r := &authorizationv1.SelfSubjectAccessReview{
				Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: attrs}}
			if err := users[name].Create(ctx, r); err == nil && r.Status.Allowed {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("RBAC never granted %s %s in %s", name, verb, ns)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	return nil
}

type miloRule struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		IncludedPermissions []string `json:"includedPermissions"`
		InheritedRoles      []struct {
			Name string `json:"name"`
		} `json:"inheritedRoles"`
	} `json:"spec"`
}

func readRole(file string) (miloRule, error) {
	var r miloRule
	data, err := os.ReadFile(filepath.Join(rolesDir, file))
	if err != nil {
		return r, err
	}
	return r, yaml.Unmarshal(data, &r)
}

func miloRules(file string) []rbacv1.PolicyRule {
	r, err := readRole(file)
	if err != nil {
		return nil
	}
	var rules []rbacv1.PolicyRule
	for _, p := range r.Spec.IncludedPermissions {
		rest, ok := strings.CutPrefix(p, group+"/")
		if !ok {
			continue
		}
		dot := strings.LastIndex(rest, ".")
		resource, verb := rest[:dot], rest[dot+1:]
		if !strings.HasPrefix(resource, "networkaccessrules") && p != group+"/networks.use" {
			continue
		}
		rules = append(rules, grant(resource, verb))
	}
	return rules
}

func grant(resource string, verbs ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{resource}, Verbs: verbs}
}

func withoutUse(rules []rbacv1.PolicyRule) []rbacv1.PolicyRule {
	var out []rbacv1.PolicyRule
	for _, r := range rules {
		if r.Resources[0] == "networks" {
			continue
		}
		out = append(out, r)
	}
	return out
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

func rule(ns, name, network string) *networkingv1alpha.NetworkAccessRule {
	return &networkingv1alpha.NetworkAccessRule{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: networkingv1alpha.NetworkAccessRuleSpec{
			NetworkRef: networkingv1alpha.PinnedReference{Name: network, UID: "6b1f0c8e-2f5a-4e43-9d0e-6a1d3c2b9f10"},
			IssuerRef:  networkingv1alpha.PinnedReference{Name: "acme", UID: "0d6e4c3a-8b7f-4a51-b2c9-5e1f7a9d3c42"},
			Claims: []networkingv1alpha.ClaimCondition{
				{Path: "/sub", Operator: "In", Values: []string{"build"}},
				{Path: "/repository", Operator: "In", Values: []string{"acme/app"}},
			},
		},
	}
}

func requireEnv(t *testing.T) {
	t.Helper()
	if admin == nil {
		t.Skip("KUBEBUILDER_ASSETS unset; run via `make test` to exercise envtest")
	}
}
