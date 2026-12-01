package gitrepotest_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
)

func TestOriginStallRef_RefusesAPushThatReachesGitOnlyAfterTheStallEnded(t *testing.T) {
	t.Parallel()
	o := gitrepotest.SmartOrigin(t)
	base := o.Commit("patch/a", "base")
	client := filepath.Join(t.TempDir(), "client.git")
	gitrepotest.InitBare(t, client, "main")
	gitrepotest.Git(t, client, "fetch", "--quiet", o.Dir(), "patch/a:patch/a")
	next := gitrepotest.Commit(t, client, "next", map[string]string{"README": "next\n"}, base)

	o.StallRef("refs/heads/patch/a")
	arrived := gitrepotest.HoldPushesPastStall(o)
	pushed := make(chan error, 1)
	go func() {
		_, err := gitrepotest.Run(client, "", "-c", "http.sslCAInfo="+o.CAFile(), "push", o.URL(), next+":refs/heads/patch/a")
		pushed <- err
	}()
	select {
	case <-arrived:
	case <-time.After(20 * time.Second):
		t.Fatal("the push did not reach the origin")
	}
	o.Reject("")

	select {
	case err := <-pushed:
		if err == nil {
			t.Error("the push succeeded, want origin to refuse it")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the push did not end")
	}
	if got := o.Head("patch/a"); got != base {
		t.Errorf("origin's patch/a = %.7s, want it left at %.7s", got, base)
	}
}
