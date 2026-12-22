// SPDX-License-Identifier: AGPL-3.0-only

package networkaccessrule

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
)

type spec = networkingv1alpha.NetworkAccessRuleSpec

const netA = "net-a"

func requirePolicyDenied(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, apierrors.IsForbidden(err), "want 403 Forbidden, got %v", err)
	assert.Contains(t, err.Error(), "ValidatingAdmissionPolicy '"+policyName+"'")
	assert.Contains(t, err.Error(), "networks.use on network "+netA+" is required")
}

func requireAuthorizerDenied(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, apierrors.IsForbidden(err), "want 403 Forbidden, got %v", err)
	assert.NotContains(t, err.Error(), "ValidatingAdmissionPolicy")
}

func merge(c client.Client, r *networkingv1alpha.NetworkAccessRule, patch string) error {
	p := client.RawPatch(types.MergePatchType, []byte(patch))
	return c.Patch(context.Background(), r.DeepCopy(), p)
}

func claims(pairs ...string) string {
	parts := make([]string, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, fmt.Sprintf(`{"path":%q,"operator":"In","values":[%q]}`, pairs[i], pairs[i+1]))
	}
	return `{"spec":{"claims":[` + strings.Join(parts, ",") + `]}}`
}

func generation(t *testing.T, r *networkingv1alpha.NetworkAccessRule) int64 {
	t.Helper()
	var got networkingv1alpha.NetworkAccessRule
	require.NoError(t, admin.Get(context.Background(), client.ObjectKeyFromObject(r), &got))
	return got.Generation
}

func TestSchemaAcceptsAValidRule(t *testing.T) {
	requireEnv(t)
	ctx := context.Background()
	r := rule("schema", "valid", netA)
	require.NoError(t, admin.Create(ctx, r))
	t.Cleanup(func() { _ = admin.Delete(ctx, r) })

	var got networkingv1alpha.NetworkAccessRule
	require.NoError(t, admin.Get(ctx, client.ObjectKeyFromObject(r), &got))
	assert.Equal(t, r.Spec, got.Spec)
	assert.Equal(t, int64(1), got.Generation)
}

type refusal struct {
	name   string
	mutate func(*spec)
	want   string
}

func schemaRefusals() []refusal {
	long := strings.Repeat("x", 257)
	reserved := []string{"/iss", "/aud", "/exp", "/nbf", "/iat", "/jti"}
	cases := make([]refusal, 0, 16+len(reserved))
	cases = append(cases, []refusal{
		{"network uid empty", func(s *spec) { s.NetworkRef.UID = "" }, "spec.networkRef.uid"},
		{"issuer uid empty", func(s *spec) { s.IssuerRef.UID = "" }, "spec.issuerRef.uid"},
		{"uid too long", func(s *spec) { s.IssuerRef.UID = types.UID(strings.Repeat("a", 37)) }, "spec.issuerRef.uid"},
		{"network name empty", func(s *spec) { s.NetworkRef.Name = "" }, "spec.networkRef.name"},
		{"issuer name empty", func(s *spec) { s.IssuerRef.Name = "" }, "spec.issuerRef.name"},
		{"no claims", func(s *spec) { s.Claims = nil }, "spec.claims"},
		{"17 claims", func(s *spec) {
			s.Claims = make([]networkingv1alpha.ClaimCondition, 0, 17)
			for i := range 17 {
				c := networkingv1alpha.ClaimCondition{Path: fmt.Sprintf("/c%d", i), Operator: "In", Values: []string{"v"}}
				s.Claims = append(s.Claims, c)
			}
		}, "spec.claims"},
		{"a path twice", func(s *spec) { s.Claims[1].Path = "/sub" }, "Duplicate value"},
		{"a nested path", func(s *spec) { s.Claims[0].Path = "/a/b" }, "spec.claims[0].path"},
		{"an escaped path", func(s *spec) { s.Claims[0].Path = "/a~1b" }, "spec.claims[0].path"},
		{"no leading slash", func(s *spec) { s.Claims[0].Path = "sub" }, "spec.claims[0].path"},
		{"another operator", func(s *spec) { s.Claims[0].Operator = "NotIn" }, "spec.claims[0].operator"},
		{"two values", func(s *spec) { s.Claims[0].Values = []string{"a", "b"} }, "spec.claims[0].values"},
		{"no value", func(s *spec) { s.Claims[0].Values = nil }, "spec.claims[0].values"},
		{"a value too long", func(s *spec) { s.Claims[0].Values = []string{long} }, "spec.claims[0].values[0]"},
		{"an empty value", func(s *spec) { s.Claims[0].Values = []string{""} }, "spec.claims[0].values[0]"},
	}...)
	for _, path := range reserved {
		cases = append(cases, refusal{"reserved " + path, func(s *spec) { s.Claims[0].Path = path },
			"checked separately and cannot be named"})
	}
	return cases
}

