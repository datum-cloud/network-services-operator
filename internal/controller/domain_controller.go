// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	redis "github.com/go-redis/redis/v7"
	"github.com/google/uuid"
	"golang.org/x/net/publicsuffix"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/config"
	"go.datum.net/network-services-operator/internal/registrydata"
	conditionutil "go.datum.net/network-services-operator/internal/util/condition"
	dnsutil "go.datum.net/network-services-operator/internal/util/dns"
)

const registrationRefreshFloor = 5 * time.Minute

// DomainReconciler reconciles a Domain object
type DomainReconciler struct {
	mgr    mcmanager.Manager
	Config config.NetworkServicesOperator

	timeNow   func() time.Time
	httpGet   func(ctx context.Context, url string) ([]byte, *http.Response, error)
	lookupTXT func(ctx context.Context, name string) ([]string, error)

	registryClient registrydata.Client
}

// +kubebuilder:rbac:groups=networking.datumapis.com,resources=domains,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=domains/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=domains/finalizers,verbs=update
// +kubebuilder:rbac:groups=dns.networking.miloapis.com,resources=dnszones,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *DomainReconciler) Reconcile(ctx context.Context, req mcreconcile.Request) (_ ctrl.Result, err error) {
	logger := log.FromContext(ctx, "cluster", req.ClusterName)
	ctx = log.IntoContext(ctx, logger)

	// Get the cluster client
	cl, err := r.mgr.GetCluster(ctx, req.ClusterName)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Fetch the Domain instance
	domain := &networkingv1alpha.Domain{}
	if err := cl.GetClient().Get(ctx, req.NamespacedName, domain); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	logger.V(1).Info("reconciling domain")
	defer logger.V(1).Info("reconcile complete")

	origStatus := domain.Status.DeepCopy()

	// Validate domain is registrable (eTLD+1 present and not a public suffix only)
	validCond := conditionutil.FindStatusConditionOrDefault(domain.Status.Conditions, &metav1.Condition{
		Type:               networkingv1alpha.DomainConditionValidDomain,
		Status:             metav1.ConditionUnknown,
		Reason:             networkingv1alpha.DomainReasonValid,
		Message:            "",
		LastTransitionTime: metav1.Now(),
	})
	validCond.ObservedGeneration = domain.Generation

	apex, apexErr := registeredApex(domain.Spec.DomainName)
	registrable := (apexErr == nil && apex != "")
	if registrable {
		validCond.Status = metav1.ConditionTrue
		validCond.Reason = networkingv1alpha.DomainReasonValid
		validCond.Message = "Domain is registrable"
	} else {
		validCond.Status = metav1.ConditionFalse
		validCond.Reason = networkingv1alpha.DomainReasonInvalidDomain
		validCond.Message = "Domain is not registrable (public-suffix only or invalid)"
		// Clear timers to avoid auto-retries
		if domain.Status.Verification != nil {
			domain.Status.Verification.NextVerificationAttempt = metav1.Time{}
		}
		if domain.Status.Registration != nil {
			domain.Status.Registration.NextRefreshAttempt = metav1.Time{}
		}
	}
	apimeta.SetStatusCondition(&domain.Status.Conditions, *validCond)

	// Persist and short-circuit if invalid
	if validCond.Status == metav1.ConditionFalse {
		if !equality.Semantic.DeepEqual(*origStatus, domain.Status) {
			if err := cl.GetClient().Status().Update(ctx, domain); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed updating domain status: %w", err)
			}
		}
		return ctrl.Result{}, nil
	}

	// Delegate all verification work (including timers/backoff)
	nextVerification := r.reconcileVerification(ctx, cl.GetAPIReader(), domain)

	// Delegate all registration work (including timers/backoff)
	nextRegistration := r.reconcileRegistration(ctx, domain, apex)

	// Persist status if changed
	if !equality.Semantic.DeepEqual(*origStatus, domain.Status) {
		if err := cl.GetClient().Status().Update(ctx, domain); err != nil {
			if !apierrors.IsConflict(err) {
				return ctrl.Result{}, fmt.Errorf("failed updating domain status: %w", err)
			}
			if err := recordRegistrationAttempt(ctx, cl.GetClient(), domain, origStatus.Registration); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: conflictRequeueInterval}, nil
		}
	}

	// Compute earliest independent timer
	now := r.timeNow()
	var wake *time.Time
	if !nextVerification.IsZero() {
		w := nextVerification
		wake = &w
	}
	if !nextRegistration.IsZero() {
		if wake == nil || nextRegistration.Before(*wake) {
			w := nextRegistration
			wake = &w
		}
	}

	if wake != nil {
		// If the wake time is in the future, schedule a requeue after the remaining duration.
		if wake.After(now) {
			remaining := wake.Sub(now)
			// Floor sub-second values to a minimum of 1s to avoid a zero requeue
			if remaining < time.Second {
				return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
			}
			return ctrl.Result{RequeueAfter: remaining.Truncate(time.Second)}, nil
		}
		// If the wake time is now or already in the past, use a minimal positive RequeueAfter
		// to avoid the deprecated Requeue flag.
		return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
	}

	return ctrl.Result{}, nil
}

