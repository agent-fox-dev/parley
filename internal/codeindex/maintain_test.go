package codeindex_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agent-fox-dev/parley/internal/codeindex"
	"github.com/agent-fox-dev/parley/internal/hubtest"
)

func TestMaintenance_QueuesWhatIsBehindAndRemovesWhatIsStray(t *testing.T) {
	t.Parallel()
	// The test runs the passes: a pass of the hub's own sweeps the
	// directory while the test makes its strays, and can take a stray's
	// first level before its second is made.
	w := newClockedWorld(t, newSeam())
	hubtest.Eventually(t, "the hub's first maintenance pass", func() bool { return w.passes.Load() >= 1 })
	first := w.addWorkspace(t, "demo", map[string]string{"a.go": "package a\n"})
	w.queue(t, "demo")
	w.run(t, "demo")
	w.reaches(t, "demo", first)
	head := w.noticed(t, "demo", map[string]string{"b.go": "package a\n"})
	w.run(t, "demo")
	built := w.reaches(t, "demo", head)

	// The record falls behind the head with no notice of it, and the
	// directory gains what belongs to no workspace and to no build.
	if _, err := w.Store.Main().Exec(`UPDATE code_index_records SET indexed_sha = ? WHERE workspace_slug = 'demo'`, first); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(w.dataDir, codeindex.DirName)
	for _, stray := range []string{filepath.Join(root, "ghost", "0123", "tree"), filepath.Join(root, "demo", "leftover", "tree")} {
		if err := os.MkdirAll(stray, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	w.maintain(t)
	w.run(t, "demo")
	rec := w.reaches(t, "demo", head)
	if !rec.BuiltAt.After(*built.BuiltAt) {
		t.Errorf("the index of demo was built at %s, want a build after the pass found it behind (%s)", rec.BuiltAt, built.BuiltAt)
	}
	w.maintain(t)
	if got := w.entries(t, ""); !slices.Equal(got, []string{"demo"}) {
		t.Errorf("the code index directory holds %q, want demo alone", got)
	}
	if got := w.entries(t, "demo"); !slices.Equal(got, []string{head}) {
		t.Errorf("the directory of demo holds %q, want the build of its head, %s, alone", got, head)
	}
}

// maintain does what the code index's maintenance task does in a pass.
func (c *clockedWorld) maintain(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := c.index.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.index.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
}
