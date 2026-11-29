// Package hubtest runs a real hub in-process for tests. Serve runs hub.Run
// in a goroutine until the test ends, and Start bootstraps a hub with an
// admin token first, then serves it on a loopback port the system picks.
// The tests of every module that need a running hub use it, so that there
// is one way to start one.
package hubtest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/config"
	"github.com/agent-fox-dev/parley/internal/hub"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/store"
)

// LogBuffer is a buffer a hub may write to while the test reads it.
type LogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *LogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *LogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Served is a hub running in a goroutine.
type Served struct {
	// Log is what the hub wrote to its stderr.
	Log *LogBuffer
	// Listening is the hub's listening line.
	Listening map[string]any

	code   chan int
	cancel context.CancelFunc
	// client sends Call's requests. It is this run's own, so that a call
	// after a restart never goes over a connection the stopped run kept
	// open, which a request the client may not retry, such as a DELETE,
	// would fail on.
	client *http.Client
}

// startWait is how long a hub is given to reach its listening line, and
// how long a stopped one is given to return. A hub that starts takes
// milliseconds; the wait is long because the whole suite's test binaries
// run side by side, and a machine they saturate can leave a goroutine
// waiting seconds for its turn. A hub that never listens fails the test
// then, and one that gives up on the way fails it at once.
const startWait = 30 * time.Second

