// SPDX-License-Identifier: AGPL-3.0-only

package accessrule

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
)

const GroupVersion = "networking.datumapis.com/v1alpha"

const (
	namespace    = "default"
	ruleKind     = "NetworkAccessRule"
	resource     = "networkaccessrule"
	defaultWait  = 60 * time.Second
	condAccepted = "Accepted"
	noJudge      = "Connect judges rules only in a project with a managed gateway, and only where the feature is on"
)

var settle = 15 * time.Second

var (
	ruleGVR    = networkingv1alpha.GroupVersion.WithResource("networkaccessrules")
	networkGVR = networkingv1alpha.GroupVersion.WithResource("networks")
	reserved   = map[string]bool{"/iss": true, "/aud": true, "/exp": true, "/nbf": true, "/iat": true, "/jti": true}
)

func NewCommand(newEnv func(*cobra.Command) Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "access-rule",
		Aliases: []string{"access-rules"},
		Short:   "Let an issuer's tokens join a network (NetworkAccessRule)",
		Long: `Let tokens from one of the project's issuers join one of its networks.

An access rule names an issuer, a network, and the claims a token must carry,
such as its subject. Connect judges each rule and says on it whether the
network's settings use it (Accepted), and why not. A network with no accepted
rule admits no workload by token.

Rules live in the default namespace, beside the project's networks.`,
		RunE: func(c *cobra.Command, args []string) error {
			if len(args) == 0 {
				return c.Help()
			}
			msg := fmt.Sprintf("unknown command %q for %q", args[0], c.CommandPath())
			if s := c.SuggestionsFor(args[0]); len(s) > 0 {
				msg += "\n\nDid you mean this?\n\t" + strings.Join(s, "\n\t")
			}
			return &Error{Code: ExitUsage, Msg: msg, Lined: true}
		},
	}
	cmd.SuggestionsMinimumDistance = 2
	cmd.AddCommand(
		newCreateCommand(newEnv),
		newListCommand(newEnv),
		newShowCommand(newEnv),
		newDisableCommand(newEnv),
		newEnableCommand(newEnv),
		newDeleteCommand(newEnv),
	)
	return cmd
}

type env struct {
	a Env
	c dynamic.Interface
	t Target
}

func connect(a Env) (*env, error) {
	c, t, err := a.Client()
	if err != nil {
		return nil, err
	}
	return &env{a: a, c: c, t: t}, nil
}

func (e *env) rules() dynamic.ResourceInterface { return e.c.Resource(ruleGVR).Namespace(namespace) }

func (e *env) show(name string) string {
	return "datumctl network access-rule show " + name + e.t.Again()
}

