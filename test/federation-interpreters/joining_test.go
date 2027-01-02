package interpreters

import (
	"encoding/json"
	"strings"
	"testing"

	configv1alpha1 "github.com/karmada-io/karmada/pkg/apis/config/v1alpha1"
	workv1alpha2 "github.com/karmada-io/karmada/pkg/apis/work/v1alpha2"
	"github.com/karmada-io/karmada/pkg/resourceinterpreter/customized/declarative/luavm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type joiningShape struct {
	typ    string
	status func(i int, value string) map[string]any
	read   func(obj *unstructured.Unstructured) map[string]any
}

func keyedShape(field, refField, typ string) joiningShape {
	return joiningShape{
		typ: typ,
		status: func(i int, value string) map[string]any {
			return map[string]any{field: []any{map[string]any{
				"controllerName": "example.com/controller",
				refField:         map[string]any{"kind": "Gateway", "name": "gw"},
				"conditions":     []any{cond(typ, value, i)},
			}}}
		},
		read: func(obj *unstructured.Unstructured) map[string]any {
			entries, _, _ := unstructured.NestedSlice(obj.Object, "status", field)
			if len(entries) == 0 {
				return nil
			}
			return condition(&unstructured.Unstructured{Object: entries[0].(map[string]any)}, []string{"conditions"}, typ)
		},
	}
}

func joiningShapes() map[string]joiningShape {
	return map[string]joiningShape{
		gatewayRule: {
			typ:    "Programmed",
			status: func(i int, value string) map[string]any { return gatewayStatus(i, value) },
			read:   programmed,
		},
		"gateway.networking.k8s.io-httproute":        keyedShape("parents", "parentRef", "Accepted"),
		"gateway.networking.k8s.io-backendtlspolicy": keyedShape("ancestors", "ancestorRef", "Accepted"),
		"gateway.envoyproxy.io-backend": {
			typ: "Accepted",
			status: func(i int, value string) map[string]any {
				return map[string]any{"conditions": []any{cond("Accepted", value, i)}}
			},
			read: func(obj *unstructured.Unstructured) map[string]any {
				return condition(obj, []string{"status", "conditions"}, "Accepted")
			},
		},
		"gateway.envoyproxy.io-backendtrafficpolicy": keyedShape("ancestors", "ancestorRef", "Accepted"),
		"gateway.envoyproxy.io-securitypolicy":       keyedShape("ancestors", "ancestorRef", "Accepted"),
	}
}

func next(t *testing.T, vm *luavm.VM, rule *configv1alpha1.ResourceInterpreterCustomization, obj *unstructured.Unstructured, items ...workv1alpha2.AggregatedStatusItem) *unstructured.Unstructured {
	t.Helper()
	raw, err := json.Marshal(obj.Object)
	require.NoError(t, err)
	stored := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &stored))
	return aggregate(t, vm, rule, stored, items)
}

