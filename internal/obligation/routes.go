package obligation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/server"
	"github.com/agent-fox-dev/parley/internal/server/timefmt"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// The limits of an obligation and of how many a change takes.
const (
	maxTextChars = 2000
	maxPaths     = 50
	maxPerChange = 50
)

// hubPrefix starts the keys that are kept for the hub.
const hubPrefix = "parley."

// Routes are the component's routes. Reporting and deciding are judgements
// about the change, so they need the scope of a verdict, and read access: a
// review agent cannot write the workspace. The list and the answer are in
// the contributor table of internal/access: an agent in a task fork works
// off what its own change owes and decides nothing.
func (c *Component) Routes() []server.Route {
	const pattern = "/workspaces/:slug/changes/:number/obligations"
	read := map[string]string{access.MarkNeed: string(access.NeedRead)}
	return []server.Route{{
		Method: http.MethodPut, Pattern: pattern + "/:key", Scope: "changes:approve", Marks: read, Handler: c.putObligation,
	}, {
		Method: http.MethodGet, Pattern: pattern, Scope: "changes:read", Marks: read, Handler: c.listObligations,
	}, {
		Method: http.MethodPost, Pattern: pattern + "/:key/answer", Scope: "changes:write", Marks: read, Handler: c.answerObligation,
	}, {
		Method: http.MethodPost, Pattern: pattern + "/:key/confirm", Scope: "changes:approve", Marks: read, Handler: c.confirmObligation,
	}, {
		Method: http.MethodPost, Pattern: pattern + "/:key/dismiss", Scope: "changes:approve", Marks: read, Handler: c.dismissObligation,
	}}
}

// object is an obligation as the routes answer it.
type object struct {
	Change      int64           `json:"change"`
	Key         string          `json:"key"`
	Instruction string          `json:"instruction"`
	From        *int64          `json:"from"`
	Paths       []string        `json:"paths"`
	State       string          `json:"state"`
	Due         bool            `json:"due"`
	ReportedBy  policy.Writer   `json:"reported_by"`
	Answer      *answerObject   `json:"answer"`
	Decision    *decisionObject `json:"decision"`
	CreatedAt   timefmt.Time    `json:"created_at"`
	UpdatedAt   timefmt.Time    `json:"updated_at"`
}

type answerObject struct {
	Comment string        `json:"comment"`
	Version int64         `json:"version"`
	By      policy.Writer `json:"by"`
	At      timefmt.Time  `json:"at"`
}

type decisionObject struct {
	By     *policy.Writer `json:"by"`
	Reason *string        `json:"reason"`
	At     timefmt.Time   `json:"at"`
}

// objectOf is o as the routes answer it.
func objectOf(o stored, due bool) object {
	out := object{
		Change: o.Number, Key: o.Key, Instruction: o.Instruction, From: o.From, Paths: o.Paths, State: o.State, Due: due,
		ReportedBy: o.ReportedBy, CreatedAt: timefmt.Time(o.CreatedAt), UpdatedAt: timefmt.Time(o.UpdatedAt),
	}
	if a := o.Answer; a != nil {
		out.Answer = &answerObject{a.Comment, a.Version, a.By, timefmt.Time(a.At)}
	}
	if d := o.Decision; d != nil {
		out.Decision = &decisionObject{d.By, d.Reason, timefmt.Time(d.At)}
	}
	return out
}