// reconcileVerification contains the verification logic.
// It mutates domain.Status and returns the next verification attempt time (if any).
func (r *DomainReconciler) reconcileVerification(ctx context.Context, reader client.Reader, domain *networkingv1alpha.Domain) time.Time {
	logger := log.FromContext(ctx)

	domainStatus := domain.Status.DeepCopy()

	verifiedCondition := conditionutil.FindStatusConditionOrDefault(domainStatus.Conditions, &metav1.Condition{
		Type:               networkingv1alpha.DomainConditionVerified,
		Status:             metav1.ConditionFalse,
		Reason:             networkingv1alpha.DomainReasonPendingVerification,
		Message:            "The Domain has not been verified",
		LastTransitionTime: metav1.Now(),
	})
	verifiedCondition.ObservedGeneration = domain.Generation

	verifiedDNSCondition := conditionutil.FindStatusConditionOrDefault(domainStatus.Conditions, &metav1.Condition{
		Type:               networkingv1alpha.DomainConditionVerifiedDNS,
		Status:             metav1.ConditionFalse,
		Reason:             networkingv1alpha.DomainReasonPendingVerification,
		Message:            "The Domain has not been verified via DNS",
		LastTransitionTime: metav1.Now(),
	})
	verifiedDNSCondition.ObservedGeneration = domain.Generation

	verifiedHTTPCondition := conditionutil.FindStatusConditionOrDefault(domainStatus.Conditions, &metav1.Condition{
		Type:               networkingv1alpha.DomainConditionVerifiedHTTP,
		Status:             metav1.ConditionFalse,
		Reason:             networkingv1alpha.DomainReasonPendingVerification,
		Message:            "The Domain has not been verified via HTTP",
		LastTransitionTime: metav1.Now(),
	})
	verifiedHTTPCondition.ObservedGeneration = domain.Generation

	verifiedDNSZoneCondition := conditionutil.FindStatusConditionOrDefault(domainStatus.Conditions, &metav1.Condition{
		Type:               networkingv1alpha.DomainConditionVerifiedDNSZone,
		Status:             metav1.ConditionFalse,
		Reason:             networkingv1alpha.DomainReasonPendingVerification,
		Message:            "The Domain has not been verified via DNSZone",
		LastTransitionTime: metav1.Now(),
	})
	verifiedDNSZoneCondition.ObservedGeneration = domain.Generation

	var nextAttempt time.Time

	if verifiedCondition.Status != metav1.ConditionTrue {
		logger.Info("domain ownership has not been verified.")

		// Attempt managed DNS (DNSZone) verification first; if it succeeds we can skip
		// generating TXT/HTTP verification scaffolding entirely.
		r.attemptDNSZoneVerification(ctx, reader, domain, domainStatus, verifiedDNSZoneCondition)
		if verifiedDNSZoneCondition.Status == metav1.ConditionTrue {
			verifiedCondition.Status = metav1.ConditionTrue
			verifiedCondition.Reason = networkingv1alpha.DomainReasonVerified
			verifiedCondition.Message = "Domain verification successful"

			// Clear verification scaffolding and sub-conditions (except VerifiedDNSZone
			// which is needed by downstream consumers like the Gateway DNS controller).
			domainStatus.Verification = nil
			apimeta.RemoveStatusCondition(&domainStatus.Conditions, networkingv1alpha.DomainConditionVerifiedDNS)
			apimeta.RemoveStatusCondition(&domainStatus.Conditions, networkingv1alpha.DomainConditionVerifiedHTTP)
			// Keep VerifiedDNSZone=True so the Gateway DNS controller can detect it
			apimeta.SetStatusCondition(&domainStatus.Conditions, *verifiedDNSZoneCondition)
			// When verified, no future verification timer is needed
			nextAttempt = time.Time{}
		} else if domainStatus.Verification == nil {
			// Update the domain with content the user can leverage to update DNS or
			// HTTP endpoints for verification.
			logger.Info("updating domain with verification requirements")
			verificationContent := uuid.New().String()
			domainStatus.Verification = &networkingv1alpha.DomainVerificationStatus{
				DNSRecord: networkingv1alpha.DNSVerificationRecord{
					Name:    fmt.Sprintf("%s.%s", r.Config.DomainVerification.DNSVerificationRecordPrefix, domain.Spec.DomainName),
					Type:    dnsRecordTypeTXT,
					Content: verificationContent,
				},
				HTTPToken: networkingv1alpha.HTTPVerificationToken{
					URL:  fmt.Sprintf("http://%s/%s/%s", domain.Spec.DomainName, r.Config.DomainVerification.HTTPVerificationTokenPath, domain.UID),
					Body: verificationContent,
				},
			}

			// Schedule the first verification attempt immediately so the controller
			// will requeue and begin verification without waiting for an external trigger.
			domainStatus.Verification.NextVerificationAttempt = metav1.NewTime(r.timeNow())
			nextAttempt = domainStatus.Verification.NextVerificationAttempt.Time

			verifiedCondition.Message = "Update your DNS provider with record defined in `status.verification.dnsRecord`, " +
				"or HTTP server with token defined in `status.verification.httpToken`."
			verifiedDNSCondition.Message = "Update your DNS provider with record defined in `status.verification.dnsRecord`."
			verifiedHTTPCondition.Message = "Update your HTTP server with token defined in `status.verification.httpToken`."
		} else {
			now := r.timeNow()

			expedite := false
			var desiredWake time.Time
			if domain.Spec.DesiredVerificationRefreshAttempt != nil {
				desired := domain.Spec.DesiredVerificationRefreshAttempt.Time
				desiredPending := domainStatus.Verification.LastVerificationAttempt.IsZero() ||
					domainStatus.Verification.LastVerificationAttempt.Time.Before(desired)
				if !desired.IsZero() && !desired.After(now) && desiredPending {
					expedite = true
					logger.Info("expediting domain verification per spec.desiredVerificationRefreshAttempt", "desired", desired)
				} else if desiredPending && desired.After(now) {
					desiredWake = desired
				}
			}

			// If we're not yet due and not expediting, short-circuit
			if remaining := domainStatus.Verification.NextVerificationAttempt.Sub(now); remaining > 0 && !expedite {
				logger.Info("not attempting another validation until remaining time elapsed", "remaining", remaining)
				nextAttempt = now.Add(remaining)
				if !desiredWake.IsZero() && desiredWake.Before(nextAttempt) {
					nextAttempt = desiredWake
				}
			} else {
				// Compute next backoff based on elapsed since last transition time
				initialAttempt := lastTransitionTime(domainStatus.Conditions, verifiedCondition)
				elapsed := now.Sub(initialAttempt)
				logger.Info("time elapsed since last transition time", "duration", elapsed)

				requeueAfter := wait.Jitter(
					r.Config.DomainVerification.GetRetryInterval(elapsed),
					r.Config.DomainVerification.RetryJitterMaxFactor,
				)

				domainStatus.Verification.LastVerificationAttempt = metav1.NewTime(now)
				// Set the next attempt on status (this intentionally triggers an immediate reconcile via status update)
				domainStatus.Verification.NextVerificationAttempt = metav1.NewTime(now.Add(requeueAfter))
				nextAttempt = domainStatus.Verification.NextVerificationAttempt.Time

				// Perform verification attempts now
				attemptCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()

				r.attemptDNSVerification(attemptCtx, domainStatus, verifiedDNSCondition)

				if verifiedDNSCondition.Status != metav1.ConditionTrue {
					r.attemptHTTPVerification(attemptCtx, domainStatus, verifiedHTTPCondition)
				}

				if verifiedDNSCondition.Status == metav1.ConditionTrue || verifiedHTTPCondition.Status == metav1.ConditionTrue {
					verifiedCondition.Status = metav1.ConditionTrue
					verifiedCondition.Reason = networkingv1alpha.DomainReasonVerified
					verifiedCondition.Message = "Domain verification successful"

					// Clear verification scaffolding and sub-conditions
					domainStatus.Verification = nil
					apimeta.RemoveStatusCondition(&domainStatus.Conditions, networkingv1alpha.DomainConditionVerifiedDNS)
					apimeta.RemoveStatusCondition(&domainStatus.Conditions, networkingv1alpha.DomainConditionVerifiedHTTP)
					apimeta.RemoveStatusCondition(&domainStatus.Conditions, networkingv1alpha.DomainConditionVerifiedDNSZone)
					if r.Config.Gateway.CertificateService.Enabled {
						recordVerificationMethod(domainStatus, verifiedDNSCondition, verifiedHTTPCondition)
					}
					// When verified, no future verification timer is needed
					nextAttempt = time.Time{}
				}
			}
		}
	}

	// Update conditions
	apimeta.SetStatusCondition(&domainStatus.Conditions, *verifiedCondition)
	if verifiedCondition.Status == metav1.ConditionFalse {
		apimeta.SetStatusCondition(&domainStatus.Conditions, *verifiedDNSCondition)
		apimeta.SetStatusCondition(&domainStatus.Conditions, *verifiedHTTPCondition)
		apimeta.SetStatusCondition(&domainStatus.Conditions, *verifiedDNSZoneCondition)
	}
	// Note: When verified via DNSZone, the VerifiedDNSZone condition is already
	// set (with status=True) above and must be preserved for downstream consumers.

	// Commit the staged status back
	domain.Status = *domainStatus

	return nextAttempt
}

