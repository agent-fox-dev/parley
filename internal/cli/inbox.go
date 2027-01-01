package cli

import (
	"strings"

	"github.com/spf13/cobra"
)

// inboxRoles are the roles the inbox addresses a reason to its reader in.
var inboxRoles = []string{"author", "reviewer", "approver", "owner", "reporter"}

// newInboxCommand builds parley inbox: the changes that wait for the
// caller, and for what. It names no workspace, because the hub answers every
// workspace the credential reaches.
func newInboxCommand() *cobra.Command {
	return scmRead{
		command: command{
			Name:        "inbox",
			Description: "List the changes in which you have to act, and why, the longest-waiting version first",
			Path:        "/user/inbox",
		},
		query: []queryFlag{
			{name: "as", param: "as", kind: listFlag, oneOf: inboxRoles, usage: "only what is asked of you in this role: " + strings.Join(inboxRoles, ", ") + "; repeatable"},
			{name: "workspace", param: "workspace", usage: "only the changes of this workspace"},
			{name: "session", param: "session_id", usage: "only the changes of the agent session with this id"},
			{name: "now", param: "now", kind: switchFlag, sends: "true", usage: "only the changes whose next move is yours already"},
			limitFlag, cursorFlag,
		},
	}.build()
}