func newCreateCommand(newEnv func(*cobra.Command) Env) *cobra.Command {
	var (
		issuer, network       string
		issuerUID, networkUID string
		claims                []string
		force, noWait         bool
		timeout               time.Duration
	)
	cmd := &cobra.Command{
		Use:   "create NAME --issuer ISSUER --network NETWORK --claim /sub=VALUE",
		Short: "Let tokens from an issuer, carrying the claims named, join a network",
		Long: `Let tokens from an issuer, carrying the claims named, join a network.

The rule pins the issuer and the network by UID, which the command looks up;
--issuer-uid and --network-uid give them instead, for someone who can't read
issuers or networks. Each --claim names a top-level claim and the one value it
must have, such as --claim /sub=system:serviceaccount:ci:deployer.

It refuses a second enabled rule for the same issuer and network: Connect can
leave out both, and then the first one's workloads lose their sessions. The
check reads the project's rules first, so two commands at once can both pass it.

Then it waits for Connect's verdict on the rule and prints it as Connect wrote
it. Exit codes: 0 when Connect accepts the rule; 7 when it refuses it; 10 when
nothing has judged it in time (` + noJudge + `).
Accepted means Connect counts the rule in the network's settings; whether gateways
have received them isn't confirmed here.`,
		Example: `  # Let one Kubernetes service account join a network
  datumctl network access-rule create ci-deployer --issuer build-cluster --network prod \
    --claim /sub=system:serviceaccount:ci:deployer`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a := newEnv(cmd)
			name := args[0]
			if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
				return errorf(ExitUsage, "", "invalid access rule name %q: %s", name, strings.Join(errs, "; "))
			}
			conds, err := parseClaims(claims)
			if err != nil {
				return err
			}
			if err := nonEmpty(cmd, map[string]string{"issuer": issuer, "network": network,
				"issuer-uid": issuerUID, "network-uid": networkUID}); err != nil {
				return err
			}
			e, err := connect(a)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if issuerUID == "" {
				if issuerUID, err = e.issuerUID(ctx, issuer); err != nil {
					return err
				}
			}
			if networkUID == "" {
				if networkUID, err = e.networkUID(ctx, network); err != nil {
					return err
				}
			}
			if !force {
				if err := e.refuseRival(ctx, name, networkUID, issuerUID, "create"); err != nil {
					return err
				}
			}
			rule := &networkingv1alpha.NetworkAccessRule{
				TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion, Kind: ruleKind},
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Spec: networkingv1alpha.NetworkAccessRuleSpec{
					NetworkRef: networkingv1alpha.PinnedReference{Name: network, UID: types.UID(networkUID)},
					IssuerRef:  networkingv1alpha.PinnedReference{Name: issuer, UID: types.UID(issuerUID)},
					Claims:     conds,
				},
			}
			obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(rule)
			if err != nil {
				return err
			}
			delete(obj, "status")
			created, err := e.rules().Create(ctx, &unstructured.Unstructured{Object: obj}, metav1.CreateOptions{})
			switch {
			case apierrors.IsAlreadyExists(err):
				return errorf(ExitConflict, fmt.Sprintf("choose another name, or delete that rule first to replace "+
					"it: datumctl network access-rule delete %s%s. See it with: %s", name, e.t.Again(), e.show(name)),
					"an access rule named %q already exists in %s", name, e.t.Where())
			case err != nil:
				return e.ruleError(err, name)
			}
			if noWait {
				return e.emit(created, func(out io.Writer) error {
					_, err := fmt.Fprintf(out, "Access rule %s created in %s. See Connect's verdict with: %s\n",
						name, e.t.Where(), e.show(name))
					return err
				})
			}
			want, err := fromUnstructured(created)
			if err != nil {
				return err
			}
			return e.awaitVerdict(ctx, created, timeout, func(r *networkingv1alpha.NetworkAccessRule) bool {
				return equality.Semantic.DeepEqual(r.Spec, want.Spec)
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&issuer, "issuer", "", "The issuer whose tokens the rule admits (required)")
	f.StringVar(&network, "network", "", "The network the tokens may join (required)")
	f.StringArrayVar(&claims, "claim", nil, "/CLAIM=VALUE: a top-level claim the token must carry, with this value (repeatable; at least one)")
	f.StringVar(&issuerUID, "issuer-uid", "", "The issuer's UID, instead of looking it up")
	f.StringVar(&networkUID, "network-uid", "", "The network's UID, instead of looking it up")
	f.BoolVar(&force, "force", false, "Create it even beside another enabled rule for the same issuer and network; then Connect can leave out both")
	f.BoolVar(&noWait, "no-wait", false, "Return once the rule is written, without waiting for Connect's verdict")
	f.DurationVar(&timeout, "timeout", defaultWait, "How long to wait for Connect's verdict")
	_ = cmd.MarkFlagRequired("issuer")
	_ = cmd.MarkFlagRequired("network")
	_ = cmd.MarkFlagRequired("claim")
	return cmd
}

func nonEmpty(cmd *cobra.Command, values map[string]string) error {
	for flag, value := range values {
		if cmd.Flags().Changed(flag) && strings.TrimSpace(value) == "" {
			return errorf(ExitUsage, "", "--%s is empty", flag)
		}
	}
	return nil
}

