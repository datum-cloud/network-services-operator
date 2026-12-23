// SPDX-License-Identifier: AGPL-3.0-only

package workloadidentityissuer

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"
)

type outcome int

const (
	allowedOutcome outcome = iota
	refusedByPolicy
)

func (o outcome) String() string {
	if o == refusedByPolicy {
		return "refused by the policy"
	}
	return "allowed"
}

func result(err error) (outcome, error) {
	switch {
	case err == nil:
		return allowedOutcome, nil
	case strings.Contains(err.Error(), "ValidatingAdmissionPolicy '"+policyName+"'"):
		return refusedByPolicy, nil
	default:
		return 0, err
	}
}

func TestEachChangeNeedsNetworksUse(t *testing.T) {
	requireEnv(t)
	cases := []struct {
		name, issuer, body string
		withoutUse         outcome
	}{
		{"replace pasted keys", "ci", newKeys(), refusedByPolicy},
		{"switch a URL issuer to pasted keys", "url",
			fmt.Sprintf(`{"spec":{"oidc":{"jwks":{"source":"Inline","inline":%q}}}}`, keySetB), refusedByPolicy},
		{"switch an explicit key URL to pasted keys", "explicit",
			fmt.Sprintf(`{"spec":{"oidc":{"jwks":{"source":"Inline","inline":%q,"explicitUrl":null}}}}`, keySetB),
			refusedByPolicy},
		{"drop a required claim", "ci", `{"spec":{"requiredClaims":null}}`, refusedByPolicy},
		{"add a required claim", "ci", `{"spec":{"requiredClaims":{"team":"build","env":"ci"}}}`, refusedByPolicy},
		{"a longer token lifetime", "ci", `{"spec":{"maxTokenLifetime":"2h0m0s"}}`, refusedByPolicy},
		{"disable", "ci", `{"spec":{"disabled":true}}`, allowedOutcome},
		{"disable and replace keys at once", "ci",
			fmt.Sprintf(`{"spec":{"disabled":true,"oidc":{"jwks":{"inline":%q}}}}`, keySetB), refusedByPolicy},
		{"disable and drop a required claim at once", "ci", `{"spec":{"disabled":true,"requiredClaims":null}}`,
			refusedByPolicy},
		{"replace keys while disabled", "off", newKeys(), refusedByPolicy},
		{"enable by setting disabled to false", "off", `{"spec":{"disabled":false}}`, refusedByPolicy},
		{"enable by removing disabled", "off", `{"spec":{"disabled":null}}`, refusedByPolicy},
		{"a label", "ci", `{"metadata":{"labels":{"team":"build"}}}`, allowedOutcome},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for user, want := range map[string]outcome{
				"editor":    tc.withoutUse,
				"elsewhere": tc.withoutUse,
				"holder":    allowedOutcome,
			} {
				got, err := result(patch(users[user], tc.issuer, tc.body))
				if err != nil {
					t.Fatalf("%s: unexpected error: %v", user, err)
				}
				if got != want {
					t.Errorf("%s: %s, want %s", user, got, want)
				}
			}
		})
	}
}

func TestTheCheckNamesNoNetwork(t *testing.T) {
	requireEnv(t)
	ctx := context.Background()
	use := authorizationv1.ResourceAttributes{Group: netGroup, Resource: "networks", Verb: "use"}
	if !allowed(ctx, users["holder"], use) {
		t.Error("holder: networks use without a name is refused")
	}
	if allowed(ctx, users["elsewhere"], use) {
		t.Error("elsewhere: networks use without a name is allowed with a grant in one namespace only")
	}
	inElsewhere := use
	inElsewhere.Namespace = elsewhere
	if !allowed(ctx, users["elsewhere"], inElsewhere) {
		t.Error("elsewhere: its grant in its own namespace doesn't work")
	}
}

func TestStatusWritesAreNotMatched(t *testing.T) {
	requireEnv(t)
	got, err := result(patchStatus(users["status"], "ci", `{"status":{"observedGeneration":1}}`))
	if err != nil {
		t.Fatalf("status writer: %v", err)
	}
	if got != allowedOutcome {
		t.Errorf("status writer: %s, want allowed", got)
	}
}

func TestThePolicyIsWhatRefuses(t *testing.T) {
	requireEnv(t)
	ctx := context.Background()
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := admin.Get(ctx, types.NamespacedName{Name: policyName}, binding); err != nil {
		t.Fatal(err)
	}
	restore := binding.DeepCopy()
	restore.ResourceVersion = ""
	if err := admin.Delete(ctx, binding); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		got, err := result(patch(users["editor"], "ci", newKeys()))
		if err == nil && got == allowedOutcome {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("with the binding removed the editor is still refused: %v %v", got, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := admin.Create(ctx, restore); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(30 * time.Second)
	for {
		if got, _ := result(patch(users["editor"], "ci", newKeys())); got == refusedByPolicy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("with the binding back the policy doesn't refuse the editor")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestPolicyShipsWithTheIAMComponent(t *testing.T) {
	data, err := os.ReadFile("../../config/iam/kustomization.yaml")
	require.NoError(t, err)
	var k struct {
		Resources []string `json:"resources"`
	}
	require.NoError(t, yaml.Unmarshal(data, &k))
	assert.Contains(t, k.Resources, "admission/workloadidentityissuer-network-use.yaml")

	objs, err := readObjects(policyFile)
	require.NoError(t, err)
	require.Len(t, objs, 2)
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(objs[0].Object, policy, true))
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(objs[1].Object, binding, true))

	require.NotNil(t, policy.Spec.FailurePolicy)
	assert.Equal(t, admissionregistrationv1.Fail, *policy.Spec.FailurePolicy)
	require.Len(t, policy.Spec.MatchConstraints.ResourceRules, 1)
	rule := policy.Spec.MatchConstraints.ResourceRules[0]
	assert.Equal(t, []string{"workloadidentityissuers"}, rule.Resources, "the status subresource stays unmatched")
	assert.Equal(t, []admissionregistrationv1.OperationType{admissionregistrationv1.Update}, rule.Operations,
		"a new issuer has no rule on it, and deleting one only narrows access")
	assert.Equal(t, policy.Name, binding.Spec.PolicyName)
	assert.Equal(t, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		binding.Spec.ValidationActions)
}
