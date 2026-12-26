// SPDX-License-Identifier: AGPL-3.0-only

package status

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.miloapis.com/instrumentation/metrics"
)

const defaultSilentMemberGracePeriod = 3 * time.Minute

var (
	silentMember = metrics.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "nso_federation_member_silent",
			Help: "1 when a federation member has reported no Gateway status for the full grace period, 0 otherwise.",
		},
		[]string{"member_cluster"},
	)
	programmedCountMessage = regexp.MustCompile(`^Programmed on [0-9]+ of [0-9]+ clusters(?:, waiting on .+)?$`)
	pendingCountMessage    = regexp.MustCompile(`^[^ ]+ on ([0-9]+) of ([0-9]+) clusters, waiting on (.+)$`)
)

type SilentMemberResolver struct {
	reader client.Reader
	grace  time.Duration
	now    func() time.Time

	mu          sync.Mutex
	silentSince map[string]time.Time
}

func NewSilentMemberResolver(reader client.Reader) *SilentMemberResolver {
	return &SilentMemberResolver{
		reader:      reader,
		grace:       defaultSilentMemberGracePeriod,
		now:         time.Now,
		silentSince: map[string]time.Time{},
	}
}

type conditionView struct {
	conditionType string
	status        string
	reason        string
	message       string
	accept        func([]string)
}

func (r *SilentMemberResolver) ResolveCondition(ctx context.Context, condition *metav1.Condition) (time.Duration, error) {
	if condition == nil {
		return 0, nil
	}
	view := conditionView{
		conditionType: condition.Type,
		status:        string(condition.Status),
		reason:        condition.Reason,
		message:       condition.Message,
		accept: func(silent []string) {
			condition.Status = metav1.ConditionTrue
			condition.Reason = condition.Type
			condition.Message = fmt.Sprintf("%s by every responding member; no status from %s", condition.Type, strings.Join(silent, ", "))
		},
	}
	return r.resolve(ctx, []conditionView{view})
}

func (r *SilentMemberResolver) ResolveStatus(ctx context.Context, status map[string]any) (time.Duration, error) {
	views := statusConditionViews(status)
	return r.resolve(ctx, views)
}

func statusConditionViews(value any) []conditionView {
	var views []conditionView
	switch typed := value.(type) {
	case []any:
		for _, item := range typed {
			views = append(views, statusConditionViews(item)...)
		}
	case map[string]any:
		if rawConditions, ok := typed["conditions"].([]any); ok {
			for _, rawCondition := range rawConditions {
				condition, ok := rawCondition.(map[string]any)
				if !ok {
					continue
				}
				conditionType, _ := condition["type"].(string)
				conditionStatus, _ := condition["status"].(string)
				reason, _ := condition["reason"].(string)
				message, _ := condition["message"].(string)
				views = append(views, conditionView{
					conditionType: conditionType,
					status:        conditionStatus,
					reason:        reason,
					message:       message,
					accept: func(silent []string) {
						condition["status"] = string(metav1.ConditionTrue)
						condition["reason"] = conditionType
						condition["message"] = fmt.Sprintf("%s by every responding member; no status from %s", conditionType, strings.Join(silent, ", "))
					},
				})
			}
		}
		for _, nested := range typed {
			views = append(views, statusConditionViews(nested)...)
		}
	}
	return views
}

