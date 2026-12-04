package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/globulario/sensei-code/internal/behavioral"
	"github.com/globulario/sensei-code/internal/pyparse"
)

type Permissions struct {
	ReadRepository  bool `json:"read_repository"`
	WriteCandidates bool `json:"write_candidates"`
	CreateWorktrees bool `json:"create_worktrees"`
	// RunFormatters is separate from builds and tests because a formatter can
	// rewrite the candidate. A check that mutates invalidates every piece of
	// evidence gathered before it, so it cannot be lumped in with the checks
	// that only certify.
	RunFormatters    bool `json:"run_formatters"`
	RunBuilds        bool `json:"run_builds"`
	RunTests         bool `json:"run_tests"`
	LocalCommit      bool `json:"local_commit"`
	Push             bool `json:"push"`
	ForcePush        bool `json:"force_push"`
	ProductionDeploy bool `json:"production_deploy"`
}

type Agent struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	// Graph declares how this provider reaches the awareness graph. Empty or
	// "mcp": the engine binds it to the graph it verified, per provider, and
	// refuses to run a provider it cannot bind -- "unbound" must never look
	// like "bound". "none": the provider consumes no graph at all (a
	// deterministic stub, a tool with no MCP), so there is nothing to bind and
	// nothing to diverge. A declaration, so the exception is visible in config
	// rather than inferred from a command name.
	Graph string `json:"graph,omitempty"`
}

// ConsumesGraph reports whether the engine must bind this provider to the
// verified graph before running it.
func (a Agent) ConsumesGraph() bool {
	return !strings.EqualFold(strings.TrimSpace(a.Graph), "none")
}

type Workflow struct {
	ReviewCycles int `json:"review_cycles"`
	// OwnerAttestation grants this workspace's local operator the authority to
	// advance a candidate on a relayed review that established no independence,
	// as a recorded human override.
	//
	// Off unless the owner turns it on, and deliberately configuration rather
	// than something a run can decide: the question "may a human override this
	// obligation here" is the owner's answer about this repository, not a
	// property of the candidate being judged.
	OwnerAttestation bool `json:"owner_attestation,omitempty"`
	// PublishBase is the branch a pull request targets. Empty lets the host
	// choose its own default rather than Sensei Code guessing one.
	PublishBase string `json:"publish_base,omitempty"`
}

