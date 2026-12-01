package forge_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/agent-fox-dev/parley/internal/forge"
	"github.com/agent-fox-dev/parley/internal/forge/forgetest"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// The fake GitLab's project acme/widgets, as its path is sent.
const glWidgets = forgetest.GitLabPrefix + "/projects/acme%2Fwidgets"

// listRoute is a forge list route as the paging tests call it: its path
// below /api/v1/workspaces/<slug>, what puts n entries in the collection
// it reads on the fake GitHub's acme/widgets or the fake GitLab's, the
// member that tells the items it answers apart, and that member's value for
// the entry seed puts at index i.
type listRoute struct {
	path string
	seed func(w *world, kind forge.ForgeKind, n int)
	id   string
	idOf func(i int) string
}

// numbered is the id of the entry at index i of a collection numbered from 1.
func numbered(i int) string { return fmt.Sprint(i + 1) }

// named is the idOf of a collection whose entries are named prefix<i>.
func named(prefix string) func(int) string {
	return func(i int) string { return fmt.Sprintf("%s%d", prefix, i) }
}

// listRoutes are the forge's list routes. A route that pages a forge
// collection is a row here.
var listRoutes = []listRoute{
	{"/issues", func(w *world, kind forge.ForgeKind, n int) {
		issues := make([]any, n)
		for i := range issues {
			if kind == forge.KindGitLab {
				issues[i] = gitlabIssue(i+1, "Issue", nil)
			} else {
				issues[i] = githubIssue(i+1, "Issue", nil)
			}
		}
		if kind == forge.KindGitLab {
			w.fake.SetList(glWidgets+"/issues", issues...)
		} else {
			w.fake.SetList(ghRepo+"/issues", issues...)
		}
	}, "number", numbered},
	{"/issues/1/comments", func(w *world, kind forge.ForgeKind, n int) {
		comments := make([]any, n)
		for i := range comments {
			if kind == forge.KindGitLab {
				comments[i] = gitlabNote(i+1, "note", false)
			} else {
				comments[i] = githubComment(i+1, "comment")
			}
		}
		if kind == forge.KindGitLab {
			w.fake.SetList(glWidgets+"/issues/1/notes", comments...)
		} else {
			w.fake.SetList(ghRepo+"/issues/1/comments", comments...)
		}
	}, "id", numbered},
	{"/pulls/1/files", func(w *world, kind forge.ForgeKind, n int) {
		files := make([]any, n)
		for i := range files {
			files[i] = map[string]any{"filename": fmt.Sprintf("f%d", i), "new_path": fmt.Sprintf("f%d", i), "status": "modified"}
		}
		if kind == forge.KindGitLab {
			w.fake.SetList(glWidgets+"/merge_requests/1/diffs", files...)
		} else {
			w.fake.SetList(ghRepo+"/pulls/1/files", files...)
		}
	}, "filename", named("f")},
	{"/pulls/1/checks", func(w *world, kind forge.ForgeKind, n int) {
		runs := make([]any, n)
		for i := range runs {
			runs[i] = map[string]any{"name": fmt.Sprintf("c%d", i), "status": "queued"}
		}
		if kind == forge.KindGitLab {
			w.fake.SetList(glWidgets+"/merge_requests/1/pipelines", map[string]any{"id": 7})
			w.fake.SetList(glWidgets+"/pipelines/7/jobs", runs...)
		} else {
			w.fake.SetObject(ghRepo+"/pulls/1", githubPull(1, nil))
			w.fake.SetListIn(ghRepo+"/commits/"+headSHA+"/check-runs", "check_runs", runs...)
		}
	}, "name", named("c")},
	{"/pulls/1/reviews", func(w *world, kind forge.ForgeKind, n int) {
		reviews := make([]any, n)
		for i := range reviews {
			if kind == forge.KindGitLab {
				reviews[i] = gitlabNote(i+1, fmt.Sprintf("r%d", i), false)
			} else {
				reviews[i] = map[string]any{"user": map[string]any{"login": "kim"}, "state": "COMMENTED", "body": fmt.Sprintf("r%d", i)}
			}
		}
		if kind == forge.KindGitLab {
			w.fake.SetObject(glWidgets+"/merge_requests/1/approvals", map[string]any{"approved_by": []any{}})
			w.fake.SetList(glWidgets+"/merge_requests/1/notes", reviews...)
		} else {
			w.fake.SetList(ghRepo+"/pulls/1/reviews", reviews...)
		}
	}, "body", named("r")},
}

