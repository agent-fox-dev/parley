package openshell_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"github.com/ai-openshell/sdk-go/openshell/v1/fake"

	"github.com/agent-fox-dev/parley/internal/config"
	"github.com/agent-fox-dev/parley/internal/sandbox"
	"github.com/agent-fox-dev/parley/internal/sandbox/runtime"
	"github.com/agent-fox-dev/parley/internal/sandbox/runtime/openshell/openshelltest"
)

// loadSettings writes config.toml with [server].external_url, the [sandbox]
// section keys (TOML lines) and one profile into a new config dir, next to
// files (name to content), loads it with the sandbox section registered and
// returns the settings. It fails the test on any error.
func loadSettings(t *testing.T, keys string, files map[string]string) *sandbox.Settings {
	t.Helper()
	dir := t.TempDir()
	toml := "[server]\nexternal_url = \"https://hub.test\"\n[sandbox]\n" + keys +
		"\n[[sandbox.profiles]]\nname = \"agent\"\nttl = \"4h\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reg := config.NewRegistry()
	if err := sandbox.Register(reg); err != nil {
		t.Fatal(err)
	}
	cfg, err := reg.Load(config.MapEnv(nil), dir)
	if err != nil {
		t.Fatalf("loading %s: %v", toml, err)
	}
	s, err := sandbox.FromConfig(cfg)
	if err != nil {
		t.Fatalf("checking %s: %v", toml, err)
	}
	return s
}

// gateway is the test gateway with sub-clients a test may replace. The
// replacements answer only while the gateway is reachable.
type gateway struct {
	*openshelltest.Gateway

	// sandboxes, exec, policy, config and logs replace the gateway's
	// sub-clients when they are set.
	sandboxes v1.SandboxInterface
	exec      v1.ExecInterface
	policy    v1.PolicyInterface
	config    v1.ConfigInterface
	logs      v1.SandboxLogsWatchInterface
}

func newGateway(opts ...fake.ClientOption) *gateway {
	return &gateway{Gateway: openshelltest.New(opts...)}
}

// newContractGateway is a test gateway that does what the SDK's in-memory
// client does not: it runs commands as processes of the host, with the
// contract's directory /w in a directory of the test, keeps policy drafts,
// and holds the provider profile anthropic, with one credential, in the
// workspace parley, as a gateway that ships it does. The drafts it returns
// add the proposals.
func newContractGateway(t *testing.T) (*gateway, *drafts) {
	g := newGateway()
	g.exec = processExec{sandboxes: g.Fake().Sandboxes(), dir: t.TempDir(), root: t.TempDir()}
	d := &drafts{PolicyInterface: g.Fake().Policy(), sandboxes: g.Fake().Sandboxes(), chunks: map[string][]v1.PolicyChunk{}}
	g.policy = d
	g.AddProfile("parley", v1.ProviderProfile{ID: "anthropic", Credentials: []v1.ProfileCredential{{Name: "api_key", EnvVars: []string{"ANTHROPIC_API_KEY"}}}})
	return g, d
}

func (g *gateway) Sandboxes() v1.SandboxInterface {
	if g.sandboxes != nil && !g.Unreachable() {
		return g.sandboxes
	}
	return g.Gateway.Sandboxes()
}

func (g *gateway) Exec() v1.ExecInterface {
	if g.exec != nil && !g.Unreachable() {
		return g.exec
	}
	return g.Gateway.Exec()
}

func (g *gateway) Config() v1.ConfigInterface {
	if g.config != nil && !g.Unreachable() {
		return g.config
	}
	return g.Gateway.Config()
}

func (g *gateway) SandboxLogsWatch() v1.SandboxLogsWatchInterface {
	if g.logs != nil && !g.Unreachable() {
		return g.logs
	}
	return g.Gateway.SandboxLogsWatch()
}

func (g *gateway) Policy() v1.PolicyInterface {
	if g.policy != nil && !g.Unreachable() {
		return g.policy
	}
	return g.Gateway.Policy()
}

