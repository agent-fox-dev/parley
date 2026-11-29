package policy

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
)

// eventReviewRequested is the type of the event that tells an agent a
// version of a change waits for its verdict.
const eventReviewRequested = "parley.change.review_requested"

// waitingAgent is a username a landing waits for, with the rules of the
// requirements in which its entry is pending, in the landing's order.
type waitingAgent struct {
	Username string
	Rules    []string
}

// waitingAgents are the usernames whose entry of agents is pending in a
// requirement of the landing l, in the order the landing first names them.
// The landing's status is not read: a blocked or ready landing may still
// list pending entries, and what they mean is the caller's to decide.
func waitingAgents(l change.Landing) ([]waitingAgent, error) {
	var out []waitingAgent
	at := map[string]int{}
	for _, raw := range l.Requirements {
		var req Requirement
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("decode a requirement of the landing: %w", err)
		}
		for _, a := range req.Agents {
			if a.Status != agentPending {
				continue
			}
			i, seen := at[a.Username]
			if !seen {
				i, at[a.Username] = len(out), len(out)
				out = append(out, waitingAgent{Username: a.Username})
			}
			out[i].Rules = append(out[i].Rules, req.Rule)
		}
	}
	return out, nil
}

// requestReviews writes, in tx, the transaction that stored the landing of
// the change ch, read after that store, one parley.change.review_requested
// event for each agent the landing waits for that was not yet asked for
// the change's current version, and records that it was. It writes nothing
// unless the change is open, its landing pending and its target a
// repository: a draft, a blocked or ready landing and a closed change wait
// for nobody, and a task fork has no policy.
//
// An entry is asked only while its username names an agent assigned to the
// target workspace, as the evidence resolves it (assignedAgent): any other
// names nobody who could read the change. The record is by the agent's
// user id and not read from the event log, so that an agent is asked once
// for a version past the log's retention, and an agent created later under
// a deleted agent's username is asked for itself. The event is the hub's
// act, with no actor id and no session, whoever caused the store.
//
// The error of the record and of the event is returned unchanged, so that
// the landing is not stored without the request it owes.
func (c *Component) requestReviews(ctx context.Context, tx *sql.Tx, ch change.Change) error {
	if ch.State != change.StateOpen || ch.Landing.Status != change.LandingPending {
		return nil
	}
	waiting, err := waitingAgents(ch.Landing)
	if err != nil || len(waiting) == 0 {
		return err
	}
	w, found, err := c.deps.Workspaces.Workspace(ctx, tx, ch.WorkspaceSlug)
	if err != nil || (found && w.Kind == access.KindFork) {
		return err
	}
	slug := ch.WorkspaceSlug
	for _, a := range waiting {
		id, assigned, err := assignedAgent(ctx, tx, slug, a.Username)
		if err != nil {
			return err
		}
		if !assigned {
			continue
		}
		// Write transactions run one at a time, so the conflict clause is
		// the whole check that the agent was asked for this version.
		res, err := tx.ExecContext(ctx, `INSERT INTO change_review_requests (workspace_slug, number, version, agent_id, requested_at)
VALUES (?, ?, ?, ?, ?) ON CONFLICT (workspace_slug, number, version, agent_id) DO NOTHING`,
			slug, ch.Number, ch.Version, id, c.deps.Now().UnixNano())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			if err != nil {
				return err
			}
			continue
		}
		if _, err := c.deps.Events.Emit(ctx, tx, event.Input{
			Type: eventReviewRequested, Workspace: &slug, ActorType: event.ActorSystem,
			ResourceType: "change", ResourceID: strconv.FormatInt(ch.Number, 10),
			Metadata: map[string]any{"number": ch.Number, "ref": ch.Ref, "version": ch.Version, "head_sha": ch.HeadSHA,
				"agent": a.Username, "agent_id": id, "rules": a.Rules},
		}); err != nil {
			return err
		}
	}
	return nil
}

// LandingObserver returns the observer of the landings the change
// component stores itself, from the landing evaluator: for a new version,
// an opened draft, a retarget. It asks the agents such a landing waits for
// (requestReviews), as a re-evaluation of the policy's own does after it
// stores one.
func (c *Component) LandingObserver() change.LandingObserver { return reviewRequester{c} }

// reviewRequester asks the agents a landing the change component stored
// waits for.
type reviewRequester struct{ c *Component }

func (o reviewRequester) LandingStored(ctx context.Context, tx *sql.Tx, ch change.Change) error {
	return o.c.requestReviews(ctx, tx, ch)
}