func TestJoiningCluster(t *testing.T) {
	rules := loadRules(t)
	shapes := joiningShapes()
	require.Len(t, shapes, len(rules))
	for name, rule := range rules {
		shape, ok := shapes[name]
		require.True(t, ok, name)
		vm := luavm.New(false, 1)
		report := func(cluster string, i int, value string) workv1alpha2.AggregatedStatusItem {
			return item(cluster, shape.status(i, value))
		}
		a, b, c := report("edge-a", 1, "True"), report("edge-b", 2, "True"), report("edge-c", 3, "True")
		silent := item("edge-d", nil)
		expect := func(t *testing.T, obj *unstructured.Unstructured, status, message string) {
			t.Helper()
			got := shape.read(obj)
			require.NotNil(t, got)
			assert.Equal(t, status, got["status"])
			assert.Equal(t, strings.ReplaceAll(message, "TYPE", shape.typ), got["message"])
			assert.NotEmpty(t, got["reason"])
			assert.NotEmpty(t, got["lastTransitionTime"])
		}
		start := func(t *testing.T) *unstructured.Unstructured {
			t.Helper()
			obj := aggregate(t, vm, rule, desired(rule), []workv1alpha2.AggregatedStatusItem{a, b, c})
			expect(t, obj, "True", "TYPE on 3 of 3 clusters")
			return obj
		}
		kept := "TYPE on 3 of 4 clusters, waiting on edge-d"

		t.Run(name+"/stays ready until the new cluster reports", func(t *testing.T) {
			obj := next(t, vm, rule, start(t), a, b, c, silent)
			expect(t, obj, "True", kept)
			obj = next(t, vm, rule, obj, a, b, c, silent)
			expect(t, obj, "True", kept)
			obj = next(t, vm, rule, obj, a, b, c, report("edge-d", 4, "Unknown"))
			expect(t, obj, "True", "TYPE on 3 of 4 clusters, not ready on edge-d")
			obj = next(t, vm, rule, obj, a, b, c, report("edge-d", 4, "True"))
			expect(t, obj, "True", "TYPE on 4 of 4 clusters")
		})
		t.Run(name+"/shows a failure on the new cluster", func(t *testing.T) {
			obj := next(t, vm, rule, next(t, vm, rule, start(t), a, b, c, silent), a, b, c, report("edge-d", 4, "False"))
			expect(t, obj, "False", "edge-d: from member")
		})
		t.Run(name+"/shows a failure on an old cluster while one joins", func(t *testing.T) {
			obj := next(t, vm, rule, start(t), a, report("edge-b", 2, "False"), c, silent)
			expect(t, obj, "False", "edge-b: from member")
		})
		t.Run(name+"/waits when an old cluster goes silent", func(t *testing.T) {
			obj := next(t, vm, rule, start(t), a, item("edge-b", nil), c)
			expect(t, obj, "Unknown", "TYPE on 2 of 3 clusters, waiting on edge-b")
		})
		t.Run(name+"/waits when an old cluster goes silent while one joins", func(t *testing.T) {
			joining := next(t, vm, rule, start(t), a, b, c, silent)
			obj := next(t, vm, rule, joining, a, item("edge-b", nil), c, silent)
			expect(t, obj, "Unknown", "TYPE on 2 of 4 clusters, waiting on edge-b, edge-d")
		})
		t.Run(name+"/keeps waiting when it was never ready", func(t *testing.T) {
			obj := aggregate(t, vm, rule, desired(rule), []workv1alpha2.AggregatedStatusItem{a, b, c, silent})
			expect(t, obj, "Unknown", "TYPE on 3 of 4 clusters, waiting on edge-d")
			expect(t, next(t, vm, rule, obj, a, b, c, silent), "Unknown", "TYPE on 3 of 4 clusters, waiting on edge-d")
		})
	}
}

func TestGateway_ListenersWhileAClusterJoins(t *testing.T) {
	rule := loadRules(t)[gatewayRule]
	vm := luavm.New(false, 1)
	old, added := listenerFix{"old", "True", 1}, listenerFix{"added", "True", 1}
	obj := aggregate(t, vm, rule, desired(rule), []workv1alpha2.AggregatedStatusItem{
		item("edge-a", gatewayStatus(1, "True", old)), item("edge-b", gatewayStatus(2, "True", old)),
	})
	obj = next(t, vm, rule, obj,
		item("edge-a", gatewayStatus(1, "True", old, added)),
		item("edge-b", gatewayStatus(2, "True", old, added)),
		item("edge-c", nil))
	listeners, _, _ := unstructured.NestedSlice(obj.Object, "status", "listeners")
	require.Len(t, listeners, 2)
	for i, want := range []string{"True", "Unknown"} {
		l := &unstructured.Unstructured{Object: listeners[i].(map[string]any)}
		assert.Equal(t, want, condition(l, []string{"conditions"}, "Programmed")["status"])
	}
}
