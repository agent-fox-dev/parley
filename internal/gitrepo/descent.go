package gitrepo

import (
	"context"
	"strings"
)

// Ancestry is a commit with its parents, by their full ids.
type Ancestry struct {
	ID      string
	Parents []string
}

// Descent is the commits that head reaches, every commit before its parents,
// down to the nearest commit that head and each of commits reach, or to the
// roots when they share none: enough to tell which of commits head reaches
// and how they descend from one another. An id of commits that names no
// object of the repository is passed over. All ids are full.
func (r *Repo) Descent(ctx context.Context, head string, commits []string) ([]Ancestry, error) {
	missing, err := r.Missing(ctx, commits)
	if err != nil {
		return nil, err
	}
	gone := make(map[string]bool, len(missing))
	for _, id := range missing {
		gone[id] = true
	}
	args := []string{"merge-base", "--octopus", head}
	for _, id := range commits {
		if !gone[id] {
			args = append(args, id)
		}
	}
	out, err := r.git(ctx, args...)
	// git exits with 1, saying nothing, when the commits share no ancestor.
	if err != nil && (exitCode(err) != 1 || ctx.Err() != nil) {
		return nil, err
	}
	walk, end := []string{"rev-list", "--topo-order", "--parents", head}, strings.TrimSpace(string(out))
	if end != "" {
		walk = append(walk, "^"+end)
	}
	if out, err = r.git(ctx, walk...); err != nil {
		return nil, err
	}
	var all []Ancestry
	for line := range strings.Lines(string(out)) {
		if ids := strings.Fields(line); len(ids) > 0 {
			all = append(all, Ancestry{ID: ids[0], Parents: ids[1:]})
		}
	}
	if end != "" {
		all = append(all, Ancestry{ID: end})
	}
	return all, nil
}
