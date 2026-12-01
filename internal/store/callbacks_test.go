package store_test

import (
	"slices"
	"testing"

	"github.com/agent-fox-dev/parley/internal/store"
)

func TestRegistry_AllIsASnapshotInOrderOfAdding(t *testing.T) {
	t.Parallel()
	var r store.Registry[string]
	if got := r.All(); len(got) != 0 {
		t.Fatalf("All of an empty registry = %q, want none", got)
	}
	r.Add("a")
	r.Add("b")
	snapshot := r.All()
	snapshot[0] = "changed"
	r.Add("c")
	if want := []string{"changed", "b"}; !slices.Equal(snapshot, want) {
		t.Errorf("snapshot after a later Add = %q, want %q", snapshot, want)
	}
	if got, want := r.All(), []string{"a", "b", "c"}; !slices.Equal(got, want) {
		t.Errorf("All = %q, want %q", got, want)
	}
}
