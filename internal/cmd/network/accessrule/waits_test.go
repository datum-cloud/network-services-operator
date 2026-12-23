// SPDX-License-Identifier: AGPL-3.0-only

package accessrule

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

func later(f *fake, change func(u *unstructured.Unstructured)) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		f.judge = nil
		c := u.DeepCopy()
		go func() { time.Sleep(settle / 3); change(c); f.store(c) }()
	}
}

func TestChangedWhileWaiting(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*unstructured.Unstructured)
		code   int
		says   string
	}{
		"disabled again, judged": {func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, true, "spec", "disabled")
			u.SetGeneration(u.GetGeneration() + 1)
			setAccepted(u, "False", "Disabled", "spec.disabled is set", u.GetGeneration())
		}, ExitConflict, "undid this one"},
		"recreated and accepted": {func(u *unstructured.Unstructured) {
			u.SetUID(types.UID("uid-other"))
			u.SetGeneration(1)
			setAccepted(u, "True", "Accepted", "", 1)
		}, ExitConflict, "deleted and recreated"},
		"being deleted": {func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, testNow.Format(time.RFC3339), "metadata", "deletionTimestamp")
		}, ExitConflict, "being deleted"},
		"edited by someone else and accepted": {func(u *unstructured.Unstructured) {
			u.SetGeneration(u.GetGeneration() + 1)
			setAccepted(u, "True", "Accepted", "", u.GetGeneration())
		}, ExitOK, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := world(t, ruleObj("ci", "prod", "uid-network", "build-cluster", "uid-issuer", true))
			f.judge = later(f, c.change)
			r := run(f, "access-rule", "enable", "ci")
			if r.code != c.code || (c.says != "" && !strings.Contains(r.e.Error(), c.says)) {
				t.Errorf("exit %d: %v", r.code, r.e)
			}
		})
	}
}

func TestNoWaitAndOutputs(t *testing.T) {
	f := world(t)
	start := time.Now()
	r := run(f, append(create, "--no-wait", "-o", "json")...)
	var obj map[string]any
	if r.code != 0 || json.Unmarshal([]byte(r.out), &obj) != nil || obj["kind"] != ruleKind || time.Since(start) > settle {
		t.Errorf("create --no-wait -o json: exit %d %v\n%s", r.code, r.e, r.out)
	}
	if r := run(f, "access-rule", "disable", "ci", "-o", "name"); r.out != "networkaccessrule/ci\n" {
		t.Errorf("disable -o name: %q", r.out)
	}
	if r := run(f, "access-rule", "enable", "ci", "--no-wait"); r.code != 0 || !strings.Contains(r.out, "See Connect's verdict with") {
		t.Errorf("enable --no-wait: %d %q", r.code, r.out)
	}
	r = run(f, "access-rule", "list", "--network", "none", "-o", "json")
	var list struct {
		Kind  string `json:"kind"`
		Items []any  `json:"items"`
	}
	if err := json.Unmarshal([]byte(r.out), &list); err != nil || list.Items == nil || len(list.Items) != 0 {
		t.Errorf("an empty list: %v\n%s", err, r.out)
	}
	if r := run(f, "access-rule", "delete", "ci", "--yes", "-o", "json"); r.code != ExitUsage || f.rule() == nil {
		t.Errorf("delete -o json: %d", r.code)
	}
	if r := run(f, "access-rule", "list", "-o", "wide"); r.code != ExitOK || !strings.Contains(r.out, "NAME") {
		t.Errorf("-o wide: %d %q", r.code, r.out)
	}
}