func parseClaims(flags []string) ([]networkingv1alpha.ClaimCondition, error) {
	if len(flags) > 16 {
		return nil, errorf(ExitUsage, "", "a rule takes at most 16 claims, got %d", len(flags))
	}
	seen := map[string]bool{}
	out := make([]networkingv1alpha.ClaimCondition, 0, len(flags))
	for _, f := range flags {
		claim, value, ok := strings.Cut(f, "=")
		path := "/" + strings.TrimPrefix(claim, "/")
		switch {
		case !ok || claim == "" || claim == "/":
			return nil, errorf(ExitUsage, "", "invalid --claim %q: use /CLAIM=VALUE, such as /sub=VALUE", f)
		case strings.ContainsAny(path[1:], "/~"):
			return nil, errorf(ExitUsage, "", "invalid --claim %q: a rule names only top-level claims", f)
		case utf8.RuneCountInString(path) > 129:
			return nil, errorf(ExitUsage, "", "invalid --claim %q: the claim's name is longer than 128 characters", f)
		case reserved[path]:
			return nil, errorf(ExitUsage, "", "invalid --claim %q: iss, aud, exp, nbf, iat and jti are checked "+
				"separately and can't be named", f)
		case value == "" || utf8.RuneCountInString(value) > 256:
			return nil, errorf(ExitUsage, "", "invalid --claim %q: the value must be 1 to 256 characters", f)
		case seen[path]:
			return nil, errorf(ExitUsage, "", "--claim names %s twice; a claim takes one value", path)
		}
		seen[path] = true
		out = append(out, networkingv1alpha.ClaimCondition{Path: path, Operator: "In", Values: []string{value}})
	}
	return out, nil
}

func (e *env) issuerUID(ctx context.Context, name string) (string, error) {
	u, err := e.c.Resource(issuerGVR).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", e.refError(err, "issuer", name, "issuer-uid", "datumctl iam issuer list"+e.t.Again())
	}
	return string(u.GetUID()), nil
}

func (e *env) networkUID(ctx context.Context, name string) (string, error) {
	u, err := e.c.Resource(networkGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", e.refError(err, "network", name, "network-uid", "datumctl network list"+e.t.Again())
	}
	return string(u.GetUID()), nil
}

func (e *env) refError(err error, noun, name, uidFlag, list string) error {
	switch {
	case isNamedNotFound(err, name):
		return errorf(ExitNotFound, "list them with: "+list, "no %s %q in %s", noun, name, e.t.Where())
	case apierrors.IsForbidden(err):
		return errorf(ExitForbidden, fmt.Sprintf("if you know its UID, pass --%s instead.", uidFlag),
			"cannot read %s %q to look up its UID: %w", noun, name, err)
	}
	return err
}

func (e *env) refuseRival(ctx context.Context, name, networkUID, issuerUID, verb string) error {
	list, err := e.rules().List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsForbidden(err) {
			return errorf(ExitForbidden, "ask for a role that can list access rules, or pass --force to skip the check.",
				"cannot read the project's access rules to check for another rule on this issuer and network: %w", err)
		}
		return e.ruleError(err, name)
	}
	for i := range list.Items {
		r, err := fromUnstructured(&list.Items[i])
		if err != nil || r.Name == name || r.DeletionTimestamp != nil || r.Spec.Disabled {
			continue
		}
		if string(r.Spec.NetworkRef.UID) == networkUID && string(r.Spec.IssuerRef.UID) == issuerUID {
			return errorf(ExitConflict, fmt.Sprintf("to replace it, disable it first, which ends the sessions it "+
				"admitted: datumctl network access-rule disable %s%s. See it with: %s. --force %ss this one anyway: then Connect "+
				"can leave out both, the sessions the other admitted end, and it stays out until it is disabled and enabled "+
				"again.", r.Name, e.t.Again(), e.show(r.Name), verb),
				"access rule %s already names issuer %s and network %s, and is enabled; Connect can leave out both of two "+
					"such rules", r.Name, r.Spec.IssuerRef.Name, r.Spec.NetworkRef.Name)
		}
	}
	return nil
}

