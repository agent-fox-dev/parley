package branchhealth_test

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/branchhealth"
	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/store"
)

func TestStatesStep_KeepsWhatWasFoundInAnExistingStore(t *testing.T) {
	t.Parallel()
	ctx, dir := context.Background(), t.TempDir()
	opts := store.Options{DatabasePath: filepath.Join(dir, "parley.db"), WorkspaceRoot: filepath.Join(dir, "workspaces")}
	st, err := store.Open(ctx, opts, []store.Step{branchhealth.SchemaStep})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Main().ExecContext(ctx, `INSERT INTO branch_states (workspace_slug, branch, rule, state, since, checks, last_green, first_red, suspects) VALUES
	('api', 'main', 'good', 'green', 1, '["build"]', NULL, NULL, '[]'),
	('api', 'main', 'bad', 'red', 2, '["build"]', 'c1', 'c2', '[7,8]'),
	('api', 'main', 'never', 'red', 3, '["lint"]', NULL, 'c1', '[]')`); err != nil {
		t.Fatal(err)
	}
	st.Close()

	if st, err = store.Open(ctx, opts, []store.Step{branchhealth.SchemaStep, branchhealth.StatesStep}); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	got, err := (&branchhealth.Component{}).RedBranches(ctx, st.Main(), "api", "")
	want := []policy.RedBranch{
		{Branch: "main", Rule: "bad", Since: time.Unix(0, 2).UTC(), Checks: []policy.BrokenCheck{{Check: "build", LastGreen: new("c1"), FirstRed: "c2", Suspects: []int64{7, 8}}}},
		{Branch: "main", Rule: "never", Since: time.Unix(0, 3).UTC(), Checks: []policy.BrokenCheck{{Check: "lint", FirstRed: "c1", Suspects: []int64{}}}},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("the red branches are %+v, %v; want %+v", got, err, want)
	}
}