type Config struct {
	Sensei struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
		// Repository is the "owner/name" repository whose commits the awareness
		// graph is built from -- the authority domain that owns
		// graph_build_commit.
		//
		// It is a DIFFERENT repository from the workspace in every installation
		// that governs one project with another project's graph, which is this
		// one: graph commit 05feaf64d2694e97ac42b6bb93fbb49b9851a1f1 lives in
		// globulario/sensei while the governed workspace is
		// globulario/sensei-code.
		//
		// Stated rather than derived, and deliberately left empty by Default().
		// There is no honest way to compute it: taking the workspace remote is
		// the guess that sent a graph commit to a repository that never held it,
		// and a built-in value would be that same guess frozen into the binary.
		// Unset means the architecture binding has no graph provenance pair, and
		// the architect turn refuses before publishing anything.
		Repository string `json:"repository,omitempty"`
	} `json:"sensei"`
	// Architect is the first architectural authority, and Architects is the
	// bounded set to fall back through when it cannot be obtained.
	//
	// The architect role draws the same pool that empties: its Command is the
	// authenticated ChatGPT transport, so when that account is out of quota the
	// role has nowhere to go. Measured 2026-09-24: two bounded waits and a whole
	// governed run were spent on an account whose seven-day pool was exhausted
	// with a published reset 49 minutes later. The alternates exist for the same
	// reason the reviewer's do -- an architect that is out of quota, unreachable
	// or returning unparseable output should cost a fallback rather than a run.
	//
	// They are a roster of ARCHITECTS, not a reuse of Implementors: an
	// implementor is configured with write capability, and the architect stage
	// proposes without editing.
	Architect    Agent   `json:"architect"`
	Architects   []Agent `json:"architects,omitempty"`
	Implementors []Agent `json:"implementors"`
	// Reviewer is the first independent reviewer, and Reviewers is the bounded
	// set to fall back through when it cannot do the job.
	//
	// They are a separate roster from Implementors rather than the same list
	// reused, and the difference is not cosmetic: an implementor is configured
	// with write capability, so reviewing with an implementor's argv would hand
	// the reviewer a sandbox it can edit in. A read-only reviewer that is asked
	// to attack a candidate must not be able to fix it and report it clean.
	Reviewer  Agent   `json:"reviewer"`
	Reviewers []Agent `json:"reviewers,omitempty"`
	// GitHubBridge carries architect and reviewer turns over a GitHub mailbox
	// instead of a local provider command line.
	//
	// It lives in configuration rather than only on `control`'s flags because
	// the capability and the surface that can ANSWER a human-owned decision
	// were in different processes: control could reach the bridge but had no
	// way to resolve an authority boundary, while the TUI could resolve one and
	// had no bridge. A governed run that escalates needs both, so both must be
	// reachable from one process.
	//
	// Zero value means no bridge, which is every existing installation: a
	// config file that does not mention it behaves exactly as before.
	GitHubBridge GitHubBridge      `json:"github_bridge,omitempty"`
	Workflow     Workflow          `json:"workflow"`
	Behavioral   behavioral.Config `json:"behavioral"`
	Permissions  Permissions       `json:"permissions"`
	Validation   Validation        `json:"validation"`
	// ExecBinding selects the N3 execution profile for implementers. Zero
	// value is off, which is every existing installation: the implementer is
	// launched exactly as before, and saved exactly as before: omitzero,
	// because omitempty never omits a struct.
	ExecBinding ExecBinding `json:"exec_binding,omitzero"`
	// PythonParser is the owner's approval of the ONE CPython interpreter
	// sensei-code may run to parse Python source and read pyproject.toml
	// (RULING-386 §13-15). Zero value approves nothing, so every Python
	// grant that needs a parse refuses: a measured interpreter is never its
	// own approval: `sensei-code python-parser measure <python>` reports an
	// identity for the owner to inspect and, if they choose, copy here.
	PythonParser pyparse.Approval `json:"python_parser,omitzero"`

	// Source records where this configuration came from. It is not persisted:
	// it is a fact about THIS load, not about the file.
	//
	// It exists because a diagnostic that cannot tell a repository's stated
	// choice from a built-in fallback will report the fallback as though the
	// repository had asserted it. That is how `doctor` came to announce that
	// this repository "certifies against" an address nothing here had ever
	// named, and prescribe a repair that pointed agents at another
	// repository's graph.
	Source Source `json:"-"`
}

// Source is the provenance of a loaded configuration.
type Source string

const (
	// FromRepository means .sensei-code/config.json supplied the values.
	FromRepository Source = "repository"
	// FromDefault means no configuration exists and the built-in values are in
	// use. A default is a starting point, never evidence about the repository.
	FromDefault Source = "default"
)

// SenseiAddressIsStated reports whether the Sensei endpoint in use was chosen
// for this repository, rather than inherited from the built-in default.
//
// Callers use it to decide whether a divergent agent entry is drift or merely
// unproven: without a stated address there is nothing to be drifting FROM.
func (c Config) SenseiAddressIsStated() bool { return c.Source == FromRepository }

func Default() Config {
	var c Config
	c.Source = FromDefault
	c.Sensei.Command = "awareness-mcp"
	c.Sensei.Args = []string{"--awareness-addr", "localhost:10120"}
	// ChatGPT is the first-version architectural authority, and it is the agent
	// the human talks to. The codex binary is retained only because its
	// app-server is the authenticated ChatGPT transport; agent.CLI does not
	// invoke a one-shot codex exec for this role.
	c.Architect = Agent{Name: "chatgpt", Command: "codex"}
	c.Implementors = []Agent{
		// --verbose is required: claude refuses --output-format=stream-json
		// without it under --print, so the worker exited 1 before doing any work.
		{Name: "claude", Command: "claude", Args: []string{"-p", "--output-format", "stream-json", "--verbose", "--permission-mode", "bypassPermissions"}},
		{Name: "codex", Command: "codex", Args: []string{"exec", "--sandbox", "workspace-write", "-"}},
	}
	c.Reviewer = Agent{Name: "codex", Command: "codex", Args: []string{"exec", "--sandbox", "read-only", "-"}}
	// The alternates exist so a reviewer that is out of quota, unreachable or
	// returning unparseable output costs a fallback rather than a person's
	// attention. Both are read-only: claude reviews in plan mode, which refuses
	// edits, for the same reason codex reviews in a read-only sandbox.
	c.Reviewers = []Agent{
		c.Reviewer,
		{Name: "claude", Command: "claude", Args: []string{"-p", "--output-format", "stream-json", "--verbose", "--permission-mode", "plan"}},
	}
	c.Workflow = Workflow{ReviewCycles: 3}
	// Reporting is opt-in and unscoped by default: filing this repository's
	// outcomes against a guessed project or domain would corrupt somebody
	// else's principles.
	c.Behavioral = behavioral.Config{Enabled: false, Domain: "sensei_code"}
	c.Permissions = Permissions{
		ReadRepository:  true,
		WriteCandidates: true,
		CreateWorktrees: true,
		RunFormatters:   true,
		RunBuilds:       true,
		RunTests:        true,
		LocalCommit:     true,
	}
	c.Validation = defaultValidation()
	return c
}

