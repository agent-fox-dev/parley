package policy

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/server"
	"github.com/agent-fox-dev/parley/internal/server/timefmt"
	"github.com/agent-fox-dev/parley/internal/store"
)

// verdictBatch is how many verdicts a read takes from the store at once
// while it looks for those with an outcome, which the store does not hold.
const verdictBatch = 200

// verdictRoutes are the reads of what the agents said in a workspace and
// what became of it. Neither is in the contributor table of
// internal/access: a token bound to a task fork reads, on the fork's
// parent, the verdicts on its own changes alone.
func (c *Component) verdictRoutes() []server.Route {
	read := map[string]string{access.MarkNeed: string(access.NeedRead)}
	return []server.Route{{
		Method: http.MethodGet, Pattern: "/workspaces/:slug/verdicts", Scope: "changes:read",
		Marks: read, Handler: c.listVerdicts,
	}}
}

// agentVerdict is an entry of GET …/verdicts: what an agent said of a
// version and what became of it.
type agentVerdict struct {
	ID          string       `json:"id"`
	Change      int64        `json:"change"`
	Ref         string       `json:"ref"`
	Version     int64        `json:"version"`
	Agent       string       `json:"agent"`
	Verdict     string       `json:"verdict"`
	Question    *string      `json:"question"`
	Comment     string       `json:"comment"`
	Reviewer    *reviewer    `json:"reviewer"`
	Outcome     string       `json:"outcome"`
	OverruledBy *overruling  `json:"overruled_by"`
	CreatedAt   timefmt.Time `json:"created_at"`
}

func (v agentVerdict) position() verdictPosition {
	return verdictPosition{time.Time(v.CreatedAt).Unix(), v.ID}
}

// verdictQuery is what the verdicts of a workspace are narrowed to. where
// and args are the conditions on what the store holds, and outcomes the
// outcomes wanted, any for none.
type verdictQuery struct {
	where    []string
	args     []any
	outcomes []string
}

// readVerdictQuery reads the filters of a read of the workspace slug's
// verdicts that are among names.
func readVerdictQuery(q url.Values, slug string, names ...string) (verdictQuery, error) {
	// A copy carried to a later version is the same verdict.
	vq := verdictQuery{where: []string{`workspace_slug = ?`, `user_kind = ?`, `carried_from IS NULL`}, args: []any{slug, identity.KindAgent}}
	for _, name := range names {
		if !q.Has(name) {
			continue
		}
		switch name {
		case "agent":
			vq.keep(`username = ?`, q.Get(name))
		case "config", "model":
			vq.keep(`reviewer_`+name+` = ?`, q.Get(name))
		case "since":
			since, err := time.Parse(time.RFC3339, q.Get(name))
			if err != nil {
				return verdictQuery{}, server.InvalidRequest("since must be an RFC 3339 timestamp")
			}
			vq.keep(`created_at >= ?`, since.UnixNano())
		case "verdict":
			if err := oneOf(name, q[name], []string{verdictApprove, verdictReject, verdictNeedsPerson}); err != nil {
				return verdictQuery{}, err
			}
			vq.keep(`verdict IN (`+store.Placeholders(len(q[name]))+`)`, store.Args(q[name])...)
		case "outcome":
			if err := oneOf(name, q[name], outcomes); err != nil {
				return verdictQuery{}, err
			}
			vq.outcomes = q[name]
		}
	}
	return vq, nil
}

// keep adds a condition to q.
func (q *verdictQuery) keep(condition string, args ...any) {
	q.where, q.args = append(q.where, condition), append(q.args, args...)
}

// oneOf refuses values of the query parameter name that are not in known.
func oneOf(name string, values, known []string) error {
	for _, v := range values {
		if !slices.Contains(known, v) {
			return server.InvalidRequest(fmt.Sprintf("%s takes %s; %q is none of them", name, strings.Join(known, ", "), v))
		}
	}
	return nil
}

