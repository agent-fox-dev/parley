package forgetest

import (
	"fmt"
	"slices"
	"strings"

	"github.com/agent-fox-dev/aflib/issuex"
)

// TestForge is the name of a forge that importing the package registers in
// issuex, so that a test can name a registered forge other than GitHub and
// GitLab. It recognises every host and API URL that holds its name, its API
// URL on a host h is https://h/testforge/api, and it speaks GitHub's API,
// which the fake serves for it below TestForgePrefix.
const TestForge = "testforge"

func init() { Register(TestForge) }

// Register registers in issuex the forge Registration gives for name. A
// name can be registered once in a process, and the registration cannot be
// undone, so a test that registers a forge of its own gives it a name no
// other test of the process gives.
func Register(name string) { issuex.Register(Registration(name)) }

// Registration is a forge named name, which speaks GitHub's API and takes
// GitHub's operations and limits: it recognises every host and API URL that
// holds name, and its API URL on a host h is https://h/<name>/api. A test
// changes it before registering it to register a forge that differs.
func Registration(name string) issuex.Forge {
	github := gitHub()
	holds := func(s string) bool { return strings.Contains(strings.ToLower(s), name) }
	return issuex.Forge{
		Name:             issuex.ForgeType(name),
		RecognisesHost:   holds,
		RecognisesAPIURL: holds,
		DefaultAPIURL:    func(host string) string { return "https://" + host + "/" + name + "/api" },
		MaxBodyLength:    github.MaxBodyLength,
		AssigneesByName:  github.AssigneesByName,
		Operations:       github.Operations,
		New:              github.New,
	}
}

// gitHub is the registration of GitHub, which issuex makes itself.
func gitHub() issuex.Forge {
	forges := issuex.Forges()
	i := slices.IndexFunc(forges, func(f issuex.Forge) bool { return f.Name == issuex.ForgeTypeGitHub })
	if i < 0 {
		panic(fmt.Sprintf("forgetest: issuex registers no forge %q", issuex.ForgeTypeGitHub))
	}
	return forges[i]
}