// recordVerificationMethod keeps the condition for the method that proved
// ownership, so a consumer can tell DNS proof from HTTP proof after the
// verification scaffolding is cleared. DNS wins when both passed.
func recordVerificationMethod(domainStatus *networkingv1alpha.DomainStatus, verifiedDNS, verifiedHTTP *metav1.Condition) {
	if verifiedDNS.Status == metav1.ConditionTrue {
		apimeta.SetStatusCondition(&domainStatus.Conditions, *verifiedDNS)
		return
	}
	if verifiedHTTP.Status == metav1.ConditionTrue {
		apimeta.SetStatusCondition(&domainStatus.Conditions, *verifiedHTTP)
	}
}

// lastTransitionTime returns when the condition last changed status. A copy
// from conditionutil.FindStatusConditionOrDefault carries no time, so the
// stored condition gives it.
func lastTransitionTime(conditions []metav1.Condition, condition *metav1.Condition) time.Time {
	if !condition.LastTransitionTime.IsZero() {
		return condition.LastTransitionTime.Time
	}
	if stored := apimeta.FindStatusCondition(conditions, condition.Type); stored != nil {
		return stored.LastTransitionTime.Time
	}
	return time.Time{}
}

var dnsZoneListGVK = schema.GroupVersionKind{
	Group:   "dns.networking.miloapis.com",
	Version: versionV1Alpha1,
	Kind:    "DNSZoneList",
}

