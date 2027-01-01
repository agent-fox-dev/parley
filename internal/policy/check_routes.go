package policy

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"unicode/utf8"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/server"
)

// The limits of a check report: summary and url in Unicode code points,
// details in bytes of its JSON text as received.
const (
	maxSummaryChars = 2000
	maxURLChars     = 2048
	maxDetailsBytes = 16384
)

// eventCheck is the type of the event a check report records.
const eventCheck = "parley.change.check"

// checkRoutes are the routes of the check results. Reporting one needs the
// scope checks:write, which no other scope implies, so that a runner's
// token can do nothing else, and write access to the workspace. The
// pattern is not in the contributor table of internal/access, so that a
// token bound to a task fork cannot report on the fork's parent a result
// for the work it pushed. Listing them needs changes:read and read
// access; the list is in the contributor table, and the handler confines
// it to the fork's own changes.
func (c *Component) checkRoutes() []server.Route {
	return []server.Route{{
		Method: http.MethodPut, Pattern: "/workspaces/:slug/changes/:number/checks/:name", Scope: "checks:write",
		Marks: map[string]string{access.MarkNeed: string(access.NeedWrite)}, Handler: c.putCheck,
	}, {
		Method: http.MethodGet, Pattern: "/workspaces/:slug/changes/:number/checks", Scope: "changes:read",
		Marks: map[string]string{access.MarkNeed: string(access.NeedRead)}, Handler: c.getChecks,
	}}
}

// getChecks answers the results that apply to the change's current
// version, or to the version the query names, by the same rule for every
// version: one per check name, ordered by name, in pages of the list
// envelope. A result carried from an earlier version shows the version it
// was reported on. The refusals are those of the list of verdicts.
func (c *Component) getChecks(w http.ResponseWriter, r *http.Request) error {
	page, err := server.ReadPage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	ch, err := c.readableChange(ctx, r)
	if err != nil {
		return err
	}
	version, err := queriedVersion(r, ch)
	if err != nil {
		return err
	}
	if version == 0 {
		version = ch.Version
	}
	var after checkPosition
	more, err := page.After(&after)
	if err != nil {
		return err
	}
	items, err := c.listChecks(ctx, c.deps.Store.Main(), ch, version)
	if err != nil {
		return err
	}
	// The list is computed whole, since which result applies to a name
	// depends on every version it reaches, so the page is cut from it.
	if more {
		items = items[min(len(items), sort.Search(len(items), func(i int) bool { return items[i].Name > after.Name })):]
	}
	return server.WritePage(w, page, items, func(r checkResult) any { return checkPosition{r.Name} })
}

// CheckReport is what a runner reports of a check, wherever it reports it:
// URL and Details are nil when the report has none.
type CheckReport struct {
	Status, Summary string
	URL             *string
	Details         json.RawMessage
}

// ValidCheckName refuses with 400 invalid_request a name no policy document
// may require, so that no result is stored that nothing could count.
func ValidCheckName(name string) error {
	if checkName.MatchString(name) {
		return nil
	}
	return server.InvalidRequest(fmt.Sprintf("check name %q must be 1 to 63 of a-z, 0-9, '_', '.' and '-', starting with a letter or digit", name))
}

