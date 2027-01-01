package gitrepo_test

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/parley/internal/gitrepo"
	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
)

func TestDescent_ListsTheCommitsDownToWhatTheGivenOnesShare(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gitrepotest.InitBare(t, dir, "main")
	on := func(branch, from, file string) string {
		t.Helper()
		return gitrepotest.CommitOn(t, dir, branch, from, file, map[string]string{file: file})
	}
	c1 := on("main", "", "1")
	c2 := on("main", c1, "2")
	side := on("side", c2, "s")
	c3 := on("main", c2, "3")
	merge := gitrepotest.CommitOn(t, dir, "main", c3, "m", nil, "merge "+side)
	stray := on("stray", "", "x")
	repo, err := (gitrepo.Git{}).Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		head    string
		commits []string
		want    []string
	}{
		{"the head alone", c3, []string{c3}, []string{c3}},
		{"an ancestor", c3, []string{c2}, []string{c3, c2}},
		{"both sides of a merge", merge, []string{c3, side}, []string{merge, c3, side, c2}},
		{"a commit that head does not reach", c3, []string{side}, []string{c3, c2}},
		{"a commit that shares no ancestor", c3, []string{stray}, []string{c3, c2, c1}},
		{"a commit that is not there", c3, []string{strings.Repeat("0", 40), c2}, []string{c3, c2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := repo.Descent(context.Background(), tc.head, tc.commits)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for i, c := range got {
				ids = append(ids, c.ID)
				for _, p := range c.Parents {
					if slices.Contains(ids, p) {
						t.Errorf("%s comes after its parent %s", c.ID, p)
					}
				}
				if c.ID == merge && !reflect.DeepEqual(got[i].Parents, []string{c3, side}) {
					t.Errorf("the merge has the parents %v, want %v", got[i].Parents, []string{c3, side})
				}
			}
			slices.Sort(ids)
			want := slices.Sorted(slices.Values(tc.want))
			if !slices.Equal(ids, want) {
				t.Errorf("the commits are %v, want %v", ids, want)
			}
		})
	}
}
