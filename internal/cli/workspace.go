package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// workspaceStringFlags are the string flags of parley workspace create, each
// with the body member it is sent as when given; the order is the order of
// their help.
var workspaceStringFlags = []struct {
	flag, member, usage string
}{
	{"slug", "slug", "the workspace's slug: 3 to 64 characters of a to z, digits and hyphens"},
	{"git-url", "git_url", "the repository to register: https://<host>/<path> or git@<host>:<path>"},
	{"default-branch", "default_branch", "the branch the workspace treats as its default (default: origin's)"},
	{"org", "org_id", "the id or slug of the organization the workspace is recorded in (default: your personal organization)"},
	{"display-name", "display_name", "the workspace's display name (default: the slug)"},
	{"description", "description", "the workspace's description"},
	{"workspace-mode", "workspace_mode", "standard or carry_patch (default: standard)"},
	{"upstream-url", "upstream_url", "with carry_patch, the upstream project the workspace tracks"},
	{"integration-branch", "integration_branch", "with carry_patch, the branch the hub rebuilds as upstream plus the patches"},
	{"git-pat", "git_pat", "a token origin accepts, stored as the workspace secret GIT_PAT"},
	{"git-username", "git_username", "with --git-password, the user name origin accepts, stored as the workspace secret GIT_USERNAME"},
	{"git-password", "git_password", "with --git-username, the password origin accepts, stored as the workspace secret GIT_PASSWORD"},
}

// workspaceUpdateFlags are the flags of parley workspace update that change
// one member of the workspace: each value flag sends its string, and its
// clear flag sends null in its place.
var workspaceUpdateFlags = []struct {
	flag, clear, member, usage string
}{
	{"display-name", "clear-display-name", "display_name", "the workspace's display name; an empty value is the slug"},
	{"description", "clear-description", "description", "the workspace's description"},
	{"org", "clear-org", "org_id", "the id or slug of the organization to move the workspace and its forks to"},
}

// slugArg is the <slug> argument: the slug of a workspace.
var slugArg = argSpec{Name: "slug", Required: true}

// settingFlag is the repeatable flag that sets one workspace setting.
const settingFlag = "setting"

// protectedBranchesSetting is the setting whose value is a list of branch
// patterns, so --setting splits its value at commas.
const protectedBranchesSetting = "protected_branches"

// newWorkspaceCommand builds parley workspace: the commands of the
// workspaces the hub holds.
func newWorkspaceCommand() *cobra.Command {
	create := declare(command{
		Name:        "create",
		Description: "Register a git repository as a workspace; with --wait, wait until the hub has cloned it",
		Method:      http.MethodPost,
		Path:        "/workspaces",
		Auth:        authUser,
		Flags: func(fs *pflag.FlagSet) {
			for _, f := range workspaceStringFlags {
				fs.String(f.flag, "", f.usage)
			}
			addSettingFlag(fs)
			_ = cobra.MarkFlagRequired(fs, "slug")
			_ = cobra.MarkFlagRequired(fs, "git-url")
		},
		Wait: &waitFor{
			Start: func(c *call) (apiRequest, error) {
				body, err := workspaceCreateBody(c.cmd)
				if err != nil {
					return apiRequest{}, err
				}
				return apiRequest{method: http.MethodPost, path: "/workspaces", body: body}, nil
			},
			Poll: func(c *call, _ []byte) (apiRequest, error) {
				slug, _ := c.cmd.Flags().GetString("slug")
				return apiRequest{method: http.MethodGet, path: "/workspaces/" + pathSegment(slug)}, nil
			},
			Classify: byState("status", []string{"ready"}, []string{"failed"}),
		},
	})
	checkLine := create.Args
	create.Args = func(cmd *cobra.Command, args []string) error {
		if err := checkLine(cmd, args); err != nil {
			return err
		}
		if err := checkWorkspaceCredential(cmd); err != nil {
			return err
		}
		_, err := workspaceCreateBody(cmd)
		return err
	}
	list := declare(command{
		Name:        "list",
		Description: "List the workspaces you can read, newest first, without archived workspaces and forks unless asked",
		Method:      http.MethodGet,
		Path:        "/workspaces",
		Auth:        authUser,
		Flags: func(fs *pflag.FlagSet) {
			fs.Bool("include-archived", false, "list archived workspaces too")
			fs.Bool("include-forks", false, "list task forks too")
			fs.String("parent", "", "list only the forks of the workspace with this slug")
			fs.Int("limit", 0, "the most workspaces the page holds; the hub's default, 50, when not given")
			fs.String("cursor", "", "the next_cursor of the page before, to read the page after it")
		},
		Run: listWorkspaces,
	})
	get := declare(command{
		Name:        "get",
		Description: "Print a workspace with its settings and your access to it",
		Method:      http.MethodGet,
		Path:        "/workspaces/:slug",
		Args:        []argSpec{slugArg},
		Auth:        authUser,
	})
	return group("workspace", "Register, list, read, change, sync, push, archive, reactivate, reclone and delete the workspaces of the hub, show a carry-patch workspace's patch status, and assign the agents that may read a workspace",
		create, list, get, newWorkspaceUpdateCommand(), newWorkspaceSyncCommand(), newWorkspacePushCommand(),
		newWorkspaceArchiveCommand(), newWorkspaceReactivateCommand(), newWorkspaceRecloneCommand(), newWorkspaceDeleteCommand(),
		newWorkspacePatchStatusCommand(), newWorkspaceAgentCommand())
}