func TestForgeList(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	widgets := new("https://github.com/acme/widgets.git")
	w.addWorkspace(t, workspace.Workspace{Slug: "gh", GitURL: widgets, Settings: w.github()})
	w.addWorkspace(t, workspace.Workspace{Slug: "gl", GitURL: new("https://gitlab.example.com/acme/widgets.git"), Settings: w.gitlab()})
	w.addWorkspace(t, workspace.Workspace{Slug: "carry", Mode: workspace.ModeCarryPatch, GitURL: widgets,
		UpstreamURL: new("https://github.com/up/proj.git"), Settings: w.github(forge.SettingUpstreamAPIURL, w.fake.GitHubURL())})
	slugs := map[forge.ForgeKind]string{forge.KindGitHub: "gh", forge.KindGitLab: "gl"}

	t.Run("pages by the forge's next link with the cursor's page size", func(t *testing.T) {
		for _, route := range listRoutes {
			for kind, slug := range slugs {
				name := slug + route.path
				asked := func(perPage, page string) {
					t.Helper()
					if q := w.lastQuery(t); q.Get("per_page") != perPage || q.Get("page") != page {
						t.Errorf("%s: the forge was asked for per_page=%s&page=%s, want per_page=%s&page=%s",
							name, q.Get("per_page"), q.Get("page"), perPage, page)
					}
				}
				route.seed(w, kind, 5)
				var pages []list
				for i, query := range []string{"limit=2", "cursor=%s", "limit=2&cursor=%s"} {
					if i > 0 {
						if pages[i-1].NextCursor == nil {
							t.Fatalf("%s: page %d has next_cursor null, want a cursor", name, i)
						}
						query = fmt.Sprintf(query, url.QueryEscape(*pages[i-1].NextCursor))
					}
					l, _ := w.list(t, slug, withQuery(route.path, query))
					asked("2", fmt.Sprint(i+1))
					pages = append(pages, l)
				}
				if p := pages[2]; len(pages[0].Items) != 2 || len(pages[1].Items) != 2 || len(p.Items) != 1 || p.NextCursor != nil {
					t.Errorf("%s: pages of %d, %d and %d items, the last with next_cursor %v, want 2, 2 and 1 and null",
						name, len(pages[0].Items), len(pages[1].Items), len(p.Items), p.NextCursor)
				}
				var got, want []string
				for _, p := range pages {
					for _, item := range p.Items {
						got = append(got, fmt.Sprint(item[route.id]))
					}
				}
				for i := range 5 {
					want = append(want, route.idOf(i))
				}
				if !slices.Equal(got, want) {
					t.Errorf("%s: the pages hold the entries %v, want the forge's %v in its order", name, got, want)
				}

				w.list(t, slug, route.path)
				asked("50", "1")

				route.seed(w, kind, 0)
				l, _ := w.list(t, slug, route.path)
				if len(l.Items) != 0 || l.NextCursor != nil {
					t.Errorf("%s of an empty collection = %v with next_cursor %v, want [] and null", name, l.Items, l.NextCursor)
				}
			}
		}
	})

	t.Run("reads one forge page of at most a hundred entries", func(t *testing.T) {
		// A limit repeated with the cursor reads the next page of the
		// same size, over a hundred too: it is the size the cursor has.
		for _, c := range []struct{ entries, limit, items, rest int }{{3, 2, 2, 1}, {150, 150, 100, 50}} {
			for _, route := range listRoutes {
				for kind, slug := range slugs {
					route.seed(w, kind, c.entries)
					l, _ := w.list(t, slug, fmt.Sprintf("%s?limit=%d", route.path, c.limit))
					if q := w.lastQuery(t); len(l.Items) != c.items || l.NextCursor == nil || q.Get("per_page") != fmt.Sprint(c.items) {
						t.Errorf("%s%s?limit=%d of %d entries: %d items with next_cursor %v after per_page=%s, want %d with a cursor after per_page=%d",
							slug, route.path, c.limit, c.entries, len(l.Items), l.NextCursor, q.Get("per_page"), c.items, c.items)
						continue
					}
					status, body, _ := w.get(t, slug, fmt.Sprintf("%s?limit=%d&cursor=%s", route.path, c.limit, url.QueryEscape(*l.NextCursor)), w.Token)
					var next list
					if status != http.StatusOK || json.Unmarshal(body, &next) != nil {
						t.Errorf("%s%s?limit=%d with its cursor = %d %.300s, want 200", slug, route.path, c.limit, status, body)
						continue
					}
					if q := w.lastQuery(t); len(next.Items) != c.rest || next.NextCursor != nil || q.Get("per_page") != fmt.Sprint(c.items) || q.Get("page") != "2" {
						t.Errorf("%s%s?limit=%d with its cursor: %d items with next_cursor %v after per_page=%s&page=%s, want %d and null after per_page=%d&page=2",
							slug, route.path, c.limit, len(next.Items), next.NextCursor, q.Get("per_page"), q.Get("page"), c.rest, c.items)
					}
				}
			}
		}
	})

	t.Run("refuses a limit out of bounds or a cursor of another query or page size", func(t *testing.T) {
		for _, route := range listRoutes[:2] {
			route.seed(w, forge.KindGitHub, 5)
		}
		for kind := range slugs {
			listRoutes[3].seed(w, kind, 5)
		}
		first, _ := w.list(t, "carry", "/issues?limit=2&state=open")
		comments, _ := w.list(t, "carry", "/issues/1/comments?limit=2")
		ghChecks, _ := w.list(t, "gh", "/pulls/1/checks?limit=2")
		glChecks, _ := w.list(t, "gl", "/pulls/1/checks?limit=2")
		if first.NextCursor == nil || comments.NextCursor == nil || ghChecks.NextCursor == nil || glChecks.NextCursor == nil {
			t.Fatal("a first page of two of a list of five has next_cursor null")
		}
		c := url.QueryEscape(*first.NextCursor)
		if _, sent := w.list(t, "carry", "/issues?state=open&cursor="+c); sent != 1 {
			t.Fatalf("the cursor's own query sent %d forge requests, want 1", sent)
		}
		// A position withAnchor makes is one issuex reads when its anchor is
		// one issuex accepts.
		for _, a := range []struct{ slug, cursor, anchor string }{{"gh", *ghChecks.NextCursor, headSHA}, {"gl", *glChecks.NextCursor, "7"}} {
			w.list(t, a.slug, "/pulls/1/checks?cursor="+withAnchor(t, a.cursor, a.anchor))
		}
		const (
			limitOut = "limit must be an integer from 1 to 200"
			refused  = "cursor is malformed or belongs to another query"
			sizeTwo  = "limit must be left out or equal the cursor's page size, 2"
		)
		at := forgePosition(t, *first.NextCursor)
		cases := []struct{ name, slug, path, message string }{
			{"limit 0", "carry", "/issues?limit=0", limitOut},
			{"limit 201", "carry", "/issues?limit=201", limitOut},
			{"limit x", "carry", "/issues?limit=x", limitOut},
			{"a cursor that does not decode", "carry", "/issues?cursor=not-a-cursor", refused},
			{"another route", "carry", "/issues/1/comments?cursor=" + c, refused},
			{"another number", "carry", "/issues/2/comments?cursor=" + url.QueryEscape(*comments.NextCursor), refused},
			{"another workspace", "gh", "/issues?state=open&cursor=" + c, refused},
			{"another filter", "carry", "/issues?state=closed&cursor=" + c, refused},
			{"another target", "carry", "/issues?state=open&target=upstream&cursor=" + c, refused},
			{"another page size", "carry", "/issues?limit=3&state=open&cursor=" + c, sizeTwo},
			{"a limit over a hundred with a page size under it", "carry", "/issues?limit=150&state=open&cursor=" + c, sizeTwo},
			{"a page size out of bounds", "carry", "/issues?state=open&cursor=" +
				withPosition(t, *first.NextCursor, fmt.Sprintf(`{"at":%q,"size":0}`, at)), refused},
			{"a page size over a hundred", "carry", "/issues?state=open&cursor=" +
				withPosition(t, *first.NextCursor, fmt.Sprintf(`{"at":%q,"size":101}`, at)), refused},
			{"a position the hub did not issue", "carry", "/issues?state=open&cursor=" +
				withPosition(t, *first.NextCursor, `{"page":2,"size":2,"phase":"notes","anchor":".."}`), refused},
			{"one byte of the forge's position changed", "carry", "/issues?state=open&cursor=" + withChangedForgePosition(t, *first.NextCursor), refused},
			{"a GitHub check run anchor that is no commit", "gh", "/pulls/1/checks?cursor=" + withAnchor(t, *ghChecks.NextCursor, "../../../user"), refused},
			{"a GitLab check run anchor that is no pipeline", "gl", "/pulls/1/checks?cursor=" + withAnchor(t, *glChecks.NextCursor, "7/../8"), refused},
		}
		for _, c := range cases {
			status, body, sent := w.get(t, c.slug, c.path, w.Token)
			if status != http.StatusBadRequest || sent != 0 {
				t.Errorf("%s: GET %s%s = %d %s after %d forge requests, want 400 invalid_request after none",
					c.name, c.slug, c.path, status, body, sent)
			} else if e := errorOf(t, body); e.Type != "invalid_request" || e.Message != c.message {
				t.Errorf("%s: GET %s%s = %s %q, want invalid_request %q", c.name, c.slug, c.path, e.Type, e.Message, c.message)
			}
		}
	})
}

