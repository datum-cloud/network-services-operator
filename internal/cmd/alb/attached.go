// SPDX-License-Identifier: AGPL-3.0-only

package alb

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	envoygatewayv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/cmd/alb/spec"
	"go.datum.net/network-services-operator/internal/cmd/alb/util"

	"go.datum.net/network-services-operator/internal/cmd/alb/plugincli"
)

func listTPPs(ctx context.Context, c client.Client) ([]networkingv1alpha.TrafficProtectionPolicy, error) {
	var list networkingv1alpha.TrafficProtectionPolicyList
	if err := c.List(ctx, &list, client.InNamespace(util.ResourceNamespace)); err != nil {
		return nil, util.ClassifyError(fmt.Errorf("listing traffic protection policies: %w", err))
	}
	return list.Items, nil
}

func resolveProtection(ctx context.Context, c client.Client, proxy *networkingv1alpha.HTTPProxy) (spec.Protection, error) {
	policies, err := listTPPs(ctx, c)
	if err != nil {
		return spec.Protection{}, err
	}
	return spec.ResolveProtection(proxy, policies), nil
}

func tppSummaryByProxy(ctx context.Context, c client.Client, proxies []networkingv1alpha.HTTPProxy) map[string]string {
	summaries := map[string]string{}
	policies, err := listTPPs(ctx, c)
	if err != nil {
		return summaries
	}
	for i := range proxies {
		summaries[proxies[i].Name] = spec.ResolveProtection(&proxies[i], policies).Summary()
	}
	return summaries
}

func detachTPPs(ctx context.Context, c client.Client, proxyName string, dryRun bool) ([]string, error) {
	policies, err := listTPPs(ctx, c)
	if err != nil {
		return nil, err
	}
	var done []string
	for i := range policies {
		policy := &policies[i]
		if !spec.TPPTargetsProxy(policy, proxyName) {
			continue
		}
		others := spec.TPPOtherTargets(policy, proxyName)
		if len(others) == 0 {
			if err := deleteIfExists(ctx, c, policy, dryRun); err != nil {
				return done, util.ClassifyError(fmt.Errorf("deleting traffic protection policy %q: %w", policy.Name, err))
			}
			done = append(done, fmt.Sprintf("Deleted traffic protection policy %q.", policy.Name))
			continue
		}
		if err := patchTPP(ctx, c, policy, spec.TPPWithoutProxy(policy, proxyName), dryRun); err != nil {
			return done, util.ClassifyError(fmt.Errorf("detaching traffic protection policy %q: %w", policy.Name, err))
		}
		done = append(done, fmt.Sprintf("Detached traffic protection policy %q; it still protects %s.", policy.Name, strings.Join(others, ", ")))
	}
	return done, nil
}

func protectionByRule(p spec.Protection) string {
	var b strings.Builder
	for _, r := range p.Rules {
		_, _ = fmt.Fprintf(&b, "  %s: %s\n", r.Rule, r.Detail())
	}
	return b.String()
}

func getSecurityPolicy(ctx context.Context, c client.Client, name string) (*envoygatewayv1alpha1.SecurityPolicy, error) {
	policy := &envoygatewayv1alpha1.SecurityPolicy{}
	err := c.Get(ctx, types.NamespacedName{Namespace: util.ResourceNamespace, Name: name}, policy)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, util.ClassifyError(fmt.Errorf("getting basic auth policy for %q: %w", name, err))
	}
	return policy, nil
}

type basicAuthEntry struct {
	spec.BasicAuthAttachment
	Usernames []string
	SecretErr error
}