// newWorkspaceAgentCommand builds parley workspace agent: the agents a
// workspace's owner lets read the workspace and its task forks. The agent
// need not be one the caller manages.
func newWorkspaceAgentCommand() *cobra.Command {
	const path = "/workspaces/:slug/agents/:username"
	return group("agent", "Assign, list and remove the agents that may read a workspace and its task forks",
		declare(command{
			Name:        "add",
			Description: "Assign an agent to a workspace you own, so that it reads the workspace and its task forks",
			Method:      http.MethodPut,
			Path:        path,
			Args:        []argSpec{slugArg, agentArg},
			Auth:        authUser,
		}),
		declare(command{
			Name:        "remove",
			Description: "Remove an agent's assignment to a workspace you own; the agent no longer reads it",
			Method:      http.MethodDelete,
			Path:        path,
			Args:        []argSpec{slugArg, agentArg},
			Auth:        authUser,
			// The hub answers a removal with no body, so the command prints a
			// document that names the assignment removed.
			Confirm: func(c *call) any {
				return struct {
					Status   string `json:"status"`
					Slug     string `json:"slug"`
					Username string `json:"username"`
				}{"removed", c.args[slugArg.Name], c.args[agentArg.Name]}
			},
		}),
		declare(command{
			Name:        "list",
			Description: "List the agents assigned to a workspace, by username",
			Method:      http.MethodGet,
			Path:        "/workspaces/:slug/agents",
			Args:        []argSpec{slugArg},
			Auth:        authUser,
		}),
	)
}

// safetyCopyRequestTimeout bounds the requests of parley workspace archive
// and reclone: the hub offers every branch to origin within its own
// 2-minute deadline before it answers, which the default of 30 seconds
// would not wait for.
const safetyCopyRequestTimeout = 3 * time.Minute

// confirmFlag is the flag without which a command that destroys data sends
// nothing.
const confirmFlag = "confirm"

// untilCloned is the wait of a command that puts a workspace back to
// pending: it polls the workspace until the hub's clone work has made it
// ready or failed, as parley workspace create --wait does.
func untilCloned() *waitFor {
	return &waitFor{
		Poll: func(c *call, _ []byte) (apiRequest, error) {
			return apiRequest{method: http.MethodGet, path: "/workspaces/" + pathSegment(c.args[slugArg.Name])}, nil
		},
		Classify: byState("status", []string{"ready"}, []string{"failed"}),
	}
}