func (r *SilentMemberResolver) resolve(ctx context.Context, views []conditionView) (time.Duration, error) {
	var gateways gatewayv1.GatewayList
	if err := r.reader.List(ctx, &gateways); err != nil {
		return 0, fmt.Errorf("list hub Gateways for member status comparison: %w", err)
	}

	reports := make([]gatewayReport, 0, len(gateways.Items))
	reportedNotReady := map[string]struct{}{}
	candidates := map[string]struct{}{}
	for i := range gateways.Items {
		for _, condition := range gateways.Items[i].Status.Conditions {
			if condition.Type != string(gatewayv1.GatewayConditionProgrammed) {
				continue
			}
			for name := range notReadyReporters(condition.Message) {
				reportedNotReady[name] = struct{}{}
			}
			waiting, ok := aggregatedWaiting(condition.Message)
			if !ok {
				continue
			}
			reports = append(reports, gatewayReport{status: condition.Status, waiting: waiting})
			for name := range waiting {
				candidates[name] = struct{}{}
			}
		}
	}
	for _, view := range views {
		if pending, ok := pendingWaiting(view); ok {
			for name := range pending.waiting {
				candidates[name] = struct{}{}
			}
		}
	}

	answered := map[string]bool{}
	for name := range candidates {
		if _, reported := reportedNotReady[name]; reported {
			answered[name] = true
			continue
		}
		for _, report := range reports {
			if report.status == metav1.ConditionFalse {
				continue
			}
			if _, waiting := report.waiting[name]; !waiting {
				answered[name] = true
				break
			}
		}
	}

	now := r.now()
	silent := map[string]bool{}
	var recheck time.Duration
	r.mu.Lock()
	for name := range r.silentSince {
		if _, present := candidates[name]; !present {
			delete(r.silentSince, name)
			silentMember.DeleteLabelValues(name)
		}
	}
	for name := range candidates {
		if answered[name] {
			delete(r.silentSince, name)
			silentMember.WithLabelValues(name).Set(0)
			continue
		}
		since, ok := r.silentSince[name]
		if !ok {
			since = now
			r.silentSince[name] = since
		}
		remaining := r.grace - now.Sub(since)
		if remaining <= 0 {
			silent[name] = true
			silentMember.WithLabelValues(name).Set(1)
			continue
		}
		silentMember.WithLabelValues(name).Set(0)
		if recheck == 0 || remaining < recheck {
			recheck = remaining
		}
	}
	r.mu.Unlock()

	for _, view := range views {
		pending, ok := pendingWaiting(view)
		if !ok || !pending.allReportingReady {
			continue
		}
		silentNames := make([]string, 0, len(pending.waiting))
		for name := range pending.waiting {
			if !silent[name] {
				silentNames = silentNames[:0]
				break
			}
			silentNames = append(silentNames, name)
		}
		if len(silentNames) == 0 {
			continue
		}
		slices.Sort(silentNames)
		view.accept(silentNames)
	}

	return recheck, nil
}

type gatewayReport struct {
	status  metav1.ConditionStatus
	waiting map[string]struct{}
}

type pendingStatus struct {
	waiting           map[string]struct{}
	allReportingReady bool
}

func pendingWaiting(view conditionView) (pendingStatus, bool) {
	if view.status != string(metav1.ConditionUnknown) || view.reason != "Pending" {
		return pendingStatus{}, false
	}
	if strings.HasPrefix(view.message, "Waiting on ") {
		return pendingStatus{waiting: namesAfter(view.message, "Waiting on ")}, true
	}
	matches := pendingCountMessage.FindStringSubmatch(view.message)
	if matches == nil {
		return pendingStatus{}, false
	}
	ready, err := strconv.Atoi(matches[1])
	if err != nil {
		return pendingStatus{}, false
	}
	total, err := strconv.Atoi(matches[2])
	if err != nil {
		return pendingStatus{}, false
	}
	waiting := namesAfter(matches[3], "")
	return pendingStatus{
		waiting:           waiting,
		allReportingReady: ready > 0 && ready == total-len(waiting),
	}, true
}

func notReadyReporters(message string) map[string]struct{} {
	if !strings.HasPrefix(message, "Programmed on ") {
		return nil
	}
	_, names, found := strings.Cut(message, ", not ready on ")
	if !found {
		return nil
	}
	names, _, _ = strings.Cut(names, ", waiting on ")
	return namesAfter(names, "")
}

func aggregatedWaiting(message string) (map[string]struct{}, bool) {
	if strings.HasPrefix(message, "Waiting on ") {
		return namesAfter(message, "Waiting on "), true
	}
	if !programmedCountMessage.MatchString(message) {
		return nil, false
	}
	if _, names, found := strings.Cut(message, ", waiting on "); found {
		return namesAfter(names, ""), true
	}
	return map[string]struct{}{}, true
}

func namesAfter(message, prefix string) map[string]struct{} {
	names := map[string]struct{}{}
	for name := range strings.SplitSeq(strings.TrimPrefix(message, prefix), ", ") {
		if name != "" {
			names[name] = struct{}{}
		}
	}
	return names
}