// withPosition is the cursor c holding the position pos in place of its
// own, escaped for a query.
func withPosition(t *testing.T, c, pos string) string {
	t.Helper()
	doc, err := base64.RawURLEncoding.DecodeString(c)
	var members map[string]json.RawMessage
	if err != nil || json.Unmarshal(doc, &members) != nil {
		t.Fatalf("the cursor %q does not decode", c)
	}
	members["p"] = json.RawMessage(pos)
	doc, _ = json.Marshal(members)
	return url.QueryEscape(base64.RawURLEncoding.EncodeToString(doc))
}

// forgePosition is the issuex position the hub's cursor c carries.
func forgePosition(t *testing.T, c string) string {
	t.Helper()
	doc, err := base64.RawURLEncoding.DecodeString(c)
	var cursor struct {
		P forge.Position `json:"p"`
	}
	if err != nil || json.Unmarshal(doc, &cursor) != nil || cursor.P.At == "" {
		t.Fatalf("the cursor %q carries no forge position", c)
	}
	return cursor.P.At
}

// withAnchor is the cursor c whose issuex position names anchor as the
// commit or pipeline its check runs are read from, digested anew so that
// it is a position as issuex encodes one, escaped for a query.
func withAnchor(t *testing.T, c, anchor string) string {
	t.Helper()
	// An issuex position is its JSON followed by the first 8 bytes of the
	// JSON's SHA-256, base64url without padding.
	raw, err := base64.RawURLEncoding.DecodeString(forgePosition(t, c))
	var pos map[string]any
	if err != nil || len(raw) <= 8 || json.Unmarshal(raw[:len(raw)-8], &pos) != nil {
		t.Fatalf("the forge position of the cursor %q does not decode", c)
	}
	pos["x"] = anchor
	doc, _ := json.Marshal(pos)
	sum := sha256.Sum256(doc)
	at := base64.RawURLEncoding.EncodeToString(append(doc, sum[:8]...))
	return withPosition(t, c, fmt.Sprintf(`{"at":%q,"size":2}`, at))
}

// withChangedForgePosition is the cursor c with one byte of the forge's
// position it carries changed, escaped for a query.
func withChangedForgePosition(t *testing.T, c string) string {
	t.Helper()
	doc, err := base64.RawURLEncoding.DecodeString(c)
	var members map[string]json.RawMessage
	var pos map[string]any
	if err != nil || json.Unmarshal(doc, &members) != nil || json.Unmarshal(members["p"], &pos) != nil {
		t.Fatalf("the cursor %q does not decode", c)
	}
	at, _ := pos["at"].(string)
	if len(at) < 2 {
		t.Errorf("the cursor %q carries no forge position", c)
		return url.QueryEscape(c)
	}
	b := []byte(at)
	if i := len(b) / 2; b[i] == 'A' {
		b[i] = 'B'
	} else {
		b[i] = 'A'
	}
	pos["at"] = string(b)
	changed, _ := json.Marshal(pos)
	return withPosition(t, c, string(changed))
}