// needsConfirm gives cmd the --confirm flag, whose usage is what, and
// refuses a command line without it, or with --confirm=false, as a usage
// error before any setting is resolved or any request sent.
func needsConfirm(cmd *cobra.Command, what string) *cobra.Command {
	cmd.Flags().Bool(confirmFlag, false, what)
	checkLine := cmd.Args
	cmd.Args = func(cmd *cobra.Command, args []string) error {
		if err := checkLine(cmd, args); err != nil {
			return err
		}
		if confirmed, _ := cmd.Flags().GetBool(confirmFlag); !confirmed {
			return usageError("%s needs --%s, because it cannot be undone", cmd.CommandPath(), confirmFlag)
		}
		return nil
	}
	return cmd
}

// newWorkspaceArchiveCommand builds parley workspace archive.
func newWorkspaceArchiveCommand() *cobra.Command {
	return declare(command{
		Name:        "archive",
		Description: "Take a workspace out of service, keeping its copy, after offering its branches to origin",
		Method:      http.MethodPost,
		Path:        "/workspaces/:slug/archive",
		Args:        []argSpec{slugArg},
		Auth:        authUser,
		Timeout:     safetyCopyRequestTimeout,
	})
}

// newWorkspaceReactivateCommand builds parley workspace reactivate.
func newWorkspaceReactivateCommand() *cobra.Command {
	return declare(command{
		Name:        "reactivate",
		Description: "Bring an archived workspace back into service; with --wait, wait until it is ready",
		Method:      http.MethodPost,
		Path:        "/workspaces/:slug/reactivate",
		Args:        []argSpec{slugArg},
		Auth:        authUser,
		Wait:        untilCloned(),
	})
}

// newWorkspaceRecloneCommand builds parley workspace reclone.
func newWorkspaceRecloneCommand() *cobra.Command {
	return needsConfirm(declare(command{
		Name:        "reclone",
		Description: "Discard the hub's copy of a workspace and clone origin again, after offering its branches to origin; with --wait, wait until it is ready",
		Method:      http.MethodPost,
		Path:        "/workspaces/:slug/reclone",
		Args:        []argSpec{slugArg},
		Auth:        authUser,
		Timeout:     safetyCopyRequestTimeout,
		Wait:        untilCloned(),
	}), "discard the hub's copy: commits origin refuses are lost")
}

// newWorkspaceDeleteCommand builds parley workspace delete. The hub answers
// a delete with no body, so the command prints a document that names the
// workspace deleted.
func newWorkspaceDeleteCommand() *cobra.Command {
	return needsConfirm(declare(command{
		Name:        "delete",
		Description: "Delete an archived workspace with its forks and everything they own",
		Method:      http.MethodDelete,
		Path:        "/workspaces/:slug",
		Args:        []argSpec{slugArg},
		Auth:        authUser,
		Confirm: func(c *call) any {
			return struct {
				Status string `json:"status"`
				Slug   string `json:"slug"`
			}{"deleted", c.args[slugArg.Name]}
		},
	}), "delete the workspace, its forks and everything they own")
}

// pushRequestTimeout bounds the request of parley workspace push: the hub
// pushes to origin within its own 2-minute deadline before it answers,
// which the default of 30 seconds would not wait for.
const pushRequestTimeout = 3 * time.Minute

// newWorkspacePushCommand builds parley workspace push. It always sends the
// body, {"force": false} without --force, so the request says what it asks
// for; a forced push warns first, before anything reaches the hub, because
// it may replace commits on origin.
func newWorkspacePushCommand() *cobra.Command {
	return declare(command{
		Name:        "push",
		Description: "Push one branch of a workspace to its origin, fast-forward only unless --force",
		Method:      http.MethodPost,
		Path:        "/workspaces/:slug/branches/:branch/push",
		Args:        []argSpec{slugArg, {Name: "branch", Required: true}},
		Auth:        authUser,
		Timeout:     pushRequestTimeout,
		Flags: func(fs *pflag.FlagSet) {
			fs.Bool("force", false, "replace origin's branch, but only while it is where the hub last saw it")
		},
		Run: func(c *call) error {
			force, _ := c.cmd.Flags().GetBool("force")
			if force {
				warn(c.stderr, "origin's branch %q may be replaced by the hub's", c.args["branch"])
			}
			return sendWith(c, nil, map[string]bool{"force": force})
		},
	})
}

