package cli

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// approvalsPath is the route of the verdicts of a change.
const approvalsPath = changePath + "/approvals"

// reviewerFlags are the flags with which a review agent says what it is,
// each with the member of reviewer it is sent as.
var reviewerFlags = []struct{ flag, member, usage string }{
	{"reviewer-config", "config", "as an agent, the configuration you review with, such as the commit of your instructions"},
	{"reviewer-model", "model", "as an agent, the model you review with"},
	{"reviewer-url", "url", "as an agent, an http or https URL of this review's run"},
}

// addReviewerFlags adds reviewerFlags to the flags of a verdict.
func addReviewerFlags(fs *pflag.FlagSet) {
	for _, f := range reviewerFlags {
		fs.String(f.flag, "", f.usage)
	}
}

// addReviewer adds the body's reviewer, with a member for each of
// reviewerFlags given, and none when none is.
func addReviewer(fs *pflag.FlagSet, body map[string]any) {
	said := map[string]string{}
	for _, f := range reviewerFlags {
		if fs.Changed(f.flag) {
			said[f.member], _ = fs.GetString(f.flag)
		}
	}
	if len(said) > 0 {
		body["reviewer"] = said
	}
}

// checkVerdict refuses what no verdict takes: a --version that is not a
// positive integer, and one of reviewerFlags given empty.
func checkVerdict(cmd *cobra.Command) error {
	for _, f := range reviewerFlags {
		if value, _ := cmd.Flags().GetString(f.flag); value == "" && cmd.Flags().Changed(f.flag) {
			return usageError("%s takes --%s <text>, not an empty one", cmd.CommandPath(), f.flag)
		}
	}
	return checkVersion(cmd)
}

// checkStatuses are the statuses parley change check --status takes, as
// the hub reads them.
var checkStatuses = []string{"pending", "passed", "failed"}

// versionUsage is the help of --version of a command that gives or reads
// evidence on one version of a change.
const versionUsage = "the version of the change, a positive integer (default: its current version)"

// newChangeVerdictCommand builds parley change approve or reject: a
// verdict on a version of a change. A rejection needs a comment that says
// why, so reject requires a --comment that is not empty. Either may answer
// the questions agents asked on the version, one --answer each.
func newChangeVerdictCommand(verdict, description string) *cobra.Command {
	reject := verdict == "reject"
	cmd := declare(command{
		Name:        verdict,
		Description: description,
		Method:      http.MethodPost,
		Path:        approvalsPath,
		Args:        []argSpec{slugArg, numberArg},
		Auth:        authUser,
		Flags: func(fs *pflag.FlagSet) {
			fs.String("version", "", versionUsage)
			fs.String("comment", "", "a comment on the verdict")
			fs.StringArray("answer", nil, "the id of a question an agent asked on the version, which the verdict answers: approve says yes; repeatable")
			addReviewerFlags(fs)
			if reject {
				// It fails only for a flag the set does not hold, and the
				// line above adds it.
				_ = cobra.MarkFlagRequired(fs, "comment")
			}
		},
		Run: func(c *call) error {
			fs := c.cmd.Flags()
			body := map[string]any{"verdict": verdict}
			addVersion(fs, body)
			if fs.Changed("comment") {
				body["comment"], _ = fs.GetString("comment")
			}
			if fs.Changed("answer") {
				body["answers"], _ = fs.GetStringArray("answer")
			}
			addReviewer(fs, body)
			return sendWith(c, nil, body)
		},
	})
	return checkFlags(withNumbers(cmd, true), func(cmd *cobra.Command) error {
		if err := checkVerdict(cmd); err != nil {
			return err
		}
		// GetStringArray reads the values back from their text, which loses a
		// single empty one.
		if answers := cmd.Flags().Lookup("answer").Value.(pflag.SliceValue).GetSlice(); slices.Contains(answers, "") {
			return usageError("%s takes --answer <id>, not an empty one", cmd.CommandPath())
		}
		if comment, _ := cmd.Flags().GetString("comment"); reject && comment == "" {
			return usageError("%s takes a --comment that says why, not an empty one", cmd.CommandPath())
		}
		return nil
	})
}

