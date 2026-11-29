package openshell_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"

	"github.com/agent-fox-dev/parley/internal/sandbox/runtime"
	"github.com/agent-fox-dev/parley/internal/sandbox/runtime/openshell"
)

// hostClient is a client over a test gateway that runs the commands of its
// sandboxes, the one a sandbox is created with included, as processes of
// the host, with the client's sandbox directory in a directory of the test,
// which it returns.
func hostClient(t *testing.T) (c runtime.Client, g *gateway, dir string) {
	t.Helper()
	g = newGateway()
	g.exec = processExec{sandboxes: g.Fake().Sandboxes(), dir: t.TempDir()}
	startsMain(t, g)
	dir = filepath.Join(t.TempDir(), "parley")
	return openshell.NewWithClient(g, "parley", openshell.Deps{SandboxDir: dir}), g, dir
}

// logEntries reads a log to its end.
func logEntries(t *testing.T, c runtime.Client, sandbox string, q runtime.LogQuery) []runtime.LogEntry {
	t.Helper()
	ls, err := c.Logs(t.Context(), sandbox, q)
	require(t, err, "Logs")
	defer ls.Close()
	var all []runtime.LogEntry
	for {
		e, err := ls.Next()
		if err == io.EOF {
			return all
		}
		require(t, err, "Next")
		all = append(all, e)
	}
}

// byStream is the texts of the entries of a process log, by stream.
func byStream(entries []runtime.LogEntry) map[runtime.OutputStream][]string {
	out := map[runtime.OutputStream][]string{}
	for _, e := range entries {
		out[e.Stream] = append(out[e.Stream], e.Text)
	}
	return out
}

func TestClient_HoldsTheMainProcessUntilRunMainAndReadsItsOutput(t *testing.T) {
	t.Parallel()
	c, _, dir := hostClient(t)
	ctx := t.Context()
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "marker"), []byte("in the working directory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	main := []string{"sh", "-c", "echo out; echo oops >&2; cat marker"}
	_, err := c.CreateSandbox(ctx, runtime.SandboxSpec{Name: "sb-1", WorkDir: work, Main: main})
	require(t, err, "CreateSandbox")

	fctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ls, err := c.Logs(fctx, "sb-1", runtime.LogQuery{Source: runtime.SourceProcess, Follow: true})
	require(t, err, "Logs")
	defer ls.Close()

	// The gateway started the command with the sandbox; it writes nothing
	// before RunMain.
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "stdout")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the main process wrote its output before RunMain: %v", err)
	}
	wantOneKind(t, c.RunMain(ctx, "sb-1", []string{"true"}), runtime.ErrUnsupported)
	require(t, c.RunMain(ctx, "sb-1", main), "RunMain")

	var followed []runtime.LogEntry
	for len(followed) < 3 {
		e, err := ls.Next()
		require(t, err, "Next")
		followed = append(followed, e)
	}
	want := map[runtime.OutputStream][]string{
		runtime.Stdout: {"out", "in the working directory"},
		runtime.Stderr: {"oops"},
	}
	if got := byStream(followed); !reflect.DeepEqual(got, want) {
		t.Errorf("followed output = %q, want %q", got, want)
	}
	cancel()
	if _, err := ls.Next(); err != io.EOF {
		t.Errorf("Next after the context ended = %v, want io.EOF", err)
	}

	// A line has the same time whenever it is read, so that a reader that
	// takes the log up again can leave out what it has.
	byText := func(a, b runtime.LogEntry) int { return strings.Compare(a.Text, b.Text) }
	slices.SortFunc(followed, byText)
	first := followed[0].Time
	rows := []struct {
		name  string
		query runtime.LogQuery
		want  []runtime.LogEntry
	}{
		{"the whole log", runtime.LogQuery{}, followed},
		{"from the time of its lines", runtime.LogQuery{Since: first}, followed},
		{"from after its lines", runtime.LogQuery{Since: first.Add(2 * time.Second)}, nil},
		{"its last line", runtime.LogQuery{Tail: 1}, []runtime.LogEntry{{Time: first, Source: runtime.SourceProcess, Stream: runtime.Stderr, Text: "oops"}}},
	}
	for _, row := range rows {
		row.query.Source = runtime.SourceProcess
		got := logEntries(t, c, "sb-1", row.query)
		slices.SortFunc(got, byText)
		// The lines were written within a second or two of each other.
		for i := range got {
			if d := got[i].Time.Sub(first); d < 0 || d > 2*time.Second {
				t.Errorf("%s: the line %q has the time %v, want that of its first reading, %v", row.name, got[i].Text, got[i].Time, first)
			}
		}
		if !reflect.DeepEqual(texts(got), texts(row.want)) {
			t.Errorf("%s = %q, want %q", row.name, texts(got), texts(row.want))
		}
	}
	again := logEntries(t, c, "sb-1", runtime.LogQuery{Source: runtime.SourceProcess})
	slices.SortFunc(again, byText)
	if !reflect.DeepEqual(again, followed) {
		t.Errorf("the log read again = %+v, want what was followed, %+v", again, followed)
	}
}