// syncRequestTimeout bounds each request of parley workspace sync: the hub
// fetches origin within its own 2-minute deadline before it answers, which
// the default of 30 seconds would not wait for.
const syncRequestTimeout = 3 * time.Minute

// newWorkspaceSyncCommand builds parley workspace sync.
func newWorkspaceSyncCommand() *cobra.Command {
	return declare(command{
		Name:        "sync",
		Description: "Bring a workspace up to date with its origin; with --wait, wait for the rebuild the answer names",
		Method:      http.MethodPost,
		Path:        "/workspaces/:slug/sync",
		Args:        []argSpec{slugArg},
		Auth:        authUser,
		Timeout:     syncRequestTimeout,
		Flags: func(fs *pflag.FlagSet) {
			fs.Bool("reset-to-origin", false, "move the branches that diverged from origin to origin's head")
		},
		FailOn: []failOn{{
			Name:        "diverged",
			Description: "exit 3 when a branch or a patch diverged from origin, naming them on stderr",
			Check:       divergedIn,
		}},
		// The wait is the shared one, built per run by syncWorkspace once
		// the answer names the rebuild job; this gives the command its
		// flags and the job's terminal states.
		Wait: &waitFor{Classify: byState("status", []string{"completed"}, []string{"dead_letter", "cancelled"})},
		Run:  syncWorkspace,
	})
}

// syncWorkspace is the run step of parley workspace sync. It sends the sync
// once and prints the answer, unless --wait is given and the answer names a
// rebuild job: then the shared wait reads that job at once and polls it
// until it is completed, dead_letter or cancelled (failed is a job waiting
// to retry), and prints the answer with the final job as its member
// rebuild. The job is read through its REST route alone, so the command
// needs no code of the rebuild jobs.
func syncWorkspace(c *call) error {
	var query url.Values
	if reset, _ := c.cmd.Flags().GetBool("reset-to-origin"); reset {
		query = url.Values{"reset_to_origin": {"true"}}
	}
	path := routePath(c.decl.Path, c.args)
	answer, err := c.client.send(c.ctx, apiRequest{method: c.decl.Method, path: path, query: query})
	if err != nil {
		return err
	}
	var named struct {
		RebuildJobID *string `json:"rebuild_job_id"`
	}
	// The client let only JSON through; an answer that is not an object
	// names no job.
	_ = json.Unmarshal(answer.body, &named)
	waiting, _ := c.cmd.Flags().GetBool(waitFlag)
	if !waiting || named.RebuildJobID == nil || *named.RebuildJobID == "" {
		return c.printAnswer(answer)
	}
	job := apiRequest{
		method: http.MethodGet,
		path:   "/workspaces/" + pathSegment(c.args[slugArg.Name]) + "/rebuilds/" + pathSegment(*named.RebuildJobID),
	}
	w := *c.decl.Wait
	w.Start = func(*call) (apiRequest, error) { return job, nil }
	w.Poll = func(*call, []byte) (apiRequest, error) { return job, nil }
	w.Document = func(_ *call, _, final []byte) ([]byte, error) {
		return withMember(answer.body, "rebuild", final)
	}
	c.decl.Wait = &w
	return c.wait()
}

// withMember is doc, a JSON object, with the member name holding value
// added after its own members, which keep their order and text.
func withMember(doc []byte, name string, value []byte) ([]byte, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, doc); err != nil {
		return nil, clientError("cannot read the hub's answer: %v", err)
	}
	object := compact.Bytes()
	if len(object) < 2 || object[0] != '{' {
		return nil, clientError("the hub's answer is not a JSON object")
	}
	key, _ := json.Marshal(name)
	out := append([]byte{}, object[:len(object)-1]...)
	if len(object) > 2 {
		out = append(out, ',')
	}
	out = append(append(append(out, key...), ':'), value...)
	return append(out, '}'), nil
}

