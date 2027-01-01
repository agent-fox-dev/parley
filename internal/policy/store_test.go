package policy_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/store"
)

// openStore opens a store with nothing but the schema of the policy
// component.
func openStore(t *testing.T) *store.Store {
	t.Helper()
	return openStoreIn(t, t.TempDir(), policy.SchemaStep, policy.ReviewStep, policy.ReviewRequestsStep, policy.EscalationStep, policy.ReviewerStep,
		identity.SchemaStep, identity.PersonalOrgStep, identity.AgentUsersStep, policy.VerdictKindStep)
}

// openStoreIn opens the store of the directory dir with steps.
func openStoreIn(t *testing.T, dir string, steps ...store.Step) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), store.Options{
		DatabasePath: filepath.Join(dir, "parley.db"), WorkspaceRoot: filepath.Join(dir, "workspaces"),
	}, steps)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestEscalationStep_KeepsTheVerdictsGivenBefore(t *testing.T) {
	dir := t.TempDir()
	// rows is the verdicts s holds, each as one line.
	rows := func(s *store.Store) []string {
		t.Helper()
		rs, err := s.Main().Query(`SELECT concat_ws(' ', id, workspace_slug, number, version, user_id, username, credential_type,
	credential_id, verdict, comment, carried_from, created_at) FROM change_approvals ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []string
		for rs.Next() {
			var row string
			if err := rs.Scan(&row); err != nil {
				t.Fatal(err)
			}
			out = append(out, row)
		}
		return out
	}
	const insert = `INSERT INTO change_approvals (id, workspace_slug, number, version, user_id, username, credential_type,
	credential_id, verdict, comment, carried_from, created_at) VALUES (?, 'api', 1, ?, 'u1', 'dana', 'pat', 't1', ?, 'why', ?, 7)`
	before := openStoreIn(t, dir, policy.SchemaStep, policy.ReviewStep, policy.ReviewRequestsStep)
	for _, v := range [][]any{{"a", 1, "approve", nil}, {"b", 2, "reject", 1}} {
		if _, err := before.Main().Exec(insert, v...); err != nil {
			t.Fatal(err)
		}
	}
	want := rows(before)
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}

	after := openStoreIn(t, dir, policy.SchemaStep, policy.ReviewStep, policy.ReviewRequestsStep, policy.EscalationStep)
	if got := rows(after); len(got) != 2 || !reflect.DeepEqual(got, want) {
		t.Errorf("the verdicts after the step are %q, want %q", got, want)
	}
	if _, err := after.Main().Exec(insert, "c", 1, "approve", nil); err == nil {
		t.Error("a second verdict of the user on the version is stored, want the unique key kept")
	}
	if _, err := after.Main().Exec(`INSERT INTO change_answers (approval_id, question_id) VALUES ('a', 'gone')`); err == nil {
		t.Error("an answer to a verdict that is not there is stored, want it refused")
	}
}

func TestVerdictKindStep_TakesTheKindFromTheUsersThatExist(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	steps := []store.Step{identity.SchemaStep, identity.PersonalOrgStep, identity.AgentUsersStep,
		policy.SchemaStep, policy.ReviewStep, policy.ReviewRequestsStep, policy.EscalationStep, policy.ReviewerStep}
	before := openStoreIn(t, dir, steps...)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := before.Main().Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const user = `INSERT INTO users (id, username, email, role, status, provider, provider_id, created_at, updated_at, kind, managed_by)
VALUES (?, ?, ?, 'user', 'active', 'local', ?, 0, 0, ?, ?)`
	exec(user, "u1", "dana", "dana@example", "u1", "person", nil)
	exec(user, "a1", "sec", "sec@example", "a1", "agent", "u1")
	for i, v := range [][]any{{"u1", "approve", nil}, {"a1", "reject", nil}, {"gone", "approve", nil}, {"gone", "needs_person", "May it?"}} {
		exec(`INSERT INTO change_approvals (id, workspace_slug, number, version, user_id, username, credential_type, credential_id,
	verdict, comment, created_at, question) VALUES (?, 'api', 1, ?, ?, 'name', 'pat', 't1', ?, '', 7, ?)`, fmt.Sprint("v", i), i+1, v[0], v[1], v[2])
	}
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}

	rows, err := openStoreIn(t, dir, append(steps, policy.VerdictKindStep)...).Main().Query(
		`SELECT COALESCE(user_kind, 'unknown') FROM change_approvals ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			t.Fatal(err)
		}
		got = append(got, kind)
	}
	if want := []string{"person", "agent", "unknown", "agent"}; !slices.Equal(got, want) {
		t.Errorf("the kinds of a person's, an agent's and two deleted users' verdicts are %v, want %v", got, want)
	}
}

