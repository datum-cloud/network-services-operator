// SPDX-License-Identifier: AGPL-3.0-only

package network

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"

	"go.datum.net/network-services-operator/internal/cmd/alb/util"
)

var (
	accessRuleGVR  = schema.GroupVersionResource{Group: "networking.datumapis.com", Version: "v1alpha", Resource: "networkaccessrules"}
	testNetworkGVR = schema.GroupVersionResource{Group: "networking.datumapis.com", Version: "v1alpha", Resource: "networks"}
	testIssuerGVR  = schema.GroupVersionResource{Group: "iam.miloapis.com", Version: "v1alpha1", Resource: "workloadidentityissuers"}
)

func accessRuleObj() *unstructured.Unstructured {
	const name = "ci"
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "networking.datumapis.com/v1alpha",
		"kind":       "NetworkAccessRule",
		"metadata":   map[string]any{"name": name, "namespace": "default", "uid": "rule-uid", "resourceVersion": "1", "generation": int64(1)},
		"spec": map[string]any{
			"networkRef": map[string]any{"name": "prod", "uid": "net-uid"},
			"issuerRef":  map[string]any{"name": "build", "uid": "iss-uid"},
			"claims":     []any{map[string]any{"path": "/sub", "operator": "In", "values": []any{"ci"}}},
		},
	}}
	return u
}

type accessRuleRun struct {
	out, err     string
	code         int
	entitlements int
}

func accessRuleClient(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		accessRuleGVR: "NetworkAccessRuleList", testNetworkGVR: "NetworkList", testIssuerGVR: "WorkloadIdentityIssuerList",
	}, objs...)
}

func runAccessRule(t *testing.T, objs []runtime.Object, args ...string) accessRuleRun {
	t.Helper()
	return runAccessRuleOn(t, accessRuleClient(objs...), append(args, "--project", "demo")...)
}

func runAccessRuleOn(t *testing.T, c dynamic.Interface, args ...string) accessRuleRun {
	t.Helper()
	var r accessRuleRun
	prevDynamic, prevEnsure := newDynamicClient, ensureEntitlement
	newDynamicClient = func(string) (dynamic.Interface, error) { return c, nil }
	ensureEntitlement = func(context.Context, string, io.Reader, io.Writer) error {
		r.entitlements++
		return nil
	}
	t.Cleanup(func() { newDynamicClient, ensureEntitlement = prevDynamic, prevEnsure })
	root := Command()
	root.SetArgs(args)
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetIn(strings.NewReader(""))
	if err := root.Execute(); err != nil {
		verbose, _ := root.PersistentFlags().GetBool("verbose")
		r.code = util.RenderExit(&errOut, err, verbose)
	}
	r.out, r.err = out.String(), errOut.String()
	return r
}

func TestAccessRuleWithdrawalsSkipTheEntitlementCheck(t *testing.T) {
	for _, args := range [][]string{
		{"access-rule", "list"},
		{"access-rule", "show", "ci"},
		{"access-rule", "disable", "ci"},
		{"access-rule", "delete", "ci", "--yes"},
	} {
		r := runAccessRule(t, []runtime.Object{accessRuleObj()}, args...)
		assert.Zero(t, r.entitlements, "%v", args)
		assert.Zero(t, r.code, "%v: %s", args, r.err)
	}
}

func TestAccessRuleWritesStillCheckTheEntitlement(t *testing.T) {
	for _, args := range [][]string{
		{"access-rule", "create", "ci2", "--issuer", "build", "--network", "prod", "--claim", "/sub=ci", "--no-wait"},
		{"access-rule", "enable", "ci", "--no-wait"},
	} {
		r := runAccessRule(t, []runtime.Object{accessRuleObj()}, args...)
		assert.Equal(t, 1, r.entitlements, "%v", args)
	}
}

func TestAccessRuleErrorsKeepTheirExitCodeAndFix(t *testing.T) {
	r := runAccessRule(t, nil, "access-rule", "delete", "nope", "--yes")
	assert.Equal(t, util.ExitNotFound, r.code, r.err)
	r = runAccessRule(t, nil, "access-rule", "lst")
	assert.Equal(t, util.ExitUsage, r.code, r.err)
	assert.Contains(t, r.err, "list")
}