// divergedIn is the condition of --fail-on-diverged: result names a branch
// whose result is diverged, or a non-empty patches_diverged. The message
// names each of them.
func divergedIn(result []byte) (bool, string) {
	var doc struct {
		Branches []struct {
			Name   string `json:"name"`
			Result string `json:"result"`
		} `json:"branches"`
		PatchesDiverged []string `json:"patches_diverged"`
	}
	// The document is the hub's answer, printed already; one this cannot
	// read names nothing that diverged.
	_ = json.Unmarshal(result, &doc)
	var names []string
	for _, b := range doc.Branches {
		if b.Result == "diverged" {
			names = append(names, b.Name)
		}
	}
	names = append(names, doc.PatchesDiverged...)
	if len(names) == 0 {
		return false, ""
	}
	return true, "diverged from origin: " + strings.Join(names, ", ")
}

// newWorkspaceUpdateCommand builds parley workspace update.
func newWorkspaceUpdateCommand() *cobra.Command {
	update := declare(command{
		Name:        "update",
		Description: "Change a workspace's display name, description, organization or settings",
		Method:      http.MethodPatch,
		Path:        "/workspaces/:slug",
		Args:        []argSpec{slugArg},
		Auth:        authUser,
		Flags: func(fs *pflag.FlagSet) {
			for _, f := range workspaceUpdateFlags {
				fs.String(f.flag, "", f.usage)
			}
			for _, f := range workspaceUpdateFlags {
				fs.Bool(f.clear, false, "send null as the "+f.member+", which the hub resets to its default; wins over --"+f.flag)
			}
			addSettingFlag(fs)
		},
		Run: func(c *call) error {
			body, err := workspaceUpdateBody(c.cmd)
			if err != nil {
				return err
			}
			return sendWith(c, nil, body)
		},
	})
	checkUpdateLine := update.Args
	// The body is built here too, so that an update with nothing to send
	// or a --setting the parser refuses fails with the other usage errors,
	// before any setting is resolved or any request sent (ADR 02).
	update.Args = func(cmd *cobra.Command, args []string) error {
		if err := checkUpdateLine(cmd, args); err != nil {
			return err
		}
		_, err := workspaceUpdateBody(cmd)
		return err
	}
	return update
}

// listWorkspaces is the run step of parley workspace list: it sends a query
// parameter for each flag given and none for a flag not given, so the hub's
// defaults apply, and prints the page. A value the hub would refuse (a limit
// of 0, a cursor of another query) is sent as given, so that the hub's own
// error says what is wrong with it.
func listWorkspaces(c *call) error {
	fs := c.cmd.Flags()
	query := url.Values{}
	for _, name := range []string{"include-archived", "include-forks"} {
		if include, _ := fs.GetBool(name); include {
			query.Set(strings.ReplaceAll(name, "-", "_"), "true")
		}
	}
	for _, name := range []string{"parent", "limit", "cursor"} {
		if f := fs.Lookup(name); f.Changed {
			query.Set(name, f.Value.String())
		}
	}
	return sendWith(c, query, nil)
}

// workspaceUpdateBody is the body of PATCH /workspaces/:slug for cmd's
// flags: a member for each flag given, a value flag given empty sending the
// empty string, a clear flag sending null and winning over its value flag,
// and the settings of every --setting. With none of them given there is
// nothing to change, which is a usage error.
func workspaceUpdateBody(cmd *cobra.Command) (map[string]any, error) {
	fs := cmd.Flags()
	body := map[string]any{}
	for _, f := range workspaceUpdateFlags {
		if clear, _ := fs.GetBool(f.clear); clear {
			body[f.member] = nil
		} else if fs.Changed(f.flag) {
			body[f.member], _ = fs.GetString(f.flag)
		}
	}
	if err := addSettings(fs, body); err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return nil, usageError("%s needs at least one of --display-name, --description, --org, --clear-display-name, --clear-description, --clear-org and --setting", cmd.CommandPath())
	}
	return body, nil
}