// Readers that run at once append to the index in no set order, so a line
// has the time of the first mark in the index that reaches its end, even
// when a later mark with a smaller size reaches it as well.
func TestClient_GivesALineTheTimeOfTheFirstMarkThatReachesItsEnd(t *testing.T) {
	t.Parallel()
	c, _, dir := hostClient(t)
	_, err := c.CreateSandbox(t.Context(), runtime.SandboxSpec{Name: "sb-1", Main: []string{"true"}})
	require(t, err, "CreateSandbox")
	files := map[string]string{
		"stdout": "a\nb\nc\n",
		"index":  "10 2 0\n30 6 0\n20 4 0\n",
	}
	// The gate may not have made the sandbox directory yet.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	line := func(at int64, text string) runtime.LogEntry {
		return runtime.LogEntry{Time: time.Unix(at, 0).UTC(), Source: runtime.SourceProcess, Stream: runtime.Stdout, Text: text}
	}
	rows := []struct {
		name  string
		query runtime.LogQuery
		want  []runtime.LogEntry
	}{
		{"the whole log", runtime.LogQuery{}, []runtime.LogEntry{line(10, "a"), line(30, "b"), line(30, "c")}},
		{"its last two lines", runtime.LogQuery{Tail: 2}, []runtime.LogEntry{line(30, "b"), line(30, "c")}},
	}
	for _, row := range rows {
		row.query.Source = runtime.SourceProcess
		if got := logEntries(t, c, "sb-1", row.query); !reflect.DeepEqual(got, row.want) {
			t.Errorf("%s = %+v, want %+v", row.name, got, row.want)
		}
	}
}

func texts(entries []runtime.LogEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Text
	}
	return out
}

func TestClient_GivesASandboxWithoutAMainCommandNoMainProcess(t *testing.T) {
	t.Parallel()
	c, _, _ := hostClient(t)
	ctx := t.Context()
	_, err := c.CreateSandbox(ctx, runtime.SandboxSpec{Name: "sb-1"})
	require(t, err, "CreateSandbox")
	wantOneKind(t, c.RunMain(ctx, "sb-1", []string{"true"}), runtime.ErrUnsupported)
	if got := logEntries(t, c, "sb-1", runtime.LogQuery{Source: runtime.SourceProcess}); len(got) != 0 {
		t.Errorf("the process log of a sandbox without a main process = %+v, want none", got)
	}
	_, err = c.Logs(ctx, "none", runtime.LogQuery{})
	wantOneKind(t, err, runtime.ErrNotFound)
}