func TestWorkspaceDeleted_DropsThePolicyAndEvidenceOfTheWorkspaceOnly(t *testing.T) {
	s, ctx, at := openStore(t), context.Background(), time.Now()
	by := policy.Writer{ActorType: "admin_token"}
	err := s.Tx(ctx, func(tx *sql.Tx) error {
		for _, slug := range []string{"api", "web"} {
			for n := int64(1); n <= 2; n++ {
				rev := policy.Revision{Number: n, Document: policy.NeverSet, UpdatedAt: &at, UpdatedBy: &by}
				if err := policy.InsertRevision(ctx, tx, slug, rev); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO change_approvals (id, workspace_slug, number, version, user_id,
	username, credential_type, credential_id, verdict, comment, created_at) VALUES (?, ?, 1, ?, 'u1', 'dana', 'pat', 't1', 'approve', '', 0)`,
					fmt.Sprintf("%s-%d", slug, n), slug, n); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO change_checks (workspace_slug, number, version, name, status, summary,
	actor_type, updated_at) VALUES (?, 1, ?, 'test', 'passed', '', 'admin_token', 0)`, slug, n); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO change_review_requests (workspace_slug, number, version, agent_id,
	requested_at) VALUES (?, 1, ?, 'a1', 0)`, slug, n); err != nil {
					return err
				}
			}
		}
		return (&policy.Component{}).WorkspaceDeleted(ctx, tx, "api")
	})
	if err != nil {
		t.Fatal(err)
	}
	for slug, want := range map[string]int64{"api": 0, "web": 2} {
		rev, err := policy.CurrentRevision(ctx, s.Main(), slug)
		if err != nil || rev.Number != want {
			t.Errorf("current revision of %s = %d, %v; want %d", slug, rev.Number, err, want)
		}
		if _, found, err := policy.RevisionAt(ctx, s.Main(), slug, 1); err != nil || found != (want > 0) {
			t.Errorf("revision 1 of %s found = %v, %v; want %v", slug, found, err, want > 0)
		}
		for _, table := range []string{"change_approvals", "change_checks", "change_review_requests"} {
			var n int64
			if err := s.Main().QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE workspace_slug = ?`, slug).Scan(&n); err != nil || n != want {
				t.Errorf("rows of %s in %s = %d, %v; want %d", slug, table, n, err, want)
			}
		}
	}
}

func TestReplace_KeepsTheFiftyHighestRevisions(t *testing.T) {
	s, ctx, at := openStore(t), context.Background(), time.Now()
	by := policy.Writer{ActorType: "admin_token"}
	for slug, times := range map[string]int{"api": 52, "web": 50} {
		for i := range times {
			err := s.Tx(ctx, func(tx *sql.Tx) error {
				rev, err := policy.Replace(ctx, tx, slug, policy.NeverSet, nil, by, at)
				if err == nil && rev.Number != int64(i+1) {
					err = errors.New("unexpected revision number")
				}
				return err
			})
			if err != nil {
				t.Fatalf("replacement %d of %s: %v", i+1, slug, err)
			}
		}
	}
	for slug, kept := range map[string][2]int64{"api": {3, 52}, "web": {1, 50}} {
		for n := int64(1); n <= kept[1]; n++ {
			if _, found, err := policy.RevisionAt(ctx, s.Main(), slug, n); err != nil || found != (n >= kept[0]) {
				t.Errorf("revision %d of %s found = %v, %v; want %v", n, slug, found, err, n >= kept[0])
			}
		}
		var rows int
		if err := s.Main().QueryRowContext(ctx, `SELECT count(*) FROM policy_revisions WHERE workspace_slug = ?`, slug).Scan(&rows); err != nil || rows != 50 {
			t.Errorf("stored revisions of %s = %d, %v; want 50", slug, rows, err)
		}
	}
}