func listBasicAuth(ctx context.Context, c client.Client, proxyName string) ([]basicAuthEntry, error) {
	var list envoygatewayv1alpha1.SecurityPolicyList
	if err := c.List(ctx, &list, client.InNamespace(util.ResourceNamespace)); err != nil {
		return nil, util.ClassifyError(fmt.Errorf("listing basic auth policies: %w", err))
	}
	attachments := spec.BasicAuthAttachments(proxyName, list.Items)
	entries := make([]basicAuthEntry, 0, len(attachments))
	for _, a := range attachments {
		entry := basicAuthEntry{BasicAuthAttachment: a}
		secret := &corev1.Secret{}
		err := c.Get(ctx, types.NamespacedName{Namespace: util.ResourceNamespace, Name: a.SecretName}, secret)
		switch {
		case apierrors.IsNotFound(err):
			entry.SecretErr = fmt.Errorf("secret %q not found", a.SecretName)
		case err != nil:
			entry.SecretErr = util.ClassifyError(fmt.Errorf("getting basic auth secret %q: %w", a.SecretName, err))
		default:
			entry.Usernames = spec.ParseHtpasswdUsernames(secret)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (e basicAuthEntry) users() string {
	if e.SecretErr != nil {
		return e.SecretErr.Error()
	}
	return util.OrDash(strings.Join(e.Usernames, ", "))
}

func getBasicAuthSecret(ctx context.Context, c client.Client, proxyName string) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	err := c.Get(ctx, types.NamespacedName{Namespace: util.ResourceNamespace, Name: spec.BasicAuthSecretName(proxyName)}, secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, util.ClassifyError(fmt.Errorf("getting basic auth secret for %q: %w", proxyName, err))
	}
	return secret, nil
}

func deleteIfExists(ctx context.Context, c client.Client, obj client.Object, dryRun bool) error {
	opts := util.DryRunDeleteOpts(dryRun)
	if err := c.Delete(ctx, obj, opts...); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func patchProxy(ctx context.Context, c client.Client, original, updated *networkingv1alpha.HTTPProxy, dryRun bool) error {
	return c.Patch(ctx, updated, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}), patchOpts(dryRun)...)
}

func patchProxyWithRetry(
	ctx context.Context,
	c client.Client,
	name string,
	mutate func(*networkingv1alpha.HTTPProxy) (*networkingv1alpha.HTTPProxy, error),
	dryRun bool,
) error {
	for attempt := 0; ; attempt++ {
		current, err := util.GetHTTPProxy(ctx, c, name)
		if err != nil {
			return err
		}
		updated, err := mutate(current)
		if err != nil {
			return err
		}
		err = patchProxy(ctx, c, current, updated, dryRun)
		if err == nil {
			return nil
		}
		if apierrors.IsConflict(err) && attempt == 0 {
			continue
		}
		return err
	}
}

func patchTPP(ctx context.Context, c client.Client, original, updated *networkingv1alpha.TrafficProtectionPolicy, dryRun bool) error {
	return c.Patch(ctx, updated, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}), patchOpts(dryRun)...)
}

func patchOpts(dryRun bool) []client.PatchOption {
	opts := []client.PatchOption{client.FieldOwner(util.FieldManager)}
	if dryRun {
		opts = append(opts, client.DryRunAll)
	}
	return opts
}

func mutateProxy(
	cmd *cobra.Command,
	name string,
	mutate func(*networkingv1alpha.HTTPProxy) (*networkingv1alpha.HTTPProxy, error),
	success string,
) error {
	c, err := newClient(plugincli.ProjectFromCmd(cmd))
	if err != nil {
		return err
	}
	return mutateProxyWithClient(cmd, c, name, mutate, success)
}

func mutateProxyWithClient(
	cmd *cobra.Command,
	c client.Client,
	name string,
	mutate func(*networkingv1alpha.HTTPProxy) (*networkingv1alpha.HTTPProxy, error),
	success string,
) error {
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	if err := patchProxyWithRetry(cmd.Context(), c, name, mutate, dryRun); err != nil {
		return util.ClassifyProxyPatchError(name, err)
	}
	if dryRun {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Application load balancer %q validated.\n", name)
		return nil
	}
	_, _ = fmt.Fprint(cmd.OutOrStdout(), success)
	return nil
}