func TestClient_GivesACommandItsInputThroughAFile(t *testing.T) {
	t.Parallel()
	large := make([]byte, 100<<10)
	if _, err := rand.Read(large); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		name  string
		input []byte
	}{
		{"text", []byte("a.txt\nb c.txt\n")},
		{"bytes a shell or printf would take for its own", []byte("%s\\n\x00\xff'\"$HOME -n\r\n")},
		{"more than one argument holds", large},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			c, _, dir := hostClient(t)
			ctx := t.Context()
			_, err := c.CreateSandbox(ctx, runtime.SandboxSpec{Name: "sb-1"})
			require(t, err, "CreateSandbox")

			r, err := c.Exec(ctx, "sb-1", runtime.ExecRequest{Command: []string{"cat"}, Stdin: row.input})
			require(t, err, "Exec")
			if r.ExitCode != 0 || !bytes.Equal(r.Stdout, row.input) {
				t.Errorf("Exec of cat exited %d printing %d bytes, want the %d bytes of its input: %s", r.ExitCode, len(r.Stdout), len(row.input), r.Stderr)
			}

			s, err := c.ExecStream(ctx, "sb-1", runtime.ExecRequest{Command: []string{"cat"}, Stdin: row.input})
			require(t, err, "ExecStream")
			defer s.Close()
			var streamed []byte
			for {
				out, err := s.Next()
				if err == io.EOF {
					break
				}
				require(t, err, "Next")
				streamed = append(streamed, out.Data...)
			}
			if !bytes.Equal(streamed, row.input) {
				t.Errorf("ExecStream of cat printed %d bytes, want the %d bytes of its input", len(streamed), len(row.input))
			}

			if left, _ := filepath.Glob(filepath.Join(dir, "stdin-*")); len(left) != 0 {
				t.Errorf("the input files %v are left behind", left)
			}
		})
	}
}

func TestClient_TransfersAFileByteForByteWithCommandsInTheSandbox(t *testing.T) {
	t.Parallel()
	c, _, _ := hostClient(t)
	ctx := t.Context()
	_, err := c.CreateSandbox(ctx, runtime.SandboxSpec{Name: "sb-1"})
	require(t, err, "CreateSandbox")
	// More than one command writes, of every byte there is.
	data := make([]byte, 300<<10)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "new", "bundle")

	require(t, c.Upload(ctx, "sb-1", file, 0o640, bytes.NewReader(data)), "Upload")
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("the uploaded file: %v, %v; want it in a new directory with mode 0640", fi, err)
	}
	rc, err := c.Download(ctx, "sb-1", file)
	require(t, err, "Download")
	got, err := io.ReadAll(rc)
	require(t, err, "reading the download")
	require(t, rc.Close(), "closing the download")
	if !bytes.Equal(got, data) {
		t.Errorf("Download returned %d bytes, want the %d uploaded", len(got), len(data))
	}
	// An upload replaces what the file held.
	require(t, c.Upload(ctx, "sb-1", file, 0o600, strings.NewReader("short")), "Upload again")
	if got, err := os.ReadFile(file); err != nil || string(got) != "short" {
		t.Errorf("the file uploaded again holds %q, %v; want %q", got, err, "short")
	}

	for what, missing := range map[string]string{"a path that does not exist": filepath.Join(dir, "none"), "a directory": dir} {
		if _, err := c.Download(ctx, "sb-1", missing); !errors.Is(err, runtime.ErrNotFound) {
			t.Errorf("Download of %s = %v, want not found", what, err)
		}
	}
}