func (e *env) awaitVerdict(ctx context.Context, written *unstructured.Unstructured, timeout time.Duration,
	stillStands func(*networkingv1alpha.NetworkAccessRule) bool) error {
	name, uid, gen := written.GetName(), written.GetUID(), written.GetGeneration()
	deadline := time.Now().Add(timeout)
	var falseReason string
	var falseSince time.Time
	note := func(c *metav1.Condition) bool {
		switch {
		case c == nil || c.ObservedGeneration < gen || c.Status != metav1.ConditionFalse:
			falseReason = ""
		case c.Reason != falseReason:
			falseReason, falseSince = c.Reason, time.Now()
			return true
		}
		return false
	}
	for {
		stage, stop := context.WithDeadline(ctx, deadline)
		var timer *time.Timer
		arm := func() {
			if timer != nil {
				timer.Stop()
			}
			if falseReason != "" {
				timer = time.AfterFunc(time.Until(falseSince.Add(settle)), stop)
			}
		}
		arm()
		_, err := waitFor(stage, e.rules(), name, func(u *unstructured.Unstructured) bool {
			if u.GetName() != name {
				return false
			}
			if u.GetUID() != uid || u.GetDeletionTimestamp() != nil {
				return true
			}
			c := verdict(u)
			if note(c) {
				arm()
			}
			return c != nil && c.ObservedGeneration >= gen && c.Status == metav1.ConditionTrue
		})
		if timer != nil {
			timer.Stop()
		}
		stop()
		switch {
		case err == nil, ctx.Err() == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
		case errors.Is(err, errDeleted):
			return errorf(ExitNotFound, "", "access rule %s was deleted while waiting", name)
		case ctx.Err() != nil:
			return errorf(ExitError, "see its verdict with: "+e.show(name),
				"stopped waiting for Connect's verdict on access rule %s; the change was written", name)
		default:
			return errorf(ExitCode(err), "see its verdict with: "+e.show(name),
				"the change to access rule %s was written, but following it failed: %w", name, err)
		}
		u, err := e.rules().Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			return errorf(ExitNotFound, "", "access rule %s was deleted while waiting", name)
		case err != nil:
			return errorf(ExitCode(err), "see its verdict with: "+e.show(name),
				"the change to access rule %s was written, but reading it again failed: %w", name, err)
		case u.GetUID() != uid:
			return errorf(ExitConflict, "see the new one with: "+e.show(name),
				"access rule %s was deleted and recreated while waiting; the change was made to the rule that was deleted", name)
		case u.GetDeletionTimestamp() != nil:
			return errorf(ExitConflict, "", "access rule %s is being deleted", name)
		}
		r, err := fromUnstructured(u)
		if err != nil {
			return err
		}
		if stillStands != nil && !stillStands(r) {
			return errorf(ExitConflict, "see its current state with: "+e.show(name),
				"a later change to access rule %s undid this one while waiting", name)
		}
		c := verdict(u)
		note(c)
		judged := c != nil && c.ObservedGeneration >= gen
		late := !time.Now().Before(deadline)
		switch {
		case judged && c.Status == metav1.ConditionTrue:
			return e.emit(u, func(out io.Writer) error {
				_, err := fmt.Fprintf(out, "Connect accepted access rule %s for network %s. Gateway delivery is unconfirmed.\n",
					name, printable(r.Spec.NetworkRef.Name))
				return err
			})
		case judged && c.Status == metav1.ConditionFalse && (late || time.Since(falseSince) >= settle):
			return errorf(ExitNotReady, refusedFix(e, name, r),
				"Connect didn't accept access rule %s: %s: %s", name, c.Reason, c.Message)
		case late && !judged:
			return errorf(ExitTimeout, "the rule is written; see its verdict later with: "+e.show(name),
				"no verdict on access rule %s after %s: nothing has judged this change. %s", name, timeout, noJudge)
		case late:
			return errorf(ExitTimeout, "see its verdict later with: "+e.show(name),
				"Connect's verdict on access rule %s is still %s after %s: %s: %s", name, c.Status, timeout, c.Reason, c.Message)
		}
	}
}

