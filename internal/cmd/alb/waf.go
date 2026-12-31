// SPDX-License-Identifier: AGPL-3.0-only

package alb

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	"go.datum.net/network-services-operator/internal/cmd/alb/spec"
	"go.datum.net/network-services-operator/internal/cmd/alb/util"

	"go.datum.net/network-services-operator/internal/cmd/alb/plugincli"
)

func wafCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "waf",
		Aliases: []string{"tpp"},
		Short:   "Manage traffic protection on an Application Load Balancer",
	}
	cmd.AddCommand(wafSetCommand(), wafDisableCommand(), wafDescribeCommand())
	return cmd
}

func wafSetCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set <name>",
		Short: "Enable or update traffic protection",
		Example: `  datumctl alb waf set my-app --mode Enforce --paranoia 1
  datumctl alb waf set my-app --mode Observe --paranoia 2`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: plugincli.CompleteALBNames,
		RunE:              runWAFSet,
	}
	cmd.Flags().String("mode", "Enforce", "Traffic protection mode: Enforce, Observe, or Disabled")
	cmd.Flags().Int("paranoia", 1, "OWASP CRS paranoia level (1-4); on an existing policy, sets blocking and raises detection to at least it")
	cmd.Flags().Bool("dry-run", false, "Submit for server-side validation without updating")
	_ = cmd.RegisterFlagCompletionFunc("mode", plugincli.CompleteEnum("Enforce", "Observe", "Disabled"))
	return cmd
}

func wafDisableCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:               "disable <name>",
		Short:             "Remove traffic protection",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: plugincli.CompleteALBNames,
		RunE:              runWAFDisable,
	}
	cmd.Flags().Bool("dry-run", false, "Submit for server-side validation without deleting")
	return cmd
}

func wafDescribeCommand() *cobra.Command {
	return &cobra.Command{
		Use:               "describe <name>",
		Aliases:           []string{"show", "get"},
		Short:             "Show traffic protection settings",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: plugincli.CompleteALBNames,
		RunE:              runWAFDescribe,
	}
}

func runWAFSet(cmd *cobra.Command, args []string) error {
	name := args[0]
	modeFlag, _ := cmd.Flags().GetString("mode")
	paranoia, _ := cmd.Flags().GetInt("paranoia")
	dryRun, _ := cmd.Flags().GetBool("dry-run")

	mode, err := spec.ParseWAFMode(modeFlag)
	if err != nil {
		return err
	}

	c, err := newClient(plugincli.ProjectFromCmd(cmd))
	if err != nil {
		return err
	}
	ctx := cmd.Context()

	proxy, err := util.GetHTTPProxy(ctx, c, name)
	if err != nil {
		return err
	}
	policies, err := listTPPs(ctx, c)
	if err != nil {
		return err
	}
	prot := spec.ResolveProtection(proxy, policies)
	held := tppHoldingName(policies, name)

	if !prot.Attached() {
		tpp, err := spec.BuildTPP(spec.WAFInput{
			ProxyName:   name,
			DisplayName: spec.DisplayName(proxy),
			Mode:        mode,
			Paranoia:    paranoia,
		})
		if err != nil {
			return err
		}
		opts := []client.CreateOption{client.FieldOwner(util.FieldManager)}
		if dryRun {
			opts = append(opts, client.DryRunAll)
		}
		if err := c.Create(ctx, tpp, opts...); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return nameTakenError(ctx, c, name, held)
			}
			return util.ClassifyError(fmt.Errorf("attaching traffic protection to %q: %w", name, err))
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Traffic protection on %q set to %s (paranoia %d).\n", name, mode, spec.TPPParanoia(tpp))
		return nil
	}

	existing := prot.Uniform()
	if existing == nil {
		return util.NewCLIError(util.ExitConflict,
			fmt.Sprintf("traffic protection on %q differs between its rules:\n%s", name, strings.TrimRight(protectionByRule(prot), "\n"))).
			WithFix(resetAdvice("edit each policy with `datumctl edit`", name, held))
	}
	if others := spec.TPPOtherTargets(existing, name); len(others) > 0 {
		return util.NewCLIError(util.ExitConflict,
			fmt.Sprintf("traffic protection policy %q on %q also protects %s, which this change would alter too", existing.Name, name, strings.Join(others, ", "))).
			WithFix(resetAdvice("edit the policy with `datumctl edit`", name, held))
	}

	var newMode networkingv1alpha.TrafficProtectionPolicyMode
	if cmd.Flags().Changed("mode") {
		newMode = mode
	}
	newParanoia := 0
	if cmd.Flags().Changed("paranoia") {
		newParanoia = paranoia
	}
	updated, err := spec.ApplyTPPUpdate(existing, newMode, newParanoia)
	if err != nil {
		return err
	}
	if err := patchTPP(ctx, c, existing, updated, dryRun); err != nil {
		return util.ClassifyError(fmt.Errorf("updating traffic protection on %q: %w", name, err))
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Traffic protection on %q set to %s (paranoia %d, policy %s).\n", name, spec.TPPMode(updated), spec.TPPParanoia(updated), updated.Name)
	return nil
}