// sandboxesStub answers Get, Create and GetLogs with its functions when
// they are set, and every other call with the sub-client it embeds.
type sandboxesStub struct {
	v1.SandboxInterface
	get    func(ctx context.Context, workspace, name string) (*v1.Sandbox, error)
	create func(ctx context.Context, workspace, name string, spec *v1.SandboxSpec) (*v1.Sandbox, error)
	logs   func(ctx context.Context, workspace, name string) (*v1.LogResult, error)
}

func (s sandboxesStub) GetLogs(ctx context.Context, workspace, name string, opts ...v1.LogOption) (*v1.LogResult, error) {
	if s.logs != nil {
		return s.logs(ctx, workspace, name)
	}
	return s.SandboxInterface.GetLogs(ctx, workspace, name, opts...)
}

// startsMain makes g start the command a sandbox is created with as a
// process of the host, as the gateway starts a sandbox's main process, and
// stop it when the test ends.
func startsMain(t *testing.T, g *gateway) {
	inner := g.Fake().Sandboxes()
	g.sandboxes = sandboxesStub{SandboxInterface: inner, create: func(ctx context.Context, workspace, name string, spec *v1.SandboxSpec) (*v1.Sandbox, error) {
		if len(spec.Command) > 0 {
			cmd := exec.Command(spec.Command[0], spec.Command[1:]...)
			if err := cmd.Start(); err != nil {
				return nil, err
			}
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			})
		}
		return inner.Create(ctx, workspace, name, spec)
	}}
}

// logsWatch answers WatchLogs with the events of its function.
type logsWatch func(ctx context.Context, workspace, name string) (<-chan v1.Event[*v1.WatchLogEvent], error)

func (l logsWatch) WatchLogs(ctx context.Context, workspace, name string, _ ...v1.WatchLogsOptions) (v1.WatchInterface[*v1.WatchLogEvent], error) {
	ch, err := l(ctx, workspace, name)
	if err != nil {
		return nil, err
	}
	return watch(ch), nil
}

type watch <-chan v1.Event[*v1.WatchLogEvent]

func (w watch) ResultChan() <-chan v1.Event[*v1.WatchLogEvent] { return w }
func (w watch) Stop()                                          {}

// configStub remembers the updates it is given; the rest of the
// configuration interface is the sub-client's it embeds.
type configStub struct {
	v1.ConfigInterface
	mu      sync.Mutex
	updates []*v1.ConfigUpdate
}

func (c *configStub) Update(_ context.Context, _ string, u *v1.ConfigUpdate) (*v1.ConfigUpdateResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.updates = append(c.updates, u)
	return &v1.ConfigUpdateResult{}, nil
}

func (s sandboxesStub) Get(ctx context.Context, workspace, name string) (*v1.Sandbox, error) {
	if s.get != nil {
		return s.get(ctx, workspace, name)
	}
	return s.SandboxInterface.Get(ctx, workspace, name)
}

func (s sandboxesStub) Create(ctx context.Context, workspace, name string, spec *v1.SandboxSpec, opts ...v1.CreateOption) (*v1.Sandbox, error) {
	if s.create != nil {
		return s.create(ctx, workspace, name, spec)
	}
	return s.SandboxInterface.Create(ctx, workspace, name, spec, opts...)
}

// execStub answers Stream with its function.
type execStub struct {
	v1.ExecInterface
	stream func(ctx context.Context, workspace, sandbox string, command []string) (v1.ExecStream, error)
}

func (e execStub) Stream(ctx context.Context, workspace, sandbox string, command []string, _ ...v1.ExecOptions) (v1.ExecStream, error) {
	return e.stream(ctx, workspace, sandbox, command)
}

// scriptedStream is an exec stream that delivers its chunks, then ends with
// its exit code.
type scriptedStream struct {
	chunks []v1.ExecChunk
	code   int
}

func (s *scriptedStream) Next() (*v1.ExecChunk, error) {
	if len(s.chunks) == 0 {
		return nil, io.EOF
	}
	ch := s.chunks[0]
	s.chunks = s.chunks[1:]
	return &ch, nil
}