func refusedFix(e *env, name string, r *networkingv1alpha.NetworkAccessRule) string {
	return fmt.Sprintf("the rule is stored but admits no one. If it was left out beside another rule, disable or delete "+
		"that one, then disable this rule and enable it: datumctl network access-rule disable %s%s, then datumctl network "+
		"access-rule enable %s%s. Otherwise Connect checks it again by itself, so fix what the message "+
		"names: if it is about the issuer, see it with: datumctl iam issuer show %s%s. To change the rule's claims, delete "+
		"it and create it again: datumctl network access-rule delete %s%s, then access-rule create with what the message asks "+
		"for.", name, e.t.Again(), name, e.t.Again(), ShellQuote(r.Spec.IssuerRef.Name), e.t.Again(), name, e.t.Again())
}

func verdict(u *unstructured.Unstructured) *metav1.Condition {
	r, err := fromUnstructured(u)
	if err != nil {
		return nil
	}
	c := meta.FindStatusCondition(r.Status.Conditions, condAccepted)
	if c == nil || c.ObservedGeneration != u.GetGeneration() {
		return nil
	}
	return c
}

func newListCommand(newEnv func(*cobra.Command) Env) *cobra.Command {
	var network, issuer string
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List the project's access rules and Connect's verdict on each",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a := newEnv(cmd)
			e, err := connect(a)
			if err != nil {
				return err
			}
			list, err := e.rules().List(cmd.Context(), metav1.ListOptions{})
			if err != nil {
				return e.ruleError(err, "")
			}
			kept := list.Items[:0]
			for _, u := range list.Items {
				r, err := fromUnstructured(&u)
				if err != nil || (network != "" && r.Spec.NetworkRef.Name != network) || (issuer != "" && r.Spec.IssuerRef.Name != issuer) {
					continue
				}
				kept = append(kept, u)
			}
			list.Items = kept
			switch a.Output() {
			case outputJSON, outputYAML:
				return printObject(a.Streams().Out, a.Output(), list.UnstructuredContent())
			case outputName:
				for _, u := range list.Items {
					if _, err := fmt.Fprintf(a.Streams().Out, "%s/%s\n", resource, u.GetName()); err != nil {
						return err
					}
				}
				return nil
			}
			if len(list.Items) == 0 {
				_, err := fmt.Fprintf(a.Streams().ErrOut, "No access rules in %s.\n", e.t.Where())
				return err
			}
			w := tabwriter.NewWriter(a.Streams().Out, 0, 2, 3, ' ', 0)
			row(w, "NAME", "NETWORK", "ISSUER", "CLAIMS", "STATE", "ACCEPTED", "AGE")
			for i := range list.Items {
				u := &list.Items[i]
				r, _ := fromUnstructured(u)
				row(w, u.GetName(), r.Spec.NetworkRef.Name, r.Spec.IssuerRef.Name, claimsText(r.Spec.Claims), state(r),
					acceptedCell(u), age(u.GetCreationTimestamp().Time, a.Now()))
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringVar(&network, "network", "", "Only rules for this network")
	cmd.Flags().StringVar(&issuer, "issuer", "", "Only rules for this issuer")
	return cmd
}

func newShowCommand(newEnv func(*cobra.Command) Env) *cobra.Command {
	return &cobra.Command{
		Use:     "show NAME",
		Aliases: []string{"describe", "get"},
		Short:   "Show an access rule and Connect's verdict on it",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a := newEnv(cmd)
			name := args[0]
			e, err := connect(a)
			if err != nil {
				return err
			}
			u, err := e.rules().Get(cmd.Context(), name, metav1.GetOptions{})
			if err != nil {
				return e.ruleError(err, name)
			}
			return e.emit(u, func(out io.Writer) error { return describe(out, u, a.Now()) })
		},
	}
}

