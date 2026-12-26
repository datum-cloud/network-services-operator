// SPDX-License-Identifier: AGPL-3.0-only

package status

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestSilentMemberResolver(t *testing.T) {
	start := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	tests := []struct {
		name         string
		other        *gatewayv1.Gateway
		condition    metav1.Condition
		advance      time.Duration
		want         metav1.ConditionStatus
		wantRecheck  time.Duration
		wantSilent   float64
		wantMessages []string
	}{
		{
			name:        "a new object waits through the grace period",
			other:       hubGateway("Programmed on 2 of 3 clusters, waiting on edge-silent"),
			condition:   pendingCondition("Programmed on 3 of 4 clusters, waiting on edge-silent"),
			want:        metav1.ConditionUnknown,
			wantRecheck: 3 * time.Minute,
		},
		{
			name:         "a new object becomes ready after the grace period",
			other:        hubGateway("Programmed on 2 of 3 clusters, waiting on edge-silent"),
			condition:    pendingCondition("Programmed on 3 of 4 clusters, waiting on edge-silent"),
			advance:      3 * time.Minute,
			want:         metav1.ConditionTrue,
			wantSilent:   1,
			wantMessages: []string{"edge-silent"},
		},
		{
			name:       "a slow member that reports elsewhere still waits",
			other:      hubGateway("Programmed on 2 of 2 clusters"),
			condition:  pendingCondition("Programmed on 1 of 2 clusters, waiting on edge-slow"),
			advance:    10 * time.Minute,
			want:       metav1.ConditionUnknown,
			wantSilent: 0,
		},
		{
			name:      "an explicit Unknown report still waits",
			other:     hubGateway("Programmed on 2 of 3 clusters, not ready on edge-unknown"),
			condition: pendingCondition("Programmed on 2 of 3 clusters, not ready on edge-unknown"),
			advance:   10 * time.Minute,
			want:      metav1.ConditionUnknown,
		},
		{
			name:      "an Unknown report on another Gateway proves the member is slow",
			other:     hubGateway("Programmed on 1 of 2 clusters, not ready on edge-slow"),
			condition: pendingCondition("Programmed on 1 of 2 clusters, waiting on edge-slow"),
			advance:   10 * time.Minute,
			want:      metav1.ConditionUnknown,
		},
		{
			name:       "a reported failure is preserved",
			other:      hubGateway("Programmed on 2 of 2 clusters"),
			condition:  metav1.Condition{Type: "Programmed", Status: metav1.ConditionFalse, Reason: "Invalid", Message: "edge-slow: bad listener"},
			advance:    10 * time.Minute,
			want:       metav1.ConditionFalse,
			wantSilent: 0,
		},
		{
			name:       "a slow member prevents a mixed wait from becoming ready",
			other:      hubGateway("Programmed on 2 of 3 clusters, waiting on edge-silent"),
			condition:  pendingCondition("Programmed on 2 of 4 clusters, waiting on edge-silent, edge-slow"),
			advance:    10 * time.Minute,
			want:       metav1.ConditionUnknown,
			wantSilent: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := start
			scheme := runtime.NewScheme()
			require.NoError(t, gatewayv1.Install(scheme))
			client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.other).Build()
			resolver := NewSilentMemberResolver(client)
			resolver.grace = 3 * time.Minute
			resolver.now = func() time.Time { return now }

			if tt.advance > 0 {
				_, err := resolver.ResolveCondition(context.Background(), tt.condition.DeepCopy())
				require.NoError(t, err)
				now = now.Add(tt.advance)
			}
			recheck, err := resolver.ResolveCondition(context.Background(), &tt.condition)
			require.NoError(t, err)
			assert.Equal(t, tt.want, tt.condition.Status)
			assert.Equal(t, tt.wantRecheck, recheck)
			if tt.name == "a new object waits through the grace period" {
				assert.Equal(t, "Pending", tt.condition.Reason)
			}
			for _, message := range tt.wantMessages {
				assert.Contains(t, tt.condition.Message, message)
			}
			if strings.Contains(tt.condition.Message, "edge-silent") {
				assert.Equal(t, tt.wantSilent, testutil.ToFloat64(silentMember.WithLabelValues("edge-silent")))
			}
		})
	}
}

func TestSilentMemberResolverUpdatesNestedPolicyStatus(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		hubGateway("Programmed on 2 of 3 clusters, waiting on edge-silent"),
	).Build()
	resolver := NewSilentMemberResolver(client)
	resolver.grace = 0
	status := map[string]any{"ancestors": []any{map[string]any{
		"conditions": []any{map[string]any{
			"type": "Accepted", "status": "Unknown", "reason": "Pending", "message": "Accepted on 1 of 2 clusters, waiting on edge-silent",
		}},
	}}}

	_, err := resolver.ResolveStatus(context.Background(), status)
	require.NoError(t, err)
	condition := status["ancestors"].([]any)[0].(map[string]any)["conditions"].([]any)[0].(map[string]any)
	assert.Equal(t, "True", condition["status"])
	assert.Equal(t, "Accepted", condition["reason"])
	assert.Contains(t, condition["message"], "edge-silent")
}

func pendingCondition(message string) metav1.Condition {
	return metav1.Condition{Type: "Programmed", Status: metav1.ConditionUnknown, Reason: "Pending", Message: message}
}

func hubGateway(message string) *gatewayv1.Gateway {
	gateway := &gatewayv1.Gateway{}
	gateway.Name = "old"
	gateway.Namespace = "ns-a"
	gateway.Status.Conditions = []metav1.Condition{{
		Type: string(gatewayv1.GatewayConditionProgrammed), Status: metav1.ConditionTrue, Reason: "Programmed", Message: message,
	}}
	return gateway
}

func TestSilentMemberResolverKeepsUncountedPending(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		hubGateway("Programmed on 2 of 3 clusters, waiting on edge-silent"),
	).Build()
	resolver := NewSilentMemberResolver(client)
	resolver.grace = 0
	condition := pendingCondition("Waiting on edge-silent")

	_, err := resolver.ResolveCondition(context.Background(), &condition)
	require.NoError(t, err)
	assert.Equal(t, metav1.ConditionUnknown, condition.Status)
}

func TestSilentMemberResolverRequiresAReadyReporter(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		hubGateway("Programmed on 0 of 2 clusters, waiting on edge-a, edge-b"),
	).Build()
	resolver := NewSilentMemberResolver(client)
	resolver.grace = 0
	condition := pendingCondition("Programmed on 0 of 2 clusters, waiting on edge-a, edge-b")

	_, err := resolver.ResolveCondition(context.Background(), &condition)
	require.NoError(t, err)
	assert.Equal(t, metav1.ConditionUnknown, condition.Status)
}