func TestAccessRuleEscapesTextFromTheAPI(t *testing.T) {
	u := accessRuleObj()
	require.NoError(t, unstructured.SetNestedField(u.Object, "prod\nfake row", "spec", "networkRef", "name"))
	r := runAccessRule(t, []runtime.Object{u}, "access-rule", "delete", "ci", "--yes")
	assert.Zero(t, r.code, r.err)
	assert.NotContains(t, r.out+r.err, "prod\nfake row")
}

func TestAccessRuleEscapesTheAPIsErrors(t *testing.T) {
	create := []string{"access-rule", "create", "ci2", "--issuer", "build", "--issuer-uid", "iss-uid", "--network", "prod",
		"--network-uid", "net-uid", "--claim", "/sub=ci"}
	for _, args := range [][]string{
		{"access-rule", "list"},
		{"access-rule", "show", "ci"},
		{"access-rule", "disable", "ci"},
		{"access-rule", "enable", "ci"},
		{"access-rule", "delete", "ci", "--yes"},
		create,
	} {
		c := accessRuleClient()
		c.PrependReactor("*", "networkaccessrules", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, &apierrors.StatusError{ErrStatus: metav1.Status{
				Status: metav1.StatusFailure, Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden,
				Message: "denied\nsecond line\x1b[2J",
			}}
		})
		r := runAccessRuleOn(t, c, append(args, "--project", "demo", "--verbose")...)
		assert.Equal(t, util.ExitForbidden, r.code, "%v: %s", args, r.err)
		assert.Contains(t, r.err, `denied\nsecond line\x1b[2J`, "%v", args)
		assert.NotContains(t, r.err, "\x1b", "%v", args)
		assert.NotContains(t, r.err, "\nsecond line", "%v", args)
	}
}

func TestAccessRuleRefusesAnUnknownOutputBeforeAnyRequest(t *testing.T) {
	for _, args := range [][]string{
		{"access-rule", "list"},
		{"access-rule", "show", "ci"},
		{"access-rule", "disable", "ci"},
		{"access-rule", "enable", "ci", "--no-wait"},
		{"access-rule", "delete", "ci", "--yes"},
		{"access-rule", "create", "ci2", "--issuer", "build", "--network", "prod", "--claim", "/sub=ci", "--no-wait"},
	} {
		c := accessRuleClient(accessRuleObj())
		r := runAccessRuleOn(t, c, append(args, "--project", "demo", "-o", "jsn")...)
		assert.Equal(t, util.ExitUsage, r.code, "%v: %s", args, r.err)
		assert.Empty(t, c.Actions(), "%v", args)
		assert.Zero(t, r.entitlements, "%v", args)
	}
}

func TestAccessRuleNextStepsNameDatumctlsProjectAndSession(t *testing.T) {
	t.Setenv("DATUM_PROJECT", "chosen")
	t.Setenv("DATUM_SESSION", "me@example.com's lab")
	r := runAccessRuleOn(t, accessRuleClient(accessRuleObj()), "access-rule", "create", "ci2", "--issuer", "build",
		"--issuer-uid", "iss-uid", "--network", "prod", "--network-uid", "net-uid", "--claim", "/sub=ci")
	assert.Equal(t, util.ExitConflict, r.code, r.err)
	assert.Contains(t, r.err, `access-rule disable ci --project chosen --session 'me@example.com'\''s lab'`)
}

func TestAccessRuleNextStepsRepeatAnExplicitProject(t *testing.T) {
	r := runAccessRule(t, []runtime.Object{accessRuleObj()}, "access-rule", "enable", "ci", "--no-wait")
	assert.Zero(t, r.code, r.err)
	assert.Contains(t, r.out+r.err, "datumctl network access-rule show ci")
	assert.Contains(t, r.out+r.err, "--project demo")
}

func TestAccessRuleDeleteNeedsTheGlobalYesWithoutATerminal(t *testing.T) {
	r := runAccessRule(t, []runtime.Object{accessRuleObj()}, "access-rule", "delete", "ci")
	assert.Equal(t, util.ExitAborted, r.code, r.err)
	r = runAccessRule(t, []runtime.Object{accessRuleObj()}, "access-rule", "delete", "ci", "-y")
	assert.Zero(t, r.code, r.err)
}