func TestClient_ReadsThePolicyLogFromTheLogLinesOfTheSandbox(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 28, 18, 0, 0, 0, time.UTC)
	line := func(after time.Duration, source, message string) v1.LogLine {
		return v1.LogLine{Timestamp: at.Add(after), Level: "OCSF", Source: source, Message: message}
	}
	lines := []v1.LogLine{
		line(0, "sandbox", "CONFIG:LOADED [INFO] Acknowledged initial policy revision as loaded [version:1]"),
		line(0, "sandbox", "NET:OPEN [INFO] host.containers.internal:17670"),
		line(1*time.Second, "sandbox", "NET:OPEN [INFO] ALLOWED /usr/bin/git(0) -> hub.test:443 [policy:parley-hub engine:opa]"),
		line(2*time.Second, "sandbox", "HTTP:GET [INFO] ALLOWED GET https://hub.test/api/v1/user [policy:parley-hub engine:l7] [http_event_kind:decision request_sequence:1]"),
		line(3*time.Second, "gateway", "NET:OPEN [MED] DENIED /usr/bin/curl(0) -> not.the.sandbox:1"),
		line(4*time.Second, "sandbox", "NET:OPEN [MED] DENIED /usr/bin/curl(41) -> 10.1.2.3:8080 [reason:transparent_tcp_policy_denied]"),
		line(5*time.Second, "sandbox", "HTTP:POST [MED] DENIED POST http://example.test:8080/a%20b?q=1"),
		line(6*time.Second, "sandbox", "NET:REFUSE [MED] DENIED example.test [reason:policy_dns_ineligible]"),
	}
	entry := func(after time.Duration, i int, e runtime.LogEntry) runtime.LogEntry {
		e.Time, e.Source, e.Text = at.Add(after), runtime.SourcePolicy, lines[i].Message
		return e
	}
	all := []runtime.LogEntry{
		entry(1*time.Second, 2, runtime.LogEntry{Action: "allow", Program: "/usr/bin/git", Host: "hub.test", Port: 443}),
		entry(2*time.Second, 3, runtime.LogEntry{Action: "allow", Host: "hub.test", Port: 443, Method: "GET", Path: "/api/v1/user"}),
		entry(4*time.Second, 5, runtime.LogEntry{Action: "deny", Program: "/usr/bin/curl", Host: "10.1.2.3", Port: 8080}),
		entry(5*time.Second, 6, runtime.LogEntry{Action: "deny", Host: "example.test", Port: 8080, Method: "POST", Path: "/a%20b"}),
	}

	g := newGateway()
	g.sandboxes = sandboxesStub{SandboxInterface: g.Fake().Sandboxes(), logs: func(context.Context, string, string) (*v1.LogResult, error) {
		return &v1.LogResult{Lines: lines}, nil
	}}
	g.logs = logsWatch(func(context.Context, string, string) (<-chan v1.Event[*v1.WatchLogEvent], error) {
		ch := make(chan v1.Event[*v1.WatchLogEvent], len(lines))
		for i := range lines {
			ch <- v1.Event[*v1.WatchLogEvent]{Type: v1.EventAdded, Object: &v1.WatchLogEvent{Kind: v1.WatchLogKindLog, Log: &lines[i]}}
		}
		return ch, nil
	})
	c := openshell.NewWithClient(g, "parley", openshell.Deps{})
	_, err := c.CreateSandbox(t.Context(), runtime.SandboxSpec{Name: "sb-1"})
	require(t, err, "CreateSandbox")

	rows := []struct {
		name  string
		query runtime.LogQuery
		want  []runtime.LogEntry
	}{
		{"every decision", runtime.LogQuery{Source: runtime.SourcePolicy}, all},
		{"the decisions from a time on", runtime.LogQuery{Source: runtime.SourcePolicy, Since: at.Add(4 * time.Second)}, all[2:]},
		{"the last decision", runtime.LogQuery{Source: runtime.SourcePolicy, Tail: 1}, all[3:]},
		// The sandbox has no main process, so both logs are the policy log.
		{"both logs", runtime.LogQuery{}, all},
	}
	for _, row := range rows {
		if got := logEntries(t, c, "sb-1", row.query); !reflect.DeepEqual(got, row.want) {
			t.Errorf("%s = %+v\nwant %+v", row.name, got, row.want)
		}
	}

	// Followed, the log delivers the decisions as the gateway sends their
	// lines, and ends with the context.
	fctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ls, err := c.Logs(fctx, "sb-1", runtime.LogQuery{Source: runtime.SourcePolicy, Since: at.Add(4 * time.Second), Follow: true})
	require(t, err, "Logs")
	defer ls.Close()
	for _, want := range all[2:] {
		got, err := ls.Next()
		require(t, err, "Next")
		if !reflect.DeepEqual(got, want) {
			t.Errorf("followed entry = %+v\nwant %+v", got, want)
		}
	}
	cancel()
	if _, err := ls.Next(); err != io.EOF {
		t.Errorf("Next after the context ended = %v, want io.EOF", err)
	}
}