// putCheck stores the result of the check :name on a version of the change
// and answers it, 200 for a first report as for one that replaces the last.
// The refusals come in this order: a change the workspace does not have, a
// name or a body that is not valid, an archived workspace, a closed change
// and a version the change does not have. The admin token may report; it is
// named as the reporter with no user. The result, the landing it
// re-evaluates and its event are written in one store transaction, so that
// a failure of any of them writes none.
func (c *Component) putCheck(w http.ResponseWriter, r *http.Request) error {
	ctx, slug, name := r.Context(), server.Param(r, "slug"), server.Param(r, "name")
	found, err := c.existingChange(ctx, r)
	if err != nil {
		return err
	}
	if err := ValidCheckName(name); err != nil {
		return err
	}
	var body map[string]json.RawMessage
	if err := server.DecodeJSON(r, &body); err != nil {
		return err
	}
	req, err := ReadCheckReport(body, "version")
	if err != nil {
		return err
	}
	version, err := optionalVersion(body)
	if err != nil {
		return err
	}
	p, ok := identity.PrincipalOf(ctx)
	if !ok {
		return errors.New("a check report was reached without a caller")
	}
	by := WriterOf(p)
	var res checkResult
	err = c.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		ch, err := c.writableChange(ctx, tx, slug, found.Number)
		if err != nil {
			return err
		}
		s := storedCheck{
			Workspace: slug, Number: ch.Number, Version: version, Name: name, Status: req.Status,
			Summary: req.Summary, URL: req.URL, Details: req.Details, By: by, UpdatedAt: c.deps.Now(),
		}
		if s.Version == 0 {
			s.Version = ch.Version
		}
		if s.Version > ch.Version {
			return server.NotFound(fmt.Sprintf("%s has no version %d", ch.Ref, s.Version))
		}
		if err := upsertCheck(ctx, tx, s); err != nil {
			return err
		}
		if _, _, err := c.ReevaluateIn(ctx, tx, slug, ch.Number); err != nil {
			return err
		}
		res = checkOf(s)
		_, err = c.deps.Events.Emit(ctx, tx, event.Input{
			Type: eventCheck, Workspace: &slug, ActorType: by.ActorType, ActorID: by.ActorID,
			ResourceType: "change", ResourceID: strconv.FormatInt(ch.Number, 10),
			Metadata: map[string]any{"version": s.Version, "name": name, "status": s.Status,
				"number": ch.Number, "ref": ch.Ref},
		})
		return err
	})
	if err != nil {
		return err
	}
	server.WriteJSON(w, http.StatusOK, res)
	return nil
}

// ReadCheckReport reads the members of a check report, refusing with 400
// invalid_request a member other than status, summary, url, details and the
// one that says what the result is for, where, which the caller reads; a
// status other than pending, passed and failed, a summary that is not a
// string of at most maxSummaryChars code points, a url that is not an
// absolute http or https URL of at most maxURLChars, and details that is not
// a JSON object of at most maxDetailsBytes as received.
func ReadCheckReport(body map[string]json.RawMessage, where string) (CheckReport, error) {
	var req CheckReport
	for name := range body {
		switch name {
		case "status", "summary", "url", "details", where:
		default:
			return req, server.InvalidRequest(fmt.Sprintf("unknown member %q; a check report has status, summary, url, details and %s", name, where))
		}
	}
	if json.Unmarshal(body["status"], &req.Status) != nil ||
		(req.Status != CheckPending && req.Status != CheckPassed && req.Status != CheckFailed) {
		return req, server.InvalidRequest("status must be pending, passed or failed")
	}
	var err error
	if req.Summary, err = optionalText(body, "summary", maxSummaryChars); err != nil {
		return req, err
	}
	if raw, given := body["url"]; given {
		if json.Unmarshal(raw, &req.URL) != nil || req.URL == nil || !webURL(*req.URL) {
			return req, server.InvalidRequest(fmt.Sprintf("url must be an absolute http or https URL of at most %d characters", maxURLChars))
		}
	}
	if raw, given := body["details"]; given {
		// The member's bytes are its text as the request holds it, so the
		// limit is on what the runner sent, not on a re-encoding.
		if len(raw) == 0 || raw[0] != '{' || len(raw) > maxDetailsBytes {
			return req, server.InvalidRequest(fmt.Sprintf("details must be a JSON object of at most %d bytes", maxDetailsBytes))
		}
		req.Details = raw
	}
	return req, nil
}

// webURL reports whether s is an absolute http or https URL with a host, of
// at most maxURLChars characters.
func webURL(s string) bool {
	if utf8.RuneCountInString(s) > maxURLChars {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
