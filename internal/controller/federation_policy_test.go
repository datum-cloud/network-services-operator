package controller

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"
)

type propagationPolicy struct {
	Spec struct {
		ResourceSelectors []struct {
			APIVersion    string                `json:"apiVersion"`
			Kind          string                `json:"kind"`
			LabelSelector *metav1.LabelSelector `json:"labelSelector"`
		} `json:"resourceSelectors"`
	} `json:"spec"`
}

func TestFederationPolicyKeepsHTTP01SolverServicesOnTheHub(t *testing.T) {
	raw, err := os.ReadFile("../../config/federation/clusterpropagationpolicy.yaml")
	require.NoError(t, err)

	var policy propagationPolicy
	require.NoError(t, yaml.Unmarshal(raw, &policy))

	var selectors []labels.Selector
	for _, rs := range policy.Spec.ResourceSelectors {
		if rs.APIVersion != "v1" || rs.Kind != "Service" {
			continue
		}
		require.NotNil(t, rs.LabelSelector, "a Service selector without labels copies every Service")
		selector, err := metav1.LabelSelectorAsSelector(rs.LabelSelector)
		require.NoError(t, err)
		selectors = append(selectors, selector)
	}
	require.NotEmpty(t, selectors, "expected the policy to select Services")

	selected := func(set labels.Set) bool {
		for _, selector := range selectors {
			if selector.Matches(set) {
				return true
			}
		}
		return false
	}

	assert.False(t, selected(labels.Set{"acme.cert-manager.io/http01-solver": "true"}), "cert-manager's solver Service must stay on the hub")
	assert.True(t, selected(labels.Set{"app": "backend"}), "other Services must still propagate")
}
