package webhook_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/hub"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/metrics"
	"github.com/agent-fox-dev/parley/internal/secret"
	"github.com/agent-fox-dev/parley/internal/webhook"
)

// TestMain runs the package's tests at most hubtest.HubParallel at a time:
// each starts a hub, and hubs contend for one lock past that (see
// hubtest.HubParallel).
func TestMain(m *testing.M) {
	hubtest.LimitParallel(hubtest.HubParallel)
	os.Exit(m.Run())
}

// The workspaces of the seed, both repositories of the owner.
const (
	demo  = "demo"
	other = "other"
)

// clock is a settable clock for the hub and the webhook component, starting
// on a whole second. Its timers fire only when advance reaches them, so that
// no test waits for real time to pass.
type clock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[*clockTimer]bool
}

func newClock() *clock {
	return &clock{now: time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC), timers: map[*clockTimer]bool{}}
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// NewTimer returns a timer that fires once advance has brought the clock d
// from now, at once when d is not positive.
func (c *clock) NewTimer(d time.Duration) event.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &clockTimer{clock: c, at: c.now.Add(d), c: make(chan time.Time, 1)}
	if d <= 0 {
		t.c <- c.now
	} else {
		c.timers[t] = true
	}
	return t
}

// advance moves the clock d forward and fires the timers then due.
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for t := range c.timers {
		if !t.at.After(c.now) {
			delete(c.timers, t)
			t.c <- c.now
		}
	}
}

// armed reports whether a timer waits for the clock to reach at.
func (c *clock) armed(at time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for t := range c.timers {
		if t.at.Equal(at) {
			return true
		}
	}
	return false
}

type clockTimer struct {
	clock *clock
	at    time.Time
	c     chan time.Time
}

func (t *clockTimer) C() <-chan time.Time { return t.c }

func (t *clockTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	pending := t.clock.timers[t]
	delete(t.clock.timers, t)
	return pending
}

// stamp is the clock's time as the hub writes a timestamp.
func (c *clock) stamp() string { return c.Now().UTC().Truncate(time.Second).Format(time.RFC3339) }

// world is a hub with a secret key configured, on a settable clock, and the
// seed: the user owner, with the API key ownerKey, owns the repositories
// demo and other in the org acme. log is the hub's event component, which
// the tests write events of other packages with, and hooks its webhook
// component; a restart replaces both with those of the new run.
// The webhook component runs on the world's clock, reports to its metrics
// and connects through a dialer that reaches loopback receivers alone.
// key is the secret key the hub starts with, and logger the hub's log of the
// current run.
type world struct {
	*hubtest.Hub
	clock    *clock
	log      *event.Component
	hooks    *webhook.Component
	metrics  *recorder
	key      secret.Key
	logger   *slog.Logger
	owner    string
	ownerKey string
	org      string
}

// options are what a world is started with besides its seed.
type options struct {
	// toml is added to config.toml, such as a [webhooks] section.
	toml string
	// adjust change the webhook component's dependencies before they are
	// bound.
	adjust []func(*webhook.Deps)
	// env is added to the hub's environment after the world's own secret
	// key, such as other keys.
	env map[string]string
	// hubMetrics leaves the webhook component reporting to the hub's
	// metrics registry instead of the world's recorder.
	hubMetrics bool
	// maintenance is the time between two maintenance passes; zero for the
	// hub's hour.
	maintenance time.Duration
	// manualMaintenance runs a maintenance pass only when the test runs one,
	// besides the first pass of each run, which has ended when the world's
	// hub has started.
	manualMaintenance bool
}