func describe(out io.Writer, u *unstructured.Unstructured, now time.Time) error {
	r, err := fromUnstructured(u)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 2, 1, ' ', 0)
	row(w, "Name:", u.GetName())
	row(w, "Namespace:", u.GetNamespace())
	row(w, "Network:", fmt.Sprintf("%s (uid %s)", r.Spec.NetworkRef.Name, r.Spec.NetworkRef.UID))
	row(w, "Issuer:", fmt.Sprintf("%s (uid %s)", r.Spec.IssuerRef.Name, r.Spec.IssuerRef.UID))
	for i, c := range r.Spec.Claims {
		label := ""
		if i == 0 {
			label = "Claims:"
		}
		row(w, label, fmt.Sprintf("%s %s %s", c.Path, c.Operator, strings.Join(c.Values, ", ")))
	}
	row(w, "State:", state(r))
	c := meta.FindStatusCondition(r.Status.Conditions, condAccepted)
	switch {
	case c == nil:
		row(w, "Accepted:", "no verdict yet. "+noJudge)
	case c.ObservedGeneration != u.GetGeneration():
		row(w, "Accepted:", fmt.Sprintf("Pending: Connect hasn't judged the latest change yet (its last verdict, %s %s, "+
			"is for generation %d; the rule is at %d)", c.Status, c.Reason, c.ObservedGeneration, u.GetGeneration()))
	default:
		row(w, "Accepted:", fmt.Sprintf("%s (%s)", c.Status, c.Reason))
		row(w, "Message:", c.Message)
		row(w, "Since:", age(c.LastTransitionTime.Time, now)+" ago")
	}
	row(w, "Age:", age(u.GetCreationTimestamp().Time, now))
	return w.Flush()
}

func newDisableCommand(newEnv func(*cobra.Command) Env) *cobra.Command {
	return &cobra.Command{
		Use:   "disable NAME",
		Short: "Stop a rule from admitting anyone",
		Long: `Stop a rule from admitting anyone.

It returns once the change is stored. The sessions the rule admitted end once
gateways receive the change. It reads nothing first and asks nothing, so nothing
else can hold it back.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a := newEnv(cmd)
			name := args[0]
			e, err := connect(a)
			if err != nil {
				return err
			}
			u, err := e.rules().Patch(cmd.Context(), name, types.MergePatchType, []byte(`{"spec":{"disabled":true}}`), metav1.PatchOptions{})
			if err != nil {
				return e.ruleError(err, name)
			}
			return e.emit(u, func(out io.Writer) error {
				_, err := fmt.Fprintf(out, "Access rule %s disabled; the change is stored. The sessions it admitted end once "+
					"gateways receive it.\n", name)
				return err
			})
		},
	}
}

func newEnableCommand(newEnv func(*cobra.Command) Env) *cobra.Command {
	var (
		force, noWait bool
		timeout       time.Duration
	)
	cmd := &cobra.Command{
		Use:   "enable NAME",
		Short: "Let a disabled rule admit again",
		Long: `Let a disabled rule admit again.

It refuses while another enabled rule pins the same issuer and network, since
Connect can leave out both. Then it waits for Connect's verdict on the change,
with the exit codes of create.

On a rule that is already enabled it changes nothing, and reports Connect's
verdict as it stands. Connect checks each rule again by itself. The exception is
a rule left out as conflicting: it comes back only once the other rule is gone
and it is disabled, then enabled.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a := newEnv(cmd)
			name := args[0]
			e, err := connect(a)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var u *unstructured.Unstructured
			var checked types.UID
			for attempt := 1; ; attempt++ {
				current, err := e.rules().Get(ctx, name, metav1.GetOptions{})
				if err != nil {
					return e.ruleError(err, name)
				}
				if checked != "" && current.GetUID() != checked {
					return errorf(ExitConflict, "see the new one with: "+e.show(name)+", then enable it if it's the one meant.",
						"access rule %s was deleted and recreated while it was being enabled; nothing was enabled", name)
				}
				checked = current.GetUID()
				r, err := fromUnstructured(current)
				if err != nil {
					return err
				}
				if !r.Spec.Disabled && r.DeletionTimestamp == nil {
					if c := verdict(current); c != nil || noWait {
						return e.alreadyEnabled(current, r, c)
					}
					return e.awaitVerdict(ctx, current, timeout, func(r *networkingv1alpha.NetworkAccessRule) bool { return !r.Spec.Disabled })
				}
				if !force {
					if err := e.refuseRival(ctx, name, string(r.Spec.NetworkRef.UID), string(r.Spec.IssuerRef.UID), "enable"); err != nil {
						return err
					}
				}
				body := fmt.Sprintf(`{"metadata":{"resourceVersion":%q},"spec":{"disabled":null}}`, current.GetResourceVersion())
				u, err = e.rules().Patch(ctx, name, types.MergePatchType, []byte(body), metav1.PatchOptions{})
				if apierrors.IsConflict(err) && attempt < 3 {
					continue
				}
				if apierrors.IsConflict(err) {
					return errorf(ExitConflict, "try again: datumctl network access-rule enable "+name+e.t.Again(),
						"access rule %s kept changing while it was being enabled; nothing was enabled", name)
				}
				if err != nil {
					return e.ruleError(err, name)
				}
				break
			}
			if noWait {
				return e.emit(u, func(out io.Writer) error {
					_, err := fmt.Fprintf(out, "Access rule %s enabled. See Connect's verdict with: %s\n", name, e.show(name))
					return err
				})
			}
			return e.awaitVerdict(ctx, u, timeout, func(r *networkingv1alpha.NetworkAccessRule) bool { return !r.Spec.Disabled })
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Enable it even beside another enabled rule for the same issuer and network; then Connect can leave out both")
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "Return once the change is written, without waiting for Connect's verdict")
	cmd.Flags().DurationVar(&timeout, "timeout", defaultWait, "How long to wait for Connect's verdict")
	return cmd
}

