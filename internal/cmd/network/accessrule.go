// SPDX-License-Identifier: AGPL-3.0-only

package network

import (
	"errors"
	"time"

	"github.com/spf13/cobra"
	"go.datum.net/datumctl/plugin"
	"k8s.io/client-go/dynamic"

	"go.datum.net/network-services-operator/internal/cmd/alb/plugincli"
	"go.datum.net/network-services-operator/internal/cmd/alb/util"
	"go.datum.net/network-services-operator/internal/cmd/network/accessrule"
)

var newDynamicClient = func(project string) (dynamic.Interface, error) {
	cfg, err := plugincli.RestConfig(project)
	if err != nil {
		return nil, err
	}
	return dynamic.NewForConfig(cfg)
}

func accessRuleCommand() *cobra.Command {
	cmd := accessrule.NewCommand(func(c *cobra.Command) accessrule.Env { return accessRuleEnv{cmd: c} })
	for _, c := range append([]*cobra.Command{cmd}, cmd.Commands()...) {
		switch c.Name() {
		case "list", "show", "disable", "delete":
			plugincli.SkipEntitlement(c)
		}
		if c != cmd {
			inner := c.Args
			c.Args = func(c *cobra.Command, args []string) error {
				if _, err := util.ParseOutputFormat(plugincli.OutputFromCmd(c)); err != nil {
					return err
				}
				if inner != nil {
					return inner(c, args)
				}
				return nil
			}
		}
		if run := c.RunE; run != nil {
			c.RunE = func(c *cobra.Command, args []string) error { return accessRuleError(run(c, args)) }
		}
	}
	return cmd
}

func accessRuleError(err error) error {
	var e *accessrule.Error
	if !errors.As(err, &e) {
		var already *util.CLIError
		if err == nil || errors.As(err, &already) {
			return err
		}
		ce := util.ClassifyError(err)
		return util.NewCLIError(ce.Code(), accessrule.Printable(ce.Error())).WithFix(ce.Fix()).WithCause(printableCause(err))
	}
	msg := e.Msg
	if !e.Lined {
		msg = accessrule.Printable(msg)
	}
	ce := util.NewCLIError(e.Code, msg).WithCause(printableCause(e.Cause))
	if e.Fix != "" {
		ce = ce.WithFix(accessrule.Printable(e.Fix))
	}
	return ce
}

type escapedError struct{ error }

func (e escapedError) Error() string { return accessrule.Printable(e.error.Error()) }

func (e escapedError) Unwrap() error { return e.error }

func printableCause(err error) error {
	if err == nil {
		return nil
	}
	return escapedError{err}
}

type accessRuleEnv struct{ cmd *cobra.Command }

type accessRuleTarget struct{ project, session string }

func (t accessRuleTarget) Again() string {
	again := " --project " + accessrule.ShellQuote(t.project)
	if t.session != "" {
		again += " --session " + accessrule.ShellQuote(t.session)
	}
	return again
}

func (t accessRuleTarget) Project() string { return t.project }

func (t accessRuleTarget) Where() string { return "project " + t.project }

func (e accessRuleEnv) Client() (dynamic.Interface, accessrule.Target, error) {
	if _, err := util.ParseOutputFormat(plugincli.OutputFromCmd(e.cmd)); err != nil {
		return nil, nil, err
	}
	project := plugincli.ProjectFromCmd(e.cmd)
	c, err := newDynamicClient(project)
	if err != nil {
		return nil, nil, err
	}
	return c, accessRuleTarget{project: project, session: plugin.Context().Session}, nil
}

func (e accessRuleEnv) Streams() accessrule.Streams {
	return accessrule.Streams{In: e.cmd.InOrStdin(), Out: e.cmd.OutOrStdout(), ErrOut: e.cmd.ErrOrStderr()}
}

func (e accessRuleEnv) Output() string {
	format, _ := util.ParseOutputFormat(plugincli.OutputFromCmd(e.cmd))
	return string(format)
}

func (e accessRuleEnv) Now() time.Time { return time.Now() }

func (e accessRuleEnv) ConfirmTyped(name, prompt string) error {
	return confirmed(e.cmd, prompt, name)
}