// newChangeEscalateCommand builds parley change escalate: an agent's verdict
// that asks a person a question instead of approving or rejecting.
func newChangeEscalateCommand() *cobra.Command {
	cmd := declare(command{
		Name:        "escalate",
		Description: "As an agent, ask a person a yes-or-no question on a version of a change instead of approving or rejecting it",
		Method:      http.MethodPost,
		Path:        approvalsPath,
		Args:        []argSpec{slugArg, numberArg},
		Auth:        authUser,
		Flags: func(fs *pflag.FlagSet) {
			fs.String("question", "", "the question, one line that ends with ?; yes has to mean that the version may land")
			// It fails only for a flag the set does not hold, and the line
			// above adds it.
			_ = cobra.MarkFlagRequired(fs, "question")
			fs.String("comment", "", "what the person should know to answer")
			fs.String("version", "", versionUsage)
			addReviewerFlags(fs)
		},
		Run: func(c *call) error {
			fs := c.cmd.Flags()
			body := map[string]any{"verdict": "needs_person"}
			body["question"], _ = fs.GetString("question")
			addVersion(fs, body)
			addReviewer(fs, body)
			if fs.Changed("comment") {
				body["comment"], _ = fs.GetString("comment")
			}
			return sendWith(c, nil, body)
		},
	})
	return checkFlags(withNumbers(cmd, true), func(cmd *cobra.Command) error {
		if err := checkVerdict(cmd); err != nil {
			return err
		}
		if q, _ := cmd.Flags().GetString("question"); strings.ContainsAny(q, "\n\v\f\r\u0085\u2028\u2029") || !strings.HasSuffix(q, "?") {
			return usageError("%s takes a --question of one line that ends with ?, got %q", cmd.CommandPath(), q)
		}
		return nil
	})
}

// newChangeApprovalsCommand builds parley change approvals: the verdicts
// on a version of a change, or with --withdraw the withdrawal of one.
func newChangeApprovalsCommand() *cobra.Command {
	cmd := declare(command{
		Name:        "approvals",
		Description: "List the verdicts on a version of a change, newest first, or withdraw one",
		Method:      http.MethodGet,
		Path:        approvalsPath,
		Args:        []argSpec{slugArg, numberArg},
		Auth:        authUser,
		Flags: func(fs *pflag.FlagSet) {
			fs.String("version", "", versionUsage)
			fs.String("withdraw", "", "withdraw the verdict with this id instead of listing")
			markWrites(fs, "withdraw")
		},
		Run: func(c *call) error {
			fs := c.cmd.Flags()
			if !fs.Changed("withdraw") {
				return sendWith(c, versionQuery(fs), nil)
			}
			// The withdrawal is the list route's child; the declaration
			// names the list route, which the JSON help shows.
			id, _ := fs.GetString("withdraw")
			resp, err := c.client.request(c.ctx, http.MethodDelete, routePath(approvalsPath, c.args)+"/"+pathSegment(id), nil, nil)
			if err != nil {
				return err
			}
			return c.printAnswer(resp)
		},
	})
	return checkFlags(withNumbers(cmd, true), func(cmd *cobra.Command) error {
		if err := checkVersion(cmd); err != nil {
			return err
		}
		fs := cmd.Flags()
		if !fs.Changed("withdraw") {
			return nil
		}
		// A withdrawal names one verdict, which is on one version already.
		if fs.Changed("version") {
			return usageError("%s takes --withdraw or --version, not both", cmd.CommandPath())
		}
		if id, _ := fs.GetString("withdraw"); id == "" {
			return usageError("%s takes --withdraw <id>, not an empty one", cmd.CommandPath())
		}
		return nil
	})
}

// newChangeReviewRequestsCommand builds parley change review-requests: the
// changes that wait for the caller's verdict as a review agent. It names no
// workspace, because the hub answers every workspace the agent is assigned
// to, and pages as the other lists of the group do.
func newChangeReviewRequestsCommand() *cobra.Command {
	return scmRead{
		command: command{
			Name:        "review-requests",
			Description: "List the changes that wait for your verdict as a review agent, the longest-waiting version first",
			Path:        "/user/review-requests",
		},
		query: []queryFlag{limitFlag, cursorFlag},
	}.build()
}

// The values --verdict and --outcome of parley change verdicts take, as the
// hub reads them.
var (
	verdicts        = []string{"approve", "reject", "needs_person"}
	verdictOutcomes = []string{"upheld", "overruled", "reverted", "answered", "superseded", "open"}
)

// The filters parley change verdicts and review-stats share.
var (
	verdictAgentFlag = queryFlag{name: "agent", param: "agent", usage: "only the verdicts of the agent with this username"}
	verdictSinceFlag = queryFlag{name: "since", param: "since", usage: "only the verdicts given at or after this RFC 3339 time"}
)

// newChangeVerdictsCommand builds parley change verdicts: what the agents
// said in a workspace and what became of it.
func newChangeVerdictsCommand() *cobra.Command {
	return scmRead{
		command: command{
			Name:        "verdicts",
			Description: "List the verdicts the review agents gave in a workspace, newest first, each with what became of it and who overruled it",
			Path:        "/workspaces/:slug/verdicts",
			Args:        []argSpec{slugArg},
		},
		query: []queryFlag{
			verdictAgentFlag,
			{name: "verdict", param: "verdict", kind: listFlag, oneOf: verdicts, usage: "only this verdict: " + strings.Join(verdicts, ", ") + "; repeatable"},
			{name: "outcome", param: "outcome", kind: listFlag, oneOf: verdictOutcomes, usage: "only the verdicts with this outcome: " + strings.Join(verdictOutcomes, ", ") + "; repeatable"},
			{name: "config", param: "config", usage: "only the verdicts given with this configuration"},
			{name: "model", param: "model", usage: "only the verdicts given with this model"},
			verdictSinceFlag, limitFlag, cursorFlag,
		},
	}.build()
}