// Validation is the set of checks a candidate must pass before a reviewer can
// accept it. They are configuration rather than hard-coded, because what proves
// a change in one repository proves nothing in another -- but they default to
// this project's own, which are the ones AGENTS.md already requires.
type Validation struct {
	// Format may rewrite the candidate and therefore runs first. Its own
	// evidence is discarded, because it describes the bytes before the rewrite.
	Format []Command `json:"format"`
	// FormatVerify proves formatting holds for the bytes that will actually be
	// reviewed. It must not mutate.
	//
	// This exists because discarding the formatter's evidence left the reviewer
	// unable to see that a mandated format check had run at all, and it refused
	// on those grounds -- correctly, and with no way for any worker to satisfy
	// it. A passing non-mutating verification bound to the final digest is also
	// simply better evidence than a record of a rewrite: it states that the
	// reviewed candidate is formatted, rather than that something once
	// reformatted something.
	FormatVerify []Command `json:"format_verify"`
	// Vet, Build and Test certify without mutating.
	Vet   []Command `json:"vet"`
	Build []Command `json:"build"`
	Test  []Command `json:"test"`
	// Confined selects confined validation (N4): every command above, the
	// formatter included, and every baseline attribution and named required
	// test runs under the pinned D2 profile through the launcher status
	// protocol, or is refused. ExecBinding.Enabled makes it mandatory
	// whatever this says. False with ExecBinding off is the unconfined
	// broker, and its evidence never claims confinement.
	Confined bool `json:"confined,omitempty"`
	// Confinement is the pinned D2 profile confined validation runs under.
	// Unset is ExecBinding.Confinement; with neither, every check is refused.
	// It never means unconfined.
	Confinement Confinement `json:"confinement,omitzero"`
}

// ReviewRoster is the bounded set of independent reviewers, in fallback order.
//
// A configuration that names only the single Reviewer still gets a roster of
// one rather than an empty one: a deployment with no alternate is a real and
// supportable state, and it should fail by exhausting a bounded set rather than
// by finding no set at all.
func (c Config) ReviewRoster() []Agent {
	if len(c.Reviewers) != 0 {
		return c.Reviewers
	}
	if strings.TrimSpace(c.Reviewer.Name) == "" {
		return nil
	}
	return []Agent{c.Reviewer}
}

// ArchitectRoster is the bounded set of architects, in fallback order.
//
// Deliberately identical in shape to ReviewRoster, including its stated
// property: a configuration naming only the single Architect still gets a
// roster of ONE rather than an empty one. A deployment with no alternate is a
// real and supportable state, and when no architect can be obtained it should
// end by exhausting a bounded set rather than by finding no set at all --
// exhaustion of nothing cannot be reported as exhaustion.
func (c Config) ArchitectRoster() []Agent {
	if len(c.Architects) != 0 {
		return c.Architects
	}
	if strings.TrimSpace(c.Architect.Name) == "" {
		return nil
	}
	return []Agent{c.Architect}
}

// ExecBinding is the N3 execution profile: an implementer reaches the
// candidate only through the engine's task-bound read_file, apply_patch and
// run_check service, and no built-in tool.
//
// It is configuration in the canonical checkout, never in the candidate: the
// candidate cannot change the client configuration, the server command, the
// socket it reaches or the confinement its checks run under.
type ExecBinding struct {
	Enabled bool `json:"enabled,omitempty"`
	// RuntimeDir is where each invocation's private 0700 directory -- socket
	// and generated client configuration -- is created. Empty is the system
	// temporary directory. It must lie outside every candidate worktree.
	RuntimeDir string `json:"runtime_dir,omitempty"`
	// ShimCommand is the sensei-code binary the client launches as its MCP
	// server. Empty is this process's own executable.
	ShimCommand string `json:"shim_command,omitempty"`
	// Confinement is the mandatory pinned D2 profile run_check executes
	// under. Unset refuses every check; it never means unconfined.
	Confinement Confinement `json:"confinement,omitzero"`
	// DisabledPlugins are client plugins the trusted client settings turn
	// off IN ADDITION to DefaultDisabledPlugins, which always apply: this
	// list can narrow the client, never re-enable a mandatory exclusion.
	DisabledPlugins []string `json:"disabled_plugins,omitempty"`
}

