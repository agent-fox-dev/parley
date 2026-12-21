package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

// directoryArg is the optional <directory> parley fork clone clones into.
var directoryArg = argSpec{Name: "directory"}

// newForkCloneCommand builds parley fork clone: a git clone of a task fork
// whose commits are authored by the caller, as a sandbox's clone is. A plain
// git clone takes its author from the machine's git configuration, which
// may name an address the forge does not know as the caller's.
func newForkCloneCommand() *cobra.Command {
	return forkOnly(declare(command{
		Name:        "clone",
		Description: "Clone a task fork with git, with your profile as the clone's commit author and parley as its credential helper",
		Args:        []argSpec{slugArg, directoryArg},
		Auth:        authUser,
		Local:       true,
		Run:         cloneFork,
	}))
}

// cloneAnswer is what parley fork clone prints.
type cloneAnswer struct {
	Workspace string `json:"workspace"`
	Remote    string `json:"remote"`
	Directory string `json:"directory"`
	Author    struct {
		Name  string  `json:"name"`
		Email *string `json:"email"`
	} `json:"author"`
}

// cloneFork is the run step of parley fork clone. It reads the fork's git
// URL and the caller's profile before it runs git, so that a refusal of
// either leaves no directory behind; then it clones, and sets in the
// clone's own configuration the author and, for a remote over HTTP, the
// credential helper.
func cloneFork(c *call) error {
	slug := c.args[slugArg.Name]
	var fork struct {
		HubURL *string `json:"hub_url"`
	}
	if err := c.getJSON(routePath("/workspaces/:slug", c.args), &fork); err != nil {
		return err
	}
	if fork.HubURL == nil || *fork.HubURL == "" {
		return clientError("the hub gives %s no git URL: its [server].external_url is not set", slug)
	}
	var profile struct {
		Username string `json:"username"`
		FullName string `json:"full_name"`
		Email    string `json:"email"`
	}
	if err := c.getJSON("/user", &profile); err != nil {
		return err
	}

	ans := cloneAnswer{Workspace: slug, Remote: *fork.HubURL}
	ans.Author.Name = profile.FullName
	if strings.TrimSpace(ans.Author.Name) == "" {
		ans.Author.Name = profile.Username
	}
	if profile.Email != "" {
		ans.Author.Email = &profile.Email
	}
	dir := c.args[directoryArg.Name]
	if dir == "" {
		dir = slug
	}
	var err error
	if ans.Directory, err = filepath.Abs(dir); err != nil {
		return clientError("cannot resolve the directory %q: %v", dir, err)
	}

	helperKey, helper := credentialHelperConfig(ans.Remote)
	cloneArgs := []string{"clone", "--quiet", "--", ans.Remote, ans.Directory}
	if helperKey != "" {
		cloneArgs = append([]string{"-c", helperKey + "=" + helper}, cloneArgs...)
	}
	// The helper git starts for the clone answers with the settings this
	// command runs with, flags included, which git does not pass on.
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0",
		endpointURLEnv+"="+c.client.hubURL, apiKeyEnv+"="+c.client.credential)
	if err := runGit(c, env, cloneArgs...); err != nil {
		return err
	}
	config := [][2]string{{"user.name", ans.Author.Name}}
	if ans.Author.Email != nil {
		config = append(config, [2]string{"user.email", *ans.Author.Email})
	}
	if helperKey != "" {
		config = append(config, [2]string{helperKey, helper})
	}
	for _, kv := range config {
		if err := runGit(c, nil, "-C", ans.Directory, "config", "--local", "--", kv[0], kv[1]); err != nil {
			return err
		}
	}
	result, err := json.Marshal(ans)
	if err != nil {
		return clientError("cannot encode the result: %v", err)
	}
	return c.printResult(result)
}

// getJSON reads the JSON object of the route path into v.
func (c *call) getJSON(path string, v any) error {
	resp, err := c.client.request(c.ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(resp.body, v); err != nil {
		return clientError("the hub's answer to GET %s is not the JSON object expected: %v", path, err)
	}
	return nil
}

// credentialHelperConfig is the configuration key and value that make this
// program git's credential helper for the scheme, host and port of remote,
// or two empty strings for a remote that is not over HTTP. The program is
// named by its path, so that a clone works with a parley that is not on
// PATH.
func credentialHelperConfig(remote string) (key, value string) {
	u, err := url.Parse(remote)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", ""
	}
	program, err := os.Executable()
	if err != nil {
		program = "parley"
	}
	return "credential." + u.Scheme + "://" + u.Host + ".helper", "!" + shellQuote(program) + " credential-helper"
}

// shellQuote is s as one word of a POSIX shell, which runs a helper that
// starts with "!".
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// runGit runs git with args, in env when it is not nil, and turns a
// failure into a client error that holds what git wrote on stderr.
func runGit(c *call, env []string, args ...string) error {
	cmd := exec.CommandContext(c.ctx, "git", args...)
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return clientError("git %s: %v: %s", gitVerb(args), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// gitVerb is the git command args run, the first word that is no option
// and no option's value.
func gitVerb(args []string) string {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-c", "-C":
			i++
		default:
			return args[i]
		}
	}
	return ""
}