func (r *DomainReconciler) attemptDNSZoneVerification(
	ctx context.Context,
	reader client.Reader,
	domain *networkingv1alpha.Domain,
	domainStatus *networkingv1alpha.DomainStatus,
	verifiedDNSZoneCondition *metav1.Condition,
) {
	logger := log.FromContext(ctx)

	zoneList := &unstructured.UnstructuredList{}
	zoneList.SetGroupVersionKind(dnsZoneListGVK)

	// Use a server-side field selector using the DNSZone CRD selectable field
	// `status.domainRef.name`. This is intentionally done via the API reader
	// (uncached) so the API server evaluates the field selector. Unit tests that
	// use the controller-runtime fake client must install a corresponding index
	// for `status.domainRef.name` to support MatchingFields.
	if err := reader.List(
		ctx,
		zoneList,
		client.InNamespace(domain.Namespace),
		client.MatchingFields{"status.domainRef.name": domain.Name},
	); err != nil {
		logger.Error(err, "failed listing DNSZones for managed DNS verification")
		verifiedDNSZoneCondition.Reason = networkingv1alpha.DomainReasonVerificationInternalError
		verifiedDNSZoneCondition.Message = "Internal error encountered during DNSZone lookup"
		return
	}

	zones := zoneList.Items

	if len(zones) == 0 {
		verifiedDNSZoneCondition.Reason = networkingv1alpha.DomainReasonDNSZoneNotFound
		verifiedDNSZoneCondition.Message = "No DNSZone found referencing this Domain; managed DNS verification not applicable"
		return
	}

	// Domain provisioned nameservers (from registry lookup)
	var domainNS []string
	for _, ns := range domainStatus.Nameservers {
		if ns.Hostname != "" {
			domainNS = append(domainNS, ns.Hostname)
		}
	}

	// Evaluate zones; any one matching is sufficient
	sawNotReady := false
	sawReady := false
	sawPendingSubdomain := false
	for _, z := range zones {
		zoneName := z.GetName()

		// Must be Accepted=True and Programmed=True, or held back by the DNS
		// operator until this Domain is verified. The DNS operator won't serve
		// a zone for an unverified domain, so a zone waiting on verification
		// never becomes Programmed; requiring that would deadlock.
		accepted := false
		programmed := false
		pendingVerification := false
		if conds, found, _ := unstructured.NestedSlice(z.Object, jsonKeyStatus, "conditions"); found {
			for _, c := range conds {
				cm, ok := c.(map[string]any)
				if !ok {
					continue
				}
				ct, _ := cm[jsonKeyType].(string)
				cs, _ := cm[jsonKeyStatus].(string)
				if ct == conditionTypeAccepted && cs == certManagerConditionStatusTrue {
					accepted = true
				}
				if ct == conditionTypeAccepted && cs != certManagerConditionStatusTrue {
					reason, _ := cm["reason"].(string)
					pendingVerification = reason == dnsZoneReasonPendingDomainVerification
				}
				if ct == conditionTypeProgrammed && cs == certManagerConditionStatusTrue {
					programmed = true
				}
			}
		}
		// A waiting zone only counts at the apex. Every zone shares the same
		// nameservers, and a subdomain with no delegation of its own reports its
		// parent's nameservers. Without this check, anyone could verify
		// sub.example.com once example.com was delegated to Datum.
		if pendingVerification && !domainStatus.Apex {
			sawPendingSubdomain = true
			continue
		}
		if !pendingVerification && (!accepted || !programmed) {
			sawNotReady = true
			// Keep evaluating other zones in case one is ready.
			continue
		}
		sawReady = true

		zoneNS, _, _ := unstructured.NestedStringSlice(z.Object, jsonKeyStatus, "nameservers")
		if len(zoneNS) == 0 {
			verifiedDNSZoneCondition.Reason = networkingv1alpha.DomainReasonPendingVerification
			verifiedDNSZoneCondition.Message = fmt.Sprintf("DNSZone %q is ready but has no status.nameservers yet", zoneName)
			continue
		}

		// Verify via managed DNS once Domain.status.nameservers includes at least one of DNSZone.status.nameservers.
		if len(domainNS) == 0 {
			verifiedDNSZoneCondition.Reason = networkingv1alpha.DomainReasonPendingVerification
			verifiedDNSZoneCondition.Message = fmt.Sprintf("Waiting for Domain status.nameservers before verifying via DNSZone %q", zoneName)
			continue
		}
		if !dnsutil.HasNameserverOverlap(domainNS, zoneNS) {
			verifiedDNSZoneCondition.Reason = networkingv1alpha.DomainReasonDNSZoneNameserverMismatch
			verifiedDNSZoneCondition.Message = fmt.Sprintf("Domain nameservers do not match DNSZone %q nameservers yet", zoneName)
			continue
		}

		verifiedDNSZoneCondition.Status = metav1.ConditionTrue
		verifiedDNSZoneCondition.Reason = networkingv1alpha.DomainReasonVerified
		verifiedDNSZoneCondition.Message = fmt.Sprintf("DNSZone %q verification successful", zoneName)
		return
	}

	// If we saw a DNSZone referencing the Domain but none are ready, report that.
	if sawNotReady && !sawReady {
		verifiedDNSZoneCondition.Reason = networkingv1alpha.DomainReasonDNSZoneNotReady
		verifiedDNSZoneCondition.Message = "DNSZone exists but is not yet Accepted and Programmed"
	}
	if sawPendingSubdomain && !sawReady {
		verifiedDNSZoneCondition.Reason = networkingv1alpha.DomainReasonDNSZoneNotReady
		verifiedDNSZoneCondition.Message = "Nameserver delegation verifies only a registered domain; " +
			"verify this subdomain with the TXT record or HTTP token, or verify its parent domain"
	}
}