// newWorld starts a world's hub with opts.
func newWorld(t *testing.T, opts options) *world {
	t.Helper()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	w := &world{clock: newClock(), metrics: &recorder{Recorder: metrics.Discard}, key: key}
	env := map[string]string{secret.EnvCurrentKey: base64.StdEncoding.EncodeToString(key)}
	maps.Copy(env, opts.env)
	w.Hub = hubtest.StartWith(t, hubtest.Config{
		TOML:                opts.toml,
		Now:                 w.clock.Now,
		Env:                 env,
		MaintenanceInterval: opts.maintenance,
		ManualMaintenance:   opts.manualMaintenance,
		Compose: func(c *hub.Composition) {
			w.log, w.hooks = c.Events(), c.Webhooks()
			c.AddStartHook("webhook-test-logger", func(_ context.Context, rt *hub.Runtime) error {
				w.logger = rt.Logger
				return nil
			})
			c.AdjustWebhooks(func(d *webhook.Deps) {
				d.Resolver, d.Clock, d.Dialer = names, w.clock, &loopbackDialer{}
				if !opts.hubMetrics {
					d.Recorder = w.metrics
				}
			})
			for _, a := range opts.adjust {
				c.AdjustWebhooks(a)
			}
		},
	})
	w.owner = w.CreateUser(t, "owner")
	w.ownerKey = w.IssueKey(t, w.owner)
	w.org = w.CreateOrg(t, "acme")
	for _, slug := range []string{demo, other} {
		w.AddWorkspace(t, access.Record{Slug: slug, OwnerID: w.owner, OrgID: w.org, Kind: access.KindRepository, Status: access.StatusReady})
	}
	return w
}

// resolver answers host names as a DNS server would, from a fixed list, so
// that no test asks the network; a name it does not list does not resolve.
type resolver map[string][]netip.Addr