func TestSchemaRefusals(t *testing.T) {
	requireEnv(t)
	for _, tc := range schemaRefusals() {
		t.Run(tc.name, func(t *testing.T) {
			r := rule("schema", "refused", netA)
			tc.mutate(&r.Spec)
			err := admin.Create(context.Background(), r, client.DryRunAll)
			require.Error(t, err)
			assert.True(t, apierrors.IsInvalid(err), "want 422 Invalid, got %v", err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestSchemaRequiresBothReferencesWhole(t *testing.T) {
	requireEnv(t)
	issuer := map[string]any{"name": "acme", "uid": "u"}
	conditions := []any{map[string]any{"path": "/sub", "operator": "In", "values": []any{"a"}}}
	for name, spec := range map[string]map[string]any{
		"no network":            {"issuerRef": issuer, "claims": conditions},
		"a name-only reference": {"networkRef": map[string]any{"name": netA}, "issuerRef": issuer, "claims": conditions},
	} {
		t.Run(name, func(t *testing.T) {
			u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
			u.SetAPIVersion(networkingv1alpha.GroupVersion.String())
			u.SetKind("NetworkAccessRule")
			u.SetNamespace("schema")
			u.SetName("partial")
			err := admin.Create(context.Background(), u, client.DryRunAll)
			require.Error(t, err)
			assert.True(t, apierrors.IsInvalid(err), "want 422 Invalid, got %v", err)
			assert.Contains(t, err.Error(), "Required value")
		})
	}
}

func TestReferencesCannotChange(t *testing.T) {
	requireEnv(t)
	ctx := context.Background()
	r := rule("schema", "pinned", netA)
	require.NoError(t, admin.Create(ctx, r))
	t.Cleanup(func() { _ = admin.Delete(ctx, r) })

	for name, patch := range map[string]string{
		"network name": `{"spec":{"networkRef":{"name":"net-b"}}}`,
		"network uid":  `{"spec":{"networkRef":{"uid":"another"}}}`,
		"issuer name":  `{"spec":{"issuerRef":{"name":"other"}}}`,
		"issuer uid":   `{"spec":{"issuerRef":{"uid":"another"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			err := merge(admin, r, patch)
			require.Error(t, err)
			assert.True(t, apierrors.IsInvalid(err), "want 422 Invalid, got %v", err)
			assert.Contains(t, err.Error(), "cannot be changed")
		})
	}
}

func TestPolicyNeedsUseToLetWorkloadsJoin(t *testing.T) {
	requireEnv(t)
	ctx := context.Background()
	both, writer, netOnly := users["both"], users["writer"], users["netonly"]
	t.Cleanup(func() {
		for _, ns := range []string{projectA, projectB} {
			_ = admin.DeleteAllOf(ctx, &networkingv1alpha.NetworkAccessRule{}, client.InNamespace(ns))
		}
	})

	r := rule(projectA, "joins", netA)
	t.Run("create with use", func(t *testing.T) { require.NoError(t, both.Create(ctx, r.DeepCopy())) })
	t.Run("create without use", func(t *testing.T) {
		requirePolicyDenied(t, writer.Create(ctx, rule(projectA, "refused", netA)))
	})
	t.Run("use on another network only", func(t *testing.T) {
		requirePolicyDenied(t, netOnly.Create(ctx, rule(projectA, "elsewhere", netA)))
		require.NoError(t, netOnly.Create(ctx, rule(projectA, "its-own", "net-b")))
	})
	t.Run("the other project, same names", func(t *testing.T) {
		requirePolicyDenied(t, both.Create(ctx, rule(projectB, "joins", netA)))
		require.NoError(t, writer.Create(ctx, rule(projectB, "joins", netA)))
	})

	refused := map[string]string{
		"claims changed":               claims("/sub", "deploy", "/repository", "acme/app"),
		"claims reordered":             claims("/repository", "acme/app", "/sub", "build"),
		"a claim added":                claims("/sub", "build", "/repository", "acme/app", "/ref", "main"),
		"a claim removed":              claims("/sub", "build"),
		"disabled false, where absent": `{"spec":{"disabled":false}}`,
		"disabled and claims at once":  strings.Replace(claims("/sub", "any"), `{"spec":{`, `{"spec":{"disabled":true,`, 1),
	}
	for name, patch := range refused {
		t.Run("refused: "+name, func(t *testing.T) {
			before := generation(t, r)
			requirePolicyDenied(t, merge(writer, r, patch))
			assert.Equal(t, before, generation(t, r))
		})
	}
	t.Run("allowed: metadata only", func(t *testing.T) {
		before := generation(t, r)
		require.NoError(t, merge(writer, r, `{"metadata":{"labels":{"team":"build"}}}`))
		require.NoError(t, merge(writer, r, `{"metadata":{"finalizers":["example.com/hold"]}}`))
		require.NoError(t, merge(writer, r, `{"metadata":{"finalizers":null}}`))
		assert.Equal(t, before, generation(t, r), "metadata changes must not raise the generation")
	})
	t.Run("allowed: disable", func(t *testing.T) {
		before := generation(t, r)
		require.NoError(t, merge(writer, r, `{"spec":{"disabled":true}}`))
		assert.Greater(t, generation(t, r), before)
	})
	t.Run("refused: claims changed while disabled", func(t *testing.T) {
		requirePolicyDenied(t, merge(writer, r, claims("/sub", "any")))
	})
	t.Run("refused: re-enable", func(t *testing.T) {
		requirePolicyDenied(t, merge(writer, r, `{"spec":{"disabled":false}}`))
		requirePolicyDenied(t, merge(writer, r, `{"spec":{"disabled":null}}`))
	})
	t.Run("allowed: re-enable with use", func(t *testing.T) {
		before := generation(t, r)
		require.NoError(t, merge(both, r, `{"spec":{"disabled":null}}`))
		assert.Greater(t, generation(t, r), before)
	})
	t.Run("allowed: delete without use", func(t *testing.T) {
		require.NoError(t, writer.Delete(ctx, r.DeepCopy()))
	})
}

func TestOnlyConnectWritesStatus(t *testing.T) {
	requireEnv(t)
	ctx := context.Background()
	r := rule(projectA, "reported", netA)
	require.NoError(t, users["both"].Create(ctx, r.DeepCopy()))
	t.Cleanup(func() { _ = admin.Delete(ctx, r) })

	gen := strconv.FormatInt(generation(t, r), 10)
	status := `{"status":{"conditions":[{"type":"Accepted","status":"False","reason":"Pending",` +
		`"message":"not judged yet","lastTransitionTime":"2026-12-22T00:00:00Z","observedGeneration":` + gen + `}]}}`
	patch := func(c client.Client) error {
		return c.Status().Patch(ctx, r.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(status)))
	}
	for _, who := range []string{"both", "writer", "viewer", "netonly"} {
		t.Run(who+" can't write status", func(t *testing.T) { requireAuthorizerDenied(t, patch(users[who])) })
	}
	t.Run("connect writes status without use", func(t *testing.T) {
		require.NoError(t, patch(users["connect"]))
	})
	for _, who := range []string{"viewer", "writer"} {
		t.Run(who+" reads it", func(t *testing.T) {
			var got networkingv1alpha.NetworkAccessRule
			require.NoError(t, users[who].Get(ctx, client.ObjectKeyFromObject(r), &got))
			c := apimeta.FindStatusCondition(got.Status.Conditions, "Accepted")
			require.NotNil(t, c)
			assert.Equal(t, got.Generation, c.ObservedGeneration)
		})
	}
}

func TestShippedRoles(t *testing.T) {
	adminRole, err := readRole("networking-admin.yaml")
	require.NoError(t, err)
	viewerRole, err := readRole("networking-viewer.yaml")
	require.NoError(t, err)
	assert.Subset(t, adminRole.Spec.IncludedPermissions, []string{
		group + "/networkaccessrules.create", group + "/networkaccessrules.update",
		group + "/networkaccessrules.patch", group + "/networkaccessrules.delete", group + "/networks.use"})
	inherited := make([]string, 0, len(adminRole.Spec.InheritedRoles))
	for _, r := range adminRole.Spec.InheritedRoles {
		inherited = append(inherited, r.Name)
	}
	assert.Contains(t, inherited, viewerRole.Metadata.Name, "the admin role reads rules through the viewer role")
	assert.Subset(t, viewerRole.Spec.IncludedPermissions, []string{
		group + "/networkaccessrules.list", group + "/networkaccessrules.get",
		group + "/networkaccessrules/status.get", group + "/networkaccessrules.watch"})

	files, err := filepath.Glob(filepath.Join(rolesDir, "*.yaml"))
	require.NoError(t, err)
	statusWrites := []string{group + "/networkaccessrules/status.update", group + "/networkaccessrules/status.patch"}
	for _, f := range files {
		r, err := readRole(filepath.Base(f))
		require.NoError(t, err, f)
		for _, p := range r.Spec.IncludedPermissions {
			assert.NotContains(t, statusWrites, p,
				"%s grants %s: only Connect writes a rule's status", filepath.Base(f), p)
		}
	}
}

func TestPolicyShipsWithTheGrants(t *testing.T) {
	data, err := os.ReadFile("../../config/iam/kustomization.yaml")
	require.NoError(t, err)
	var k struct {
		Resources []string `json:"resources"`
	}
	require.NoError(t, yaml.Unmarshal(data, &k))
	assert.Contains(t, k.Resources, "roles/")
	assert.Contains(t, k.Resources, "admission/networkaccessrule-network-use.yaml")

	objs, err := readObjects(policyFile)
	require.NoError(t, err)
	require.Len(t, objs, 2)
	policy, binding := objs[0], objs[1]
	assert.Equal(t, "ValidatingAdmissionPolicy", policy.GetKind())
	assert.Equal(t, policyName, policy.GetName())
	failure, _, _ := unstructured.NestedString(policy.Object, "spec", "failurePolicy")
	assert.Equal(t, "Fail", failure)
	rules, _, _ := unstructured.NestedSlice(policy.Object, "spec", "matchConstraints", "resourceRules")
	require.Len(t, rules, 1)
	match := rules[0].(map[string]any)
	assert.ElementsMatch(t, []any{"networkaccessrules"}, match["resources"],
		"the status subresource stays unmatched")
	assert.ElementsMatch(t, []any{"CREATE", "UPDATE"}, match["operations"],
		"delete stays open, so access can always be withdrawn")

	assert.Equal(t, "ValidatingAdmissionPolicyBinding", binding.GetKind())
	ref, _, _ := unstructured.NestedString(binding.Object, "spec", "policyName")
	assert.Equal(t, policyName, ref)
	actions, _, _ := unstructured.NestedStringSlice(binding.Object, "spec", "validationActions")
	assert.Equal(t, []string{"Deny"}, actions)
}