func (r *DomainReconciler) attemptDNSVerification(
	ctx context.Context,
	domainStatus *networkingv1alpha.DomainStatus,
	verifiedDNSCondition *metav1.Condition,
) {
	logger := log.FromContext(ctx)

	logger.Info("looking for TXT record", "record", domainStatus.Verification.DNSRecord.Name+".")
	txtContent, err := r.lookupTXT(ctx, domainStatus.Verification.DNSRecord.Name+".")
	if err != nil {
		if dnsErr, ok := err.(*net.DNSError); ok {
			switch {
			case dnsErr.IsNotFound:
				verifiedDNSCondition.Reason = networkingv1alpha.DomainReasonVerificationRecordNotFound
				verifiedDNSCondition.Message = "TXT record not found"
			case dnsErr.IsTemporary, dnsErr.IsTimeout:
				verifiedDNSCondition.Reason = networkingv1alpha.DomainReasonPendingVerification
				verifiedDNSCondition.Message = "Temporary error or timeout encountered"
			default:
				verifiedDNSCondition.Reason = networkingv1alpha.DomainReasonVerificationInternalError
				verifiedDNSCondition.Message = "Internal error encountered during DNS lookup"
			}
		} else {
			verifiedDNSCondition.Reason = networkingv1alpha.DomainReasonVerificationInternalError
			verifiedDNSCondition.Message = "Internal error encountered during DNS lookup"
		}
	} else {

		logger.Info("received DNS response")

		expectedContent := domainStatus.Verification.DNSRecord.Content
		if slices.Contains(txtContent, expectedContent) {
			verifiedDNSCondition.Status = metav1.ConditionTrue
			verifiedDNSCondition.Reason = networkingv1alpha.DomainReasonVerified
			verifiedDNSCondition.Message = "TXT record verification successful"
		} else {
			verifiedDNSCondition.Reason = networkingv1alpha.DomainReasonVerificationRecordContentMismatch
			verifiedDNSCondition.Message = fmt.Sprintf("TXT record content mismatch. Expected %q, got %q", expectedContent, strings.Join(txtContent, ", "))

		}
		logger.Info(verifiedDNSCondition.Message)
	}
}