// Serve runs hub.Run with opts, its stderr captured in Log, and waits up to
// startWait for its listening line. The hub is stopped when the test ends.
func Serve(t testing.TB, opts hub.Options) *Served {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &Served{Log: &LogBuffer{}, code: make(chan int, 1), cancel: cancel,
		client: &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}}
	opts.Stderr = s.Log
	go func() { s.code <- hub.Run(ctx, opts) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-s.code:
		case <-time.After(startWait):
		}
		s.client.CloseIdleConnections()
	})
	deadline := time.Now().Add(startWait)
	for {
		for line := range strings.SplitSeq(s.Log.String(), "\n") {
			var rec map[string]any
			if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == "listening" {
				s.Listening = rec
				return s
			}
		}
		select {
		case code := <-s.code:
			t.Fatalf("the hub stopped with %d before listening; stderr = %q", code, s.Log.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no listening line within %v; stderr = %q", startWait, s.Log.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// URL is the hub's URL for path.
func (s *Served) URL(path string) string {
	addr, _ := s.Listening["addr"].(string)
	return "http://" + addr + path
}

// Stop asks the hub to stop, as a cancelled context does.
func (s *Served) Stop() { s.cancel() }

// ExitCode waits up to within for hub.Run to return and gives its status.
func (s *Served) ExitCode(t testing.TB, within time.Duration) int {
	t.Helper()
	select {
	case code := <-s.code:
		s.code <- code // the cleanup reads it again
		return code
	case <-time.After(within):
		t.Fatalf("hub.Run did not return within %v", within)
		return -1
	}
}

// Hub is a running hub bootstrapped with an admin token, and its store, for
// what no route does: seeding users, issuing an API key the way a login
// does, storing a PAT and a workspace record. Orgs and their members are
// made through the admin routes, with Call.
type Hub struct {
	*Served
	Token string
	Store *store.Store
	// opts are the options the hub is served with, which Restart serves it
	// with again.
	opts hub.Options
	// baseEnv is the environment every run of the hub has, before what
	// Config.Env or RestartEnv adds.
	baseEnv map[string]string
	// socket is the hub's listening socket, which outlives a restart, and
	// run is the current run's hold on it.
	socket *net.TCPListener
	run    *runListener
	// ticks start the maintenance passes of a hub started with
	// Config.ManualMaintenance, and passEnded receives from the task that
	// runs last in each of them; both are nil otherwise.
	ticks     chan time.Time
	passEnded chan struct{}
}

// runListener is one run's hold on the hub's socket. A stop closes it, as
// the hub closes its listener; when the hub's Stop or a restart stopped the
// run, the close only ends the run's accepting, and the socket stays bound
// for a later run, so that no other listener can take the port in between.
type runListener struct {
	*net.TCPListener
	// detach is set by Stop and by a restart before they stop the run.
	detach atomic.Bool
	closed atomic.Bool
}

func (l *runListener) Accept() (net.Conn, error) {
	if l.closed.Load() {
		return nil, net.ErrClosed
	}
	conn, err := l.TCPListener.Accept()
	if err != nil && l.closed.Load() {
		return nil, net.ErrClosed
	}
	return conn, err
}

func (l *runListener) Close() error {
	if l.closed.Swap(true) {
		return nil
	}
	if l.detach.Load() {
		// A deadline in the past wakes the run's pending Accept, which then
		// reports the listener closed.
		return l.TCPListener.SetDeadline(time.Now())
	}
	return l.TCPListener.Close()
}

// Config is what StartWith starts a hub with besides its defaults.
type Config struct {
	// Server is TOML added inside the [server] table, after bind and port,
	// such as an external_url line.
	Server string
	// TOML is added to config.toml after the [server] table, such as a
	// [sandbox] section.
	TOML string
	// Files are written into the config dir, where config.toml is, before
	// the hub is bootstrapped: name to content. A relative path in the
	// configuration is taken from that directory.
	Files map[string]string
	// Compose is run on the hub's composition; nil for nothing.
	Compose func(*hub.Composition)
	// Now is the hub's clock once it is served; nil for time.Now.
	Now func() time.Time
	// Env is added to the hub's environment, for the bootstrap and every
	// run, such as the operator's secret keys; nil for nothing.
	Env map[string]string
	// MaintenanceInterval is the time between two maintenance passes of
	// every run; zero for the hub's hour.
	MaintenanceInterval time.Duration
	// ManualMaintenance leaves the maintenance passes to the test: a run
	// passes once when it starts, and StartWith, Restart and RestartEnv
	// return only once that pass has ended; after it, a pass runs only when
	// Hub.MaintenancePass asks for one. MaintenanceInterval is then not
	// used.
	ManualMaintenance bool
}

// Start bootstraps a hub with an admin token in a fresh data directory,
// then serves it on a free loopback port with compose run on its
// composition (nil for none), until the test ends. The hub reads no process
// environment, so tests that start one may run in parallel.
func Start(t testing.TB, compose func(*hub.Composition)) *Hub {
	t.Helper()
	return StartWith(t, Config{Compose: compose})
}

// StartWith is Start with what cfg adds to config.toml and to the config
// dir.
func StartWith(t testing.TB, cfg Config) *Hub {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"config.toml": "[server]\nbind = \"127.0.0.1\"\nport = 0\n" + cfg.Server + "\n" + cfg.TOML}
	for name, content := range cfg.Files {
		files[name] = content
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	baseEnv := map[string]string{"XDG_CONFIG_HOME": dir, "XDG_DATA_HOME": dir}
	env := withEnv(baseEnv, cfg.Env)
	var out, errb LogBuffer
	if code := hub.Run(context.Background(), hub.Options{
		Args: []string{"--admin-email", "boss@example.com"}, Env: env, WorkDir: dir, Stdout: &out, Stderr: &errb,
	}); code != 0 {
		t.Fatalf("bootstrap returned %d, want 0; stderr = %q", code, errb.String())
	}
	tokenFile := filepath.Join(dir, "admin_token")
	token, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tokenFile); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("bind a loopback port for the hub: %v", err)
	}
	// Registered before Serve's cleanup, so it runs after the hub stopped.
	t.Cleanup(func() { _ = ln.Close() })
	h := &Hub{Token: strings.TrimSpace(string(token)), baseEnv: baseEnv, socket: ln.(*net.TCPListener)}
	if cfg.ManualMaintenance {
		h.ticks, h.passEnded = make(chan time.Time), make(chan struct{})
	}
	h.opts = hub.Options{Env: env, WorkDir: dir, Now: cfg.Now, MaintenanceInterval: cfg.MaintenanceInterval, Compose: func(c *hub.Composition) {
		c.AddStartHook("test-store", func(_ context.Context, rt *hub.Runtime) error {
			h.Store = rt.Store
			return nil
		})
		if cfg.Compose != nil {
			cfg.Compose(c)
		}
		if h.ticks != nil {
			// Added after every other task under a name the maintenance
			// order does not know, so it runs last in a pass.
			c.AddMaintenanceTask("hubtest_pass_end", func(ctx context.Context, _ *hub.Runtime) error {
				select {
				case h.passEnded <- struct{}{}:
				case <-ctx.Done():
				}
				return nil
			})
		}
	}}
	if h.ticks != nil {
		h.opts.MaintenanceTicks = h.ticks
	}
	h.serve(t, h.opts)
	return h
}

// serve runs the hub with opts on its socket.
func (h *Hub) serve(t testing.TB, opts hub.Options) {
	t.Helper()
	if err := h.socket.SetDeadline(time.Time{}); err != nil {
		t.Fatalf("hand the hub's socket to a new run: %v", err)
	}
	h.run = &runListener{TCPListener: h.socket}
	opts.Listener = h.run
	h.Served = Serve(t, opts)
	if h.ticks != nil {
		h.waitPassEnd(t, "the first maintenance pass")
	}
}

// MaintenancePass runs one maintenance pass of a hub started with
// Config.ManualMaintenance and returns once it has ended, so that what the
// test checks next sees all that the pass did.
func (h *Hub) MaintenancePass(t testing.TB) {
	t.Helper()
	if h.ticks == nil {
		t.Fatal("MaintenancePass needs a hub started with ManualMaintenance")
	}
	// The loop drops a tick that arrives before it has seen the previous
	// pass end, which may still be ending when this is called, so the tick
	// is sent again until the pass has ended. One that arrives while the
	// pass runs is dropped as well, and starts no pass after it.
	resend := time.NewTicker(10 * time.Millisecond)
	defer resend.Stop()
	deadline := time.After(startWait)
	ticks := h.ticks
	for {
		select {
		case ticks <- time.Now():
			ticks = nil
		case <-resend.C:
			ticks = h.ticks
		case <-h.passEnded:
			return
		case <-deadline:
			t.Fatalf("the maintenance pass did not end within %v; stderr = %q", startWait, h.Log.String())
		}
	}
}

// waitPassEnd waits up to startWait for the end of the pass what names.
func (h *Hub) waitPassEnd(t testing.TB, what string) {
	t.Helper()
	select {
	case <-h.passEnded:
	case <-time.After(startWait):
		t.Fatalf("%s did not end within %v; stderr = %q", what, startWait, h.Log.String())
	}
}

// withEnv is base with extra added, as an environment.
func withEnv(base, extra map[string]string) config.Env {
	env := maps.Clone(base)
	maps.Copy(env, extra)
	return config.MapEnv(env)
}

// Restart stops the hub, waits up to 10 s for it to return with status 0,
// and serves it again with the same data directory, configuration,
// environment and composition on the same port, as a restart of parleyd
// does. The port stays bound while the hub is down, so that no other
// listener can take it. Served, URL and Store are those of the new run
// afterwards.
func (h *Hub) Restart(t testing.TB) {
	t.Helper()
	h.restart(t, h.opts.Env)
}

// RestartEnv is Restart with env added to the hub's environment in place of
// what Config.Env or an earlier RestartEnv added, as an operator restarts
// parleyd with other variables, such as another secret key; later restarts
// keep it.
func (h *Hub) RestartEnv(t testing.TB, env map[string]string) {
	t.Helper()
	h.restart(t, withEnv(h.baseEnv, env))
}

// Stop asks the hub to stop, as a cancelled context does. The port stays
// bound until the test ends, so that a later Restart serves the hub on it
// and no other listener can take it while the test waits.
func (h *Hub) Stop() {
	h.run.detach.Store(true)
	h.Served.Stop()
}

func (h *Hub) restart(t testing.TB, env config.Env) {
	t.Helper()
	h.Stop()
	if code := h.ExitCode(t, 10*time.Second); code != 0 {
		t.Fatalf("the hub stopped with %d, want 0; stderr = %q", code, h.Log.String())
	}
	h.client.CloseIdleConnections()
	h.opts.Env = env
	h.serve(t, h.opts)
}

// CreateUser stores the user username with role user and a personal org,
// and returns the user's id.
func (h *Hub) CreateUser(t testing.TB, username string) string {
	t.Helper()
	ctx := context.Background()
	var u identity.User
	err := h.Store.Tx(ctx, func(tx *sql.Tx) (err error) {
		u, _, err = identity.CreateUserAndPersonalOrg(ctx, tx, identity.NewUser{
			Username: username, Email: username + "@example.com", Provider: "github", ProviderID: username, CreatedAt: time.Now(),
		}, identity.RoleUser)
		return err
	})
	if err != nil {
		t.Fatalf("create user %s: %v", username, err)
	}
	return u.ID
}

// IssueKey issues an API key for the user userID, with the function a
// login issues its key with.
func (h *Hub) IssueKey(t testing.TB, userID string) string {
	t.Helper()
	ctx := context.Background()
	var key string
	err := h.Store.Tx(ctx, func(tx *sql.Tx) (err error) {
		key, _, err = identity.IssueAPIKey(ctx, tx, userID, 0, time.Now())
		return err
	})
	if err != nil {
		t.Fatalf("issue a key for %s: %v", userID, err)
	}
	return key
}

// IssuePAT stores the PAT spec describes, as minting one does, and returns
// the token. An empty name is "test" and a zero creation time is now.
func (h *Hub) IssuePAT(t testing.TB, spec identity.PATSpec) string {
	t.Helper()
	token, _ := h.IssuePATID(t, spec)
	return token
}

// IssuePATID is IssuePAT that returns the stored token's id as well, for a
// test that looks for the token by its id.
func (h *Hub) IssuePATID(t testing.TB, spec identity.PATSpec) (token, id string) {
	t.Helper()
	if spec.Name == "" {
		spec.Name = "test"
	}
	if spec.CreatedAt.IsZero() {
		spec.CreatedAt = time.Now()
	}
	ctx := context.Background()
	err := h.Store.Tx(ctx, func(tx *sql.Tx) error {
		var rec identity.PAT
		var err error
		token, rec, err = identity.StorePAT(ctx, tx, spec)
		id = rec.TokenID
		return err
	})
	if err != nil {
		t.Fatalf("store a PAT for %s: %v", spec.UserID, err)
	}
	return token, id
}

// CreateOrg creates the active org slug, named slug, through the admin
// route and returns its id.
func (h *Hub) CreateOrg(t testing.TB, slug string) string {
	t.Helper()
	status, body := h.Call(t, http.MethodPost, "/api/v1/orgs", h.Token, map[string]string{"name": slug, "slug": slug})
	var org struct {
		ID string `json:"id"`
	}
	if status != http.StatusCreated || json.Unmarshal(body, &org) != nil || org.ID == "" {
		t.Fatalf("create org %s = %d %s, want 201 with an id", slug, status, body)
	}
	return org.ID
}

// AddMember makes the user userID a member of the org orgID through the
// admin route.
func (h *Hub) AddMember(t testing.TB, orgID, userID string) {
	t.Helper()
	if status, body := h.Call(t, http.MethodPut, "/api/v1/orgs/"+orgID+"/members/"+userID, h.Token, nil); status != http.StatusNoContent {
		t.Fatalf("add member %s to %s = %d %s, want 204", userID, orgID, status, body)
	}
}

// AddWorkspace stores the workspace record rec, the record the access rule
// decides from, as registering or forking a workspace does.
func (h *Hub) AddWorkspace(t testing.TB, rec access.Record) {
	t.Helper()
	ctx := context.Background()
	if err := h.Store.Tx(ctx, func(tx *sql.Tx) error { return access.InsertRecord(ctx, tx, rec) }); err != nil {
		t.Fatalf("store the workspace record %+v: %v", rec, err)
	}
}

// CreateAgent stores the agent username, managed by the user managerID, as
// the manager's own route creates one, and returns the agent's id. A manager
// has room for five agents.
func (h *Hub) CreateAgent(t testing.TB, managerID, username string) string {
	t.Helper()
	ctx := context.Background()
	var u identity.User
	err := h.Store.Tx(ctx, func(tx *sql.Tx) (err error) {
		u, err = identity.CreateAgent(ctx, tx, managerID, username, "", time.Now())
		return err
	})
	if err != nil {
		t.Fatalf("create agent %s of %s: %v", username, managerID, err)
	}
	return u.ID
}

// AssignAgent stores the assignment of the agent agentID to the repository
// slug, made now by the user assignedBy, or by the admin token when it is
// "". It writes no event.
func (h *Hub) AssignAgent(t testing.TB, slug, agentID, assignedBy string) {
	t.Helper()
	ctx := context.Background()
	a := access.Assignment{WorkspaceSlug: slug, UserID: agentID, AssignedBy: assignedBy, CreatedAt: time.Now()}
	if err := h.Store.Tx(ctx, func(tx *sql.Tx) error { return access.InsertAssignment(ctx, tx, a) }); err != nil {
		t.Fatalf("assign agent %s to %s: %v", agentID, slug, err)
	}
}

// Call sends method path to the hub with credential as the bearer
// credential ("" for none) and body: nil for none, a []byte or a string as
// it is, an io.Reader as it reads, without a declared length unless it is
// one of the readers net/http knows the length of, anything else as JSON; a
// body is sent as application/json. It returns the status and the body of
// the answer, and fails the test when the request cannot be sent or the
// answer read.
func (s *Served) Call(t testing.TB, method, path, credential string, body any) (int, []byte) {
	t.Helper()
	return s.CallWith(t, method, path, credential, body, nil)
}

// CallWith is Call with the headers of header added to the request, such
// as an Idempotency-Key.
func (s *Served) CallWith(t testing.TB, method, path, credential string, body any, header http.Header) (int, []byte) {
	t.Helper()
	status, _, b := s.Exchange(t, method, path, credential, body, header)
	return status, b
}

// Exchange is CallWith that also returns the headers of the answer, such
// as an ETag.
func (s *Served) Exchange(t testing.TB, method, path, credential string, body any, header http.Header) (int, http.Header, []byte) {
	t.Helper()
	var data io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		data = bytes.NewReader(b)
	case string:
		data = strings.NewReader(b)
	case io.Reader:
		data = b
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		data = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, s.URL(path), data)
	if err != nil {
		t.Fatal(err)
	}
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	res, err := s.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("%s %s: read the body: %v", method, path, err)
	}
	return res.StatusCode, res.Header, b
}
