package obligation

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/server"
)

// EventObligation is the event of every obligation that is reported, moves
// to another state or becomes due.
const EventObligation = "parley.change.obligation"

// step is what one of the routes that move an obligation does with it.
type step struct {
	// member is the text the body must have, "" for a route without one.
	member string
	// author says that the caller must be one who may edit the change; else
	// it must be one who may decide on the obligation.
	author bool
	// from are the states it moves an obligation out of, and refusal the
	// error_type for the others.
	from    []string
	refusal string
	// apply moves o, which is on a change whose current version is version.
	apply func(o *stored, text string, version int64, by policy.Writer, at time.Time)
}

// answerObligation records what the author's side did.
func (c *Component) answerObligation(w http.ResponseWriter, r *http.Request) error {
	return c.move(w, r, step{member: "comment", author: true, from: []string{stateOpen, stateAnswered}, refusal: "obligation_decided",
		apply: func(o *stored, text string, version int64, by policy.Writer, at time.Time) {
			o.State, o.Answer = stateAnswered, &answer{Comment: text, Version: version, By: by, At: at}
		}})
}

// confirmObligation records that the answer is enough.
func (c *Component) confirmObligation(w http.ResponseWriter, r *http.Request) error {
	return c.move(w, r, step{from: []string{stateAnswered}, refusal: "obligation_not_answered",
		apply: func(o *stored, _ string, _ int64, by policy.Writer, at time.Time) {
			o.State, o.Decision = stateConfirmed, &decision{By: &by, At: at}
		}})
}

// dismissObligation records that the obligation does not apply.
func (c *Component) dismissObligation(w http.ResponseWriter, r *http.Request) error {
	return c.move(w, r, step{member: "reason", from: []string{stateOpen, stateAnswered}, refusal: "obligation_decided",
		apply: func(o *stored, text string, _ int64, by policy.Writer, at time.Time) {
			o.State, o.Decision = stateDismissed, &decision{By: &by, Reason: &text, At: at}
		}})
}

// move applies s to the obligation the request names and answers it. The
// refusals come in this order: a change the workspace does not have, for an
// answer a caller who may not edit it, a body that is not valid, an
// archived workspace, a closed change, a key that names no obligation, for
// a decision a caller who may not decide, and a state s does not move. What
// is stored, its event and the landing evaluated again are written in one
// store transaction.
func (c *Component) move(w http.ResponseWriter, r *http.Request, s step) error {
	ctx, key := r.Context(), server.Param(r, "key")
	p, _ := identity.PrincipalOf(ctx)
	found, err := c.deps.Changes.RequestedChange(r)
	if err != nil {
		return err
	}
	if s.author {
		if err := change.AuthorizeModify(r, found); err != nil {
			return err
		}
	}
	var said string
	if s.member != "" {
		body, err := readBody(r, s.member)
		if err != nil {
			return err
		}
		if said, err = text(body, s.member); err != nil {
			return err
		}
	}
	var answered object
	err = c.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		ch, err := c.writable(ctx, tx, found.WorkspaceSlug, found.Number)
		if err != nil {
			return err
		}
		o, exists, err := readKey(ctx, tx, ch.WorkspaceSlug, ch.Number, key)
		if err != nil {
			return err
		}
		if !exists {
			return server.NewError("obligation_not_found", http.StatusNotFound, fmt.Sprintf("%s has no obligation %q", ch.Ref, key))
		}
		if !s.author {
			if err := c.mayDecide(ctx, tx, r, p, ch, o); err != nil {
				return err
			}
		}
		if !o.in(s.from...) {
			return server.NewError(s.refusal, http.StatusConflict, fmt.Sprintf("the obligation %q of %s is %s", key, ch.Ref, o.State))
		}
		due, err := c.sourcesOf(tx, ch.WorkspaceSlug).due(ctx, o)
		if err != nil {
			return err
		}
		o.UpdatedAt = c.deps.Now().UTC()
		s.apply(&o, said, ch.Version, policy.WriterOf(p), o.UpdatedAt)
		if err := c.store(ctx, tx, ch, o, due, &p); err != nil {
			return err
		}
		if err := c.deps.Reevaluate(ctx, tx, ch.WorkspaceSlug, ch.Number); err != nil {
			return err
		}
		answered = objectOf(o, due)
		return nil
	})
	if err != nil {
		return err
	}
	server.WriteJSON(w, http.StatusOK, answered)
	return nil
}

// mayDecide refuses the caller p of r the decision on o unless they
// reported it or own the workspace, and did not write the code it is about:
// a credential that created a version of the change does not say that the
// change is good enough.
func (c *Component) mayDecide(ctx context.Context, tx *sql.Tx, r *http.Request, p identity.Principal, ch change.Change, o stored) error {
	d, _ := access.DecisionOf(r)
	if p.User == nil || d.Level != access.LevelOwner && *o.ReportedBy.ActorID != p.User.ID {
		return server.Forbidden("only the obligation's reporter and the workspace's owner decide on it")
	}
	versions, err := c.deps.Changes.ReadVersions(ctx, tx, ch.WorkspaceSlug, ch.Number)
	if err != nil {
		return err
	}
	if policy.CreatedVersion(versions, ch.Version, p.User.ID, change.CallerOf(p).Credential) {
		return server.Forbidden(fmt.Sprintf("the credential created a version of %s, and who wrote the change does not decide on its obligations", ch.Ref))
	}
	return nil
}

// store writes o, an obligation on ch, and its event in tx. The event does
// not have the text of the instruction, the answer or the reason. by is who
// wrote it, nil for the hub.
func (c *Component) store(ctx context.Context, tx *sql.Tx, ch change.Change, o stored, due bool, by *identity.Principal) error {
	if err := write(ctx, tx, o); err != nil {
		return err
	}
	in := event.Input{
		Type: EventObligation, Workspace: &ch.WorkspaceSlug, ActorType: event.ActorSystem,
		ResourceType: "change", ResourceID: strconv.FormatInt(ch.Number, 10),
		Metadata: map[string]any{"number": ch.Number, "ref": ch.Ref, "version": ch.Version, "key": o.Key, "state": o.State, "due": due, "from": o.From},
	}
	if by != nil {
		w := policy.WriterOf(*by)
		in.ActorType, in.ActorID = w.ActorType, w.ActorID
	}
	_, err := c.deps.Events.Emit(ctx, tx, in)
	return err
}