func (r *DomainReconciler) attemptHTTPVerification(
	ctx context.Context,
	domainStatus *networkingv1alpha.DomainStatus,
	verifiedHTTPCondition *metav1.Condition,
) {
	logger := log.FromContext(ctx)

	logger.Info("looking for HTTP token", "url", domainStatus.Verification.HTTPToken.URL)
	responseBody, httpResponse, err := r.httpGet(ctx, domainStatus.Verification.HTTPToken.URL)
	if npe, ok := asNonPublicAddress(err); ok {
		logger.Info("refused non-public HTTP token endpoint", "address", npe.addr.String(), "range", npe.r.Prefix.String())
		verifiedHTTPCondition.Reason = networkingv1alpha.DomainReasonAddressNotPublic
		verifiedHTTPCondition.Message = "The HTTP token URL, or a redirect it returned, leads to a non-public address, " +
			"and verification connects only to public addresses. " +
			"Serve the token from a public address, or verify with the TXT record."
	} else if err != nil {
		if strings.Contains(err.Error(), "no such host") || strings.Contains(err.Error(), "connection refused") {
			verifiedHTTPCondition.Reason = networkingv1alpha.DomainReasonPendingVerification
			verifiedHTTPCondition.Message = "unable to establish connection with HTTP token endpoint"
		} else if strings.Contains(err.Error(), "timeout") || strings.Contains(err.Error(), "deadline exceeded") {
			verifiedHTTPCondition.Reason = networkingv1alpha.DomainReasonPendingVerification
			verifiedHTTPCondition.Message = "Timeout encountered while fetching HTTP token"
		} else {
			logger.Error(err, "unhandled error during http token verification")
			verifiedHTTPCondition.Reason = networkingv1alpha.DomainReasonVerificationInternalError
			verifiedHTTPCondition.Message = "Internal error encountered during HTTP verification"
		}
	} else if httpResponse.StatusCode == http.StatusNotFound {
		verifiedHTTPCondition.Reason = networkingv1alpha.DomainReasonVerificationRecordNotFound
		verifiedHTTPCondition.Message = "HTTP token endpoint not found"
	} else if httpResponse.StatusCode == http.StatusOK {
		logger.Info("received HTTP response")

		expectedContent := domainStatus.Verification.HTTPToken.Body
		actualContent := strings.TrimSpace(string(responseBody))
		if actualContent == expectedContent {
			verifiedHTTPCondition.Status = metav1.ConditionTrue
			verifiedHTTPCondition.Reason = networkingv1alpha.DomainReasonVerified
			verifiedHTTPCondition.Message = "HTTP token verification successful"
		} else {
			verifiedHTTPCondition.Reason = networkingv1alpha.DomainReasonVerificationRecordContentMismatch
			verifiedHTTPCondition.Message = fmt.Sprintf("HTTP token content mismatch. Expected %q", expectedContent)
		}
		logger.Info(verifiedHTTPCondition.Message)
	} else {
		verifiedHTTPCondition.Reason = networkingv1alpha.DomainReasonVerificationUnexpectedResponse
		verifiedHTTPCondition.Message = fmt.Sprintf("unexpected status code from HTTP token endpoint. HTTP %d", httpResponse.StatusCode)
	}
}

func defaultHTTPGet(ctx context.Context, url string) ([]byte, *http.Response, error) {
	return verificationGet(ctx, verificationHTTPClient, url)
}