// Confinement is a pinned execution wrapper, invoked as
// `command args... -- check-command check-args...`.
type Confinement struct {
	Profile string   `json:"profile,omitempty"`
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	// SHA256 is the digest the wrapper binary must have.
	SHA256 string `json:"sha256,omitempty"`
	// FailureExit is the wrapper's own failure status; zero means 125.
	FailureExit int `json:"failure_exit,omitempty"`
}

// DefaultDisabledPlugins are the claude builtin plugins RULING-302 Q5
// requires disabled in the trusted client settings. claude keys
// enabledPlugins by the canonical "<name>@builtin" identifier; a bare name
// disables nothing (RULING-307: measured with the real 2.1.296 client).
var DefaultDisabledPlugins = []string{"cc-plugin-agents-md@builtin", "cc-plugin-plugin-authoring@builtin", "cc-plugin-telemetry@builtin"}

// Command is one executable check.
type Command struct {
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	// FailIfOutput treats any output as failure even on a zero exit, for
	// verifiers that report by printing rather than by exit status.
	FailIfOutput bool `json:"fail_if_output,omitempty"`
}

func defaultValidation() Validation {
	return Validation{
		Format:       []Command{{Command: "gofmt", Args: []string{"-w", "cmd", "internal"}}},
		FormatVerify: []Command{{Command: "gofmt", Args: []string{"-l", "cmd", "internal"}, FailIfOutput: true}},
		Vet:          []Command{{Command: "go", Args: []string{"vet", "./..."}}},
		// -buildvcs=false because a candidate is a git worktree, and `go build`
		// tries to stamp VCS metadata into the binary from it. That fails with
		// "error obtaining VCS status: exit status 128" for reasons that have
		// nothing to do with whether the code compiles, so without this the
		// build check reports a failure no worker can fix and the review loop
		// never converges. Stamping is irrelevant to the question the check is
		// asking, so disabling it weakens nothing.
		Build: []Command{{Command: "go", Args: []string{"build", "-buildvcs=false", "./..."}}},
		Test:  []Command{{Command: "go", Args: []string{"test", "./..."}}},
	}
}

func Path(repo string) string { return filepath.Join(repo, ".sensei-code", "config.json") }

func Load(repo string) (Config, error) {
	p := Path(repo)
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		d := Default()
		d.Source = FromDefault
		return d, nil
	}
	if err != nil {
		return Config{}, err
	}
	c := Default()
	if err := json.Unmarshal(b, &c); err != nil {
		return Config{}, err
	}
	// A repository that names ONE reviewer means that reviewer, and unmarshalling
	// over Default() cannot express it.
	//
	// Default populates BOTH Reviewer and Reviewers, and ReviewRoster prefers
	// Reviewers whenever it is non-empty -- which it always is. So a config
	// stating `"reviewer": {"name": "chatgpt"}` and no `"reviewers"` set the
	// field and changed nothing: the roster stayed [codex, claude], the engine
	// assigned codex, and the []Agent{c.Reviewer} branch was unreachable. No
	// error, no warning, no diagnostic -- the configuration was simply not the
	// one in force.
	//
	// That is how sensei #355's review ran on codex at 12:47:32Z on 2026-09-12
	// while the repository had asked for chatgpt, which also meant the GitHub
	// bridge never saw the turn: it carries by agent NAME and was handed one it
	// does not carry.
	//
	// The file is re-read for the KEYS it stated, because after unmarshalling
	// there is no way to tell a stated value from an inherited default. Stating
	// a reviewer and no roster replaces the default roster; stating a roster is
	// unaffected; stating neither is unaffected.
	stated, err := statedKeys(b)
	if err != nil {
		return Config{}, err
	}
	if stated["reviewer"] && !stated["reviewers"] {
		c.Reviewers = nil
	}
	// The same precedence for the architect roster, stated rather than left to
	// depend on what Default() happens to populate. Default() names no
	// alternate architect today, so a stated single architect already yields a
	// roster of one -- but that is an accident of the default, and the rule
	// #355 cost a governed review to learn belongs to both rosters, not to
	// whichever one was written first.
	if stated["architect"] && !stated["architects"] {
		c.Architects = nil
	}
	// Migrate only the exact old built-in architect. A deliberately customized
	// architect remains user-owned configuration and is never rewritten.
	if isLegacyDefaultArchitect(c.Architect) {
		c.Architect = Default().Architect
	}
	if c.Workflow.ReviewCycles < 1 {
		c.Workflow.ReviewCycles = 1
	}
	c.Source = FromRepository
	return c, nil
}

