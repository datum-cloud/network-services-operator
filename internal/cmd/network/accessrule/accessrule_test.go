// SPDX-License-Identifier: AGPL-3.0-only

package accessrule

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

var testNow = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func TestMain(m *testing.M) {
	settle = 300 * time.Millisecond
	os.Exit(m.Run())
}

type fake struct {
	t      *testing.T
	client *dynamicfake.FakeDynamicClient
	mu     sync.Mutex
	rv     int
	judge  func(u *unstructured.Unstructured)
}

func (f *fake) nextRV() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rv++
	return strconv.Itoa(100 + f.rv)
}

func newFake(t *testing.T, objs ...*unstructured.Unstructured) *fake {
	t.Helper()
	runtimeObjs := make([]runtime.Object, len(objs))
	for i, o := range objs {
		runtimeObjs[i] = o
	}
	c := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		ruleGVR: "NetworkAccessRuleList", networkGVR: "NetworkList", issuerGVR: "WorkloadIdentityIssuerList",
	}, runtimeObjs...)
	f := &fake{t: t, client: c}
	react := clienttesting.ObjectReaction(c.Tracker())
	c.PrependReactor("create", ruleGVR.Resource, func(action clienttesting.Action) (bool, runtime.Object, error) {
		obj := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured)
		obj.SetGeneration(1)
		obj.SetUID(types.UID("uid-" + obj.GetName()))
		obj.SetResourceVersion(f.nextRV())
		handled, out, err := react(action)
		if err != nil || !handled {
			return handled, out, err
		}
		f.afterWrite(out)
		return true, out, nil
	})
	c.PrependReactor("patch", ruleGVR.Resource, func(action clienttesting.Action) (bool, runtime.Object, error) {
		patch := action.(clienttesting.PatchAction)
		before, err := c.Tracker().Get(ruleGVR, patch.GetNamespace(), patch.GetName())
		if err != nil {
			return true, nil, err
		}
		var precondition struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
		}
		_ = json.Unmarshal(patch.GetPatch(), &precondition)
		if rv := precondition.Metadata.ResourceVersion; rv != "" && rv != before.(*unstructured.Unstructured).GetResourceVersion() {
			return true, nil, apierrors.NewConflict(ruleGVR.GroupResource(), patch.GetName(), errStr("the object has been modified"))
		}
		handled, out, err := react(action)
		if err != nil || !handled {
			return handled, out, err
		}
		u := out.(*unstructured.Unstructured)
		if !equality.Semantic.DeepEqual(before.(*unstructured.Unstructured).Object["spec"], u.Object["spec"]) {
			u.SetGeneration(u.GetGeneration() + 1)
		}
		u.SetResourceVersion(f.nextRV())
		if err := c.Tracker().Update(ruleGVR, u, patch.GetNamespace()); err != nil {
			return true, nil, err
		}
		f.afterWrite(u)
		return true, u, nil
	})
	return f
}

func (f *fake) afterWrite(written runtime.Object) {
	if f.judge == nil {
		return
	}
	u := written.(*unstructured.Unstructured).DeepCopy()
	f.judge(u)
	f.store(u)
}

func (f *fake) store(u *unstructured.Unstructured) {
	u.SetResourceVersion(f.nextRV())
	if err := f.client.Tracker().Update(ruleGVR, u, namespace); err != nil {
		f.t.Errorf("the fake judge's status write failed: %v", err)
	}
}

func (f *fake) rule() *unstructured.Unstructured {
	const name = "ci"
	f.t.Helper()
	obj, err := f.client.Tracker().Get(ruleGVR, namespace, name)
	if err != nil {
		f.t.Fatalf("get %s: %v", name, err)
	}
	return obj.(*unstructured.Unstructured)
}

func (f *fake) requests() []string {
	actions := f.client.Actions()
	out := make([]string, 0, len(actions))
	for _, a := range actions {
		out = append(out, a.GetVerb()+" "+a.GetResource().Resource)
	}
	return out
}

func setAccepted(u *unstructured.Unstructured, status, reason, message string, gen int64) {
	_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{
		"type": condAccepted, "status": status, "reason": reason, "message": message,
		"observedGeneration": gen, "lastTransitionTime": testNow.Format(time.RFC3339),
	}}, "status", "conditions")
}

