package cli

import (
	"net/http"
	"strconv"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// obligationsPath is the route of the obligations of a change, and
// obligationPath that of one.
const (
	obligationsPath = changePath + "/obligations"
	obligationPath  = obligationsPath + "/:key"
)

// obligationArgs are the arguments that name one obligation.
var obligationArgs = []argSpec{slugArg, numberArg, {Name: "key", Required: true}}

// newObligationCommand builds parley obligation: what another change, or a
// reviewer, asks of a change before it lands, and what its author did.
func newObligationCommand() *cobra.Command {
	return group("obligation", "List, report, answer, confirm and dismiss what a change has to account for before it lands",
		withNumbers(scmRead{
			command: command{
				Name:        "list",
				Description: "List the obligations of a change by their key: what it has to account for, and the answers",
				Path:        obligationsPath,
				Args:        []argSpec{slugArg, numberArg},
			},
			query: []queryFlag{
				{name: "state", param: "state", kind: listFlag, oneOf: []string{"open", "answered", "confirmed", "dismissed"}, usage: "only the obligations in this state: open, answered, confirmed or dismissed; repeatable"},
				{name: "due", param: "due", kind: switchFlag, sends: "true", usage: "only the obligations that are due: those without a source change and those whose source has landed"},
			},
		}.build(), true),
		newObligationReportCommand(),
		obligationMove("answer", "Answer an obligation of your change with what you did about it", "comment", "what you did about it, or why nothing has to be done"),
		withNumbers(declare(command{
			Name:        "confirm",
			Description: "Confirm, as its reporter or the workspace's owner, that the answer to an obligation settles it",
			Method:      http.MethodPost,
			Path:        obligationPath + "/confirm",
			Args:        obligationArgs,
			Auth:        authUser,
		}), true),
		obligationMove("dismiss", "Dismiss, as its reporter or the workspace's owner, an obligation that does not apply", "reason", "why it does not apply"),
	)
}

// newObligationReportCommand builds parley obligation report: an obligation
// under a key its reporter chooses, which the same report leaves as it is.
func newObligationReportCommand() *cobra.Command {
	cmd := declare(command{
		Name:        "report",
		Description: "Report, as the workspace's owner or an assigned agent, what a change has to account for, under a key of your own",
		Method:      http.MethodPut,
		Path:        obligationPath,
		Args:        obligationArgs,
		Auth:        authUser,
		Flags: func(fs *pflag.FlagSet) {
			fs.String("instruction", "", "what the change has to do")
			// It fails only for a flag the set does not hold, and the line
			// above adds it.
			_ = cobra.MarkFlagRequired(fs, "instruction")
			fs.String("from", "", "the number of the change it comes from; the obligation is due once that change has landed (default: due at once)")
			fs.StringArray("path", nil, "a glob of the files it is about, repeatable; * within a segment, ** across segments")
			fs.Bool("reopen", false, "open it again although nothing in the report differs")
		},
		Run: func(c *call) error {
			fs := c.cmd.Flags()
			body := map[string]any{}
			body["instruction"], _ = fs.GetString("instruction")
			if fs.Changed("from") {
				// withNumbers accepted it, so it parses.
				value, _ := fs.GetString("from")
				body["from"], _ = strconv.ParseInt(value, 10, 64)
			}
			if fs.Changed("path") {
				body["paths"], _ = fs.GetStringArray("path")
			}
			if fs.Changed("reopen") {
				body["reopen"], _ = fs.GetBool("reopen")
			}
			return sendWith(c, nil, body)
		},
	})
	return notEmpty(withNumbers(cmd, true, "from"), "instruction")
}

// obligationMove builds the command name of one obligation, which posts the
// required text flag to the route of that name.
func obligationMove(name, description, flag, usage string) *cobra.Command {
	return notEmpty(withNumbers(declare(command{
		Name:        name,
		Description: description,
		Method:      http.MethodPost,
		Path:        obligationPath + "/" + name,
		Args:        obligationArgs,
		Auth:        authUser,
		Flags: func(fs *pflag.FlagSet) {
			fs.String(flag, "", usage)
			// It fails only for a flag the set does not hold, and the line
			// above adds it.
			_ = cobra.MarkFlagRequired(fs, flag)
		},
		Run: func(c *call) error {
			text, _ := c.cmd.Flags().GetString(flag)
			return sendWith(c, nil, map[string]any{flag: text})
		},
	}), true), flag)
}

// notEmpty makes cmd refuse an empty --flag.
func notEmpty(cmd *cobra.Command, flag string) *cobra.Command {
	return checkFlags(cmd, func(cmd *cobra.Command) error {
		if value, _ := cmd.Flags().GetString(flag); value == "" {
			return usageError("%s takes a --%s that is not empty", cmd.CommandPath(), flag)
		}
		return nil
	})
}