func (s *scriptedStream) ExitCode() (int, error) { return s.code, nil }
func (s *scriptedStream) Close() error           { return nil }

// processExec runs the commands of the sandboxes the SDK's in-memory client
// holds as processes of the host, in dir, with the environment of the
// options added to the test's. A stream delivers the output as the command
// writes it, and its command is stopped when its context ends. With root
// set, a sandbox's directory /w is the directory w of root: an argument
// that names a path in /w names that path there.
type processExec struct {
	sandboxes v1.SandboxInterface
	dir       string
	root      string
}

func (e processExec) command(ctx context.Context, workspace, sandbox string, command []string, opts []v1.ExecOptions) (*exec.Cmd, error) {
	if _, err := e.sandboxes.Get(ctx, workspace, sandbox); err != nil {
		return nil, err
	}
	if len(command) == 0 {
		return nil, &v1.StatusError{Code: v1.ErrorInvalidArgument, Message: "no command"}
	}
	if e.root != "" {
		command = slices.Clone(command)
		for i, arg := range command {
			if arg == "/w" || strings.HasPrefix(arg, "/w/") {
				command[i] = filepath.Join(e.root, arg)
			}
		}
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Dir = e.dir
	cmd.Env = os.Environ()
	for _, o := range opts {
		for k, v := range o.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	return cmd, nil
}

// exitCode is the exit code of a command that ended with err, and the error
// of one that could not run.
func exitCode(err error) (int, error) {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}

func (e processExec) Run(ctx context.Context, workspace, sandbox string, command []string, opts ...v1.ExecOptions) (*v1.ExecResult, error) {
	cmd, err := e.command(ctx, workspace, sandbox, command, opts)
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code, err := exitCode(cmd.Run())
	if err != nil {
		return nil, err
	}
	return &v1.ExecResult{ExitCode: code, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
}

func (e processExec) Stream(ctx context.Context, workspace, sandbox string, command []string, opts ...v1.ExecOptions) (v1.ExecStream, error) {
	cmd, err := e.command(ctx, workspace, sandbox, command, opts)
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	s := &processStream{cmd: cmd, chunks: make(chan v1.ExecChunk)}
	var wg sync.WaitGroup
	for stream, pipe := range map[v1.StreamType]io.Reader{v1.StreamStdout: stdout, v1.StreamStderr: stderr} {
		wg.Go(func() {
			for {
				buf := make([]byte, 32<<10)
				n, err := pipe.Read(buf)
				if n > 0 {
					s.chunks <- v1.ExecChunk{Stream: stream, Data: buf[:n]}
				}
				if err != nil {
					return
				}
			}
		})
	}
	go func() {
		wg.Wait()
		s.code, s.err = exitCode(cmd.Wait())
		close(s.chunks)
	}()
	return s, nil
}

// processStream is the output of a running command; code and err are set
// before chunks is closed.
type processStream struct {
	cmd    *exec.Cmd
	chunks chan v1.ExecChunk
	code   int
	err    error
}

func (s *processStream) Next() (*v1.ExecChunk, error) {
	ch, ok := <-s.chunks
	if !ok {
		return nil, io.EOF
	}
	return &ch, nil
}

func (s *processStream) ExitCode() (int, error) { return s.code, s.err }

func (s *processStream) Close() error {
	_ = s.cmd.Process.Kill()
	for range s.chunks {
	}
	return nil
}

// Interactive runs the command with its input from Write and its stdout and
// stderr to Read; the terminal size is not used.
func (e processExec) Interactive(ctx context.Context, workspace, sandbox string, command []string, _, _ uint32, opts ...v1.ExecOptions) (v1.InteractiveSession, error) {
	cmd, err := e.command(ctx, workspace, sandbox, command, opts)
	if err != nil {
		return nil, err
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		_ = out.Close()
		return nil, err
	}
	return &processSession{cmd: cmd, in: in, out: out}, nil
}

type processSession struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  *os.File
	once sync.Once
	code int
	err  error
}

func (s *processSession) Read(p []byte) (int, error)  { return s.out.Read(p) }
func (s *processSession) Write(p []byte) (int, error) { return s.in.Write(p) }
func (s *processSession) Resize(uint32, uint32) error { return nil }

// ExitCode ends the input and waits for the command.
func (s *processSession) ExitCode() (int, error) {
	s.once.Do(func() {
		_ = s.in.Close()
		s.code, s.err = exitCode(s.cmd.Wait())
	})
	return s.code, s.err
}

func (s *processSession) Close() error {
	_ = s.in.Close()
	_ = s.cmd.Process.Kill()
	_, _ = s.ExitCode()
	return s.out.Close()
}

// drafts keeps the policy draft chunks of the sandboxes the SDK's in-memory
// client holds, by workspace and sandbox; the rest of the policy interface
// is the in-memory client's. GetDraft returns every chunk whatever its
// status.
type drafts struct {
	v1.PolicyInterface
	sandboxes v1.SandboxInterface

	mu     sync.Mutex
	chunks map[string][]v1.PolicyChunk // by workspace + "/" + sandbox
	last   int
}

// add adds a pending chunk proposing p's rule to p's sandbox, with p's
// summary as its rationale and p's findings as its security notes, and
// returns its id.
func (d *drafts) add(workspace string, p runtime.Proposal) string {
	var rule v1.NetworkPolicyRule
	if err := json.Unmarshal(p.Rule.Body, &rule); err != nil {
		panic("proposal rule " + p.Rule.Name + ": " + err.Error())
	}
	rule.Name = p.Rule.Name
	notes := make([]string, len(p.Findings))
	for i, f := range p.Findings {
		notes[i] = f.Message
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.last++
	id := strconv.Itoa(d.last)
	key := workspace + "/" + p.Sandbox
	d.chunks[key] = append(d.chunks[key], v1.PolicyChunk{
		ID:            id,
		Status:        "pending",
		RuleName:      p.Rule.Name,
		ProposedRule:  &rule,
		Rationale:     p.Summary,
		SecurityNotes: strings.Join(notes, "; "),
		ReviewToken:   "review-" + id,
	})
	return id
}

func (d *drafts) GetDraft(ctx context.Context, workspace, sandbox string, _ ...v1.GetDraftOption) (*v1.DraftPolicy, error) {
	if _, err := d.sandboxes.Get(ctx, workspace, sandbox); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return &v1.DraftPolicy{Chunks: slices.Clone(d.chunks[workspace+"/"+sandbox])}, nil
}

// decide gives a pending chunk its decision.
func (d *drafts) decide(workspace, sandbox, id string, decide func(*v1.PolicyChunk) error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, ch := range d.chunks[workspace+"/"+sandbox] {
		if ch.ID != id {
			continue
		}
		if ch.Status != "pending" {
			return &v1.StatusError{Code: v1.ErrorConflict, Message: "chunk " + id + " is " + ch.Status}
		}
		return decide(&d.chunks[workspace+"/"+sandbox][i])
	}
	return &v1.StatusError{Code: v1.ErrorNotFound, Message: "chunk " + id + " not found"}
}

func (d *drafts) ApproveDraftChunk(_ context.Context, workspace, sandbox, id, token string) (*v1.ApproveResult, error) {
	err := d.decide(workspace, sandbox, id, func(ch *v1.PolicyChunk) error {
		if token != ch.ReviewToken {
			return &v1.StatusError{Code: v1.ErrorConflict, Message: "stale review token"}
		}
		ch.Status = "approved"
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &v1.ApproveResult{}, nil
}

func (d *drafts) RejectDraftChunk(_ context.Context, workspace, sandbox, id, reason string) error {
	return d.decide(workspace, sandbox, id, func(ch *v1.PolicyChunk) error {
		ch.Status, ch.RejectionReason = "rejected", reason
		return nil
	})
}