// listVerdicts answers GET …/verdicts: a page of what the agents said in the
// workspace, newest first.
func (c *Component) listVerdicts(w http.ResponseWriter, r *http.Request) error {
	page, err := server.ReadPage(r)
	if err != nil {
		return err
	}
	vq, err := readVerdictQuery(r.URL.Query(), server.Param(r, "slug"), "agent", "verdict", "outcome", "config", "model", "since")
	if err != nil {
		return err
	}
	var after verdictPosition
	more, err := page.After(&after)
	if err != nil {
		return err
	}
	from := &after
	if !more {
		from = nil
	}
	items, err := c.agentVerdicts(r.Context(), vq, from, page.Limit+1)
	if err != nil {
		return err
	}
	return server.WritePage(w, page, items, func(v agentVerdict) any { return v.position() })
}

// agentVerdicts are the first limit of the agents' verdicts q lets through,
// all of them for 0, after the position after, from the first for nil, with
// what became of each. They are read from one snapshot of the store, and
// what is stored about a change once, however many verdicts it has.
func (c *Component) agentVerdicts(ctx context.Context, q verdictQuery, after *verdictPosition, limit int) ([]agentVerdict, error) {
	out := []agentVerdict{}
	err := store.ReadTx(ctx, c.deps.Store.Main(), func(tx *sql.Tx) error {
		changes := map[int64]aftermath{}
		for {
			where, args := slices.Clone(q.where), slices.Clone(q.args)
			if after != nil {
				where = append(where, afterPosition)
				args = append(args, after.Seconds, after.Seconds, after.ID)
			}
			batch, err := queryVerdicts(ctx, tx, `SELECT `+verdictColumns+` FROM change_approvals WHERE `+strings.Join(where, ` AND `)+
				newestFirst+` LIMIT ?`, append(args, verdictBatch)...)
			if err != nil {
				return err
			}
			for _, v := range batch {
				a, read := changes[v.Number]
				if !read {
					if a, err = c.aftermathOf(ctx, tx, v.Workspace, v.Number); err != nil {
						return err
					}
					changes[v.Number] = a
				}
				outcome, by := a.outcomeOf(v)
				if len(q.outcomes) > 0 && !slices.Contains(q.outcomes, outcome) {
					continue
				}
				out = append(out, agentVerdict{
					ID: v.ID, Change: v.Number, Ref: a.change.Ref, Version: v.Version, Agent: v.Username, Verdict: v.Verdict,
					Question: v.Question, Comment: v.Comment, Reviewer: v.Reviewer.said(), Outcome: outcome, OverruledBy: by,
					CreatedAt: timefmt.Time(v.CreatedAt),
				})
				if limit > 0 && len(out) == limit {
					return nil
				}
			}
			if len(batch) < verdictBatch {
				return nil
			}
			last := batch[len(batch)-1]
			after = &verdictPosition{last.CreatedAt.Unix(), last.ID}
		}
	})
	return out, err
}

// aftermathOf reads through q what is stored about the change number of the
// workspace slug that tells what became of the verdicts on it.
func (c *Component) aftermathOf(ctx context.Context, q *sql.Tx, slug string, number int64) (aftermath, error) {
	var (
		a   aftermath
		err error
	)
	if a.change, err = c.deps.Changes.ReadChange(ctx, q, slug, number); err != nil {
		return aftermath{}, err
	}
	if a.versions, err = c.deps.Changes.ReadVersions(ctx, q, slug, number); err != nil {
		return aftermath{}, err
	}
	if a.verdicts, err = readVerdicts(ctx, q, slug, number, verdictFilter{}); err != nil {
		return aftermath{}, err
	}
	if a.change.State != change.StateLanded {
		return a, nil
	}
	landed, err := c.deps.LandOf(ctx, q, slug, a.change.Landed.LandID, number)
	if err != nil {
		return aftermath{}, err
	}
	a.landed = &landed
	a.reverted, err = c.deps.Changes.RevertLanded(ctx, q, slug, number)
	return a, err
}