// putObligation stores the obligation :key on the change and answers it,
// 201 when the key is new. The refusals come in this order: a change the
// workspace does not have, a caller who may not report, a key or a body
// that is not valid, a source that is none, an archived workspace, a closed
// change, a key of another reporter, and a change that has enough. All of
// it is read and written in one store transaction, so that the limit holds
// for reports at the same time.
func (c *Component) putObligation(w http.ResponseWriter, r *http.Request) error {
	ctx, key := r.Context(), server.Param(r, "key")
	p, _ := identity.PrincipalOf(ctx)
	found, err := c.deps.Changes.RequestedChange(r)
	if err != nil {
		return err
	}
	if err := c.mayReport(r, p); err != nil {
		return err
	}
	report, reopen, err := readReport(r, key)
	if err != nil {
		return err
	}
	status, answered := http.StatusOK, object{}
	err = c.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		from := c.sourcesOf(tx, found.WorkspaceSlug)
		if err := validSource(ctx, from, report.From, found.Number); err != nil {
			return err
		}
		ch, err := c.writable(ctx, tx, found.WorkspaceSlug, found.Number)
		if err != nil {
			return err
		}
		o, exists, err := readKey(ctx, tx, ch.WorkspaceSlug, ch.Number, key)
		if err != nil {
			return err
		}
		if exists && *o.ReportedBy.ActorID != p.User.ID {
			return server.NewError("obligation_exists", http.StatusConflict, fmt.Sprintf("%s has an obligation %q of another reporter", ch.Ref, key))
		}
		if !exists {
			n, err := undismissed(ctx, tx, ch.WorkspaceSlug, ch.Number)
			if err != nil {
				return err
			}
			if n >= maxPerChange {
				return server.NewError("too_many_obligations", http.StatusConflict,
					fmt.Sprintf("%s has %d obligations that are not dismissed and takes no more", ch.Ref, n))
			}
			status = http.StatusCreated
		}
		due, err := from.due(ctx, report)
		if err != nil {
			return err
		}
		if !exists || reopen || !sameContent(o, report) {
			now := c.deps.Now().UTC()
			if !exists {
				o.CreatedAt = now
			}
			o.Workspace, o.Number, o.Key = ch.WorkspaceSlug, ch.Number, key
			o.Instruction, o.From, o.Paths = report.Instruction, report.From, report.Paths
			o.State, o.Answer, o.Decision, o.DueTold, o.UpdatedAt = stateOpen, nil, nil, due, now
			o.ReportedBy, o.ByAgent = policy.WriterOf(p), p.User.Kind == identity.KindAgent
			if err := c.store(ctx, tx, ch, o, due, &p); err != nil {
				return err
			}
			if err := c.deps.Reevaluate(ctx, tx, ch.WorkspaceSlug, ch.Number); err != nil {
				return err
			}
		}
		answered = objectOf(o, due)
		return nil
	})
	if err != nil {
		return err
	}
	server.WriteJSON(w, status, answered)
	return nil
}

// mayReport refuses the caller p of r unless they own the workspace or are
// an agent assigned to it. The admin token is neither: an obligation has a
// reporter, who decides on the answer.
func (c *Component) mayReport(r *http.Request, p identity.Principal) error {
	if d, _ := access.DecisionOf(r); p.User != nil && d.Level == access.LevelOwner {
		return nil
	}
	if p.User != nil && p.User.Kind == identity.KindAgent {
		assigned, err := access.StoreAssignments(c.deps.Store.Main()).Assigned(r.Context(), p.User.ID, server.Param(r, "slug"))
		if err != nil || assigned {
			return err
		}
	}
	return server.Forbidden("only the workspace's owner and the agents assigned to it report an obligation")
}

// readReport reads the body of a report under key.
func readReport(r *http.Request, key string) (o stored, reopen bool, err error) {
	if policy.ValidCheckName(key) != nil {
		return o, false, server.InvalidRequest(fmt.Sprintf("key %q must have the form of a check name: 1 to 63 of a-z, 0-9, '_', '.' and '-', starting with a letter or digit", key))
	}
	if strings.HasPrefix(key, hubPrefix) {
		return o, false, server.InvalidRequest(fmt.Sprintf("key %q starts with %s, which is kept for the hub", key, hubPrefix))
	}
	body, err := readBody(r, "instruction", "from", "paths", "reopen")
	if err != nil {
		return o, false, err
	}
	if o.Instruction, err = text(body, "instruction"); err != nil {
		return o, false, err
	}
	if raw, given := body["from"]; given && !server.IsNull(raw) {
		if json.Unmarshal(raw, &o.From) != nil || *o.From <= 0 {
			return o, false, server.InvalidRequest("from must be the number of a change")
		}
	}
	o.Paths = []string{}
	if raw, given := body["paths"]; given {
		if json.Unmarshal(raw, &o.Paths) != nil || o.Paths == nil || len(o.Paths) > maxPaths {
			return o, false, server.InvalidRequest(fmt.Sprintf("paths must be a list of at most %d globs", maxPaths))
		}
		for i, glob := range o.Paths {
			if fault := policy.GlobFault(glob); fault != "" {
				return o, false, server.InvalidRequest(fmt.Sprintf("paths[%d] %s", i, fault))
			}
		}
	}
	if raw, given := body["reopen"]; given && (server.IsNull(raw) || json.Unmarshal(raw, &reopen) != nil) {
		return o, false, server.InvalidRequest("reopen must be true or false")
	}
	return o, reopen, nil
}

