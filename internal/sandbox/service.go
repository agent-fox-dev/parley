package sandbox

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agent-fox-dev/parley/internal/config"
	"github.com/agent-fox-dev/parley/internal/sandbox/runtime"
	"github.com/agent-fox-dev/parley/internal/scrub"
	"github.com/agent-fox-dev/parley/internal/store"
)

// RuntimeDeps is what a RuntimeFactory builds a client with besides the
// settings: the hub's scrubber, for the client's error texts, and the
// recorder its reachability flag reports to.
type RuntimeDeps struct {
	Scrubber *scrub.Scrubber
	Recorder Recorder
}

// RuntimeFactory builds the runtime client of checked settings with
// sandboxes on. The hub's default builds the OpenShell implementation; a
// test passes one that builds a client of a fake.
type RuntimeFactory func(settings *Settings, deps RuntimeDeps) (runtime.Client, error)

// RuntimeVersion is the sandbox_runtime member of the document of GET
// /version: the supported range and the release read at start.
type RuntimeVersion struct {
	Supported string `json:"supported"`
	Connected string `json:"connected"`
}

// Service is the sandbox feature of one hub: the loaded [sandbox] settings
// and, with sandboxes on, the runtime client the start-up check succeeded
// through. The hub creates it while it composes, before the configuration
// is loaded, so that the parts composed after it can keep it; they read it
// once the hub serves. Configure and Start are called once, in that order,
// before the first request; after that the service does not change.
//
// The service also holds the stored sandboxes: Bind gives it the store, the
// clock, the event component, the metrics recorder and the repositories in
// a start hook, Create stores a new sandbox and Transition moves a record
// from one state to another. The sandbox packages register their hooks on
// it, and the session feature its session-linking rule.
type Service struct {
	settings    *Settings
	externalURL string
	client      runtime.Client
	release     runtime.Release
	releases    ReleaseRange
	scrubber    *scrub.Scrubber
	// source is what the hub-wide list reads; nil until one is registered.
	source Source
	// deps are what the stored sandboxes are worked with, set by Bind.
	deps Deps
	// deleteHooks and purgeHooks are the clean-up other sandbox packages
	// register for the records.
	deleteHooks, purgeHooks hooks
	// mu guards linker, the session-linking rule (nil for none), values,
	// the secret values each sandbox's text is scrubbed of, and hubValues,
	// the value of each hub credential this process minted, which is never
	// stored.
	mu        sync.Mutex
	linker    SessionLinker
	values    map[string]Values
	hubValues map[string]string
	// ruleProvider is the workspace rule provider a create asks, nil for
	// none, and composer the policy composer of a provisioning, nil for the
	// default; both guarded by mu.
	ruleProvider WorkspaceRuleProvider
	composer     PolicyComposer
	// restorer restores a checkpoint into a sandbox created from one, nil
	// for none; guarded by mu.
	restorer Restorer
	// unstored maps each sandbox created in a caller's transaction, whose
	// record may not be committed, to when the provisioner checks that it
	// is; guarded by mu.
	unstored map[string]time.Time
	// wakeup holds a token while a created sandbox waits for the
	// provisioner.
	wakeup chan struct{}
	// changes is notified by the report of every applied transition, for
	// the reads that wait for a sandbox.
	changes notifier
	// use is the table of the routes that use a sandbox.
	use []*useEntry
	// toolDefs keeps the tool definitions read from the sandboxes' tool
	// servers while the sandboxes stay ready.
	toolDefs toolDefs
	// logs is what the log collector tells the reads of the stored logs.
	logs logState
	// observers are told of each operation on a sandbox once it ended.
	observers store.Registry[Observer]
	// checkpointLimit is the size in bytes above which a checkpoint leaves
	// an untracked file out; 0 for CheckpointFileLimit.
	checkpointLimit atomic.Int64
	// lifecycle gives the stops and deletions of one sandbox their turns.
	lifecycle sandboxLocks
	// checkpointing gives the checkpoint attempts of one sandbox their
	// turns; it is not lifecycle, which a stop or a deletion holds while it
	// takes its checkpoint.
	checkpointing sandboxLocks
	// deciding gives the decisions of the proposals of one sandbox their
	// turns, from the first read of the proposal to the commit.
	deciding sandboxLocks
	// promoting gives the approvals for the workspace of one holding
	// workspace their turns, keyed by its slug, from before the identical
	// rule and the limit are looked up to the commit.
	promoting sandboxLocks
}

// NewService returns the service of a hub whose configuration is not loaded
// yet: sandboxes are off until Configure says otherwise.
func NewService() *Service {
	s := &Service{settings: &Settings{}, wakeup: make(chan struct{}, 1)}
	s.use = s.useTable()
	return s
}

// Configure checks the [sandbox] section of cfg (see FromConfig) and keeps
// its settings and [server].external_url. It returns the section's error
// and then keeps nothing.
func (s *Service) Configure(cfg *config.Config) error {
	settings, err := FromConfig(cfg)
	if err != nil {
		return err
	}
	s.settings, s.externalURL = settings, cfg.Server.ExternalURL
	return nil
}

// Settings returns the loaded settings; Enabled is false while sandboxes
// are off.
func (s *Service) Settings() *Settings { return s.settings }

// Enabled reports whether the configuration holds a [sandbox] section.
func (s *Service) Enabled() bool { return s.settings.Enabled }

// ExternalURL returns [server].external_url as the configuration gives it.
func (s *Service) ExternalURL() string { return s.externalURL }

// Start runs the start-up check (RunStartCheck) through client, with the
// external URL Configure kept when opts names none, and keeps the client
// and the release once the check has succeeded. It refuses to run while
// sandboxes are off.
func (s *Service) Start(ctx context.Context, client runtime.Client, opts CheckOptions) error {
	if !s.Enabled() {
		return errors.New("sandboxes are not enabled")
	}
	if opts.ExternalURL == "" {
		opts.ExternalURL = s.externalURL
	}
	release, err := RunStartCheck(ctx, s.settings, client, opts)
	if err != nil {
		return err
	}
	s.client, s.release, s.releases = client, release, opts.Releases
	if s.releases == (ReleaseRange{}) {
		s.releases = SupportedReleases
	}
	return nil
}

// Client returns the runtime client; nil while sandboxes are off or before
// the start-up check has succeeded.
func (s *Service) Client() runtime.Client { return s.client }

// Version returns the sandbox_runtime member of GET /version: the
// supported range and the release the start-up check read. ok is false
// while sandboxes are off or before the check has succeeded. It makes no
// call, so it stays the same while the runtime is unreachable.
func (s *Service) Version() (v RuntimeVersion, ok bool) {
	if s.client == nil {
		return RuntimeVersion{}, false
	}
	return RuntimeVersion{Supported: s.releases.String(), Connected: s.release.Version}, true
}
