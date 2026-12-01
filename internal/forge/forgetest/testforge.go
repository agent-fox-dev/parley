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
// which the fake serves for it below TestForgePrefix. Its rules are its own
// (see Registration), and it supports every operation but listing the
// reviews of a pull request and opening one, so that what depends on a
// forge's registration is seen on a forge that is neither GitHub nor GitLab.
const TestForge = "testforge"

func init() { Register(TestForge, issuex.OperationListReviews, issuex.OperationCreatePullRequest) }

// Register registers in issuex the forge Registration gives for name and
// lacks. A name can be registered once in a process, and the registration
// cannot be undone, so a test that registers a forge of its own gives it a
// name no other test of the process gives.
func Register(name string, lacks ...issuex.Operation) { issuex.Register(Registration(name, lacks...)) }

// maxBodyLength is the longest text, in code points, a forge of Registration
// takes: far below GitHub's and GitLab's, so that a test can tell which
// limit holds.
const maxBodyLength = 1000

// Registration is a forge named name, which speaks GitHub's API and supports
// every operation of issuex but those in lacks. It recognises every host and
// API URL that holds name, and its API URL on a host h is
// https://h/<name>/api. Its rules are not GitHub's: it takes a text of at
// most 1,000 code points and does not take assignees by name. A test
// changes it before registering it to register a forge that differs.
func Registration(name string, lacks ...issuex.Operation) issuex.Forge {
	github := gitHub()
	holds := func(s string) bool { return strings.Contains(strings.ToLower(s), name) }
	return issuex.Forge{
		Name:             issuex.ForgeType(name),
		RecognisesHost:   holds,
		RecognisesAPIURL: holds,
		DefaultAPIURL:    func(host string) string { return "https://" + host + "/" + name + "/api" },
		MaxBodyLength:    maxBodyLength,
		AssigneesByName:  false,
		Operations:       slices.DeleteFunc(github.Operations, func(op issuex.Operation) bool { return slices.Contains(lacks, op) }),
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