func (r resolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if addrs, ok := r[host]; ok {
		return addrs, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// names are the host names every world's webhook component resolves:
// ci.example is outside the hub's networks, inside.example inside them, and
// mixed.example has one address of each.
var names = resolver{
	"ci.example":     {netip.MustParseAddr("203.0.113.10")},
	"inside.example": {netip.MustParseAddr("10.0.0.5")},
	"mixed.example":  {netip.MustParseAddr("203.0.113.10"), netip.MustParseAddr("10.0.0.5")},
}

// loopbackDialer dials the loopback addresses the tests' receivers listen
// on, and holds a dial to any other address until the attempt ends, as a
// network that drops the packets does, so that no test reaches the network
// and an attempt to a name of the resolver above stays in flight.
type loopbackDialer struct{ net.Dialer }

func (d *loopbackDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if addr, err := netip.ParseAddr(host); err == nil && addr.IsLoopback() {
		return d.Dialer.DialContext(ctx, network, address)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// recorder records what the webhook component reports to the metrics: the
// sum of the Adds of each metric and result.
type recorder struct {
	metrics.Recorder
	mu   sync.Mutex
	adds map[string]float64
}

func (r *recorder) Add(name string, labels map[string]string, value float64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.adds == nil {
		r.adds = map[string]float64{}
	}
	r.adds[name+"/"+labels["result"]] += value
	return nil
}

// deliveries is the number of delivery attempts reported with result.
func (r *recorder) deliveries(result string) float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.adds[metrics.WebhookDeliveriesTotal+"/"+result]
}

// hooksPath is the path of the webhook collection of the workspace slug.
func hooksPath(slug string) string { return "/api/v1/workspaces/" + slug + "/webhooks" }

// hookPath is the path of the subscription id of the workspace slug.
func hookPath(slug, id string) string { return hooksPath(slug) + "/" + id }

// create sends a create of body on the workspace slug as credential.
func (w *world) create(t *testing.T, credential, slug string, body any) (int, []byte) {
	t.Helper()
	return w.Call(t, http.MethodPost, hooksPath(slug), credential, body)
}

// mustCreate creates a subscription of url on slug as the owner, fails the
// test unless it is answered 201, and returns the answer.
func (w *world) mustCreate(t *testing.T, slug, url string) map[string]any {
	t.Helper()
	return w.mustCreateWith(t, slug, map[string]any{"url": url})
}

// mustCreateWith creates a subscription of body on slug as the owner, fails
// the test unless it is answered 201, and returns the answer.
func (w *world) mustCreateWith(t *testing.T, slug string, body map[string]any) map[string]any {
	t.Helper()
	status, raw := w.create(t, w.ownerKey, slug, body)
	if status != http.StatusCreated {
		t.Fatalf("create on %s = %d %s, want 201", slug, status, raw)
	}
	return decode(t, raw)
}

// count is the number of subscriptions of the workspace slug, "" for all.
func (w *world) count(t *testing.T, slug string) int {
	t.Helper()
	var n int
	err := w.Store.Main().QueryRow(`SELECT count(*) FROM webhook_subscriptions WHERE ? = '' OR workspace = ?`, slug, slug).Scan(&n)
	if err != nil {
		t.Fatalf("count the subscriptions: %v", err)
	}
	return n
}

// hubEvent is a hub event as the tests read it from the event log.
type hubEvent struct {
	Seq          int64
	Type         string
	Workspace    sql.NullString
	ActorType    string
	ActorID      sql.NullString
	ResourceType string
	ResourceID   string
	Metadata     map[string]any
}

// events are the hub events of the type typ in the log, oldest first.
func (w *world) events(t *testing.T, typ string) []hubEvent {
	t.Helper()
	rows, err := w.Store.Main().QueryContext(context.Background(),
		`SELECT seq, type, workspace, actor_type, actor_id, resource_type, resource_id, metadata
		 FROM hub_events WHERE type = ? ORDER BY seq`, typ)
	if err != nil {
		t.Fatalf("read the event log: %v", err)
	}
	defer rows.Close()
	var out []hubEvent
	for rows.Next() {
		var e hubEvent
		var meta string
		if err := rows.Scan(&e.Seq, &e.Type, &e.Workspace, &e.ActorType, &e.ActorID, &e.ResourceType, &e.ResourceID, &meta); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(meta), &e.Metadata); err != nil {
			t.Fatalf("metadata %s: %v", meta, err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// lastSeq is the seq of the newest event of the log.
func (w *world) lastSeq(t *testing.T) int64 {
	t.Helper()
	var seq int64
	if err := w.Store.Main().QueryRow(`SELECT coalesce(max(seq), 0) FROM hub_events`).Scan(&seq); err != nil {
		t.Fatalf("read the newest seq: %v", err)
	}
	return seq
}

// emit writes an event of the type typ on the workspace slug, as another
// package of the hub does, and returns its seq; parent is the slug of the
// fork's parent when slug is a task fork, else "".
func (w *world) emit(t *testing.T, slug, typ, parent string) int64 {
	t.Helper()
	return w.write(t, event.Input{
		Type: typ, Workspace: &slug, ActorType: event.ActorSystem,
		ResourceType: "test", ResourceID: "r1", Parent: parent,
	})
}

// write writes the event in to the log and returns its seq.
func (w *world) write(t *testing.T, in event.Input) int64 {
	t.Helper()
	var seq int64
	err := w.Store.Tx(context.Background(), func(tx *sql.Tx) error {
		rec, err := w.log.Emit(context.Background(), tx, in)
		seq = rec.Seq
		return err
	})
	if err != nil {
		t.Fatalf("emit %s: %v", in.Type, err)
	}
	return seq
}

// archive sets the status of the workspace slug to archived.
func (w *world) archive(t *testing.T, slug string) {
	t.Helper()
	if _, err := w.Store.Main().Exec(`UPDATE workspaces SET status = 'archived' WHERE slug = ?`, slug); err != nil {
		t.Fatalf("archive %s: %v", slug, err)
	}
}

// configured is every subscription's row as the routes write it, every
// column as text, ordered by id, so that two snapshots compare equal only
// when no route changed a subscription. The columns the delivery loop moves
// as it goes, the position and the outcome of the last delivery, are left
// out.
func (w *world) configured(t *testing.T) []string {
	t.Helper()
	rows, err := w.Store.Main().Query(`SELECT id, workspace, url, types, include_forks, description, state,
		created_by, created_at, updated_at, secret_sealed FROM webhook_subscriptions ORDER BY id`)
	if err != nil {
		t.Fatalf("read the subscriptions: %v", err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprint(vals...))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// decode decodes a JSON object.
func decode(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return m
}

// errorOf is the error member of an error envelope.
func errorOf(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	e, ok := decode(t, raw)["error"].(map[string]any)
	if !ok {
		t.Fatalf("no error envelope in %s", raw)
	}
	return e
}

// insecure lets a subscription deliver to the tests' http receivers on
// 127.0.0.1.
const insecure = "[webhooks]\nallow_insecure = true\n"

// delivered is a request a receiver got: the event's seq and type, the
// delivery's id, the timestamp and the signature from its headers, and its
// body.
type delivered struct {
	seq       int64
	typ       string
	delivery  string
	timestamp string
	signature string
	body      []byte
}

// inbox is a webhook receiver on 127.0.0.1 that records every request and
// answers it with the status answer returns. stop is closed when the test
// ends, before the server closes, so that an answer that waits lets the test
// end.
type inbox struct {
	*httptest.Server
	mu  sync.Mutex
	got []delivered
}

func newInbox(t *testing.T, answer func(d delivered, stop <-chan struct{}) int) *inbox {
	t.Helper()
	in := &inbox{}
	stop := make(chan struct{})
	in.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seq, _ := strconv.ParseInt(r.Header.Get("Parley-Seq"), 10, 64)
		d := delivered{
			seq: seq, typ: r.Header.Get("Parley-Event"), delivery: r.Header.Get("Parley-Delivery"),
			timestamp: r.Header.Get("Parley-Timestamp"), signature: r.Header.Get("Parley-Signature"), body: body,
		}
		in.mu.Lock()
		in.got = append(in.got, d)
		in.mu.Unlock()
		w.WriteHeader(answer(d, stop))
	}))
	t.Cleanup(in.Close)
	t.Cleanup(func() { close(stop) })
	return in
}

// answerOK answers every request 200.
func answerOK(delivered, <-chan struct{}) int { return http.StatusOK }

// url is the receiver's webhook URL.
func (in *inbox) url() string { return in.URL + "/hook" }

// requests are the requests the receiver got, in arrival order.
func (in *inbox) requests() []delivered {
	in.mu.Lock()
	defer in.mu.Unlock()
	return append([]delivered(nil), in.got...)
}

// seqs are the seqs of the requests the receiver got, in arrival order.
func (in *inbox) seqs() []int64 {
	var out []int64
	for _, d := range in.requests() {
		out = append(out, d.seq)
	}
	return out
}

// subscribe creates a subscription of body on slug as the owner, fails the
// test unless it is answered 201, and returns its id.
func (w *world) subscribe(t *testing.T, slug string, body map[string]any) string {
	t.Helper()
	id, _ := w.mustCreateWith(t, slug, body)["id"].(string)
	return id
}

// subscriptionRow is the stored state of a subscription the delivery loop
// changes.
type subscriptionRow struct {
	position       int64
	state          string
	lastStatus     sql.NullString
	lastDeliveryAt sql.NullInt64
	failingSince   sql.NullInt64
}

// row reads the stored state of the subscription id.
func (w *world) row(t *testing.T, id string) subscriptionRow {
	t.Helper()
	var r subscriptionRow
	err := w.Store.Main().QueryRow(`SELECT position, state, last_status, last_delivery_at, failing_since
		FROM webhook_subscriptions WHERE id = ?`, id).Scan(&r.position, &r.state, &r.lastStatus, &r.lastDeliveryAt, &r.failingSince)
	if err != nil {
		t.Fatalf("read event webhook %s: %v", id, err)
	}
	return r
}

// deliveryRow is a stored delivery record.
type deliveryRow struct {
	id            string
	seq           int64
	typ           string
	status        string
	attempts      int
	responseCode  sql.NullInt64
	err           sql.NullString
	lastAttemptAt sql.NullInt64
	nextAttemptAt sql.NullInt64
}

// deliveries reads the delivery records of the subscription id, by seq.
func (w *world) deliveries(t *testing.T, id string) []deliveryRow {
	t.Helper()
	rows, err := w.Store.Main().Query(`SELECT id, seq, type, status, attempts, response_code, error, last_attempt_at, next_attempt_at
		FROM webhook_deliveries WHERE subscription_id = ? ORDER BY seq`, id)
	if err != nil {
		t.Fatalf("read the deliveries of %s: %v", id, err)
	}
	defer rows.Close()
	var out []deliveryRow
	for rows.Next() {
		var d deliveryRow
		if err := rows.Scan(&d.id, &d.seq, &d.typ, &d.status, &d.attempts, &d.responseCode, &d.err, &d.lastAttemptAt, &d.nextAttemptAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// settled reports whether the subscription id has examined the log up to
// its newest event and has no pending delivery.
func (w *world) settled(t *testing.T, id string) bool {
	t.Helper()
	if w.row(t, id).position != w.lastSeq(t) {
		return false
	}
	for _, d := range w.deliveries(t, id) {
		if d.status == "pending" {
			return false
		}
	}
	return true
}

// retrying waits until the pending delivery of the subscription id has had
// attempts attempts and has its next one scheduled, and the loop waits for
// it, and returns it.
func (w *world) retrying(t *testing.T, id string, attempts int) deliveryRow {
	t.Helper()
	var d deliveryRow
	hubtest.Eventually(t, fmt.Sprintf("attempt %d to fail and the next to be scheduled", attempts), func() bool {
		for _, r := range w.deliveries(t, id) {
			if r.status == "pending" && r.attempts == attempts && r.nextAttemptAt.Valid && w.waitsFor(r.nextAttemptAt.Int64) {
				d = r
				return true
			}
		}
		return false
	})
	return d
}

// waitsFor reports whether the clock has reached the stored time at, or a
// timer waits for it. The loop records the next attempt before it arms the
// timer for it, from a reading of the clock it took before: moving the clock
// in between would arm the timer past the attempt, where nothing fires it.
func (w *world) waitsFor(at int64) bool {
	due := timeAt(at)
	return !due.After(w.clock.Now()) || w.clock.armed(due)
}

// drive moves the clock step at a time, as time passing would, until cond
// holds, and fails the test when it does not within 10 s of real time.
func (w *world) drive(t *testing.T, what string, step time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("drove the clock for 10 s waiting for %s", what)
		}
		w.clock.advance(step)
		time.Sleep(5 * time.Millisecond)
	}
}

// maxDriveSteps bounds the attempts retryWhile moves the clock through.
const maxDriveSteps = 300

// answering is a receiver's answer that the test changes as it goes.
type answering struct{ status atomic.Int64 }

func answeringWith(status int) *answering {
	a := &answering{}
	a.status.Store(int64(status))
	return a
}

func (a *answering) answer(delivered, <-chan struct{}) int { return int(a.status.Load()) }

func (a *answering) set(status int) { a.status.Store(int64(status)) }

// retryWhile moves the clock from one scheduled attempt of the subscription
// id to the next, each time once the last attempt is recorded and the loop
// waits for the next, while more holds for the time the next one is due. It
// returns that time, or false when the subscription has nothing left to
// send. It fails the test after maxDriveSteps attempts, more than three days
// of retries take.
func (w *world) retryWhile(t *testing.T, id string, more func(next time.Time) bool) (time.Time, bool) {
	t.Helper()
	for step := 0; ; step++ {
		if step == maxDriveSteps {
			t.Fatalf("moved the clock through %d attempts and the subscription still has one scheduled", step)
		}
		var next time.Time
		var scheduled bool
		hubtest.Eventually(t, "the next attempt to be scheduled", func() bool {
			now := w.clock.Now().UnixNano()
			for _, d := range w.deliveries(t, id) {
				if d.status == "pending" {
					scheduled = d.nextAttemptAt.Valid && d.nextAttemptAt.Int64 > now
					next = time.Unix(0, d.nextAttemptAt.Int64).UTC()
					return scheduled && w.waitsFor(d.nextAttemptAt.Int64)
				}
			}
			r := w.row(t, id)
			return r.state == "disabled" || r.position == w.lastSeq(t)
		})
		if !scheduled || !more(next) {
			return next, scheduled
		}
		w.clock.advance(next.Sub(w.clock.Now()))
	}
}

// holder is a webhook receiver on 127.0.0.1 that answers 200 at once until
// hold is set, and then holds each request until release is called: arrived
// gets a value when a held request has come in, and aborted one when the
// hub ended a held request before its release.
type holder struct {
	*httptest.Server
	hold     atomic.Bool
	arrived  chan struct{}
	aborted  chan struct{}
	released chan struct{}
	once     sync.Once
}

func newHolder(t *testing.T) *holder {
	t.Helper()
	h := &holder{arrived: make(chan struct{}, 1), aborted: make(chan struct{}, 1), released: make(chan struct{})}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if h.hold.Load() {
			h.arrived <- struct{}{}
			select {
			case <-h.released:
			case <-r.Context().Done():
				h.aborted <- struct{}{}
				<-h.released
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(h.Close)
	t.Cleanup(h.release)
	return h
}

// release lets the held requests be answered 200.
func (h *holder) release() { h.once.Do(func() { close(h.released) }) }

// url is the receiver's webhook URL.
func (h *holder) url() string { return h.URL + "/hook" }

// waitArrived waits for a held request, and fails the test when none comes
// within 10 s.
func (h *holder) waitArrived(t *testing.T) {
	t.Helper()
	select {
	case <-h.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("waited 10 s for a request to the receiver")
	}
}