func readVerificationBody(resp *http.Response) ([]byte, error) {
	return io.ReadAll(io.LimitReader(resp.Body, 1024))
}

// reconcileRegistration keeps Status.Registration fresh and schedules independent timers.
// Returns the next registration refresh time (zero if none).
func (r *DomainReconciler) reconcileRegistration(ctx context.Context, d *networkingv1alpha.Domain, apex string) time.Time {
	logger := log.FromContext(ctx)

	st := &d.Status
	now := r.timeNow()

	if st.Registration == nil {
		st.Registration = &networkingv1alpha.Registration{}
	}

	previousAttempt := st.Registration.LastRefreshAttempt.Time
	requestedAt := requestedRegistrationRefresh(d.Spec.DesiredRegistrationRefreshAttempt, previousAttempt)
	expedite := !requestedAt.IsZero() && !requestedAt.After(now)
	if expedite {
		logger.Info("expediting registration refresh per spec.desiredRegistrationRefreshAttempt", "desired", d.Spec.DesiredRegistrationRefreshAttempt.Time)
	}

	nextScheduled := st.Registration.NextRefreshAttempt.Time
	scheduledDue := nextScheduled.IsZero() || !nextScheduled.After(now)
	if !expedite && !scheduledDue {
		if !requestedAt.IsZero() && requestedAt.Before(nextScheduled) {
			return requestedAt
		}
		return nextScheduled
	}

	// Indicate the time of the last refresh attempt (which is now)
	st.Registration.LastRefreshAttempt = metav1.NewTime(now)

	// apex is guaranteed valid by the ValidDomain gate
	st.Apex = strings.EqualFold(strings.TrimSuffix(d.Spec.DomainName, "."), apex)

	ctxLookup, cancel := context.WithTimeout(ctx, r.Config.DomainRegistration.LookupTimeout.Duration)
	defer cancel()

	// Registry data lookup (RDAP/WHOIS/DNS + caching + rate limiting)
	opts := registrydata.LookupOptions{ForceRefresh: expedite && !previousAttempt.IsZero()}
	res, lookupErr := r.registryClient.LookupDomain(ctxLookup, d.Spec.DomainName, opts)
	var nsLookupErr *registrydata.NameserverLookupError
	nameserversUnknown := errors.As(lookupErr, &nsLookupErr)
	if res != nil {
		if res.Registration != nil {
			st.Registration = res.Registration
		}
		if !nameserversUnknown {
			st.Nameservers = res.Nameservers
		}
	}
	if nameserversUnknown {
		logger.Info("keeping the last known nameservers", "domain", d.Spec.DomainName, "reason", lookupErr.Error())
	}
	if st.Registration == nil {
		st.Registration = &networkingv1alpha.Registration{}
	}
	// Stamp the time we attempted a refresh now that we've built/updated the snapshot.
	st.Registration.LastRefreshAttempt = metav1.NewTime(now)

	// Schedule next refresh (with jitter)
	if lookupErr != nil {
		if rl, ok := lookupErr.(*registrydata.RateLimitedError); ok {
			delay := rl.RetryAfter
			if res != nil && res.SuggestedDelay > delay {
				delay = res.SuggestedDelay
			}
			if delay <= 0 {
				delay = r.Config.DomainRegistration.RetryBackoff.Duration
			}
			next := now.Add(wait.Jitter(delay, r.Config.DomainRegistration.JitterMaxFactor))
			st.Registration.NextRefreshAttempt = metav1.NewTime(next)
			return next
		}
		next := now.Add(r.Config.DomainRegistration.RetryBackoff.Duration)
		st.Registration.NextRefreshAttempt = metav1.NewTime(next)
		return next
	}

	interval := r.Config.DomainRegistration.RefreshInterval.Duration
	if res != nil && res.SuggestedDelay > interval {
		interval = res.SuggestedDelay
	}
	next := now.Add(wait.Jitter(interval, r.Config.DomainRegistration.JitterMaxFactor))
	st.Registration.NextRefreshAttempt = metav1.NewTime(next)
	return next
}

func recordRegistrationAttempt(ctx context.Context, c client.Client, domain *networkingv1alpha.Domain, previous *networkingv1alpha.Registration) error {
	if domain.Status.Registration == nil {
		return nil
	}
	attempt := domain.Status.Registration.LastRefreshAttempt
	if attempt.IsZero() || (previous != nil && previous.LastRefreshAttempt.Equal(&attempt)) {
		return nil
	}
	patch, err := json.Marshal(map[string]any{
		"status": map[string]any{
			"registration": map[string]any{"lastRefreshAttempt": attempt},
		},
	})
	if err != nil {
		return err
	}
	target := &networkingv1alpha.Domain{ObjectMeta: metav1.ObjectMeta{Namespace: domain.Namespace, Name: domain.Name}}
	if err := c.Status().Patch(ctx, target, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("failed recording registration refresh attempt: %w", err))
	}
	return nil
}