// readBody decodes the body of r and refuses a member that is none of
// names, so that a mistyped one is not taken for an absent one.
func readBody(r *http.Request, names ...string) (map[string]json.RawMessage, error) {
	var body map[string]json.RawMessage
	if err := server.DecodeJSON(r, &body); err != nil {
		return nil, err
	}
	for name := range body {
		if !slices.Contains(names, name) {
			return nil, server.InvalidRequest(fmt.Sprintf("unknown member %q; the body has %s", name, strings.Join(names, ", ")))
		}
	}
	return body, nil
}

// text is the member name of body, which must be a string of 1 to
// maxTextChars characters.
func text(body map[string]json.RawMessage, name string) (string, error) {
	s, ok := server.JSONString(body[name])
	if n := utf8.RuneCountInString(s); !ok || n == 0 || n > maxTextChars {
		return "", server.InvalidRequest(fmt.Sprintf("%s must be a string of 1 to %d characters", name, maxTextChars))
	}
	return s, nil
}

// validSource refuses a source from, nil for none, of an obligation on the
// change number that is that change, no change of the workspace or an
// abandoned one.
func validSource(ctx context.Context, s *sources, from *int64, number int64) error {
	switch {
	case from == nil:
		return nil
	case *from == number:
		return server.InvalidRequest("from names the change itself")
	}
	state, err := s.state(ctx, *from)
	if errors.Is(err, change.ErrChangeNotFound) {
		return server.InvalidRequest(fmt.Sprintf("from names %d, which is no change of the workspace", *from))
	}
	if err == nil && state == change.StateAbandoned {
		return server.InvalidRequest(fmt.Sprintf("from names %s, which is abandoned", change.Ref(s.slug, *from)))
	}
	return err
}

// writable is the change number of the workspace slug, read in tx, which
// must be a draft or open in a workspace that is not archived.
func (c *Component) writable(ctx context.Context, tx *sql.Tx, slug string, number int64) (change.Change, error) {
	ws, found, err := workspace.BySlug(ctx, tx, slug)
	switch {
	case err != nil:
		return change.Change{}, err
	case !found:
		return change.Change{}, change.ErrChangeNotFound
	case ws.Status == workspace.StatusArchived:
		return change.Change{}, server.WorkspaceArchived(fmt.Sprintf("workspace %q is archived", slug))
	}
	ch, err := c.deps.Changes.ReadChange(ctx, tx, slug, number)
	if err != nil {
		return change.Change{}, err
	}
	if ch.State != change.StateDraft && ch.State != change.StateOpen {
		return change.Change{}, server.NewError("change_closed", http.StatusConflict, fmt.Sprintf("%s is %s and its obligations stay as they are", ch.Ref, ch.State))
	}
	return ch, nil
}

// listObligations answers the obligations of the change by key, those in
// one of the states of the parameter state, and those that are due or are
// not, with the parameter due.
func (c *Component) listObligations(w http.ResponseWriter, r *http.Request) error {
	page, err := server.ReadPage(r)
	if err != nil {
		return err
	}
	ctx, query := r.Context(), r.URL.Query()
	ch, err := c.deps.Changes.RequestedChange(r)
	if err != nil {
		return err
	}
	wanted := query["state"]
	for _, state := range wanted {
		if !slices.Contains(states, state) {
			return server.InvalidRequest(fmt.Sprintf("state takes %s; %q is none of them", strings.Join(states, ", "), state))
		}
	}
	wantDue, err := server.BoolParam(query, "due", false)
	if err != nil {
		return err
	}
	var after string
	if _, err := page.After(&after); err != nil {
		return err
	}
	q := c.deps.Store.Main()
	all, err := read(ctx, q, ch.WorkspaceSlug, ch.Number)
	if err != nil {
		return err
	}
	from, items := c.sourcesOf(q, ch.WorkspaceSlug), []object{}
	for _, o := range all[sort.Search(len(all), func(i int) bool { return all[i].Key > after }):] {
		if len(wanted) > 0 && !slices.Contains(wanted, o.State) {
			continue
		}
		due, err := from.due(ctx, o)
		if err != nil {
			return err
		}
		if !query.Has("due") || due == wantDue {
			items = append(items, objectOf(o, due))
		}
	}
	return server.WritePage(w, page, items, func(o object) any { return o.Key })
}
