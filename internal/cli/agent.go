package cli

import (
	"net/http"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// agentArg is the <username> argument: the username of an agent, one the
// caller manages in parley agent and any agent in parley workspace agent.
var agentArg = argSpec{Name: "username", Required: true}

// newAgentCommand builds parley agent: the agents the caller manages and
// their tokens. The hub takes these routes from an API key or the admin
// token and from no personal access token.
func newAgentCommand() *cobra.Command {
	return group("agent", "Create, read and delete the agents you manage, and mint and revoke their tokens",
		declare(command{
			Name:        "create",
			Description: "Create an agent that you manage",
			Method:      http.MethodPost,
			Path:        "/user/agents",
			Args:        []argSpec{agentArg},
			Auth:        authUser,
			Flags: func(fs *pflag.FlagSet) {
				fs.String("full-name", "", "the agent's full name; sent only when given")
			},
			Run: func(c *call) error {
				body := map[string]string{"username": c.args[agentArg.Name]}
				// An absent --full-name leaves the member out, so the hub's
				// own default applies.
				if fs := c.cmd.Flags(); fs.Changed("full-name") {
					body["full_name"], _ = fs.GetString("full-name")
				}
				return sendWith(c, nil, body)
			},
		}),
		declare(command{
			Name:        "list",
			Description: "List the agents you manage, newest first",
			Method:      http.MethodGet,
			Path:        "/user/agents",
			Auth:        authUser,
		}),
		declare(command{
			Name:        "show",
			Description: "Show one of the agents you manage",
			Method:      http.MethodGet,
			Path:        "/user/agents/:username",
			Args:        []argSpec{agentArg},
			Auth:        authUser,
		}),
		declare(command{
			Name:        "delete",
			Description: "Delete one of the agents you manage, with its tokens",
			Method:      http.MethodDelete,
			Path:        "/user/agents/:username",
			Args:        []argSpec{agentArg},
			Auth:        authUser,
		}),
		newAgentTokenCommand(),
	)
}

// newAgentTokenCommand builds parley agent token: the personal access tokens
// of one agent. A token of an agent is bound to no workspace, so create has
// the flags of parley tokens create without --workspace.
func newAgentTokenCommand() *cobra.Command {
	return group("token", "Mint, list and revoke the tokens of an agent you manage",
		declare(command{
			Name:        "create",
			Description: "Mint a token for an agent you manage; it can hold only read scopes and changes:approve",
			Method:      http.MethodPost,
			Path:        "/user/agents/:username/tokens",
			Args:        []argSpec{agentArg},
			Auth:        authUser,
			ShowsOnce:   true,
			Flags:       newTokenFlags,
			Run:         func(c *call) error { return sendWith(c, nil, newTokenBody(c.cmd.Flags())) },
		}),
		declare(command{
			Name:        "list",
			Description: "List the tokens of an agent you manage, newest first",
			Method:      http.MethodGet,
			Path:        "/user/agents/:username/tokens",
			Args:        []argSpec{agentArg},
			Auth:        authUser,
		}),
		declare(command{
			Name:        "revoke",
			Description: "Revoke a token of an agent you manage",
			Method:      http.MethodDelete,
			Path:        "/user/agents/:username/tokens/:token_id",
			Args:        []argSpec{agentArg, tokenIDArg},
			Auth:        authUser,
		}),
	)
}