func tppHoldingName(policies []networkingv1alpha.TrafficProtectionPolicy, name string) *networkingv1alpha.TrafficProtectionPolicy {
	for i := range policies {
		if policies[i].Name == name && len(spec.TPPOtherTargets(&policies[i], name)) > 0 {
			return &policies[i]
		}
	}
	return nil
}

func resetAdvice(edit, name string, held *networkingv1alpha.TrafficProtectionPolicy) string {
	if held == nil {
		return fmt.Sprintf("%s, or protect the whole load balancer with one policy:\n       datumctl alb waf disable %s\n       datumctl alb waf set %s", edit, name, name)
	}
	return fmt.Sprintf("%s. Detaching with `datumctl alb waf disable %s` keeps policy %q for %s, so a new policy for %q needs another name: apply one by manifest",
		edit, name, held.Name, strings.Join(spec.TPPOtherTargets(held, name), ", "), name)
}

func nameTakenError(ctx context.Context, c client.Client, name string, held *networkingv1alpha.TrafficProtectionPolicy) error {
	existing := held
	if existing == nil {
		existing = &networkingv1alpha.TrafficProtectionPolicy{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: util.ResourceNamespace, Name: name}, existing); err != nil {
			return util.ClassifyError(fmt.Errorf("traffic protection policy %q already exists and could not be read: %w", name, err))
		}
	}
	if spec.TPPTargetsProxy(existing, name) {
		return util.NewCLIError(util.ExitConflict,
			fmt.Sprintf("traffic protection policy %q targets load balancer %q but governs none of its rules", name, name)).
			WithFix(fmt.Sprintf("detach it and set protection again:\n       datumctl alb waf disable %s\n       datumctl alb waf set %s", name, name))
	}
	targets := spec.TPPOtherTargets(existing, name)
	return util.NewCLIError(util.ExitConflict,
		fmt.Sprintf("traffic protection policy %q already exists and protects %s, not load balancer %q", name, util.OrDash(strings.Join(targets, ", ")), name)).
		WithFix(fmt.Sprintf("edit policy %q with `datumctl edit` to add this load balancer, or apply a policy with another name by manifest", name))
}

func runWAFDisable(cmd *cobra.Command, args []string) error {
	name := args[0]
	dryRun, _ := cmd.Flags().GetBool("dry-run")

	c, err := newClient(plugincli.ProjectFromCmd(cmd))
	if err != nil {
		return err
	}
	done, err := detachTPPs(cmd.Context(), c, name, dryRun)
	for _, line := range done {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), line)
	}
	if err != nil {
		return err
	}
	if len(done) == 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Traffic protection is already off on %q.\n", name)
		return nil
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Traffic protection removed from %q.\n", name)
	return nil
}

type ruleProtectionOutput struct {
	Rule     string `json:"rule"`
	Enabled  bool   `json:"enabled"`
	Policy   string `json:"policy,omitempty"`
	Mode     string `json:"mode,omitempty"`
	Paranoia int    `json:"paranoia,omitempty"`
}

func runWAFDescribe(cmd *cobra.Command, args []string) error {
	c, err := newClient(plugincli.ProjectFromCmd(cmd))
	if err != nil {
		return err
	}
	proxy, err := util.GetHTTPProxy(cmd.Context(), c, args[0])
	if err != nil {
		return err
	}
	prot, err := resolveProtection(cmd.Context(), c, proxy)
	if err != nil {
		return err
	}

	format, err := util.ParseOutputFormat(plugincli.OutputFromCmd(cmd),
		util.OutputTable, util.OutputWide, util.OutputJSON, util.OutputYAML)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()

	if tpp := prot.Uniform(); tpp != nil {
		switch format {
		case util.OutputJSON:
			return util.PrintJSON(out, tpp)
		case util.OutputYAML:
			return util.PrintYAML(out, tpp)
		}
		_, _ = fmt.Fprintf(out, "Traffic protection: %s\n", spec.TPPMode(tpp))
		_, _ = fmt.Fprintf(out, "Paranoia:           %d\n", spec.TPPParanoia(tpp))
		_, _ = fmt.Fprintf(out, "Policy:             %s\n", tpp.Name)
		return nil
	}

	if !prot.Mixed() {
		switch format {
		case util.OutputJSON:
			return util.PrintJSON(out, map[string]any{"enabled": false})
		case util.OutputYAML:
			return util.PrintYAML(out, map[string]any{"enabled": false})
		}
		_, _ = fmt.Fprintln(out, "Traffic protection: off")
		return nil
	}

	rules := make([]ruleProtectionOutput, 0, len(prot.Rules))
	for _, r := range prot.Rules {
		o := ruleProtectionOutput{Rule: r.Rule}
		if r.Policy != nil {
			o.Enabled = true
			o.Policy = r.Policy.Name
			o.Mode = spec.TPPMode(r.Policy)
			o.Paranoia = spec.TPPParanoia(r.Policy)
		}
		rules = append(rules, o)
	}
	mixed := map[string]any{"enabled": true, "mixed": true, "rules": rules}
	switch format {
	case util.OutputJSON:
		return util.PrintJSON(out, mixed)
	case util.OutputYAML:
		return util.PrintYAML(out, mixed)
	}
	_, _ = fmt.Fprintln(out, "Traffic protection: mixed")
	_, _ = fmt.Fprint(out, protectionByRule(prot))
	return nil
}