// addSettingFlag registers the repeatable --setting flag on fs. It is a
// string array, not a slice: a value such as protected_branches=main,release/*
// must reach the parser whole.
func addSettingFlag(fs *pflag.FlagSet) {
	fs.StringArray(settingFlag, nil, "set a workspace setting as key=value, repeatable: an empty value sends null, true and false send booleans, protected_branches takes a comma-separated list, anything else is sent as a string")
}

// addSettings puts the settings of the --setting values on fs into body,
// parsed by ParseSettingFlags, when the flag was given.
func addSettings(fs *pflag.FlagSet, body map[string]any) error {
	if !fs.Changed(settingFlag) {
		return nil
	}
	// GetStringArray reads the values back from their text, which loses a
	// lone empty value; the slice itself keeps it.
	values := fs.Lookup(settingFlag).Value.(pflag.SliceValue).GetSlice()
	settings, err := ParseSettingFlags(values)
	if err != nil {
		return err
	}
	body["settings"] = settings
	return nil
}

// checkWorkspaceCredential refuses, as usage errors, a credential flag given
// with an empty value, --git-pat with --git-username or --git-password, and
// one of --git-username and --git-password without the other, so a
// credential the hub would refuse is never sent.
func checkWorkspaceCredential(cmd *cobra.Command) error {
	fs := cmd.Flags()
	for _, name := range []string{"git-pat", "git-username", "git-password"} {
		if value, _ := fs.GetString(name); fs.Changed(name) && value == "" {
			return usageError("%s needs a value for --%s", cmd.CommandPath(), name)
		}
	}
	pat, user, password := fs.Changed("git-pat"), fs.Changed("git-username"), fs.Changed("git-password")
	switch {
	case pat && (user || password):
		return usageError("%s takes --git-pat or --git-username with --git-password, not both", cmd.CommandPath())
	case user && !password:
		return usageError("%s needs --git-password with --git-username", cmd.CommandPath())
	case password && !user:
		return usageError("%s needs --git-username with --git-password", cmd.CommandPath())
	}
	return nil
}

// workspaceCreateBody is the body of POST /workspaces for cmd's flags: a
// member for each flag given, even with an empty value, which the hub
// judges, and none for a flag not given, which leaves the hub's default.
func workspaceCreateBody(cmd *cobra.Command) (map[string]any, error) {
	fs := cmd.Flags()
	body := map[string]any{}
	for _, f := range workspaceStringFlags {
		if fs.Changed(f.flag) {
			body[f.member], _ = fs.GetString(f.flag)
		}
	}
	if err := addSettings(fs, body); err != nil {
		return nil, err
	}
	return body, nil
}

// ParseSettingFlags is the settings document of the values of --setting
// flags, each key=value: the text is split at its first =, and the value is
// null when empty; else, for protected_branches, the list of its
// comma-separated parts; else true or false as a boolean; else the string
// itself. The last value of a key given more than once wins. A value
// without = or with an empty key is a usage error. It is the one parser of
// --setting, so every command that sets settings reads them alike.
func ParseSettingFlags(values []string) (map[string]any, error) {
	settings := make(map[string]any, len(values))
	for _, v := range values {
		key, value, ok := strings.Cut(v, "=")
		switch {
		case !ok:
			return nil, usageError("--%s %q has no =: give key=value", settingFlag, v)
		case key == "":
			return nil, usageError("--%s %q has no key before =", settingFlag, v)
		}
		switch {
		case value == "":
			settings[key] = nil
		case key == protectedBranchesSetting:
			settings[key] = strings.Split(value, ",")
		case value == "true" || value == "false":
			settings[key] = value == "true"
		default:
			settings[key] = value
		}
	}
	return settings, nil
}