func accept(u *unstructured.Unstructured) {
	setAccepted(u, "True", "Accepted", "the settings use this rule", u.GetGeneration())
}

func refuse(reason, message string) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) { setAccepted(u, "False", reason, message, u.GetGeneration()) }
}

func issuerObj(name, uid string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "iam.miloapis.com/v1alpha1", "kind": "WorkloadIdentityIssuer",
		"metadata": map[string]any{"name": name, "uid": uid},
	}}
}

func networkObj(name, uid string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": GroupVersion, "kind": "Network",
		"metadata": map[string]any{"name": name, "namespace": namespace, "uid": uid},
	}}
}

func ruleObj(name, network, networkUID, issuer, issuerUID string, disabled bool) *unstructured.Unstructured {
	spec := map[string]any{
		"networkRef": map[string]any{"name": network, "uid": networkUID},
		"issuerRef":  map[string]any{"name": issuer, "uid": issuerUID},
		"claims":     []any{map[string]any{"path": "/sub", "operator": "In", "values": []any{"ci"}}},
	}
	if disabled {
		spec["disabled"] = true
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": GroupVersion, "kind": ruleKind,
		"metadata": map[string]any{
			"name": name, "namespace": namespace, "uid": "uid-" + name, "generation": int64(1), "resourceVersion": "1",
			"creationTimestamp": testNow.Add(-time.Hour).Format(time.RFC3339),
		},
		"spec": spec,
	}}
}

func world(t *testing.T, objs ...*unstructured.Unstructured) *fake {
	return newFake(t, append([]*unstructured.Unstructured{
		issuerObj("build-cluster", "uid-issuer"), networkObj("prod", "uid-network"),
	}, objs...)...)
}

type result struct {
	out, err string
	code     int
	e        error
}

type testEnv struct {
	cmd     *cobra.Command
	client  dynamic.Interface
	streams Streams
}

type testTarget struct{ project, session string }

func (t testTarget) Again() string {
	again := " --project " + t.project
	if t.session != "" {
		again += " --session " + t.session
	}
	return again
}

func (t testTarget) Project() string { return t.project }

func (t testTarget) Where() string { return "project " + t.project }

func (e testEnv) Client() (dynamic.Interface, Target, error) {
	p, _ := e.cmd.Flags().GetString("project")
	s, _ := e.cmd.Flags().GetString("session")
	return e.client, testTarget{project: p, session: s}, nil
}

func (e testEnv) Streams() Streams { return e.streams }

func (e testEnv) Output() string {
	o, _ := e.cmd.Flags().GetString("output")
	return o
}

func (e testEnv) Now() time.Time { return testNow }

func (e testEnv) ConfirmTyped(name, prompt string) error {
	if yes, _ := e.cmd.Flags().GetBool("yes"); yes {
		return nil
	}
	return errorf(ExitAborted, "add --yes to delete it without asking", "%s: no terminal to type %s into", prompt, name)
}

func run(f *fake, args ...string) result {
	var out, errOut bytes.Buffer
	streams := Streams{In: strings.NewReader(""), Out: &out, ErrOut: &errOut}
	root := &cobra.Command{Use: "network", SilenceErrors: true, SilenceUsage: true}
	root.PersistentFlags().StringP("output", "o", outputTable, "")
	root.PersistentFlags().String("project", "acme-prod", "")
	root.PersistentFlags().String("session", "", "")
	root.PersistentFlags().BoolP("yes", "y", false, "")
	root.AddCommand(NewCommand(func(cmd *cobra.Command) Env { return testEnv{cmd: cmd, client: f.client, streams: streams} }))
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	err := root.Execute()
	return result{out: out.String(), err: errOut.String(), code: ExitCode(err), e: err}
}

var create = []string{"access-rule", "create", "ci", "--issuer", "build-cluster", "--network", "prod", "--claim", "/sub=ci"}

func TestCreatePinsBothUIDsAndReportsAcceptance(t *testing.T) {
	f := world(t)
	f.judge = accept
	r := run(f, create...)
	if r.code != ExitOK || !strings.Contains(r.out, "Connect accepted access rule ci for network prod") ||
		!strings.Contains(r.out, "Gateway delivery is unconfirmed") {
		t.Fatalf("exit %d, %v\n%s", r.code, r.e, r.out)
	}
	spec := f.rule().Object["spec"].(map[string]any)
	b, _ := json.Marshal(spec)
	want := `{"claims":[{"operator":"In","path":"/sub","values":["ci"]}],"issuerRef":{"name":"build-cluster","uid":"uid-issuer"},` +
		`"networkRef":{"name":"prod","uid":"uid-network"}}`
	if string(b) != want {
		t.Errorf("spec %s\nwant %s", b, want)
	}
}