func requestedRegistrationRefresh(desired *metav1.Time, previousAttempt time.Time) time.Time {
	if desired == nil || desired.IsZero() {
		return time.Time{}
	}
	if previousAttempt.IsZero() {
		return desired.Time
	}
	if !previousAttempt.Before(desired.Time) {
		return time.Time{}
	}
	if floor := previousAttempt.Add(registrationRefreshFloor); floor.After(desired.Time) {
		return floor
	}
	return desired.Time
}

func registeredApex(name string) (string, error) {
	n := strings.TrimSuffix(strings.ToLower(name), ".")
	return publicsuffix.EffectiveTLDPlusOne(n)
}

// SetupWithManager sets up the controller with the Manager.
func (r *DomainReconciler) SetupWithManager(mgr mcmanager.Manager) error {
	r.mgr = mgr

	r.timeNow = time.Now
	r.httpGet = defaultHTTPGet
	r.lookupTXT = net.DefaultResolver.LookupTXT

	registryCfg := r.Config.DomainRegistration.RegistryData
	cacheCfg := registryCfg.Cache
	cacheBackend := cacheCfg.Backend
	// cacheBackend and redisKeyPrefix will be defaulted by config.

	var redisClient redis.UniversalClient

	// If redis is requested, try to build a client from config.
	if cacheBackend == registrydata.CacheBackendRedis {
		logger := ctrl.Log.WithName("domain")
		redisCfg := r.Config.Redis
		if strings.TrimSpace(redisCfg.URL) == "" {
			logger.Info("registrydata cache backend is redis but redis.url is empty; falling back to memory")
			cacheBackend = registrydata.CacheBackendMemory
		} else {
			opts, err := redis.ParseURL(strings.TrimSpace(redisCfg.URL))
			if err != nil {
				logger.Error(err, "failed parsing registrydata redis.url; falling back to memory")
				cacheBackend = registrydata.CacheBackendMemory
			} else {
				// Conservative defaults; we don't want a degraded Redis to stall reconciles.
				if redisCfg.DialTimeout != nil {
					opts.DialTimeout = redisCfg.DialTimeout.Duration
				}
				if redisCfg.ReadTimeout != nil {
					opts.ReadTimeout = redisCfg.ReadTimeout.Duration
				}
				if redisCfg.WriteTimeout != nil {
					opts.WriteTimeout = redisCfg.WriteTimeout.Duration
				}
				rdb := redis.NewClient(opts)
				if _, err := rdb.Ping().Result(); err != nil {
					logger.Error(err, "failed connecting to redis; falling back to memory")
					_ = rdb.Close()
					cacheBackend = registrydata.CacheBackendMemory
				} else {
					redisClient = rdb
				}
			}
		}
	}

	regClient, err := registrydata.NewClient(registrydata.Config{
		Cache: registrydata.CacheConfig{
			Backend:        cacheBackend,
			RedisKeyPrefix: cacheCfg.RedisKeyPrefix,
		},
		RedisClient: redisClient,
		CacheTTLs: registrydata.CacheTTLs{
			Domain:       registryCfg.CacheTTLs.Domain.Duration,
			Nameserver:   registryCfg.CacheTTLs.Nameserver.Duration,
			IPRegistrant: registryCfg.CacheTTLs.IPRegistrant.Duration,
		},
		RateLimits: registrydata.RateLimits{
			DefaultRatePerSec: registryCfg.RateLimits.DefaultRatePerSec,
			DefaultBurst:      registryCfg.RateLimits.DefaultBurst,
			DefaultBlock:      registryCfg.RateLimits.DefaultBlock.Duration,
		},
		HTTPClient:         &http.Client{Timeout: r.Config.DomainRegistration.LookupTimeout.Duration},
		WhoisBootstrapHost: r.Config.DomainRegistration.WhoisBootstrapHost,
	})
	if err != nil {
		return err
	}
	r.registryClient = regClient
	return mcbuilder.ControllerManagedBy(mgr).
		// Watch all Domains so registration continues after verification
		For(&networkingv1alpha.Domain{}).
		WithOptions(controller.TypedOptions[mcreconcile.Request]{
			MaxConcurrentReconciles: r.Config.DomainVerification.MaxConcurrentVerifications,
		}).
		Named("domain").
		Complete(r)
}