func isLegacyDefaultArchitect(a Agent) bool {
	return a.Name == "codex" &&
		a.Command == "codex" &&
		reflect.DeepEqual(a.Args, []string{"exec", "--sandbox", "read-only", "-"})
}

func Save(repo string, c Config) error {
	p := Path(repo)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(p, b, 0o600)
}

// DisplayName renders an agent identifier for humans. The identifier itself is
// load-bearing -- output normalization and event routing match on it -- so it is
// never replaced by this label.
func DisplayName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "chatgpt":
		return "ChatGPT"
	case "codex":
		return "Codex"
	case "claude":
		return "Claude"
	case "antigravity", "agy":
		return "Antigravity"
	case "grok":
		return "Grok"
	case "":
		return "agent"
	default:
		return name
	}
}

// GitHubBridge is the mailbox transport for role turns.
//
// Field-for-field the same configuration `control` takes as flags, so one
// repository describes one bridge however it is launched. Nothing here is a
// credential: AppKey is a PATH, and the key's bytes never enter this struct,
// an error, or a log line.
type GitHubBridge struct {
	// MailboxPR is the pull request whose conversation carries turns. Empty
	// means the bridge is off, and it is the ONLY field that decides that --
	// see Configured.
	MailboxPR string `json:"mailbox_pr,omitempty"`
	// Roles is the closed set this bridge carries: "none", or a comma list of
	// "architect" and "reviewer". Read by membership, never by exclusion.
	Roles string `json:"roles,omitempty"`
	// Doorbell wakes the remote after publishing. Without it a request waits
	// its full deadline with nobody having been asked to look, which is
	// indistinguishable from a remote that declined to answer.
	Doorbell bool `json:"doorbell,omitempty"`
	// ReviewerID is the immutable numeric id whose comments are read as
	// answers. A login can be reassigned; an id cannot.
	ReviewerID    int64  `json:"reviewer_id,omitempty"`
	ReviewerLogin string `json:"reviewer_login,omitempty"`
	Provider      string `json:"provider,omitempty"`
	// Remote is the git remote the review snapshot is pushed to. It resolves
	// through the governed WORKSPACE, not the mailbox repository: the snapshot
	// is a candidate-scoped proof artifact and its objects live where the work
	// does. The mailbox locator is deliberately the other way round.
	Remote         string `json:"remote,omitempty"`
	AppID          int64  `json:"app_id,omitempty"`
	InstallationID int64  `json:"installation_id,omitempty"`
	AppKey         string `json:"app_key,omitempty"`
	Owner          string `json:"owner,omitempty"`
	Repo           string `json:"repo,omitempty"`
}

// Configured reports whether a bridge was asked for at all.
//
// Keyed on the mailbox alone, deliberately. Completeness is then REQUIRED
// rather than assumed, the same way AppConfig.Selected treats any App field as
// intent: a half-filled bridge must refuse loudly instead of silently falling
// back to a local provider, because a silent fallback is how a governed turn
// gets answered by the very agent it was meant to be independent of.
func (g GitHubBridge) Configured() bool {
	return strings.TrimSpace(g.MailboxPR) != ""
}

// statedKeys reports which top-level keys the configuration file actually
// contained.
//
// Necessary because Load unmarshals over Default(): afterwards every field holds
// a value and nothing distinguishes "the repository asked for this" from "this
// is what it would have been anyway". Any precedence rule that needs to know
// which the operator wrote has to read the bytes.
func statedKeys(b []byte) (map[string]bool, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	keys := make(map[string]bool, len(raw))
	for k := range raw {
		keys[k] = true
	}
	return keys, nil
}