func (e *env) alreadyEnabled(u *unstructured.Unstructured, r *networkingv1alpha.NetworkAccessRule, c *metav1.Condition) error {
	name := u.GetName()
	switch {
	case c != nil && c.Status == metav1.ConditionTrue:
		return e.emit(u, func(out io.Writer) error {
			_, err := fmt.Fprintf(out, "Access rule %s is already enabled, and Connect accepts it.\n", name)
			return err
		})
	case c != nil && c.Status == metav1.ConditionFalse:
		return errorf(ExitNotReady, refusedFix(e, name, r),
			"access rule %s is already enabled, so nothing changed; Connect's verdict stands: %s: %s", name, c.Reason, c.Message)
	}
	return e.emit(u, func(out io.Writer) error {
		_, err := fmt.Fprintf(out, "Access rule %s is already enabled; Connect hasn't judged it yet. See its verdict with: %s\n",
			name, e.show(name))
		return err
	})
}

func newDeleteCommand(newEnv func(*cobra.Command) Env) *cobra.Command {
	var ignoreNotFound bool
	cmd := &cobra.Command{
		Use:     "delete NAME",
		Aliases: []string{"rm"},
		Short:   "Delete an access rule",
		Long: `Delete an access rule. The sessions the rule admitted end once gateways
receive the change. To withdraw access and keep the rule, use disable.

It asks you to type the rule's name, unless --yes. A rule that doesn't exist is
an error, so a mistyped name can't look like success, unless --ignore-not-found.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a := newEnv(cmd)
			name := args[0]
			if a.Output() == outputJSON || a.Output() == outputYAML {
				return errorf(ExitUsage, "", "delete prints no object; use the table output or -o name")
			}
			e, err := connect(a)
			if err != nil {
				return err
			}
			gone := func() error {
				_, err := fmt.Fprintf(a.Streams().ErrOut, "No access rule %s in %s; nothing to delete.\n", name, e.t.Where())
				return err
			}
			u, err := e.rules().Get(cmd.Context(), name, metav1.GetOptions{})
			if ignoreNotFound && isNamedNotFound(err, name) {
				return gone()
			}
			if err != nil {
				return e.ruleError(err, name)
			}
			r, err := fromUnstructured(u)
			if err != nil {
				return err
			}
			prompt := fmt.Sprintf("Deleting access rule %s in %s, which lets issuer %s's tokens join network %s. The sessions "+
				"it admitted end once gateways apply the change.", name, e.t.Where(),
				printable(r.Spec.IssuerRef.Name), printable(r.Spec.NetworkRef.Name))
			if err := a.ConfirmTyped(name, prompt); err != nil {
				return err
			}
			uid := u.GetUID()
			err = e.rules().Delete(cmd.Context(), name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
			if ignoreNotFound && isNamedNotFound(err, name) {
				return gone()
			}
			if err != nil {
				return e.ruleError(err, name)
			}
			if a.Output() == outputName {
				_, err := fmt.Fprintf(a.Streams().Out, "%s/%s\n", resource, name)
				return err
			}
			_, err = fmt.Fprintf(a.Streams().Out, "Access rule %s deleted from %s.\n", name, e.t.Where())
			return err
		},
	}
	cmd.Flags().BoolVar(&ignoreNotFound, "ignore-not-found", false, "Succeed when the rule doesn't exist")
	return cmd
}

func (e *env) ruleError(err error, name string) error {
	var se *apierrors.StatusError
	if errors.As(err, &se) && se.ErrStatus.Code == 404 {
		if name != "" && isNamedNotFound(err, name) {
			return errorf(ExitNotFound, "list the project's rules with: datumctl network access-rule list"+e.t.Again(),
				"no access rule %q in %s", name, e.t.Where())
		}
		return errorf(ExitNotFound, "check the project's name, and that its control plane runs "+
			"network-services-operator with the NetworkAccessRule type.", "%s doesn't serve network access rules (%s)",
			e.t.Where(), GroupVersion)
	}
	return err
}

func isNamedNotFound(err error, name string) bool {
	var se *apierrors.StatusError
	return errors.As(err, &se) && se.ErrStatus.Code == 404 && se.ErrStatus.Details != nil && se.ErrStatus.Details.Name == name
}

func (e *env) emit(u *unstructured.Unstructured, human func(io.Writer) error) error {
	out := e.a.Streams().Out
	switch e.a.Output() {
	case outputJSON, outputYAML:
		return printObject(out, e.a.Output(), u.Object)
	case outputName:
		_, err := fmt.Fprintf(out, "%s/%s\n", resource, u.GetName())
		return err
	}
	return human(out)
}

func fromUnstructured(u *unstructured.Unstructured) (*networkingv1alpha.NetworkAccessRule, error) {
	r := &networkingv1alpha.NetworkAccessRule{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, r); err != nil {
		return nil, errorf(ExitError, "", "access rule %s doesn't parse as a %s: %w", u.GetName(), ruleKind, err)
	}
	return r, nil
}

func row(w io.Writer, cells ...string) {
	for i := range cells {
		cells[i] = printable(cells[i])
	}
	_, _ = fmt.Fprintln(w, strings.Join(cells, "\t"))
}

func claimsText(claims []networkingv1alpha.ClaimCondition) string {
	parts := make([]string, 0, len(claims))
	for _, c := range claims {
		parts = append(parts, c.Path+"="+strings.Join(c.Values, "|"))
	}
	return strings.Join(parts, ",")
}

func state(r *networkingv1alpha.NetworkAccessRule) string {
	switch {
	case r.DeletionTimestamp != nil:
		return "Deleting"
	case r.Spec.Disabled:
		return "Disabled"
	}
	return "Enabled"
}

func acceptedCell(u *unstructured.Unstructured) string {
	r, err := fromUnstructured(u)
	if err != nil {
		return "-"
	}
	c := meta.FindStatusCondition(r.Status.Conditions, condAccepted)
	switch {
	case c == nil:
		return "-"
	case c.ObservedGeneration != u.GetGeneration():
		return "Pending"
	case c.Status == metav1.ConditionTrue:
		return "True"
	}
	return string(c.Status) + ": " + c.Reason
}

func age(t, now time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := now.Sub(t)
	switch {
	case d < 0:
		return "0s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