func TestRevision_ADocumentStoredWithoutAgentsIsReadInTheNormalForm(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	// The text as the store wrote it before a requirement had agents and a
	// document rules for after landing.
	const text = `{"default":{"approvals":0,"approvers":["owner"],"checks":[],"fresh_checks":false,"block":false},` +
		`"rules":[{"name":"docs","paths":["docs/**"],"exclude":[],"require":{"approvals":1,"approvers":["owner","member"],"checks":["test"],"fresh_checks":true,"block":false}},` +
		`{"name":"secrets","paths":["deploy/secrets/**"],"exclude":[],"targets":["main"],"require":{"approvals":0,"approvers":["owner"],"checks":[],"fresh_checks":false,"block":true}}]}`
	at := time.Date(2026, 11, 16, 10, 0, 1, 500, time.UTC)
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO policy_revisions
	(workspace_slug, revision, document, updated_at, actor_type, actor_id, username) VALUES ('api', 1, ?, ?, 'api_key', ?, 'dana')`,
			text, at.UnixNano(), w.dana)
		return err
	})

	require := func(approvals float64, approvers, checks []any, fresh, block bool) map[string]any {
		return map[string]any{"approvals": approvals, "approvers": approvers, "checks": checks, "fresh_checks": fresh, "block": block,
			"agents": []any{}, "fresh_agents": false, "obligations": "none"}
	}
	want := map[string]any{
		"revision": 1.0,
		"default":  require(0, []any{"owner"}, []any{}, false, false),
		"rules": []any{
			map[string]any{"name": "docs", "paths": []any{"docs/**"}, "exclude": []any{},
				"require": require(1, []any{"owner", "member"}, []any{"test"}, true, false)},
			map[string]any{"name": "secrets", "paths": []any{"deploy/secrets/**"}, "exclude": []any{}, "targets": []any{"main"},
				"require": require(0, []any{"owner"}, []any{}, false, true)},
		},
		"after_landing": []any{},
		"updated_at":    "2026-11-16T10:00:01Z",
		"updated_by":    map[string]any{"actor_type": "api_key", "actor_id": w.dana, "username": "dana"},
	}
	for _, query := range []string{"", "?revision=1"} {
		r := w.get(t, policyPath+query, w.danaKey)
		if r.status != http.StatusOK || !reflect.DeepEqual(r.json, want) || r.header.Get("ETag") != `"1"` {
			t.Errorf("GET %s = %d ETag %q %s\nwant 200 at revision 1 with %v", query, r.status, r.header.Get("ETag"), r.body, want)
		}
	}
	var stored string
	if err := w.Store.Main().QueryRow(`SELECT document FROM policy_revisions WHERE workspace_slug = 'api'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if n := w.count(t, "policy_revisions"); n != 1 || stored != text {
		t.Errorf("after the reads %d revisions are stored, the document %s; want the one revision as it was written", n, stored)
	}

	// A change evaluated under that document names no agent.
	n := w.openPushedFiles(t, "work", map[string]string{"docs/a.md": "work\n", "src/a.go": "package src\n"}).number
	l := w.landing(t, n)
	for _, rule := range []string{"docs", "default"} {
		if req := requirementFor(l, rule); req == nil || !reflect.DeepEqual(req["agents"], []any{}) {
			t.Errorf("the requirement %s of a change under the document = %v, want it with agents []", rule, req)
		}
	}
}
