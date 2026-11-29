package access

import (
	"context"
	"fmt"
)

// ReadableSet is the set of workspaces a caller can read, which the
// cross-workspace reads (the workspace list, events, audit) filter by, so
// that they never show a workspace that would answer 404. A workspace is in
// it exactly when the caller's level on it is not LevelNone.
type ReadableSet struct {
	// All marks the admin token's set, which holds every workspace at
	// LevelAdmin.
	All bool
	// Entries are the caller's level on each workspace of the set, by slug;
	// empty when All is set.
	Entries map[string]Level
}

// Contains reports whether the set holds the workspace slug. The admin
// token's set holds every slug.
func (s ReadableSet) Contains(slug string) bool {
	return s.Level(slug) != LevelNone
}

// Level is the caller's level on the workspace slug: LevelAdmin for every
// slug in the admin token's set, otherwise its entry, and LevelNone for a
// slug the set does not hold.
func (s ReadableSet) Level(slug string) Level {
	if s.All {
		return LevelAdmin
	}
	return s.Entries[slug]
}

// Readable builds the readable set of the caller c. The admin token's is
// the set of all workspaces. A user's holds, each once and in every status,
// the workspaces they own, the forks of the repositories they own, and the
// workspaces, forks included, of the active orgs they are a member of, and
// the repositories they are assigned to with their forks, each at the level
// Level resolves for it; those at LevelNone, such as a fork
// whose owner has no level on its parent, are left out. A caller who is
// neither gets the empty set. A bound PAT's is its user's set cut down to
// the workspaces its binding covers; see CoveredSet. A failed read returns
// the error and the empty set, never part of one.
func (s *Service) Readable(ctx context.Context, c Caller) (ReadableSet, error) {
	if c.Admin {
		return ReadableSet{All: true}, nil
	}
	if c.Workspace != "" {
		return s.boundReadable(ctx, c)
	}
	if c.UserID == "" {
		return ReadableSet{}, nil
	}
	orgs, err := s.deps.Memberships.ActiveOrgIDs(ctx, c.UserID)
	if err != nil {
		return ReadableSet{}, fmt.Errorf("read the active orgs of the caller: %w", err)
	}
	recs, err := s.deps.Records.OwnedOrIn(ctx, c.UserID, orgs)
	if err != nil {
		return ReadableSet{}, err
	}
	var owned []string
	for _, rec := range recs {
		if rec.Kind == KindRepository && rec.OwnerID == c.UserID {
			owned = append(owned, rec.Slug)
		}
	}
	collected := make(map[string]Record, len(recs))
	for _, rec := range recs {
		collected[rec.Slug] = rec
	}
	assigned, err := s.assignedRepositories(ctx, c.UserID, collected)
	if err != nil {
		return ReadableSet{}, err
	}
	// The forks of a repository in one of the user's orgs are in recs, by
	// their org; those of the others are read by their parent.
	parents := owned
	for slug, rec := range assigned {
		if _, held := collected[slug]; !held {
			collected[slug] = rec
			parents = append(parents, slug)
		}
	}
	forks, err := s.deps.Records.ForksOf(ctx, parents)
	if err != nil {
		return ReadableSet{}, err
	}
	for _, rec := range forks {
		collected[rec.Slug] = rec
	}
	levels := userLevels{
		userID: c.UserID,
		orgs:   func(context.Context) ([]string, error) { return orgs, nil },
		// The assignments were read once, above.
		assigned: func(_ context.Context, slug string) (bool, error) {
			_, ok := assigned[slug]
			return ok, nil
		},
		// Every repository the user has a level on is collected, because
		// they own it, it is in one of their active orgs or they are
		// assigned to it. A parent that
		// is not collected is one the user has no level on, which the
		// resolver answers as it answers a parent with no record: no level
		// on the fork. So no record is read twice.
		parent: func(_ context.Context, slug string) (Record, bool, error) {
			rec, ok := collected[slug]
			return rec, ok, nil
		},
	}
	entries := make(map[string]Level, len(collected))
	for slug, rec := range collected {
		level, err := levels.on(ctx, rec)
		if err != nil {
			return ReadableSet{}, err
		}
		if level != LevelNone {
			entries[slug] = level
		}
	}
	return ReadableSet{Entries: entries}, nil
}

// assignedRepositories returns the records, by slug, of the repositories
// the user userID is assigned to, taking from held those it holds and
// reading the others one by one, since an agent is assigned to a handful. A
// slug whose record is gone or is no repository is left out: an assignment
// to it grants nothing.
func (s *Service) assignedRepositories(ctx context.Context, userID string, held map[string]Record) (map[string]Record, error) {
	if s.deps.Assignments == nil {
		return nil, nil
	}
	slugs, err := s.deps.Assignments.AssignedSlugs(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("read the assignments of the caller: %w", err)
	}
	assigned := make(map[string]Record, len(slugs))
	for _, slug := range slugs {
		rec, found := held[slug]
		if !found {
			if rec, found, err = s.deps.Records.Record(ctx, slug); err != nil {
				return nil, err
			}
		}
		if found && rec.Kind == KindRepository {
			assigned[slug] = rec
		}
	}
	return assigned, nil
}
