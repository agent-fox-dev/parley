package gitrepo_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/parley/internal/gitrepo"
	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
)

func TestNewCommitsAndChangedPaths_ReadTheObjectsOfAQuarantine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo, _, _, c3 := threeCommits(t)
	// A fork of the repository holds its new objects alone, as a quarantine
	// does: it reads the repository's through its alternates.
	quarantine := newFork(t, repo.Dir())
	stream := "commit refs/heads/q\ncommitter P <p@example.invalid> now\ndata 0\nfrom " + c3 + "\nM 100644 inline src/q.go\ndata 1\nq\n" +
		"commit refs/heads/q\ncommitter P <p@example.invalid> now\ndata 0\nM 100644 inline docs/b.md\ndata 1\nb\nM 100644 inline docs/a.md\ndata 1\na\n"
	if _, err := gitrepotest.Run(quarantine, stream, "fast-import", "--quiet", "--date-format=now"); err != nil {
		t.Fatal(err)
	}
	c5 := gitrepotest.Git(t, quarantine, "rev-parse", "q")
	c4 := gitrepotest.Git(t, quarantine, "rev-parse", "q~1")

	if _, err := repo.NewCommits(ctx, []string{c5}, ""); err == nil {
		t.Error("the repository alone listed commits it holds no objects of")
	}
	view, err := gitrepo.Git{Env: []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(quarantine, "objects")}}.Open(ctx, repo.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := view.NewCommits(ctx, []string{c5}, ""); err != nil || !slices.Equal(got, []string{c4, c5}) {
		t.Errorf("NewCommits = %v, %v, want [%s %s] oldest first", got, err, c4, c5)
	}
	for _, tc := range []struct {
		commit string
		want   []string
	}{
		{c4, []string{"src/q.go"}},
		{c5, []string{"docs/a.md", "docs/b.md"}},
	} {
		if got, err := view.ChangedPaths(ctx, tc.commit); err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("ChangedPaths(%.7s) = %v, %v, want %s", tc.commit, got, err, strings.Join(tc.want, " "))
		}
	}
}

// pathsHistory is a repository whose main holds a root commit, an empty
// commit, a rename, a merge that brings a file of side, a deletion and a
// merge that keeps main's tree, with paths that hold spaces and non-ASCII
// characters. ids lists the commits oldest first, side's among them.
func pathsHistory(t *testing.T) (repo *gitrepo.Repo, ids []string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "paths.git")
	gitrepotest.InitBare(t, dir, "main")
	var stream strings.Builder
	commit := func(branch, msg string, lines ...string) {
		fmt.Fprintf(&stream, "commit refs/heads/%s\nmark :%d\ncommitter P <p@example.invalid> now\ndata %d\n%s\n", branch, len(ids)+1, len(msg), msg)
		for _, l := range lines {
			stream.WriteString(l + "\n")
		}
		stream.WriteString("\n")
		ids = append(ids, msg)
	}
	commit("main", "root", "M 100644 inline a b.txt", "data 1", "a", "M 100644 inline ü/x.md", "data 1", "x", "M 100644 inline keep.txt", "data 1", "k")
	commit("side", "side", "from :1", "M 100644 inline side file.txt", "data 1", "s")
	commit("main", "empty", "from :1")
	commit("main", "rename", "from :3", "R ü/x.md moved é.md")
	commit("main", "merge", "from :4", "merge :2", "M 100644 inline side file.txt", "data 1", "s")
	commit("main", "delete", "from :5", "D a b.txt")
	commit("main", "ours", "from :6", "merge :2")
	if _, err := gitrepotest.Run(dir, stream.String(), "fast-import", "--quiet", "--date-format=now"); err != nil {
		t.Fatal(err)
	}
	bySubject := map[string]string{}
	for line := range strings.Lines(gitrepotest.Git(t, dir, "log", "--all", "--format=%s %H")) {
		subject, id, _ := strings.Cut(strings.TrimSpace(line), " ")
		bySubject[subject] = id
	}
	for i, msg := range ids {
		ids[i] = bySubject[msg]
	}
	repo, err := gitrepo.Git{}.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return repo, ids
}

func TestChangedPathsOf_ListsWhatChangedPathsListsForEachCommit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo, ids := pathsHistory(t)
	// Every commit once, then a commit again out of order: the answer
	// follows the order asked.
	commits := append(slices.Clone(ids), ids[0])
	got, err := repo.ChangedPathsOf(ctx, commits)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(commits) {
		t.Fatalf("ChangedPathsOf answered for %d commits, want %d", len(got), len(commits))
	}
	for i, c := range commits {
		want, err := repo.ChangedPaths(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got[i], want) {
			t.Errorf("ChangedPathsOf for %.7s = %q, ChangedPaths = %q", c, got[i], want)
		}
	}
	// The history holds what makes the comparison worth it.
	for _, tc := range []struct {
		at   int
		want []string
	}{
		{0, []string{"a b.txt", "keep.txt", "ü/x.md"}},
		{2, nil},
		{3, []string{"moved é.md", "ü/x.md"}},
		{4, []string{"side file.txt"}},
		{5, []string{"a b.txt"}},
		{6, nil},
	} {
		if !slices.Equal(got[tc.at], tc.want) {
			t.Errorf("ChangedPathsOf for commit %d = %q, want %q", tc.at, got[tc.at], tc.want)
		}
	}
	if got, err := repo.ChangedPathsOf(ctx, []string{ids[0], strings.Repeat("0", len(ids[0]))}); err == nil {
		t.Errorf("ChangedPathsOf with a missing commit = %q, want an error", got)
	}
}