func TestCreateWithUIDsReadsNeitherReference(t *testing.T) {
	f := newFake(t)
	f.judge = accept
	r := run(f, append(create, "--issuer-uid", "u-i", "--network-uid", "u-n")...)
	if r.code != ExitOK {
		t.Fatalf("exit %d, %v", r.code, r.e)
	}
	for _, req := range f.requests() {
		if strings.HasSuffix(req, "workloadidentityissuers") || strings.HasSuffix(req, " networks") {
			t.Errorf("read a reference: %s", req)
		}
	}
}

func TestCreateReportsARefusalAsWritten(t *testing.T) {
	f := world(t)
	f.judge = refuse("NoGateway", "no gateway serves network prod")
	start := time.Now()
	r := run(f, create...)
	if r.code != ExitNotReady || !strings.Contains(r.e.Error(), "Connect didn't accept access rule ci: NoGateway: no gateway serves network prod") {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if waited := time.Since(start); waited < settle {
		t.Errorf("reported a refusal after %s, before it stood for %s", waited, settle)
	}
}

func TestCreateWaitsOutARefusalThatClears(t *testing.T) {
	f := world(t)
	f.judge = func(u *unstructured.Unstructured) {
		refuse("IssuerStatusBehind", "the issuer's status describes an earlier change")(u)
		later := u.DeepCopy()
		go func() {
			time.Sleep(settle / 3)
			accept(later)
			f.store(later)
		}()
	}
	if r := run(f, create...); r.code != ExitOK {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
}

func TestCreateWithNoVerdictSaysNothingJudgedIt(t *testing.T) {
	f := world(t)
	r := run(f, append(create, "--timeout", "400ms")...)
	if r.code != ExitTimeout || !strings.Contains(r.e.Error(), "nothing has judged this change") ||
		!strings.Contains(r.e.Error(), noJudge) {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
}

func TestEnableIgnoresAStaleVerdict(t *testing.T) {
	rule := ruleObj("ci", "prod", "uid-network", "build-cluster", "uid-issuer", true)
	setAccepted(rule, "True", "Accepted", "before it was disabled", 1)
	rule.SetGeneration(2)
	f := world(t, rule)
	r := run(f, "access-rule", "enable", "ci", "--timeout", "400ms")
	if r.code != ExitTimeout {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if g := f.rule().GetGeneration(); g != 3 {
		t.Errorf("generation %d, want 3", g)
	}
	f.judge = accept
	if r := run(f, "access-rule", "disable", "ci"); r.code != ExitOK {
		t.Fatal(r.e)
	}
	if r := run(f, "access-rule", "enable", "ci"); r.code != ExitOK {
		t.Errorf("exit %d: %v", r.code, r.e)
	}
}

func TestCreateForcedBesideARivalSaysHowToRecover(t *testing.T) {
	f := world(t, ruleObj("first", "prod", "uid-network", "build-cluster", "uid-issuer", false))
	f.judge = refuse("ConflictingRules", "access rules ci and first name the same issuer and network")
	r := run(f, append(create, "--force")...)
	var e *Error
	if r.code != ExitNotReady || !errors.As(r.e, &e) {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if !strings.Contains(e.Fix, "disable or delete that one, then disable this rule and enable it") {
		t.Errorf("fix %q", e.Fix)
	}
}

func TestCreateRefusesARival(t *testing.T) {
	f := world(t, ruleObj("first", "prod", "uid-network", "build-cluster", "uid-issuer", false))
	r := run(f, create...)
	if r.code != ExitConflict || !strings.Contains(r.e.Error(), "access rule first already names issuer build-cluster and network prod, and is enabled") {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	for _, req := range f.requests() {
		if strings.HasPrefix(req, "create") {
			t.Errorf("wrote despite the rival: %s", req)
		}
	}
	f.judge = accept
	if r := run(f, append(create, "--force")...); r.code != ExitOK {
		t.Errorf("--force: exit %d: %v", r.code, r.e)
	}

	for name, other := range map[string]*unstructured.Unstructured{
		"disabled":       ruleObj("first", "prod", "uid-network", "build-cluster", "uid-issuer", true),
		"another issuer": ruleObj("first", "prod", "uid-network", "build-cluster", "uid-old-issuer", false),
	} {
		t.Run(name, func(t *testing.T) {
			f := world(t, other)
			f.judge = accept
			if r := run(f, create...); r.code != ExitOK {
				t.Errorf("exit %d: %v", r.code, r.e)
			}
		})
	}
}

func TestEnableRefusesARival(t *testing.T) {
	f := world(t,
		ruleObj("first", "prod", "uid-network", "build-cluster", "uid-issuer", false),
		ruleObj("ci", "prod", "uid-network", "build-cluster", "uid-issuer", true))
	r := run(f, "access-rule", "enable", "ci")
	if r.code != ExitConflict || !strings.Contains(r.e.Error(), "access rule first already names") {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if d, _, _ := unstructured.NestedBool(f.rule().Object, "spec", "disabled"); !d {
		t.Errorf("enabled despite the rival")
	}
}

func TestDisableOnlyWrites(t *testing.T) {
	f := world(t, ruleObj("ci", "prod", "uid-network", "build-cluster", "uid-issuer", false))
	r := run(f, "access-rule", "disable", "ci")
	if r.code != ExitOK || !strings.Contains(r.out, "Access rule ci disabled") {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if reqs := f.requests(); len(reqs) != 1 || reqs[0] != "patch networkaccessrules" {
		t.Errorf("requests %v, want one patch", reqs)
	}
	if r := run(f, "access-rule", "disable", "nope"); r.code != ExitNotFound || !strings.Contains(r.e.Error(), `no access rule "nope"`) {
		t.Errorf("a missing rule: exit %d: %v", r.code, r.e)
	}
}

func TestDeleteAMissingRule(t *testing.T) {
	f := world(t)
	if r := run(f, "access-rule", "delete", "nope", "--yes"); r.code != ExitNotFound {
		t.Errorf("exit %d: %v", r.code, r.e)
	}
	if r := run(f, "access-rule", "delete", "nope", "--yes", "--ignore-not-found"); r.code != ExitOK ||
		!strings.Contains(r.err, "nothing to delete") {
		t.Errorf("--ignore-not-found: exit %d: %v", r.code, r.e)
	}
}

func TestDeleteConfirmsAndDeletesTheRuleRead(t *testing.T) {
	f := world(t, ruleObj("ci", "prod", "uid-network", "build-cluster", "uid-issuer", false))
	if r := run(f, "access-rule", "delete", "ci"); r.code != ExitAborted {
		t.Fatalf("without a terminal or --yes: exit %d: %v", r.code, r.e)
	}
	if r := run(f, "access-rule", "delete", "ci", "--yes"); r.code != ExitOK {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	var uid types.UID
	for _, a := range f.client.Actions() {
		if d, ok := a.(clienttesting.DeleteAction); ok && d.GetDeleteOptions().Preconditions != nil {
			uid = *d.GetDeleteOptions().Preconditions.UID
		}
	}
	if uid != "uid-ci" {
		t.Errorf("deleted with UID precondition %q", uid)
	}
}

func TestClaims(t *testing.T) {
	cases := map[string]struct {
		args []string
		want string
	}{
		"a reserved claim":  {[]string{"--claim", "/iss=x"}, "checked separately"},
		"a nested claim":    {[]string{"--claim", "/a/b=x"}, "top-level"},
		"no value":          {[]string{"--claim", "/sub="}, "1 to 256 characters"},
		"no name":           {[]string{"--claim", "=x"}, "use /CLAIM=VALUE"},
		"a claim twice":     {[]string{"--claim", "/sub=x", "--claim", "sub=y"}, "names /sub twice"},
		"seventeen claims":  {seventeen(), "at most 16"},
		"an empty --issuer": {[]string{"--claim", "/sub=x", "--issuer", ""}, "--issuer is empty"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := world(t)
			args := append([]string{"access-rule", "create", "ci", "--issuer", "build-cluster", "--network", "prod"}, c.args...)
			r := run(f, args...)
			if r.code != ExitUsage || !strings.Contains(r.e.Error(), c.want) {
				t.Errorf("exit %d: %v", r.code, r.e)
			}
			if n := len(f.requests()); n != 0 {
				t.Errorf("sent %d requests", n)
			}
		})
	}
	f := world(t)
	f.judge = accept
	if r := run(f, "access-rule", "create", "ci", "--issuer", "build-cluster", "--network", "prod", "--claim", "sub=a=b"); r.code != ExitOK {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	c, _, _ := unstructured.NestedSlice(f.rule().Object, "spec", "claims")
	if b, _ := json.Marshal(c); string(b) != `[{"operator":"In","path":"/sub","values":["a=b"]}]` {
		t.Errorf("claims %s", b)
	}
}

func seventeen() []string {
	var out []string
	for i := 0; i < 17; i++ {
		out = append(out, "--claim", "/c"+strconv.Itoa(i)+"=x")
	}
	return out
}

func TestCreateForbiddenPrintsTheAPIsMessage(t *testing.T) {
	f := world(t)
	f.client.PrependReactor("create", ruleGVR.Resource, func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(ruleGVR.GroupResource(), "ci",
			errStr("creating this rule needs networks.use on network prod"))
	})
	r := run(f, create...)
	if r.code != ExitForbidden || !strings.Contains(r.e.Error(), "needs networks.use on network prod") {
		t.Errorf("exit %d: %v", r.code, r.e)
	}
}

type errStr string

func (e errStr) Error() string { return string(e) }

func TestMissingReferencesAndAnUnservedKind(t *testing.T) {
	f := newFake(t, networkObj("prod", "uid-network"))
	if r := run(f, create...); r.code != ExitNotFound || !strings.Contains(r.e.Error(), `no issuer "build-cluster" in project acme-prod`) {
		t.Errorf("a missing issuer: exit %d: %v", r.code, r.e)
	}
	f = newFake(t, issuerObj("build-cluster", "uid-issuer"))
	if r := run(f, create...); r.code != ExitNotFound || !strings.Contains(r.e.Error(), `no network "prod"`) {
		t.Errorf("a missing network: exit %d: %v", r.code, r.e)
	}
	f = world(t)
	f.client.PrependReactor("list", ruleGVR.Resource, func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(ruleGVR.GroupResource(), "")
	})
	if r := run(f, "access-rule", "list"); r.code != ExitNotFound || !strings.Contains(r.e.Error(), "doesn't serve network access rules") {
		t.Errorf("an unserved kind: exit %d: %v", r.code, r.e)
	}
}

func TestOutsideTextIsEscaped(t *testing.T) {
	f := world(t)
	f.judge = refuse("NoGateway", "line one\n\x1b[2Jforged")
	r := run(f, create...)
	if r.code != ExitNotReady {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if printed := printable(r.e.Error()); strings.Contains(printed, "\n") || strings.ContainsRune(printed, '\x1b') {
		t.Errorf("printed %q", printed)
	}
	f.judge = nil
	if r := run(f, "access-rule", "show", "ci"); strings.Contains(r.out, "\nforged") || strings.ContainsRune(r.out, '\x1b') {
		t.Errorf("show printed %q", r.out)
	}
}

func TestListAndShow(t *testing.T) {
	accepted := ruleObj("ok", "prod", "uid-network", "build-cluster", "uid-issuer", false)
	setAccepted(accepted, "True", "Accepted", "the settings use this rule", 1)
	stale := ruleObj("stale", "dev", "uid-dev", "build-cluster", "uid-issuer", false)
	setAccepted(stale, "False", "NoGateway", "no gateway", 1)
	stale.SetGeneration(2)
	off := ruleObj("off", "prod", "uid-network", "other", "uid-other", true)
	f := world(t, accepted, stale, off)
	r := run(f, "access-rule", "list")
	for _, want := range []string{"NAME", "ok      prod", "True", "Pending", "Disabled", "/sub=ci", "1h"} {
		if !strings.Contains(r.out, want) {
			t.Errorf("list lacks %q:\n%s", want, r.out)
		}
	}
	if r := run(f, "access-rule", "list", "--network", "dev", "-o", "name"); r.out != "networkaccessrule/stale\n" {
		t.Errorf("--network dev -o name: %q", r.out)
	}
	r = run(f, "access-rule", "show", "stale")
	if !strings.Contains(r.out, "Pending: Connect hasn't judged the latest change yet") {
		t.Errorf("show:\n%s", r.out)
	}
	r = run(f, "access-rule", "describe", "ok", "-o", "json")
	var obj map[string]any
	if err := json.Unmarshal([]byte(r.out), &obj); err != nil || obj["kind"] != ruleKind {
		t.Errorf("-o json: %v\n%s", err, r.out)
	}
}

func TestAMistypedVerbIsAUsageError(t *testing.T) {
	f := newFake(t)
	if r := run(f, "access-rule", "lst"); r.code != ExitUsage || !strings.Contains(r.e.Error(), "list") {
		t.Errorf("a mistyped verb: exit %d: %v", r.code, r.e)
	}
}

func TestARefusalWithANewReasonIsTimedAgain(t *testing.T) {
	f := world(t)
	f.judge = func(u *unstructured.Unstructured) {
		refuse("IssuerStatusBehind", "the issuer's status describes an earlier change")(u)
		later := u.DeepCopy()
		go func() {
			time.Sleep(settle * 2 / 3)
			refuse("IssuerNotUsable", "the issuer isn't Ready")(later)
			f.store(later)
		}()
	}
	start := time.Now()
	r := run(f, create...)
	if r.code != ExitNotReady || !strings.Contains(r.e.Error(), "IssuerNotUsable: the issuer isn't Ready") {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if waited := time.Since(start); waited < settle*2/3+settle {
		t.Errorf("reported the new reason after %s, before it stood for %s", waited, settle)
	}
}

func TestARefusalThatClearsToUnknownWaitsOn(t *testing.T) {
	f := world(t)
	f.judge = func(u *unstructured.Unstructured) {
		refuse("NoGateway", "no gateway serves network prod")(u)
		later := u.DeepCopy()
		go func() {
			time.Sleep(settle / 2)
			setAccepted(later, "Unknown", "Judging", "Connect is judging the rule", later.GetGeneration())
			f.store(later)
		}()
	}
	timeout := 3 * settle
	start := time.Now()
	r := run(f, append(create, "--timeout", timeout.String())...)
	if r.code != ExitTimeout || !strings.Contains(r.e.Error(), "is still Unknown") {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if waited := time.Since(start); waited < timeout {
		t.Errorf("gave up after %s, before the %s timeout", waited, timeout)
	}
}

func TestEnableOnAnEnabledRuleWritesNothing(t *testing.T) {
	held := ruleObj("ci", "prod", "uid-network", "build-cluster", "uid-issuer", false)
	setAccepted(held, "False", "ConflictingRules", "another rule named the same issuer and network", 1)
	accepted := ruleObj("ok", "prod", "uid-network", "other", "uid-other", false)
	setAccepted(accepted, "True", "Accepted", "the settings use this rule", 1)
	f := world(t, held, accepted)
	start := time.Now()
	r := run(f, "access-rule", "enable", "ci")
	if r.code != ExitNotReady || !strings.Contains(r.e.Error(), "already enabled, so nothing changed; Connect's verdict "+
		"stands: ConflictingRules") {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if waited := time.Since(start); waited >= settle {
		t.Errorf("took %s; nothing changed, so there's nothing to wait for", waited)
	}
	if r := run(f, "access-rule", "enable", "ok"); r.code != ExitOK || !strings.Contains(r.out, "already enabled, and Connect accepts it") {
		t.Errorf("an accepted rule: exit %d: %v\n%s", r.code, r.e, r.out)
	}
	for _, req := range f.requests() {
		if strings.HasPrefix(req, "patch") {
			t.Errorf("wrote to an enabled rule: %s", req)
		}
	}
}

func onFirstPatch(f *fake, change func()) {
	done := false
	f.client.PrependReactor("patch", ruleGVR.Resource, func(clienttesting.Action) (bool, runtime.Object, error) {
		if !done {
			done = true
			change()
		}
		return false, nil, nil
	})
}

func TestEnableEnablesOnlyTheRuleItChecked(t *testing.T) {
	f := world(t, ruleObj("ci", "prod", "uid-network", "build-cluster", "uid-issuer", true))
	onFirstPatch(f, func() {
		_ = f.client.Tracker().Delete(ruleGVR, namespace, "ci")
		b := ruleObj("ci", "prod", "uid-network", "build-cluster", "uid-issuer", true)
		b.SetUID("uid-replacement")
		b.SetResourceVersion(f.nextRV())
		_ = f.client.Tracker().Create(ruleGVR, b, namespace)
	})
	r := run(f, "access-rule", "enable", "ci", "--no-wait")
	if r.code != ExitConflict || !strings.Contains(r.e.Error(), "deleted and recreated while it was being enabled") {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if got := f.rule(); got.GetUID() != "uid-replacement" {
		t.Errorf("uid %s", got.GetUID())
	} else if d, _, _ := unstructured.NestedBool(got.Object, "spec", "disabled"); !d {
		t.Errorf("enabled the replacement, which was never checked")
	}

	f = world(t, ruleObj("ci", "prod", "uid-network", "build-cluster", "uid-issuer", true))
	f.judge = accept
	onFirstPatch(f, func() {
		u := f.rule().DeepCopy()
		setAccepted(u, "False", "Disabled", "spec.disabled is set", u.GetGeneration())
		f.store(u)
	})
	if r := run(f, "access-rule", "enable", "ci"); r.code != ExitOK {
		t.Errorf("after a status write: exit %d: %v", r.code, r.e)
	}
}

func TestHelpBeforeOtherFlags(t *testing.T) {
	f := newFake(t)
	if r := run(f, "access-rule", "create", "--help", "--issuer", "x"); r.code != ExitOK || !strings.Contains(r.out, "Usage:") {
		t.Errorf("exit %d %v\n%s", r.code, r.e, r.out)
	}
}

func TestARefusalQuotesTheIssuerItNames(t *testing.T) {
	f := world(t, ruleObj("ci", "prod", "uid-network", "x; touch pwned", "uid-issuer", true))
	f.judge = refuse("IssuerNotUsable", "issuer is missing")
	r := run(f, "access-rule", "enable", "ci")
	var e *Error
	if r.code != ExitNotReady || !errors.As(r.e, &e) {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if !strings.Contains(e.Fix, "datumctl iam issuer show 'x; touch pwned' --project acme-prod") {
		t.Errorf("the fix doesn't quote the issuer's name: %s", e.Fix)
	}
}

func TestAMissingNetworkHintKeepsTheSession(t *testing.T) {
	f := world(t)
	r := run(f, "--session", "s1", "access-rule", "create", "ci", "--issuer", "build-cluster", "--network", "nope", "--claim", "/sub=ci")
	var e *Error
	if r.code != ExitNotFound || !errors.As(r.e, &e) {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if !strings.Contains(e.Fix, "datumctl network list --project acme-prod --session s1") {
		t.Errorf("the fix doesn't name the project and session: %s", e.Fix)
	}
}

func TestEnableStopsWhenTheRuleIsRecreated(t *testing.T) {
	f := world(t, ruleObj("ci", "prod", "uid-network", "build-cluster", "uid-issuer", true))
	swapped := false
	f.client.PrependReactor("patch", ruleGVR.Resource, func(clienttesting.Action) (bool, runtime.Object, error) {
		if swapped {
			return false, nil, nil
		}
		swapped = true
		if err := f.client.Tracker().Delete(ruleGVR, namespace, "ci"); err != nil {
			return true, nil, err
		}
		again := ruleObj("ci", "prod", "uid-network", "build-cluster", "uid-issuer", true)
		again.SetUID("uid-ci-again")
		again.SetResourceVersion(f.nextRV())
		if err := f.client.Tracker().Create(ruleGVR, again, namespace); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewConflict(ruleGVR.GroupResource(), "ci", errStr("the object has been modified"))
	})
	r := run(f, "access-rule", "enable", "ci")
	if r.code != ExitConflict || !strings.Contains(r.e.Error(), "deleted and recreated while it was being enabled") {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
	if d, _, _ := unstructured.NestedBool(f.rule().Object, "spec", "disabled"); !d {
		t.Errorf("enabled the rule that replaced the one read")
	}
}

func TestCreateReportsAChangeMadeWhileItWaits(t *testing.T) {
	f := world(t)
	f.judge = func(u *unstructured.Unstructured) {
		_ = unstructured.SetNestedSlice(u.Object, []any{
			map[string]any{"path": "/sub", "operator": "In", "values": []any{"someone-else"}},
		}, "spec", "claims")
		u.SetGeneration(u.GetGeneration() + 1)
		accept(u)
	}
	r := run(f, create...)
	if r.code != ExitConflict || !strings.Contains(r.e.Error(), "a later change to access rule ci undid this one") {
		t.Fatalf("exit %d: %v", r.code, r.e)
	}
}