// newChangeReviewStatsCommand builds parley change review-stats: the counts
// of those verdicts per agent, configuration and model.
func newChangeReviewStatsCommand() *cobra.Command {
	return scmRead{
		command: command{
			Name:        "review-stats",
			Description: "Count the verdicts of the review agents of a workspace and what became of them, per agent, configuration and model",
			Path:        "/workspaces/:slug/review-stats",
			Args:        []argSpec{slugArg},
		},
		query: []queryFlag{verdictAgentFlag, verdictSinceFlag, limitFlag, cursorFlag},
	}.build()
}

// newChangeCheckCommand builds parley change check: the result of a named
// check on a version of a change, as a check runner reports it.
func newChangeCheckCommand() *cobra.Command {
	cmd := declare(command{
		Name:        "check",
		Description: "Report the result of a named check on a version of a change",
		Method:      http.MethodPut,
		Path:        changePath + "/checks/:name",
		Args:        []argSpec{slugArg, numberArg, {Name: "name", Required: true}},
		Auth:        authUser,
		Flags: func(fs *pflag.FlagSet) {
			statusFlag(fs)
			fs.String("version", "", versionUsage)
			resultFlags(fs)
		},
		Run: func(c *call) error {
			body := checkBody(c.cmd.Flags())
			addVersion(c.cmd.Flags(), body)
			return sendWith(c, nil, body)
		},
	})
	return checkFlags(withNumbers(cmd, true), func(cmd *cobra.Command) error {
		if err := checkVersion(cmd); err != nil {
			return err
		}
		return checkStatus(cmd)
	})
}

// statusFlag adds the required flag --status of a command that reports a
// check, resultFlags those that say more about the result.
func statusFlag(fs *pflag.FlagSet) {
	fs.String("status", "", "the check's status: pending, passed or failed")
	// It fails only for a flag the set does not hold, and the line above
	// adds it.
	_ = cobra.MarkFlagRequired(fs, "status")
}

func resultFlags(fs *pflag.FlagSet) {
	fs.String("summary", "", "a short summary of the result")
	fs.String("url", "", "an http or https URL of the check run")
}

// checkStatus refuses a --status the hub does not know.
func checkStatus(cmd *cobra.Command) error {
	if status, _ := cmd.Flags().GetString("status"); !slices.Contains(checkStatuses, status) {
		return usageError("%s takes --status pending, passed or failed, got %q", cmd.CommandPath(), status)
	}
	return nil
}

// checkBody is the body of a check report: the status, and a member for
// each flag given of --summary, --url and more.
func checkBody(fs *pflag.FlagSet, more ...string) map[string]any {
	body := map[string]any{}
	body["status"], _ = fs.GetString("status")
	for _, flag := range append(more, "summary", "url") {
		if fs.Changed(flag) {
			body[flag], _ = fs.GetString(flag)
		}
	}
	return body
}

// newChangeChecksCommand builds parley change checks: the check results
// that apply to a version of a change.
func newChangeChecksCommand() *cobra.Command {
	cmd := declare(command{
		Name:        "checks",
		Description: "List the check results that apply to a version of a change, carried-over ones included",
		Method:      http.MethodGet,
		Path:        changePath + "/checks",
		Args:        []argSpec{slugArg, numberArg},
		Auth:        authUser,
		Flags: func(fs *pflag.FlagSet) {
			fs.String("version", "", versionUsage)
		},
		Run: func(c *call) error {
			return sendWith(c, versionQuery(c.cmd.Flags()), nil)
		},
	})
	return checkFlags(withNumbers(cmd, true), checkVersion)
}

// checkVersion refuses a --version that is not a positive integer. Unlike
// withNumbers it refuses latest too, because the evidence routes read a
// version number alone.
func checkVersion(cmd *cobra.Command) error {
	fs := cmd.Flags()
	if !fs.Changed("version") {
		return nil
	}
	if value, _ := fs.GetString("version"); !isPositiveNumber(value) {
		return usageError("%s takes --version <n>, a positive integer, got %q", cmd.CommandPath(), value)
	}
	return nil
}

// addVersion adds the body's version, as a JSON integer, when --version is
// given; checkVersion accepted it, so it parses.
func addVersion(fs *pflag.FlagSet, body map[string]any) {
	if fs.Changed("version") {
		value, _ := fs.GetString("version")
		body["version"], _ = strconv.ParseInt(value, 10, 64)
	}
}

// versionQuery is the query of a read of the evidence: version when
// --version is given, else none, so that the hub reads the current version.
func versionQuery(fs *pflag.FlagSet) url.Values {
	if !fs.Changed("version") {
		return nil
	}
	value, _ := fs.GetString("version")
	return url.Values{"version": {value}}
}