func TestClient_AllowsTheAddressAnApprovedProposalNames(t *testing.T) {
	t.Parallel()
	rows := []struct {
		name string
		host string
		// allowed is the addresses the rule is added again with; nil: the
		// gateway's own rule stands.
		allowed []string
	}{
		{"a rule for an address", "10.1.2.3", []string{"10.1.2.3"}},
		{"a rule for a host name", "db.test", nil},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			g, drafts := newContractGateway(t)
			cfg := &configStub{ConfigInterface: g.Fake().Config()}
			g.config = cfg
			c := openshell.NewWithClient(g, "parley", openshell.Deps{})
			ctx := t.Context()
			_, err := c.CreateSandbox(ctx, runtime.SandboxSpec{Name: "sb-1"})
			require(t, err, "CreateSandbox")
			body, _ := json.Marshal(v1.NetworkPolicyRule{
				Endpoints: []v1.PolicyNetworkEndpoint{{Host: row.host, Port: 5432}},
				Binaries:  []v1.PolicyNetworkBinary{{Path: "/usr/bin/psql"}},
			})
			id := drafts.add("parley", runtime.Proposal{Sandbox: "sb-1", Rule: runtime.Rule{Name: "db", Body: body}})

			require(t, c.ApproveProposal(ctx, "sb-1", id), "ApproveProposal")
			var got [][]string
			for _, u := range cfg.updates {
				for _, op := range u.MergeOperations {
					if u.Name != "sb-1" || op.AddRule == nil || op.AddRule.RuleName != "db" {
						t.Fatalf("the update %+v of %s, want the rule db added to sb-1", op, u.Name)
					}
					for _, ep := range op.AddRule.Rule.Endpoints {
						got = append(got, ep.AllowedIPs)
					}
				}
			}
			var want [][]string
			if row.allowed != nil {
				want = [][]string{row.allowed}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("allowed addresses of the rule added after the approval = %v, want %v", got, want)
			}
		})
	}
}

func TestClient_EndsAFollowedLogWhenTheGatewayClosesItsStream(t *testing.T) {
	t.Parallel()
	// The gateway cancels the streams of a sandbox that stops or is
	// deleted; any other failure of the stream is one of the log.
	rows := []struct {
		name string
		err  *v1.StatusError
		want error
	}{
		{"canceled by the gateway", &v1.StatusError{Code: v1.ErrorCancelled, Message: "stream closed"}, io.EOF},
		{"a gateway that fails", &v1.StatusError{Code: v1.ErrorInternal, Message: "boom"}, runtime.ErrUnavailable},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			g := newGateway()
			g.logs = logsWatch(func(context.Context, string, string) (<-chan v1.Event[*v1.WatchLogEvent], error) {
				ch := make(chan v1.Event[*v1.WatchLogEvent], 1)
				ch <- v1.Event[*v1.WatchLogEvent]{Type: v1.EventError, Err: row.err}
				return ch, nil
			})
			c := openshell.NewWithClient(g, "parley", openshell.Deps{})
			_, err := c.CreateSandbox(t.Context(), runtime.SandboxSpec{Name: "sb-1"})
			require(t, err, "CreateSandbox")
			ls, err := c.Logs(t.Context(), "sb-1", runtime.LogQuery{Source: runtime.SourcePolicy, Follow: true})
			require(t, err, "Logs")
			defer ls.Close()
			if _, err := ls.Next(); !errors.Is(err, row.want) {
				t.Errorf("Next = %v, want %v", err, row.want)
			}
		})
	}
}
