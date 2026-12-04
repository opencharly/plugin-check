package check

// bed_run.go — the R10 acceptance-sequence engine for disposable test beds (P12:
// relocated from charly/check_bed_run.go), driving bed_session.go's plugin-side session
// + HostBuild("cli").
//
// A check bed is a `disposable: true` deploy. runCheckBed drives the canonical
// sequence against it:
//
//	build → check box → deploy add → config → start → check live →
//	fresh update (R10 acceptance gate) → tear down
//
// That is the SUCCESS path's shape, and not the only path that tears the venue down: when a step
// fails, the failure tail disposes of the deployed target (and its members) through the SAME
// teardown owner (bedVenueTeardown), so a bed that dies mid-step cannot leave a live disposable
// target behind — unless retention was explicitly requested (`--keep-on-failure`, `--keep` /
// `--keep-venue` / a bed's `keep_venue:` policy, or `ephemeral.keep_on_failure:`), which keeps it
// and prints the inspect/destroy hints. The one exit path that cannot unwind, and therefore keeps
// the venue regardless, is the SIGNAL path (see bedVenueTeardown's doc).
//
// The lock / lease / repo-override-env / deploy-config-isolation / GPU-prereq lifecycle is fully
// plugin-side now (#55 W3 B2-full — bed_session.go's bedSetup/bedTeardown; the former "check-bed"
// HostBuild seam is deleted). bedSetup returns the node-derived BedDescriptor the kind-blind
// sequence below drives from. Every `charly` subcommand still rides HostBuild("cli") (the one
// genuine clause-3 cli-reentry leg); the plugin owns the sequence LOGIC, the per-step .log +
// summary.yml writes, and the exit-code classification. Readiness waits (waitReady, below) and
// members-up/-down (deploykit.BringUpMembers/TearDownMembers, #55 W3 A4) call spec/exec and
// sdk/deploykit directly — no host round-trip for either, using data already in hand from the
// setup reply.
//
// #33: the current post-rebase sequence passes `--domain <bedDomain>` on `charly vm
// create/destroy/start` while `charly vm build` stays ENTITY-scoped (VMTemplate).
// Preserved EXACTLY — d.BedDomain for --domain, d.VMTemplate for the build/entity arg.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/vmshared"
	specexec "github.com/opencharly/spec/exec"
	"github.com/opencharly/spec/proc"
	"github.com/opencharly/spec/spec"
)

// bedRunOpts carries the per-run knobs (sourced from `charly check run` flags).
type bedRunOpts struct {
	Keep      bool // don't tear the bed down after the run (--keep / --keep-venue)
	NoRebuild bool // skip the fresh-update R10 re-verify step (--no-rebuild; forced by anchored mode)
	// KeepOnFailure retains the deployed target (and its members) when the run FAILS, so the
	// dead venue can be inspected (--keep-on-failure). Retention is an EXPLICIT opt-in: without
	// this flag a failed bed's venue is torn down exactly as a passing one's is
	// (opencharly/plugin-check#75).
	KeepOnFailure bool

	// §5.3 snapshot-anchored mode (see anchored.go for the decision table):
	Anchor    string            // --anchor <name>: revert this golden-disk snapshot before the checks
	KeepVenue bool              // --keep-venue: keep the VM venue between batch runs (forces Keep)
	Vars      map[string]string // --var key=value: per-run variable passthrough into the check-run env

	// Roster-enforced VM shape (check-roster cpu:/ram:): forwarded to
	// `charly vm create --cpus/--ram` so a roster caps every VM bed it runs.
	Cpus int
	Ram  string

	// Deadlines bound every step the runner runs over the host cli seam, by phase
	// (D-PROTO-8; bed_deadlines.go).
	Deadlines bedDeadlines
}

// stepResult captures one step's outcome for the summary.yml.
type stepResult struct {
	Name     string
	Duration time.Duration
	OK       bool
	// Skipped is how many of this step's inner plan steps SKIPPED — read from the phase's own rollup
	// line, which the inner engine already prints. Without it the record said `ok: true` for a phase
	// that asserted nothing, which is charly#865's sentence one layer up: "a check that cannot run is
	// not a check that passed" (opencharly/plugin-check#93).
	Skipped int
	// SkipReason marks a step that SKIPPED, and says why. OK stays true — a skip is not a
	// failure, the same posture this struct's Skipped field takes for a phase whose inner
	// steps all skipped — but the step is then not counted as a PASS either, which is the whole
	// point: `opencharly/plugin-check#110` was the record saying `ok: true` for a child phase
	// whose entire log was "No plan steps defined for this image." Two causes write it: the
	// child's phase resolved NOTHING (no_plan_skip.go), and a DECLARED CHECK inside the child
	// did not run (opencharly/plugin-check#132). Written only when the step skipped; its
	// PRESENCE is the skip marker.
	SkipReason string
	// Checks are the DECLARED CHECKS this step ran, with the status each one resolved to —
	// the per-check record the acceptance predicate needs ("every declared check id resolved
	// to PASS, and no declared check id resolved to SKIP"). Parsed from the child's own report
	// (spec/report's text format), which is the only place the ids and the reasons exist.
	// Empty for a step that is not a check-live child (a build, a deploy): such a step ran no
	// checks, and its absence is not a claim that a check was skipped.
	Checks []checkOutcome
	// Diag is the scan of this step's retained log (bed_diagnostics.go). The exit code alone
	// is NOT the verdict: a tool that treats its own failure as non-fatal — pacman refusing an
	// install scriptlet, the RCA case — exits 0 with the failure sitting in the log, and R10
	// requires zero warnings. Only step() populates it; a phase() has no log to scan.
	Diag stepDiagnostics
}

// bedRunResult captures one bed's full run outcome.
type bedRunResult struct {
	Bed    string
	CalVer string
	Step   []stepResult
	OK     bool
	// FailExitCode is the exit code of the FIRST failed step (0 = none).
	// CheckFailExitCode (2) means a check step reported failing checks; anything
	// else is an infra failure. The caller maps it to the process exit code so
	// `charly check run <bed>` distinguishes "checks failed" from "couldn't run".
	FailExitCode int
	// RepoOverride is the auto-added CHARLY_REPO_OVERRIDE pair (`<repo>=<dir>`)
	// this bed ran with, or "" when no override was active. Surfaced in the
	// verdict + summary so a reader knows the verdict is about the LOCAL tree,
	// not the PR head (issue #340).
	RepoOverride string
	// SkippedPrereq marks a bed that never ran because a required HOST prerequisite
	// is absent. Not a failure — the caller emits CheckSkippedExitCode + SkipReason.
	// OK stays true, so callers MUST check SkippedPrereq before OK.
	SkippedPrereq bool
	SkipReason    string
	// Driver names the binary that ran this bed (path + size + mtime). Recorded because a run
	// dir that cannot name its driver cannot be reproduced: a dev/worktree build and an
	// installed /usr/bin/charly are indistinguishable in the step logs (opencharly/charly#779).
	Driver bedDriver
	// Stopped marks a verdict written for a run that did NOT reach one of its own exit paths —
	// a signal (the registered shutdown hook) or a panic. InFlightStep then names where it was
	// when it stopped, which is the whole point of the record.
	Stopped       bool
	StoppedReason string
	InFlightStep  string
}

// rollupSkippedRe matches the inner engine's own count in its rollup line — the one spec/report
// prints as "N step(s): X passed, Y failed, Z skipped". Anchored on the ", Z skipped" tail so a step
// NAMED something-with-skipped-in-it cannot be read as a count.
var rollupSkippedRe = regexp.MustCompile(`,\s*(\d+)\s+skipped`)

// skippedFromRollup reads how many inner steps skipped, from text this file already has in hand: the
// phase branch scans the SAME logText for diagnostics one line before it decides `ok`. Returns 0 when
// no rollup line is present, which is the honest answer for a phase that has no rollup at all — it is
// NOT a claim that nothing skipped.
func skippedFromRollup(logText string) int {
	m := rollupSkippedRe.FindStringSubmatch(logText)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// prereqSkipStepName names the lone summary step a prerequisite skip records. The GPU gate
// keeps its long-standing `prereq-gpu-skipped` name (the docs' canonical example); the engine
// gate (token "engine", set by bedEnginePrereqSkip) records `prereq-engine-skipped`. Both are
// members of the documented `prereq-*-skipped` family.
func prereqSkipStepName(token string) string {
	if token == "engine" {
		return "prereq-engine-skipped"
	}
	return "prereq-gpu-skipped"
}

// withRunTag appends `--tag <tag>` to a step argv when tag is non-empty — the bed's
// per-run image tag (#75) every box build + pod deploy in the run passes so
// concurrent beds building the same fixture image name never collide.
func withRunTag(args []string, tag string) []string {
	if tag == "" {
		return args
	}
	return append(args, "--tag", tag)
}

// bedAdd builds a `charly deploy add` argv for a BED deploy. Every deploy a bed makes goes through
// it, so the bed-only flags are declared once instead of at six call sites (R3).
//
// THE RUN TAG IS ONE OF THOSE FLAGS, and it is the reason this function takes it: `charly deploy
// add` with no `--tag` resolves "the newest local CalVer" of the box, so a box with more than one
// local build can have its pod or VM run an artifact this run did not build — and the live verdict
// then certifies it. Measured on `check-crabbox-pod`: `check-image` (which uses the run-tagged ref)
// asserted the layer's `0.51.0` and passed, while the pod's `check-live` reported `0.48.1` and the
// older layer's baked plan, i.e. a different image (opencharly/plugin-check#115). The pod path had
// been tagged by hand at one call site; the VM path had no tag anywhere. Putting it HERE — where
// every deploy already passes — is what stops the next call site from missing it (R2).
//
// --dev-local-pkg is the deploy-side twin of the flag every bed image build already passes. Without
// it, a localpkg candy whose package source cannot be found takes the deploy path's benign skip and
// the bed installs nothing — which is how check-fedora-vm stopped building its rpm against a
// missing package source and failed later at a live `rpm -q` that explained none of it.
// A bed exists to prove the in-development package builds and installs, so on a bed that condition
// must be loud.
func bedAdd(refs []string, tag string) []string {
	// The ref is a ROSTER address ("openclaw.check-openclaw-pod") and the deploy side needs the DEPLOY KEY,
	// for the same reason configStartArgs converts before config/start: a roster address does not resolve
	// from the project root, and the deploy resolver then derives a bare NAMESPACE as its requested box --
	// `unknown box "openclaw"` from sdk/deploykit/graph.go's FilterBox. Measured on
	// openclaw.check-openclaw-pod's deploy-add (opencharly/plugin-build#28). Converting HERE rather than at
	// each call site is R2's answer: every caller holding only a roster address hands it here, and one
	// conversion applied in one place is what stops the next caller from missing it.
	//
	// A NESTED CHILD is the one ref this function must not receive whole: deployKeyForBed splits at the
	// first dot, which is the namespace boundary only for a namespaced root. Use bedAddChild, which
	// converts the ROOT and then appends the child.
	//
	// Remote refs are left alone: spec.ResolveBoxName resolves those by parsing, not by namespace splitting,
	// so the roster conversion would mangle them.
	args := refs
	if len(args) > 0 && !isRemoteImageRef(args[0]) {
		args = append([]string{deployKeyForBed(args[0])}, args[1:]...)
	}
	return bedAddResolved(args, tag)
}

// bedAddResolved builds the `charly deploy add` argv from refs whose first element is ALREADY a
// DEPLOY KEY. bedAdd is the roster-address entry point; this is the one the child path uses
// after converting the ROOT itself.
func bedAddResolved(refs []string, tag string) []string {
	return withRunTag(append([]string{"deploy", "add"}, append(refs, "--dev-local-pkg")...), tag)
}

// bedAddChild builds the `charly deploy add` argv for a NESTED child of a bed.
//
// The conversion must happen on the ROOT alone, BEFORE the child is appended. A child reference
// is `<root>.<child>`, and deployKeyForBed splits at the FIRST dot: for a namespaced root
// (`openclaw.check-openclaw-pod`) that dot is the namespace boundary, but for a non-namespaced
// root (`check-containerd-vm`) it is the root/child boundary. Handing the whole dotted address
// to bedAdd therefore turns a non-namespaced child into `<root>/<child>` — a deploy key nothing
// creates — and `charly deploy add` fails before any check runs (plugin-check#127).
func bedAddChild(root, child, tag string) []string {
	return bedAddResolved([]string{deployKeyForBed(root) + "." + child}, tag)
}

// deployKeyForBed maps a bed's ROSTER address to the DEPLOY KEY the deploy phase creates.
//
// A namespaced bed is addressed `<ns>.<name>` by a roster while its deploy is keyed
// `<ns>/<name>` (spec.DeployKey). `charly deploy add` performs that conversion, but
// `charly config` / `charly start` take the deploy key itself, so handing them the roster
// address makes them miss the deploy, degrade the box name to the key, and end up asking for a
// ref nothing ever built. This is the same class of defect `ResolveBedForRoot` fixed one phase
// earlier for `charly box build`: a name that does not resolve from the project root. The
// conversion is `spec.DeployKey`'s own, reused rather than re-spelled (R3), and a local bed
// with no namespace is returned unchanged.
//
// This function converts a ROOT address only. Never hand it an already-dotted `<root>.<child>`
// whose root is non-namespaced: it would treat the root/child boundary as a namespace boundary.
// Nested child refs are built by bedAddChild.
func deployKeyForBed(name string) string {
	if ns, rest, ok := strings.Cut(name, "."); ok && ns != "" && rest != "" {
		return spec.DeployKey(ns, rest)
	}
	return name
}

// configStartArgs builds the `charly config`/`charly start` argv for a pod bed's config+start
// steps. An add_candy: overlay bed's FRESH artifact to verify is the overlay `deploy-add` just
// built + persisted (resolved via the persisted resolved_image (DeployNode.ResolvedImage),
// correctly discriminated as a pod entry — the deployDiscForEntity resolved_image fix) — NOT the base image's own --tag build
// ref. Passing --tag here would force config/start to deploy <base-image>:<imageTag> (an
// existing, but WRONG, un-overlaid reference), silently dropping every add_candy candy from the
// running container. A non-overlay bed (hasAddCandy=false) keeps --tag unchanged (no regression):
// its freshness proof IS the base image's own build tag, exactly as before this fix.
func configStartArgs(name, imageTag string, hasAddCandy bool) (configArgs, startArgs []string) {
	configArgs = []string{"config", name}
	startArgs = []string{"start", name}
	if !hasAddCandy {
		configArgs = withRunTag(configArgs, imageTag)
		startArgs = withRunTag(startArgs, imageTag)
	}
	return configArgs, startArgs
}

// capturesGolden reports whether THIS run captures an on_finalize golden: a VM bed, the
// FRESH lane (no --anchor — the anchored lane reverts to the golden instead), and a
// snapshot: policy naming OnFinalize. Extracted so the §5.3 capture + the §5.3.2
// keeper-stop (which MUST both fire together) have ONE definition and a unit gate.
func capturesGolden(d spec.CheckBedReply, opts bedRunOpts, snap *spec.VmSnapshotPolicy) bool {
	return d.IsVM && opts.Anchor == "" && snap != nil && snap.OnFinalize != ""
}

// bedReclaimsVmStateDir reports whether a bed's FINAL teardown should pass `--disk` so the
// per-domain host state dir ($VmStateRoot/charly-<BedDomain>/ — the per-run disk.qcow2 overlay
// + seed + ssh keys) is reclaimed. It is TRUE only for a PLAIN disposable VM bed: one that is
// NOT capturing an on_finalize golden (which lives in <state>/snapshots/<name>/ and MUST survive),
// NOT keeping the venue (--keep / --keep-venue), and NOT an anchored run (which reverts the venue
// to the golden, so it must survive). Without this, every plain VM bed run leaked ~250M of overlay
// (opencharly/plugin-check#73 — the same accumulation class that left ~/.local/share/charly/vm at
// 86G). Safe now that plugin-vm#64/#65 landed: `vm destroy <entity> --domain <domain> --disk`
// reclaims EXACTLY the per-domain state dir and never the shared entity base.
func bedReclaimsVmStateDir(d spec.CheckBedReply, opts bedRunOpts, snap *spec.VmSnapshotPolicy) bool {
	return d.IsVM && !opts.Keep && opts.Anchor == "" && !capturesGolden(d, opts, snap)
}

// vmBedDestroyArgs builds the FINAL teardown argv for a VM bed: the base destroy, plus `--disk`
// only when bedReclaimsVmStateDir says the state dir is not needed. The ONE definition of that
// argv, so a test pins the `--disk` gating directly (the pre-run cleanup keeps its no-`--disk`
// form — it always runs BEFORE the run's overlay is created, so there is nothing to reclaim).
func vmBedDestroyArgs(d spec.CheckBedReply, opts bedRunOpts, snap *spec.VmSnapshotPolicy) []string {
	argv := []string{"vm", "destroy", d.VMTemplate, "--domain", d.BedDomain, "--if-exists"}
	if bedReclaimsVmStateDir(d, opts, snap) {
		argv = append(argv, "--disk")
	}
	return argv
}

// bedInPlace reports whether the bed's venue is applied IN PLACE: a kind:local
// (host-rooted) deploy or an external-in-place substrate (spec/deploy's HostRooted and
// ExternalInPlaceVenue). Neither has a container/VM lifecycle — their candies are applied
// during `charly deploy add` — so their teardown is the deploy-tree verb
// `charly deploy del`, never the container verb `charly remove`. This is the ONE
// predicate every call site reads (R2): the isInPlace gate and the root-teardown helper
// below, so a local bed cannot fall through into a pod arm again
// (opencharly/plugin-check#129).
func bedInPlace(d spec.CheckBedReply) bool {
	return d.IsLocal || d.IsExternal
}

// bedRootTeardownArgs is the ONE root-venue teardown command for a NON-VM bed; the VM's
// own `vm destroy` arm (which carries the domain/disk flags) stays separate. A kubevirt
// root (its plugin owns the CR teardown) and both in-place venues are torn down with the
// deploy verb `charly deploy del`; a container pod keeps `remove --purge`, which is the
// ONLY path that reaches purgeDeployArtifacts (named volumes, gocryptfs volumes and the
// synthesized <name>-overlay images). Both cleanup switches call this helper, so the two
// halves of a bed run cannot drift — and a local bed cannot reach the container verb
// (opencharly/plugin-check#129).
func bedRootTeardownArgs(d spec.CheckBedReply, name string, isKubeVirt bool) []string {
	if isKubeVirt || bedInPlace(d) {
		return []string{"deploy", "del", name}
	}
	return []string{"remove", name, "--purge"}
}

// keepVenueOnSuccess is the SUCCESS tail's retention decision, and it is deliberately the
// PRE-CHANGE gate exactly: `--keep` / `--keep-venue` / a bed's `keep_venue:` policy (all of which
// force opts.Keep). It carries no other arm, so a passing run tears its venue down exactly as it
// always has — including a root that is not marked `disposable: true` (review round 5: adding the
// disposability arm here would have changed SUCCESS-path behaviour, which is outside this change's
// scope; `check run` only admits disposable bed roots anyway — checkproject.go's `isBed`).
func keepVenueOnSuccess(opts bedRunOpts) bool {
	return opts.Keep
}

// keepVenueOnFailure reports whether the venue is kept when the run FAILS: keepVenueOnSuccess, plus
// the two requests that only ever mean "let me inspect a FAILURE" — `--keep-on-failure` and a
// root's own `ephemeral.keep_on_failure:` (the field the score path already honours —
// live_scoring.go's ephemeralKeepOnFailure — so the bed runner reads it rather than inventing a
// second retention rule) — plus the disposability guard: autonomous destroy is authorized ONLY on a
// root explicitly marked `disposable: true` (the project rulebook, "Disposable-Only Autonomy"), so a
// root that is not disposable is never destroyed by the failure tail or the panic-path defer.
//
// This is the ONE retention decision on the failure path. It is read by the failure tail (which
// points the operator at the kept venue) and by the panic-path defer (a panic IS a failure), and
// nowhere else — one predicate per path, no second gate to drift from it
// (opencharly/plugin-check#89's round-1 block was exactly such a second gate).
func keepVenueOnFailure(opts bedRunOpts, root spec.DeployNode) bool {
	if keepVenueOnSuccess(opts) || opts.KeepOnFailure {
		return true
	}
	if root.Ephemeral != nil && root.Ephemeral.KeepOnFailure {
		return true
	}
	return !root.IsDisposable()
}

// venueTeardownState is the ONE venue-teardown owner's state. deployed records that the bed ever
// got a target (nothing to tear down before that); tornDown makes the teardown idempotent, because
// the same run reaches it from the success tail AND from the every-unwinding-path defer — and a
// second `vm destroy`/`remove --purge` for a target that is already gone would be a blind retry
// (R4), not a fix.
type venueTeardownState struct {
	deployed bool
	tornDown bool
}

// bedVenueTeardown is the ONE venue-teardown owner — the venue half of the every-exit-path
// guarantee the session half already has through its bedTeardown defer. It is exactly the teardown
// a passing run has always run (nested children in reverse deploy order, then the root verb, then
// deploykit.TearDownMembers), so a `disposable: true` root and its members cannot outlive a step
// failure and wait for some later run of the SAME bed to reclaim them.
//
// It carries NO policy of its own: the caller passes `keep`, which MUST come from the predicate for
// the path it is on (keepVenueOnSuccess on the success tail, keepVenueOnFailure from the failure tail
// and the panic-path defer). One owner, one explicit decision per path — the shape that makes the
// round-1 defect (a defer enforcing a different policy than the tail that had just run) impossible
// to write by accident, and the gate itself unit-testable.
//
// It does NOT cover the SIGNAL path, and it cannot: proc.InstallSignalHandler re-raises with the
// default disposition, so nothing unwinds and no deferred function runs
// (spec/proc/cleanup.go:130-142; bed_verdict.go states the same bound for the verdict writer), and
// SIGKILL is uncatchable. On that path the venue stays up, which is why `check stop` still prints
// the scoped destroy verb.
func bedVenueTeardown(state *venueTeardownState, keep bool, teardown func() error) error {
	if state == nil || state.tornDown || !state.deployed || keep {
		return nil
	}
	state.tornDown = true
	return teardown()
}

// bedFailedVenue is the ONE act of the failure tail's venue decision: either keep the deployed
// target (and its members) and print the operator's inspect/destroy hints, or tear it down through
// the SAME teardown a passing run uses. Either way it returns the caller's ORIGINAL step error:
// the teardown is best-effort on this path, so a failed `vm destroy` must never replace the step
// failure the operator needs to read — it is reported as a warning instead.
//
// Named rather than inlined into fail() for the reason bedRunGuard documents: the decision IS the
// thing under test, and a test that replicated an inline closure could never notice the decision
// being deleted from production.
func bedFailedVenue(w io.Writer, name string, d spec.CheckBedReply, repoOverride string, opts bedRunOpts, root spec.DeployNode, teardown func() error, stepErr error) error {
	if keepVenueOnFailure(opts, root) {
		printDebugRetentionNotice(w, name, d, repoOverride)
		return stepErr
	}
	if err := teardown(); err != nil {
		fmt.Fprintf(w, "warning: venue teardown after failure %s: %v\n", name, err)
	}
	return stepErr
}

// bedStep is one emitted `charly` step in a bed run: a step name + its argv.
type bedStep struct {
	Name string
	Argv []string
}

// goldenCaptureSteps is the ORDERED step sequence emitted when a bed captures an
// on_finalize golden: §5.3 the snapshot capture, then §5.3.2 the keeper stop that
// releases the exclusive qemu write lock on the freshly captured golden. It is the ONE
// definition of that sequence, so a test pins the emitted steps themselves (not merely
// the capture predicate): deleting the keeper-stop while leaving capturesGolden intact
// fails TestGoldenCaptureSteps. Pure — no executor, no side effects.
func goldenCaptureSteps(d spec.CheckBedReply, snap *spec.VmSnapshotPolicy) []bedStep {
	verb := "create"
	if snap.Consistent {
		verb = "create-consistent"
	}
	capture := []string{"vm", "snapshot", verb, d.VMTemplate, snap.OnFinalize, "--domain", d.BedDomain}
	if snap.Mode != "" {
		capture = append(capture, "--mode", snap.Mode)
	}
	return []bedStep{
		{Name: "snapshot-capture", Argv: capture},
		// §5.3.2 STOP THE KEEPER (the golden-exclusive-lock regression): the capture
		// above created an EXTERNAL snapshot while the keeper domain stayed RUNNING on
		// it, so the keeper holds an exclusive qemu write lock on
		// snapshots/<name>/disk.qcow2 and every anchored clone fails to open it as a
		// read-only backing (`Failed to get shared "write" lock`). keep_venue: true
		// forces opts.Keep and suppresses the teardown's `vm destroy`, so this explicit
		// stop is the ONLY release. Idempotent (a shut-off domain stops cleanly); the
		// venue stays KEPT — only the process is released.
		//
		// The stop is graceful by default and FORCED when the policy declares
		// force_stop, because a desktop keeper can ignore ACPI past the stop grace:
		// measured, an Omarchy keeper was still running after the full 3m cap, and the
		// step's own error names the remedy ("use 'charly vm stop --force' if the guest
		// ignores ACPI") that the policy had no field to carry (charly#934). Both forms
		// release the same lock and both leave the venue KEPT — a force stop releases
		// the PROCESS, not the domain definition (measured: `vm list` reports the domain
		// `libvirt shut off`, still defined).
		{Name: "snapshot-stop-keeper", Argv: keeperStopArgs(d, snap.ForceStop)},
	}
}

// keeperStopArgs returns the keeper-stop argv: a graceful ACPI shutdown, or — with
// force — the force stop that kills the domain process instead. Extracted so the
// policy's intent is visible in the emitted steps and pinned by a unit test.
func keeperStopArgs(d spec.CheckBedReply, force bool) []string {
	args := []string{"vm", "stop", d.VMTemplate, "--domain", d.BedDomain}
	if force {
		args = append(args, "--force")
	}
	return args
}

// keeperStopForced reports whether argv is the forced form. It is the ONE predicate
// the runner and its test share, so "which path released the venue" is never inferred
// from the absence of a timeout in a log.
func keeperStopForced(argv []string) bool {
	return slices.Contains(argv, "--force")
}

// keeperStopPath names the form an emitted keeper-stop step carries, for the runner's
// note and for the failure tail.
func keeperStopPath(argv []string) string {
	if keeperStopForced(argv) {
		return "forced"
	}
	return "graceful"
}

// keeperStopRetry returns the forced argv to retry a FAILED step with, and false when
// there is nothing to retry: the step is not the keeper stop, or it is already the
// forced form. It is the ONE place the force fallback is bounded to a single attempt —
// so a forced stop that fails reports the failure instead of looping (charly#934), and
// a test pins that bound rather than leaving it to a reading of the runner's loop.
func keeperStopRetry(name string, argv []string, d spec.CheckBedReply) ([]string, bool) {
	if name != "snapshot-stop-keeper" || keeperStopForced(argv) {
		return nil, false
	}
	return keeperStopArgs(d, true), true
}

// vmBuildArgs returns the vm-build step args: `vm build <entity>` threaded with
// --from-snapshot <snapshot> when the deploy carries one (the unified from: name:tag
// clone drive — the bed builds the entity as a clone of its own golden at that
// snapshot). Extracted for the unit gate.
func vmBuildArgs(entity, snapshot string) []string {
	args := []string{"vm", "build", entity}
	if snapshot != "" {
		args = append(args, "--from-snapshot", snapshot)
	}
	return args
}

// runTaggedImageRef returns the exact OCI image reference produced by the
// bed's `box build --tag`. Artifact verification must consume this reference,
// not re-resolve the untagged logical box name: an older locally cached bed
// image may otherwise be selected between the build and check steps.
func runTaggedImageRef(image, tag string) string {
	if image == "" || tag == "" {
		return image
	}
	return image + ":" + tag
}

// bedArtifactRef maps a bed node's `image:` (a CONFIG ref) to the ARTIFACT-space
// name `charly check box` resolves against local storage. These are two distinct
// reference spaces: `charly box build`/`charly deploy add` take the namespace-
// QUALIFIED config ref (`charly.check-k8s-deploy-app`), while the built OCI
// artifact is named by the box's LEAF (`ghcr.io/opencharly/check-k8s-deploy-app`,
// labelled `ai.opencharly.box: check-k8s-deploy-app`). A full OCI ref (a
// `registry/name` path) is already artifact-space and passes through verbatim; a
// remote `@…` ref reduces to its box leaf.
//
// Without this, a namespaced pod bed dies at `check box
// charly.check-k8s-deploy-app:<tag>` with `image ... is not available locally`
// (measured live: charly.check-sidecar-pod).
func bedArtifactRef(image string) string {
	if image == "" {
		return image
	}
	// A full OCI ref (registry/repo path, not a remote `@` candy ref) is already
	// artifact-space.
	if strings.Contains(image, "/") && !strings.HasPrefix(image, "@") {
		return image
	}
	return spec.LeafName(spec.ResolveBoxName(image))
}

// checkLiveArgv is the argv of a bed run's check-live stage for one ref. It always asks for
// bed actions: the bed's own run: steps are its scenario actions and execute between its
// checks (D-VERB-1; the bed is disposable, D-DEP-3), while the candy/box run: steps -- the
// install timeline, which ran at build -- stay skipped. The run vars ride along as --var.
func checkLiveArgv(ref string, vars map[string]string) []string {
	return append([]string{"check", "live", ref, "--bed-actions"}, runVarsArgv(vars)...)
}

// checkRunVars returns the per-run var passthrough for ONE bed run's check-live
// steps: the operator's --var map (a fresh map when nil — never mutated
// in the caller), overlaid with the run's authoritative runtime vars:
// CHECK_RUN_DIR (the run dir, G-1/#42), CALVER (the run calver — the run dir's
// basename, single-sourced in bedSetup: logDir = filepath.Join(".check", bed,
// calver)), and BED (the bed's media-stage short name). Authoritative: a
// caller-supplied value for any of them would point at the WRONG run/calver/
// name. Empty-string safe: an empty descriptor value yields an empty env value
// (the ${…} ref then expands to "" — never a crash). Deterministic: all three
// derive from the run descriptor + entity name, never time or ordering.
func checkRunVars(optsVars map[string]string, d spec.CheckBedReply, name string) map[string]string {
	vars := optsVars
	if vars == nil {
		vars = map[string]string{}
	}
	vars["CHECK_RUN_DIR"] = d.LogDir
	vars["CALVER"] = d.Calver
	vars["BED"] = bedShortName(name)
	return vars
}

// bedShortName derives a bed's media-stage short name from its check entity
// name, mirroring how the omarchy acceptance suite names its staged media dirs
// (accept-<short>-<calver>): strip the leading "check-" prefix, the first
// (product) segment, and an "accept-" qualifier, so
// check-omarchy-accept-agents → "agents" and check-omarchy-accept-menu-bar
// → "menu-bar". Deterministic and total: a name with nothing to strip is its
// own short name, and the empty entity stays empty (empty-string safe).
func bedShortName(bed string) string {
	if bed == "" {
		return ""
	}
	rest := strings.TrimPrefix(bed, "check-")
	if i := strings.IndexByte(rest, '-'); i >= 0 {
		rest = rest[i+1:] // drop the first segment (the product: omarchy, k3s, …)
	}
	return strings.TrimPrefix(rest, "accept-")
}

// bedRunGuard is the body of runCheckBed's LAST-declared defer, so it runs FIRST — while the
// stderr capture is still live and before cap.close() restores fd 2.
//
// It is a NAMED function, not an inline closure, for one reason: the recover→RecordPanic
// hand-off is the load-bearing part of #779 item 3, and a test that merely REPLICATED this defer
// order could never notice the hand-off being deleted from production — it would keep passing on
// its own copy of the line. Because the bed run and the test both call THIS function, deleting the
// RecordPanic call below fails TestBedRunGuardRecordsAPanicWhileTheMirrorIsLive.
//
// recover() returns non-nil only when called directly by a deferred function, which is why this
// is a function USED AS a defer rather than one called from inside another.
func bedRunGuard(cap *bedStderrCapture, dir, name string, state *bedRunState, res **bedRunResult, err *error) {
	r := recover()
	if r != nil {
		cap.RecordPanic(r)
	}
	recordBedVerdict(dir, name, state, r, res, err)
	if r != nil {
		panic(r) // never swallowed: the verdict is recorded, the crash still crashes
	}
}

// buildStepNoProgress is the CHILD's readiness no_progress window for a generated BUILD
// step. The image-build step runs `charly box build` through the cli seam, and the child's
// own plugin dispatch carries an idle guard whose window is the project's readiness
// no_progress (default 90s). A build's IO-bound phases — the OCI bridge's `podman load`, a
// cold layer export — make no host-visible progress for minutes, which the guard reads as a
// wedged call and SIGKILLs (plugin-check#123, measured live as
// `bridging … into the podman store: podman load …: signal: killed` at 2m2s). The harness
// must not be the reason a legitimate image build fails, so the build steps size the child's
// window through the seam's per-call env — a build-sized bound, never the probe floor. 30m
// stays within the default absolute_cap (30m), so the child's readiness ordering validates
// without a second override.
const buildStepNoProgress = "30m"

// buildStepEnv is the per-call env that carries buildStepNoProgress to a build step's child.
func buildStepEnv() map[string]string {
	return map[string]string{"CHARLY_READINESS_NO_PROGRESS": buildStepNoProgress}
}

// runCheckBed executes the canonical R10 sequence for one check bed and writes
// per-step logs + summary.yml to .check/<name>/<calver>/. Returns the result struct
// (always non-nil once setup succeeds) and the first error encountered.
//
// Named results on purpose: the deferred verdict writer below must see the outcome the
// function actually returns (an error that never reached a record, or a panic) to mark the
// verdict truthfully (opencharly/charly#779).
//
//nolint:gocyclo // canonical R10 bed sequence (build→check→deploy→check-live→update→teardown) woven from interdependent inline closures over a shared mutable result + the check-bed host session; contiguous-block extraction is not behavior-preserving
func runCheckBed(ctx context.Context, ex *sdk.Executor, name string, opts bedRunOpts) (res *bedRunResult, err error) {
	// setup — opens the session (locks/lease/env/GPU-prereq) plugin-side and returns the
	// BedDescriptor the sequence drives from (#55 W3 B2-full: no more HostBuild round-trip).
	// bedSetup also returns the run's ISOLATED ctx (its per-bed spec.RunEnv), which runCheckBed
	// adopts for the whole run so every in-process read and every forked child sees THIS bed's
	// values, never a sibling's (plan §4.2).
	d, sess, runCtx, err := bedSetup(ctx, ex, name, "")
	if err != nil {
		return nil, err
	}
	ctx = runCtx

	// Connect the out-of-process check-verb plugins (spice/record/wl/vnc/cdp/adb/appium) the
	// bed's INSTRUMENT entries reference — the SAME check-load-plugins seam `charly check live`
	// and `feature run` invoke at command scope (live_gather.go / feature_run_gather.go). The
	// check-run sequence drives the instrument brackets (runInstrumentBracket) over the
	// in-process provider registry, so without this call the capture verbs' serving plugins are
	// never connected and the instrument live-start fails with "no provider registered for
	// plugin verb spice" (the baked search path is empty under CHARLY_PLUGIN_ONLY=1).
	dir, _ := os.Getwd()
	checkLoadPlugins(ex, ctx, name, dir)

	res = &bedRunResult{Bed: name, CalVer: d.Calver, OK: true}
	if sess != nil {
		res.RepoOverride = sess.repoOvPair
	}

	// ONE deferred writer owns the verdict for every path that UNWINDS (opencharly/charly#779).
	// It replaces three scattered writeBedSummary call sites — the prereq-skip arm, the fail()
	// tail and the success tail — so that NO return, error or panic can leave the run dir with
	// logs and no verdict. Deferring also makes the record MORE complete than before, not less:
	// it runs last, after bedTeardown and the instrument finalizer, so the summary describes the
	// state the run ended in rather than a snapshot taken mid-sequence.
	//
	// It does NOT cover the signal path, and it cannot: InstallSignalHandler re-raises with the
	// default disposition, so nothing unwinds and no deferred function runs (spec/proc/
	// cleanup.go:130-142). bed_verdict.go's registered shutdown hook owns that path.
	state := beginBedVerdict(d.LogDir, name, d.Calver)
	defer endBedVerdict(state)
	// The stderr mirror. THE DEFER ORDER IS THE MECHANISM, not a style choice: bedRunGuard is
	// declared LAST of the three so that it runs FIRST, while the capture is still live — a
	// recovered panic's stack has to reach the file through RecordPanic, because the runtime
	// prints its own stack only AFTER every deferred function has run, by which time cap.close()
	// has already restored fd 2. That restoration is also what keeps a crash visible on the
	// operator's terminal instead of only in the run dir (#779 item 3).
	cap := startBedStderrCapture(d.LogDir)
	defer cap.close()
	defer bedRunGuard(cap, d.LogDir, name, state, &res, &err)

	// diagPolicy decides what step()'s log scan DOES with what it finds. One value, read at
	// every step, so the disposition is reviewable in one place rather than inferred from
	// conditions scattered through the sequence (bed_diagnostics.go owns the rationale).
	diagPolicy := defaultDiagnosticPolicy()

	// GPU-prereq skip: setup acquired NOTHING (sess is nil), so run NO other op — write the
	// prereq-skip summary + return CheckSkippedError (exit 3).
	if d.PrereqSkip != nil {
		res.SkippedPrereq = true
		res.SkipReason = d.PrereqSkip.Reason
		res.Step = append(res.Step, stepResult{Name: prereqSkipStepName(d.PrereqSkip.Token), OK: true})
		// No write here: the deferred writer records this return too, and SkippedPrereq keeps
		// ok: true / skip_reason set exactly as before (#779).
		return res, &CheckSkippedError{Msg: fmt.Sprintf("charly check run %s: skipped (%s)", name, res.SkipReason)}
	}

	// The evidence dir plan steps write into (the media stage's source) — created up
	// front so artifact-writing verbs (record/spice/transcode) never fail on a missing
	// parent (they write the host artifact path verbatim, no MkdirAll of their own).
	if err := os.MkdirAll(filepath.Join(d.LogDir, "evidence"), 0o755); err != nil {
		return nil, fmt.Errorf("creating evidence dir %s: %w", filepath.Join(d.LogDir, "evidence"), err)
	}

	// bedNode is the bed-root DeployNode decoded once from d.NodeJSON — the members-up/-down
	// call sites below pass it directly to sdk/deploykit.BringUpMembers/TearDownMembers (#55 W3
	// A4), no HostBuild seam and no core-side session lookup needed anymore.
	var bedNode spec.DeployNode
	_ = json.Unmarshal(d.NodeJSON, &bedNode)

	// isKubeVirt classifies a bed ROOT that is a `kubevirt:` deploy — a cluster-managed
	// VirtualMachine CR whose lifecycle candy/plugin-kubevirt owns. Computed from the bed-root
	// node's stamped Descent (the descriptor the host already carries in NodeJSON), NOT a host
	// reply field: a kubevirt root descends over the ssh transport (the guest IS reached over
	// ssh) yet is NOT the host-libvirt vm (the vm carries the ExclusiveVenue host-lease trait a
	// kubevirt CR does not). Both are existing shared predicates — no new spec surface.
	// Defined once here, before every arm that branches on it.
	isKubeVirt := isKubeVirtDeployNode(&bedNode)

	// The bed's OWN VM shape (`cpu:`/`ram:` authored on the bed deploy) reaches
	// `charly vm create --cpus/--ram`: `vm create` targets the TEMPLATE entity, so
	// plugin-vm's vmShapeOverride (which walks the template chain) never sees the
	// BED's own declaration. A roster-supplied cap (opts.Cpus/Ram) wins as the
	// operator override.
	opts = seedBedVmShape(opts, bedNode)
	// The bed's snapshot: policy keep_venue: true forces --keep: a batch loop keeps
	// this VM between runs (the golden snapshot + venue survive for the anchored
	// lanes); teardown happens only at batch end. The policy is the validated
	// default; the --keep-venue flag is the operator override (same effect).
	if bedNode.Snapshot != nil && bedNode.Snapshot.KeepVenue {
		opts.Keep = true
	}

	// teardown runs on EVERY exit path after a successful setup — it releases the
	// session's locks/lease/env (NOT the deployed target). res.OK controls the
	// preempt-lease disposition (Release vs ReleaseFailed). Registered BEFORE the
	// anchored-mode validation below: a rejected --anchor/--variant still releases
	// the session's flock/domain locks/lease.
	defer func() {
		bedTeardown(ctx, ex, sess, res.OK)
	}()

	// Capture-session lifecycle (Cutover A): the bedSetup orphan sweep reaps stale recorder
	// sessions a previous run of THIS bed left behind (a crashed invocation survives in
	// .check/<bed>/*/capture — the unit name / pidfile is the liveness key, RDD-2), then the
	// run's instrument: entries resolve per venue (venue-scoped ids) and the EVERY-terminal-
	// path finalizer arms (stops live sessions + runs the evidence phase + writes
	// evidence.yml — idempotent and best-effort, so instrument failure never masks the
	// bed's own verdict).
	sweepStaleSessions(ctx, filepath.Join(".check", name))
	inst, ierr := newInstrumentRuntime(ctx, ex, &d, name)
	if ierr != nil {
		return nil, fmt.Errorf("check run %s: instruments: %w", name, ierr)
	}
	defer inst.finalizeRunInstruments(ctx)

	// Anchored-mode validation BEFORE any step runs (bad --anchor/--variant fails
	// fast, before anything is destroyed or persisted).
	if verr := validateAnchoredRun(opts, d, name); verr != nil {
		return nil, verr
	}

	// bestEffort runs a `charly` subcommand host-side, discarding the result (the
	// pre-run cleanups that clear a lingering target from an interrupted run).
	bestEffort := func(argv ...string) {
		_, _ = bedCli(ex, ctx, true, argv...)
	}

	// Pre-run cleanup: clear any lingering target + sibling members left over from a previous
	// interrupted run, BEFORE anything seeds or reads this run's own overlay state. Hoisted out of
	// the Step-3 build/add/config/start switch below into its own block (#21 RCA — the K-wave
	// terminus RCA's preempt-live-pod defect): `remove --purge`/`deploy del` fan out to
	// deploykit.CleanDeployEntry per member, which DELETES the per-host overlay entry outright: with
	// this cleanup running AFTER persistBedDeployOverridePluginSide (as it did before this fix), it
	// silently destroyed the arbitration fields (Preemptible/RequiresExclusive/RequiresShared) the
	// persist call had just seeded — fields with no downstream re-writer (unlike ports/env/tunnel/
	// security, which `charly config` itself re-seeds on every run), so the loss was invisible for
	// every OTHER overlay field and every non-arbiter bed. VM beds never called CleanDeployEntry (their
	// cleanup is `vm destroy`, a different substrate teardown), so they were never exposed. Each arm's
	// cleanup body below is the SAME code the Step-3 switch used to run inline in each of its cases,
	// moved verbatim (R3 — no duplication, nothing left behind in Step 3).
	switch {
	case d.IsVM:
		// Anchored mode keeps the venue: the VM (domain + per-domain disk) survives
		// from the fresh/previous run so the snapshot revert below can reset it to
		// the golden disk — destroying it here would throw the golden state away.
		if opts.Anchor == "" {
			bestEffort("vm", "destroy", d.VMTemplate, "--domain", d.BedDomain, "--if-exists")
		}
	default:
		// Non-VM roots: kubevirt, in-place local/external and pod all take the ONE
		// teardown decision (bedRootTeardownArgs) — a kubevirt CR and an in-place venue
		// are `deploy del`, a container pod is `remove --purge`, never the reverse.
		bestEffort(bedRootTeardownArgs(d, name, isKubeVirt)...)
		_ = deploykit.TearDownMembers(ctx, &bedNode)
	}

	// Seed the per-host overlay with the bed ROOT's + each MEMBER's project-declared deploy-shaped
	// overrides PLUGIN-SIDE (#55 coneC-dsh β1 — the former host-side persistBedDeployOverrides wrapper
	// shed from charly core). The host seam threads the bed-root DeployNode (with nested peer Members)
	// as d.NodeJSON; persistBedDeployOverridePluginSide calls deploykit.PersistBedDeployOverrides with
	// plugin-side marshalNode + reader. MUST run AFTER the pre-run cleanup above and BEFORE anything
	// else reads the overlay (build/config/start): the pre-run cleanup deletes overlay entries via
	// `remove --purge`/CleanDeployEntry, and this persist's arbitration-role fields (Preemptible/
	// RequiresExclusive/RequiresShared) have no downstream re-writer — running it before cleanup let
	// cleanup silently destroy what it had just seeded (#21, first site). This call covers the
	// default arm's own `charly config`/`charly start` steps below; the peer-members path
	// (BringUpMembers, both call sites) re-asserts the SAME invariant itself — see bringUpMembersFresh.
	persistBedDeployOverridePluginSide(ctx, ex, name, d)

	// bringUpMembersFresh persists this run's arbitration-role overlay fields IMMEDIATELY before every
	// deploykit.BringUpMembers call, rather than relying on whatever persist happened earlier in the
	// function. #21's SAME defect recurred at a SECOND site: the fresh-rebuild cycle's
	// rebuild-members-down (deploykit.TearDownMembers) purges each member via `remove --purge` →
	// CleanDeployEntry — identical to the pre-run cleanup's purge — deleting the overlay entries
	// re-bring-up-members then needs, with no re-persist in between. Folding persist+bring-up into one
	// call, used at BOTH BringUpMembers sites (Step 4's initial bring-up-members AND Step 5's
	// re-bring-up-members), makes the ordering structurally impossible to violate at either site,
	// instead of chasing each purge site with its own ad hoc re-persist call (R3 — one shared shape).
	bringUpMembersFresh := func() error {
		persistBedDeployOverridePluginSide(ctx, ex, name, d)
		return deploykit.BringUpMembers(ctx, &bedNode, d.ImageTag)
	}

	// Acceptance-depth gating comes from the descriptor (the box's check_level rung,
	// resolved host-side): RunBuild → build-context acceptance (check box); RunRuntime
	// → deploy/runtime acceptance (check live + feature run --no-agent); RunAgent → +
	// the prose-step agent grader (feature run WITHOUT --no-agent).
	featureRunArgs := func() []string {
		args := []string{"check", "feature", "run", name}
		if !d.RunAgent {
			args = append(args, "--no-agent")
		}
		return args
	}

	// waitReady picks WaitForVmSshReady vs WaitForContainerReady directly — no host round-trip
	// needed (#55 W3 B2): d.IsVM + d.BedDomain are already in hand from the setup reply, and
	// spec/exec's readiness gates are pure process-driving pollers with no session/registry
	// coupling (spec/exec/venue_wait.go's own header). Best-effort, matching the former op.
	// waitReady waits for the venue to become reachable. The VM/kubevirt arm runs under a TOTAL
	// deadline (bed_readiness.go's initialReadyDeadline) and names the class it is waiting on, so
	// a lease-less guest fails the bed as a time-bounded, diagnostic failure instead of stalling
	// silently until the cap-only window closes (opencharly/charly#951 — the hop between
	// `[vm-create] PASS` and `[deploy-add] START` had neither a bound nor a log line). The container
	// arm keeps the shared self-bounding gate (WaitForContainerReady's 90-second no-progress
	// watchdog early-outs a stalled container — the RCA's stall is VM-only).
	waitReady := func() error {
		if d.IsVM || isKubeVirt {
			// Wait on the per-deploy DOMAIN IDENTITY (charly-<BedDomain> is the live domain /
			// managed ssh alias, post-P33), NOT the shared entity. For a kubevirt root the
			// alias is written by candy/plugin-kubevirt's PrepareVenue under the SAME
			// VmSshAlias(BedDomain) scheme, so the identical readiness gate works.
			return waitVenueReady(ctx, initialReadyDeadline, d.BedDomain, vmSshReadyProbe(d.BedDomain))
		}
		specexec.WaitForContainerReady(name)
		return nil
	}

	// waitRebuildReady bounds the POST-RESTART reconnect (G-3c — bed_readiness.go's RCA). A VM
	// bed's rebooted guest is waited for under a TOTAL deadline, so a lease-less boot becomes a
	// named, time-bounded failure instead of the silent 30-minute cap-only stall; the container
	// arm keeps the shared self-bounding gate (WaitForContainerReady's 90-second no-progress
	// watchdog early-outs a stalled container — the RCA's stall is VM-only).
	waitRebuildReady := func() error {
		if !d.IsVM {
			return waitReady()
		}
		return waitVenueReady(ctx, rebuildReadyDeadline, d.BedDomain, vmSshReadyProbe(d.BedDomain))
	}

	// phase records an IN-PROCESS phase (member bring-up / teardown — ops that do not
	// shell out to a `charly` subcommand) in the summary with its real duration.
	phase := func(stepName string, fn func() error) error {
		// Publish the in-flight step BEFORE the work, so a signal or panic during it can name
		// where the run died rather than leaving an unattributed gap (#779).
		state.enterStep(stepName)
		defer state.leaveStep()
		t0 := time.Now()
		fmt.Fprintf(os.Stderr, "charly check run %s: [%s] START\n", name, stepName)
		err := fn()
		dur := time.Since(t0)
		res.Step = append(res.Step, stepResult{Name: stepName, Duration: dur, OK: err == nil})
		if err != nil {
			res.OK = false
			if res.FailExitCode == 0 {
				res.FailExitCode = 1
			}
			fmt.Fprintf(os.Stderr, "charly check run %s: [%s] FAIL after %s: %v\n", name, stepName, dur.Round(time.Millisecond), err)
			return err
		}
		fmt.Fprintf(os.Stderr, "charly check run %s: [%s] PASS after %s\n", name, stepName, dur.Round(time.Millisecond))
		return nil
	}

	// step records a step's outcome (a `charly` subcommand over the cli seam) and
	// writes its log file. Returns the run error so the caller can short-circuit.
	stepEnv := func(stepName string, env map[string]string, argv ...string) error {
		state.enterStep(stepName)
		defer state.leaveStep()
		t0 := time.Now()
		logPath := filepath.Join(d.LogDir, stepName+".log")
		command := checkStepCommandSummary(argv)
		fmt.Fprintf(os.Stderr, "charly check run %s: [%s] START (%s; log: %s)\n", name, stepName, command, logPath)
		if writeErr := os.WriteFile(logPath, []byte("status: RUNNING\ncommand: "+command+"\n"), 0o644); writeErr != nil {
			fmt.Fprintf(os.Stderr, "charly check run %s: [%s] cannot initialize log %s: %v\n", name, stepName, logPath, writeErr)
		}
		stepCtx, cancelStep := opts.Deadlines.withPhaseDeadline(ctx, argv)
		reply, cerr := bedCliCombinedEnv(ex, stepCtx, env, argv...)
		cancelStep()
		dur := time.Since(t0)
		logText := cliStepLog(reply)
		// R10's "a warning is not a pass", MEASURED. Scan the retained log before deciding the
		// step passed: an `error:` line under a zero exit code is a failure the child swallowed
		// (pacman's refused hooks shipped 51 unexecuted scriptlets in every CachyOS image that
		// way). diagPolicy owns the disposition; the report goes to summary.yml either way.
		diag := scanStepDiagnostics(logText)
		diagFail := diag.failure(diagPolicy, stepName, logPath)
		// The child's own report — the per-check outcomes it printed, and whether it printed a
		// report at all. Read BEFORE the verdict is decided, because the report is where the
		// per-check statuses live (opencharly/plugin-check#132).
		//
		// ONLY a plan child's report is read. Every other child in a bed run — a build, a
		// deploy, an update, a teardown — prints no report, so report-shaped text in its log
		// is CONTENT: reading it would let a build's output bank a PASS for a run whose plan
		// proved nothing (opencharly/plugin-check#134; the remaining root fix, where the
		// report is not text at all, is opencharly/plugin-check#135).
		report, innerSkipped := childReport(argv, logText)
		// A child that reports a SKIP resolved nothing: it rendered no verdict, so it must not be
		// banked as a PASS (opencharly/plugin-check#110). Recorded and announced, then the bed
		// continues — a skip is not a failure, and the reason is what tells a reader that this step
		// asserted nothing.
		if skipReason := stepSkipReason(reply.ExitCode, logText); skipReason != "" {
			if writeErr := os.WriteFile(logPath, []byte(logText), 0o644); writeErr != nil {
				fmt.Fprintf(os.Stderr, "charly check run %s: writing %s: %v\n", name, logPath, writeErr)
			}
			res.Step = append(res.Step, stepResult{Name: stepName, Duration: dur, OK: true, Diag: diag,
				Skipped: innerSkipped, SkipReason: skipReason,
				Checks: report.Checks})
			fmt.Fprintf(os.Stderr, "charly check run %s: [%s] SKIPPED after %s: %s (log: %s)\n", name, stepName, dur.Round(time.Millisecond), skipReason, logPath)
			return nil
		}
		ok := cerr == nil && reply.ExitCode == 0 && diagFail == ""
		sk := stepResult{Name: stepName, Duration: dur, OK: ok, Diag: diag,
			Skipped: innerSkipped, Checks: report.Checks}
		// A DECLARED CHECK that did not run is a SKIP, not a pass: the step completed, but it did
		// not prove what it declared (opencharly/plugin-check#132). The step is still not a
		// failure — the bed continues and tears down as it would after a pass — but the run's
		// verdict is no longer a PASS.
		//
		// A declared check that FAILED is a FAILURE, whatever the exit code says: the thing
		// under test is broken, not the harness — the same rule the diagnostic backstop below
		// applies to an `error:` line under a zero exit. The report and the exit code are
		// derived from the same step results, so a child that honoured its contract already
		// exited 2 and this cannot fire for it; it closes the case where a child exits 0 and
		// its own report says otherwise (opencharly/plugin-check#134).
		reportFail := ""
		if ok {
			reportFail = stepVerdictFromReport(report, &sk)
		}
		if reportFail != "" {
			ok = false
		}
		res.Step = append(res.Step, sk)
		if !ok {
			res.OK = false
			if res.FailExitCode == 0 {
				// First failure wins; capture the sub-charly exit code so the caller
				// can tell a check-check failure (2) from an infra failure (1).
				switch {
				case cerr != nil:
					res.FailExitCode = 1
				case reply.ExitCode != 0:
					res.FailExitCode = reply.ExitCode
				default:
					// The child exited 0 and its LOG carried the failure: the thing under test is
					// broken, not the harness — the same class `charly check live` reports as 2.
					res.FailExitCode = CheckFailExitCode
				}
			}
		}
		if writeErr := os.WriteFile(logPath, []byte(logText), 0o644); writeErr != nil {
			fmt.Fprintf(os.Stderr, "charly check run %s: writing %s: %v\n", name, logPath, writeErr)
		}
		if cerr != nil {
			fmt.Fprintf(os.Stderr, "charly check run %s: [%s] FAIL after %s: %v (log: %s)\n", name, stepName, dur.Round(time.Millisecond), cerr, logPath)
			return fmt.Errorf("%s (%s) failed after %s: %w; log: %s", stepName, command, dur.Round(time.Millisecond), cerr, logPath)
		}
		if reply.ExitCode != 0 {
			detail := strings.TrimSpace(reply.Error)
			if detail == "" {
				detail = strings.TrimSpace(reply.Stdout)
			}
			fmt.Fprintf(os.Stderr, "charly check run %s: [%s] FAIL after %s: exit %d: %s (log: %s)\n", name, stepName, dur.Round(time.Millisecond), reply.ExitCode, detail, logPath)
			return fmt.Errorf("%s (%s) exited %d after %s: %s; log: %s", stepName, command, reply.ExitCode, dur.Round(time.Millisecond), detail, logPath)
		}
		if diagFail != "" {
			// The child was happy; its log was not. Print the distinct shapes so the reason is
			// on the console, not only in the log the message points at.
			fmt.Fprintf(os.Stderr, "charly check run %s: [%s] FAIL after %s: %s\n", name, stepName, dur.Round(time.Millisecond), diagFail)
			printDiagnosticShapes(os.Stderr, diag)
			return fmt.Errorf("%s: %s", command, diagFail)
		}
		if reportFail != "" {
			// The child was happy; its OWN REPORT was not — it says a declared check failed.
			// The thing under test is broken, not the harness: the same class the diagnostic
			// backstop above reports as 2 (opencharly/plugin-check#134).
			fmt.Fprintf(os.Stderr, "charly check run %s: [%s] FAIL after %s: %s (log: %s)\n", name, stepName, dur.Round(time.Millisecond), reportFail, logPath)
			return fmt.Errorf("%s: %s", command, reportFail)
		}
		// A step whose phase asserted NOTHING is not a PASS, and the console says so — the
		// per-step line is read by whoever watches the run (opencharly/plugin-check#132).
		if stepStatus(&sk) == verdictSkip {
			fmt.Fprintf(os.Stderr, "charly check run %s: [%s] SKIP after %s: %s (log: %s)\n", name, stepName, dur.Round(time.Millisecond), sk.SkipReason, logPath)
			return nil
		}
		fmt.Fprintf(os.Stderr, "charly check run %s: [%s] PASS after %s%s (log: %s)\n", name, stepName, dur.Round(time.Millisecond), diagNotice(diag), logPath)
		return nil
	}

	// step runs a non-build step: its child keeps the project's readiness windows.
	step := func(stepName string, argv ...string) error {
		return stepEnv(stepName, nil, argv...)
	}

	// cleanup is the ONE venue-teardown BODY: nested children in reverse deploy order, then the
	// root verb, then deploykit.TearDownMembers. It is called ONLY by bedVenueTeardown, which owns
	// the gate (retention / disposability / already-torn-down) — the body therefore carries no
	// second copy of that decision (opencharly/plugin-check#75). Runtime and member cleanup are
	// independently recorded, and either failure fails the bed on the SUCCESS path; the failure
	// path reports it as a warning so the original step error survives. The session's
	// locks/lease/env are still released by the teardown defer on every path.
	cleanup := func() error {
		// NESTED CHILDREN FIRST — the reverse of the deploy order above, which walks d.ChildKeys
		// pre-order issuing `deploy add <root>.<child>`. Teardown mirrors that exact collection with
		// `deploy del`, so the two halves cannot drift: a child the bed knows how to deploy is a
		// child it knows how to remove.
		//
		// This is an ADDITION, not a change to the root verb. The pod branch below keeps
		// `remove --purge`, which is the ONLY path that reaches purgeDeployArtifacts — named
		// volumes, gocryptfs volumes and the synthesized <name>-overlay images. `deploy del` cannot
		// purge: both purge call sites in candy/plugin-pod/remove_orchestration.go are gated on the
		// flag and candy/plugin-fleet never sets it, so swapping the root verb to `deploy del` would
		// have left three artifact classes behind on EVERY pod bed teardown.
		//
		// Without this loop a nested child simply survives the bed: `charly remove` is a container
		// verb with no deploy-tree walk, so check-sidecar-pod's ephemeral VM outlived every run —
		// contradicting the bed's own authored comment that it is "torn down as part of the bed's
		// own cleanup". No new tree walk is introduced here; d.ChildKeys is already host-resolved.
		for i := len(d.ChildKeys) - 1; i >= 0; i-- {
			childKey := d.ChildKeys[i]
			if err := step("cleanup-"+childKey, "deploy", "del", name+"."+childKey, "--assume-yes"); err != nil {
				// Warn, never fail: the root teardown below must still run, and a child that is
				// already gone (torn down mid-plan by the bed's own steps) is the common case.
				fmt.Fprintf(os.Stderr, "warning: tearing down nested child %s.%s: %v\n", name, childKey, err)
			}
		}

		var targetErr error
		switch {
		case d.IsVM:
			targetErr = step("cleanup", vmBedDestroyArgs(d, opts, bedNode.Snapshot)...)
		default:
			// Every non-VM root takes the ONE teardown decision — kubevirt and both
			// in-place venues via `deploy del`, a container pod via `remove --purge`.
			// A local bed has no container engine to remove from (#129).
			targetErr = step("cleanup", bedRootTeardownArgs(d, name, isKubeVirt)...)
		}
		membersErr := phase("cleanup-members", func() error {
			return deploykit.TearDownMembers(ctx, &bedNode)
		})
		if targetErr != nil {
			return targetErr
		}
		return membersErr
	}

	// venue is the venue-teardown owner's state: whether the bed ever got a target, and whether
	// the teardown already ran. Both are read through bedVenueTeardown, the ONE owner — see its
	// doc for the gate and for the one exit path it cannot cover.
	venue := &venueTeardownState{}
	// The failure path's owner call: a panic or a `fail()` tail is a FAILURE, so it reads
	// keepVenueOnFailure — the same predicate the tail itself reads.
	tearDownVenue := func() error {
		return bedVenueTeardown(venue, keepVenueOnFailure(opts, bedNode), cleanup)
	}
	// fail is the SINGLE failure tail: record the outcome, dispose of the venue unless retention
	// was explicitly requested, and return the step error the caller needs to read.
	fail := func(format string, args ...any) (*bedRunResult, error) {
		res.OK = false
		if res.FailExitCode == 0 {
			res.FailExitCode = 1 // infra failure; a checks-failure (2) is set by step()
		}
		// No write here: the deferred writer records this return, and it runs later (after
		// teardown), so the summary it writes is strictly more complete than this one was (#779).
		stepErr := fmt.Errorf(format, args...)
		if !venue.deployed {
			return res, stepErr
		}
		return res, bedFailedVenue(os.Stderr, name, d, res.RepoOverride, opts, bedNode, tearDownVenue, stepErr)
	}
	// The unwinding paths that do NOT route through fail(): a panic reaches bedRunGuard (which
	// records it and re-panics) with the venue still up unless this defer disposes of it. It runs
	// on the normal tail too, where the explicit teardown below has already run and it is a no-op.
	// It reads the SAME gate as every other caller, so a retained venue stays retained here —
	// including a venue kept for `--keep-on-failure` on a run that then panicked.
	defer func() { _ = tearDownVenue() }()

	// Instrument phase bracket: BUILD — around the image/domain build steps (the deploy-level
	// member builds + Steps 1+2 below). Start before the first build step; the stop runs
	// after the last build step. A build-step failure between them skips the stop — the
	// EVERY-terminal-path finalizer (registered above) still finalizes live sessions.
	if err := inst.runInstrumentBracket(ctx, phaseBuild, "start"); err != nil {
		return fail("instruments (build start) %s: %w", name, err)
	}

	// Deploy-level members (the migrated former-group shape: a primary substrate root carrying
	// sibling members — the targetless group kind itself was deleted at spec #105) need EACH
	// member's substrate built BEFORE members-up (the host bringUpMembers assumes pre-built
	// images). Per-member coordinates ride the descriptor's Members (the host-resolved {Key, IsVM,
	// Image, From}). A VM member builds its disk (`vm build <from>`, ENTITY-scoped —
	// bringUpMembers does the per-member `vm create --domain` + ssh-wait); a pod / kubernetes
	// member builds its box image (+ RunBuild-gated `check box`); a kind:local member carries no
	// image (applies candies in place). The root's OWN substrate builds in Steps 1+2 below — the
	// former group arm was the whole build only because a targetless group had no root image.
	// libvirt was already started by the check-bed setup op (VM beds), so no per-member start is
	// needed here.
	if len(d.Members) > 0 {
		for _, m := range d.Members {
			if m.IsVM {
				if err := stepEnv("vm-build-"+m.Key, buildStepEnv(), vmBuildArgs(m.From, m.FromSnapshot)...); err != nil {
					return fail("vm build member %s (%s): %w", m.Key, m.From, err)
				}
				continue
			}
			if m.Image == "" {
				continue // kind:local member — applies candies in place, no image
			}
			if err := stepEnv("image-build-"+m.Key, buildStepEnv(), withRunTag([]string{"box", "build", m.Image, "--dev-local-pkg"}, d.ImageTag)...); err != nil {
				return fail("image build member %s (%s): %w", m.Key, m.Image, err)
			}
			if d.RunBuild {
				if err := step("check-image-"+m.Key, "check", "box", runTaggedImageRef(bedArtifactRef(m.Image), d.ImageTag)); err != nil {
					return fail("check box member %s (%s): %w", m.Key, m.Image, err)
				}
			}
		}
	}

	// isInPlace unifies local + in-place-external: they apply candies in place during
	// `charly deploy add` (no container/VM lifecycle — no `charly config`/`charly
	// start`, teardown via `charly deploy del`). ONE predicate (bedInPlace) with the
	// cleanup switches above, so the bring-up and teardown halves cannot drift.
	isInPlace := bedInPlace(d)

	// Steps 1+2: image build + check box. A VM/kubevirt substrate is an image-backed
	// CR (no box build); a kind:local deploy carries no image. An EXTERNAL-IN-PLACE
	// deploy MAY carry a workload image: the `kindcluster` substrate's deploy
	// provisions a cluster AND applies an optional workload image
	// (resolveWorkloadImage + materializeKustomize), whose ref it pins as
	// `<image>:<deploy>-<calver>` — so the build must run BEFORE `deploy add` or the
	// preresolve fails with "pinned image … not present in local storage". See
	// bedBuildsImage (bed_session.go) for the predicate + its unit test.
	if bedBuildsImage(d.IsVM, isKubeVirt, d.IsLocal, d.Image) {
		// Disposable check beds ALWAYS bake the IN-DEVELOPMENT charly toolchain via
		// --dev-local-pkg — so a bed tests the code under development.
		if err := stepEnv("image-build", buildStepEnv(), withRunTag([]string{"box", "build", d.Image, "--dev-local-pkg"}, d.ImageTag)...); err != nil {
			return fail("image build %s: %w", d.Image, err)
		}
		if d.RunBuild {
			if err := step("check-image", "check", "box", runTaggedImageRef(bedArtifactRef(d.Image), d.ImageTag)); err != nil {
				return fail("check box %s: %w", d.Image, err)
			}
		}
	}

	// Instrument phase bracket: BUILD stop — after the last build step. A build-phase
	// instrument with a started capture segment ends its segment here (Cutover A).
	if err := inst.runInstrumentBracket(ctx, phaseBuild, "stop"); err != nil {
		return fail("instruments (build stop) %s: %w", name, err)
	}

	// Step 3: bring up the bed.
	switch {
	case d.IsVM:
		// This bed's libvirt domain is named after the DEPLOY (BedDomain), not the
		// shared kind:vm entity (VMTemplate) — #33/P33. `vm build` builds the shared
		// base off the ENTITY; every `charly vm …` that touches THIS domain passes
		// --domain <BedDomain>. The pre-run `vm destroy --if-exists` now runs in the
		// hoisted pre-run-cleanup block above, before persist.
		// BASE AUTO-PROVISION: a bed built from a base bed's snapshot asks whether the
		// base holds it, provisions the base bed's FRESH lane (which captures the
		// snapshot) when it does not, and then builds once (buildCloneVm).
		hasSnapshot := func(vm, snapshot string) (bool, error) {
			reply, err := bedCli(ex, ctx, true, "vm", "snapshot", "list", vm)
			if err != nil {
				return false, err
			}
			if reply.ExitCode != 0 {
				return false, fmt.Errorf("charly vm snapshot list %s exited %d", vm, reply.ExitCode)
			}
			return snapshotListed(reply.Stdout, snapshot), nil
		}
		provision := func(base string) error { return provisionBaseGoldenRun(base, opts.Deadlines) }
		if err := buildCloneVm(d.VMTemplate, d.FromSnapshot, hasSnapshot, provision,
			func() error { return stepEnv("vm-build", buildStepEnv(), vmBuildArgs(d.VMTemplate, d.FromSnapshot)...) },
		); err != nil {
			return fail("vm build %s: %w", d.VMTemplate, err)
		}
		// Anchored mode keeps the venue: the domain exists from the fresh lane
		// (which captured the golden snapshot on_finalize). Skip vm-create — the
		// snapshot-revert step below resets the kept domain's disk. A missing
		// domain (anchored lane without a fresh lane first) fails at the revert
		// with guidance to run the fresh lane.
		if opts.Anchor == "" {
			if err := step("vm-create", vmCreateArgs(d, opts)...); err != nil {
				return fail("vm create %s: %w", d.VMTemplate, err)
			}
		}
		// VM domain exists — the failure tail now disposes of it unless keepVenueOnFailure says otherwise
		// (opencharly/plugin-check#75).
		venue.deployed = true
		// Anchored mode reuses the venue: the domain is already deployed from the
		// fresh lane, so skip waitReady + deploy-add (the deploy plugin's prepare-
		// venue would try to `vm create` the existing domain and fail). The
		// snapshot-revert-and-start step below resets the kept domain's disk and
		// boots it; waitReady runs after it, before the checks.
		if opts.Anchor == "" {
			if err := phase("wait-ready", waitReady); err != nil {
				return fail("venue readiness after vm create: %w", err)
			}
			if err := step("deploy-add", bedAdd([]string{name, d.VMTemplate}, d.ImageTag)...); err != nil {
				return fail("deploy add %s: %w", name, err)
			}
			// Deploy the VM's nested HOST-ROOTED (kind:local) children only (d.LocalChildKeys, the
			// host-resolved deployNestedLocalChildren subset). A VM's nested CONTAINER children are
			// deployed IN-GUEST by plugin-deploy-vm's PostApply, so a host-side re-deploy would be wrong.
			for _, childKey := range d.LocalChildKeys {
				if err := step("deploy-"+childKey, bedAddChild(name, childKey, d.ImageTag)...); err != nil {
					return fail("deploy nested local child %s.%s: %w", name, childKey, err)
				}
			}
		}
	case isKubeVirt:
		// KubeVirt root: a cluster-managed VirtualMachine CR. candy/plugin-kubevirt's
		// deploy lifecycle owns EVERYTHING — ensure the DataVolume, apply the VM CR, wait
		// VMI Ready + AgentConnected, open the managed `virtctl port-forward`, publish the
		// ssh stanza. So bring-up is a single `charly deploy add <bed>` (the plugin's
		// OpPrepareVenue/OpApply), then wait on the managed ssh alias (the plugin writes it
		// under VmSshAlias(VmDomainIdentity(name)) — identical to the vm path). No
		// `charly vm build`/`create`; no libvirt domain; no `charly config`/`start`.
		if err := step("deploy-add", bedAdd([]string{name}, d.ImageTag)...); err != nil {
			return fail("deploy add %s: %w", name, err)
		}
		// CR registered — the failure tail now disposes of it unless keepVenueOnFailure says otherwise
		// (opencharly/plugin-check#75).
		venue.deployed = true
		if err := phase("wait-ready", waitReady); err != nil {
			return fail("venue readiness after deploy add: %w", err)
		}
		// Nested HOST-ROOTED (kind:local) children deploy host-side after the root;
		// the kubevirt plugin's own PostApply handles in-guest children.
		for _, childKey := range d.ChildKeys {
			if err := step("deploy-"+childKey, bedAddChild(name, childKey, d.ImageTag)...); err != nil {
				return fail("deploy nested child %s.%s: %w", name, childKey, err)
			}
		}
	default:
		// Pod beds → image ref; kind:local beds → local template ref; an EXTERNAL
		// deploy substrate composes its candies via add_candy: and carries no ref.
		positional := []string{name}
		switch {
		case d.IsExternal:
			// no ref — add_candy: is the workload
		case d.IsLocal:
			positional = append(positional, d.LocalRef)
		default:
			positional = append(positional, d.Image)
		}
		// Positionals first, then flags: bedAdd appends its own, so the ref must already be in
		// place before it is called.
		addArgs := append(bedAdd(positional, d.ImageTag), "--node-only")
		// The pre-run tear-down of any lingering bed + sibling members from a previous interrupted
		// run now happens in the hoisted pre-run-cleanup block above, before persist.
		// (The run tag used to be appended HERE by hand, at this one call site — which is exactly
		// why the VM path, three other call sites away, had none. bedAdd carries it now.)
		if err := step("deploy-add", addArgs...); err != nil {
			return fail("deploy add %s: %w", name, err)
		}
		// target registered — the failure tail now disposes of it unless keepVenueOnFailure says otherwise
		// (opencharly/plugin-check#75).
		venue.deployed = true
		// kind:local + external apply candies in place during deploy add; pod beds
		// need `charly config` + `charly start`.
		if !isInPlace {
			configArgs, startArgs := configStartArgs(deployKeyForBed(name), d.ImageTag, d.HasAddCandy)
			if err := step("config", configArgs...); err != nil {
				return fail("config %s: %w", name, err)
			}
			if err := step("start", startArgs...); err != nil {
				return fail("start %s: %w", name, err)
			}
			if err := phase("wait-ready", waitReady); err != nil {
				return fail("venue readiness after start: %w", err)
			}
			// Deploy any nested children onto the started substrate, pre-order.
			for _, childKey := range d.ChildKeys {
				if err := step("deploy-"+childKey, bedAddChild(name, childKey, d.ImageTag)...); err != nil {
					return fail("deploy nested child %s.%s: %w", name, childKey, err)
				}
			}
		}
	}

	// checkLiveTree runs each `charly check live` exactly once against the bed's substrate AND every
	// nested child through the multi-hop chain (bedCheckLiveRefs, resolved host-side
	// into d.CheckLiveRefs). Readiness synchronization happens before this function;
	// an acceptance failure is evidence and is never hidden by a timed retry.
	// stepLabel disambiguates initial vs rebuild.
	checkLiveTree := func(stepLabel string) error {
		// The run vars ride the check-live env — CHECK_RUN_DIR (the run dir, G-1/#42),
		// CALVER (the run calver = the run dir's basename), and BED (the media-stage
		// short name) — so plan steps can write evidence into the run's evidence/ dir
		// and author their FINAL media path directly (e.g. an artifact string of
		// "media/${CALVER}/${BED}/${BED}.cast" — no shell derivation, no later move).
		// The operator's own --var passthrough is preserved; the run-derived vars are
		// authoritative (a caller-supplied value would point at the wrong run).
		vars := checkRunVars(opts.Vars, d, name)
		for i, ref := range d.CheckLiveRefs {
			label := stepLabel
			if i > 0 {
				label = stepLabel + "-" + ref[len(name)+1:] // childKey after "<name>."
			}
			// Per-run --var passthrough rides the check-live cli-reentry argv
			// (CheckLiveCmd.Vars → CheckRunRequest.Vars → the live runner env).
			argv := checkLiveArgv(ref, vars)
			if err := step(label, argv...); err != nil {
				return err
			}
		}
		return nil
	}

	// §5.3 anchored mode: BEFORE the checks run, reset the venue's disk to the
	// golden snapshot (captured on_finalize by the operator's fresh lane). Revert
	// ≈ seconds vs a fresh install ≈ 20-30 min. A missing snapshot (revert fails)
	// fails the run with guidance to run the fresh lane first. The revert-and-start
	// composite boots the domain; waitReady (skipped in the VM arm for anchored
	// runs) runs here so the checks find SSH up.
	if argv := anchoredPreCheckStep(d, opts); argv != nil {
		if err := step("snapshot-revert", argv...); err != nil {
			return fail("snapshot revert %s -> %q: %w — run the FRESH lane first: `charly check run %s` (NO --anchor) builds the golden disk and captures the snapshot on_finalize",
				d.VMTemplate, opts.Anchor, err, name)
		}
		// The revert BOOTS the kept domain — a restart of an already-provisioned disk, the
		// same class as the fresh rebuild's reboot, so the reconnect gets the same TOTAL
		// deadline (G-3c) instead of the silent cap-only readiness wait.
		if err := phase("revert-ready", waitRebuildReady); err != nil {
			return fail("venue readiness after snapshot revert %s: %w", name, err)
		}
	}

	// Step 4: deploy/runtime acceptance — gated out at check_level: none|build.
	// Members are the runtime probes' instruments, so bring-up is gated with them.
	// Instrument phase bracket: LIVE — start BEFORE the first live pass, stop AFTER the
	// whole first live pass (bring-up-members → check-live → feature-run). The R10 rebuild
	// phase below RECREATES the venue, so a live-phase capture session cannot outlive the
	// pre-update venue — the bracket captures the install-to-check flow (a session that
	// also spans the rebuild does so as its OWN [update] segment; the venue is recreated,
	// never re-attached — honest segments, Cutover A A-task-4).
	if err := inst.runInstrumentBracket(ctx, phaseLive, "start"); err != nil {
		return fail("instruments (live start) %s: %w", name, err)
	}

	if d.RunRuntime {
		// A previous bed's teardown can leave aardvark-dns serving a dead network namespace,
		// which kills container-name resolution host-wide until something repairs it. Do that
		// here rather than letting members come up into a venue where peers cannot resolve.
		repairStrandedContainerDNS(func(f string, a ...any) { fmt.Printf(f+"\n", a...) })
		if err := phase("bring-up-members", bringUpMembersFresh); err != nil {
			return fail("bring up peers for %s: %w", name, err)
		}
		if err := checkLiveTree("check-live"); err != nil {
			return fail("check live %s: %w", name, err)
		}
		// Step 4b: ADE acceptance — run the bed image's baked plan steps. Pod beds only.
		if !d.IsVM && !d.IsLocal && !d.IsExternal && d.Image != "" {
			if err := step("feature-run", featureRunArgs()...); err != nil {
				return fail("feature run %s: %w", name, err)
			}
		}
	}

	// Instrument phase bracket: LIVE stop — the first live pass is over; live-phase
	// segments end here (the rebuild's own pass is the [update] bracket's).
	if err := inst.runInstrumentBracket(ctx, phaseLive, "stop"); err != nil {
		return fail("instruments (live stop) %s: %w", name, err)
	}

	// Step 5: fresh-update re-verify (the R10 acceptance gate). The gate's change
	// class comes from the plan's declarative update_gate: field (full default =
	// the canonical `charly update` destroy+recreate; restart-only = reboot the
	// existing clone/container and re-check; skip = nothing), suppressed by
	// --no-rebuild — and structurally suppressed in anchored mode (opts.Anchor !=
	// ""): revert IS the freshness mechanism, so a fresh update against a rever-
	// ted golden disk is meaningless (checkRunBedOpts also forces NoRebuild from
	// --anchor; this guard keeps the invariant at the point of decision for any
	// direct caller).
	gate := updateGateFor(opts, &bedNode)
	// Instrument phase bracket: UPDATE — around the fresh-rebuild/update gate steps. A
	// [live, update] instrument yields TWO evidence segments across the rebuild (the venue
	// is recreated — honest, never re-attached); an update-gate skip suppresses the
	// bracket entirely (there is no update phase to capture).
	if gate != updateGateSkip && opts.Anchor == "" {
		if err := inst.runInstrumentBracket(ctx, phaseUpdate, "start"); err != nil {
			return fail("instruments (update start) %s: %w", name, err)
		}
	}
	if gate != updateGateSkip && opts.Anchor == "" {
		// Deploy-level members (the migrated former-group shape: a primary substrate root carrying
		// sibling members — the targetless group kind itself was deleted at spec #105) cycle down/up
		// around the root's own rebuild: the full gate re-builds each member image first (VM/local
		// members carry no Image and are skipped, as on the initial build); restart-only skips the
		// per-member image REBUILD (nothing can change in a runtime-injection eval) but keeps the
		// members-down/up cycle — the members restart on their existing images. The root is now a
		// real substrate deploy, so its OWN update steps (updateGateSteps) run below — the former
		// group arm skipped them only because a targetless group had no root to update (a generic
		// `charly update <bed>` mis-resolved it as a default-pod deploy).
		if gate == updateGateFull {
			for _, m := range d.Members {
				if m.Image == "" {
					continue
				}
				if err := stepEnv("update-image-"+m.Key, buildStepEnv(), withRunTag([]string{"box", "build", m.Image, "--dev-local-pkg"}, d.ImageTag)...); err != nil {
					return fail("rebuild member image %s (%s): %w", m.Key, m.Image, err)
				}
			}
		}
		if len(d.Members) > 0 {
			if err := phase("rebuild-members-down", func() error {
				return deploykit.TearDownMembers(ctx, &bedNode)
			}); err != nil {
				return fail("tear down members for fresh rebuild of %s: %w", name, err)
			}
		}
		// The fresh-rebuild gate must verify the JUST-BUILT per-run image, not re-resolve
		// the untagged logical box name: `charly update` without --tag resolves "newest
		// local CalVer", and a bed-run tag (<bed>-<calver>) is NOT a plain CalVer, so the
		// resolver's tag-CalVer tiebreak is empty and the lexical fallback can select an
		// OLDER cached bed image (the check-live-rebuild stale-image defect). Pin the same
		// per-run tag the build + deploy-add steps used — the exact principle the
		// runTaggedImageRef comment above states for the check steps.
		//
		// restart-only REPLACES the update step by change class: a VM bed reboots its
		// existing per-deploy domain (vm stop → vm start, same clone disk — no destroy,
		// no recreate, no reinstall; the tail below waits for SSH and then redeploys
		// the one-time children exactly like the full gate's tail), a pod bed restarts
		// its container (`charly restart`, same image). An in-place (local/external)
		// bed has no restartable venue: there the gate step is the in-place re-apply
		// itself, unchanged (full's own step).
		for _, gs := range updateGateSteps(gate, d, name, d.ImageTag, isInPlace) {
			if err := step(gs.name, gs.argv...); err != nil {
				return fail("%s %s: %w", gs.name, name, err)
			}
		}
		if d.RunRuntime && len(d.Members) > 0 {
			if err := phase("re-bring-up-members", bringUpMembersFresh); err != nil {
				return fail("re-bring up members for %s: %w", name, err)
			}
			// An in-place root has no post-update check-live pass below (no restartable venue);
			// the members' own re-check must not be lost with it — the former group arm always
			// re-checked after the member cycle. Non-in-place roots check live once, below.
			if isInPlace {
				if err := checkLiveTree("check-live-rebuild"); err != nil {
					return fail("check live (fresh rebuild) %s: %w", name, err)
				}
			}
		}
		// EVERY runtime, non-in-place bed gets a genuine post-rebuild check-live pass — not just
		// ones with nested children. Before this fix, a childless bed's `checkLiveTree` call was
		// gated on `len(d.ChildKeys) > 0`, so its OWN deploy-level plan checks (a `check:` step
		// asserting the running container's state — e.g. check-pod-overlay's ripgrep-installed
		// assertion) were never re-evaluated after `charly update`: the SAME single check-live pass
		// that ran before `update` was the only one the whole 12-step bed run ever executed, so a
		// regression that broke ONLY the fresh-rebuild path (as distinct from the initial-deploy
		// path) would still show 100% green (a live-bed-validator finding on charly#186's
		// check-pod-overlay — "a gate that cannot fail on the change proves nothing", R10). For a
		// NESTED bed, the fresh rebuild additionally discards the substrate's children, so those
		// must be explicitly re-applied first. A VM's own update recreates the domain: a nested
		// target:pod child's persistent in-guest quadlet (installed by plugin-deploy-vm's PostApply)
		// auto-starts on the fresh boot, so it needs only a wait — but a nested target:local child
		// (deployed via a ONE-TIME InstallPlan walk over SSH, no persistent service) does NOT survive
		// the disk recreate and must be explicitly redeployed, exactly like the initial-deploy path
		// already does for it (d.LocalChildKeys, above). This loop was missing here entirely until the
		// K-wave terminus RCA (#20): check-live-rebuild's own gate used to be masked for VM beds by a
		// classification bug (the deleted bedExternalInPlace treated any externalized, non-container
		// substrate as "in-place" — including VM — so this whole block never ran for a VM bed and the
		// gap went unverified); #55 W3 B2-full's ExternalInPlaceVenue fix corrected that classification
		// as a side effect, which finally exercised this path and surfaced the missing redeploy.
		if d.RunRuntime && !isInPlace {
			// G-3c: the post-rebuild reconnect is BOUNDED — a lease-less guest must fail the
			// bed with a named, time-bounded error instead of silently burning the readiness
			// cap and stalling the whole suite (the update-bed deadlock RCA).
			if err := phase("rebuild-ready", waitRebuildReady); err != nil {
				return fail("venue readiness (fresh rebuild) %s: %w", name, err)
			}
			if d.IsVM {
				for _, childKey := range d.LocalChildKeys {
					if err := step("redeploy-"+childKey, bedAddChild(name, childKey, d.ImageTag)...); err != nil {
						return fail("re-deploy nested local child %s.%s (fresh rebuild): %w", name, childKey, err)
					}
				}
			} else {
				for _, childKey := range d.ChildKeys {
					if err := step("redeploy-"+childKey, bedAddChild(name, childKey, d.ImageTag)...); err != nil {
						return fail("re-deploy nested child %s.%s (fresh rebuild): %w", name, childKey, err)
					}
				}
			}
			if err := checkLiveTree("check-live-rebuild"); err != nil {
				return fail("check live (fresh rebuild) %s: %w", name, err)
			}
		}
		// Re-run the bed image's baked plan steps on the fresh rebuild (pod beds).
		if d.RunRuntime && !d.IsVM && !d.IsLocal && !d.IsExternal && d.Image != "" {
			if err := phase("wait-ready", waitReady); err != nil {
				return fail("venue readiness after fresh rebuild: %w", err)
			}
			if err := step("feature-run-rebuild", featureRunArgs()...); err != nil {
				return fail("feature run (fresh rebuild) %s: %w", name, err)
			}
		}
	}

	// Instrument phase bracket: UPDATE stop — the fresh-rebuild pass is over; update-phase
	// segments end here (the venue the rebuild created is captured, the pre-update venue is
	// gone — honest segments).
	if gate != updateGateSkip && opts.Anchor == "" {
		if err := inst.runInstrumentBracket(ctx, phaseUpdate, "stop"); err != nil {
			return fail("instruments (update stop) %s: %w", name, err)
		}
	}

	// §5.3 snapshot: on_finalize capture — the FRESH lane (no --anchor) captures
	// the golden snapshot at install finalize, per the bed's snapshot: policy. The
	// anchored lane (--anchor) reverts to it instead of reinstalling. The capture
	// targets the bed's per-deploy domain (--domain <BedDomain>, #33/P33) and is
	// idempotent: an already-captured baseline (a re-run of the fresh lane) skips.
	if capturesGolden(d, opts, bedNode.Snapshot) {
		// The ONE ordered sequence (capture then keeper-stop); see goldenCaptureSteps.
		for _, s := range goldenCaptureSteps(d, bedNode.Snapshot) {
			err := step(s.Name, s.Argv...)
			if err == nil {
				if s.Name == "snapshot-stop-keeper" {
					fmt.Fprintf(os.Stderr, "note: keeper stop on %s: %s\n", d.BedDomain, keeperStopPath(s.Argv))
				}
				continue
			}
			if s.Name == "snapshot-capture" && strings.Contains(err.Error(), "already exists") {
				fmt.Fprintf(os.Stderr, "note: snapshot %q already captured on %s \u2014 keeping the existing baseline\n", bedNode.Snapshot.OnFinalize, d.BedDomain)
				continue
			}
			// §5.3.2 A failed keeper stop must not fail a bed whose every
			// change-consuming step already passed: the release is retried ONCE
			// through the force path the tool's own message names ("use 'charly vm
			// stop --force' if the guest ignores ACPI"). The bound lives in
			// keeperStopRetry — the forced form carries no fallback of its own
			// (charly#934).
			if forced, ok := keeperStopRetry(s.Name, s.Argv, d); ok {
				fmt.Fprintf(os.Stderr, "note: keeper stop on %s: graceful stop failed (%v) \u2014 retrying with --force\n", d.BedDomain, err)
				if retryErr := step(s.Name, forced...); retryErr != nil {
					return fail("%s %s -> %q (force fallback): %w", s.Name, d.VMTemplate, bedNode.Snapshot.OnFinalize, retryErr)
				}
				fmt.Fprintf(os.Stderr, "note: keeper stop on %s: forced (fallback after a failed graceful stop)\n", d.BedDomain)
				continue
			}
			return fail("%s %s -> %q: %w", s.Name, d.VMTemplate, bedNode.Snapshot.OnFinalize, err)
		}
	}

	// Instrument phase bracket: TEARDOWN — before the venue teardown steps. A kept venue
	// (--keep) is not torn down, so a teardown-phase capture would record an empty span —
	// the bracket runs only when the teardown actually happens.
	if !opts.Keep {
		if err := inst.runInstrumentBracket(ctx, phaseTeardown, "start"); err != nil {
			return fail("instruments (teardown start) %s: %w", name, err)
		}
	}

	// Evidence phase (Cutover A, the plan's binding): pipelines dispatch BEFORE the venue
	// teardown steps — an in-venue pipeline word must still resolve its venue. The
	// teardown-bracket instruments (whose captures complete during cleanup) dispatch their
	// pipelines at the every-terminal-path finalizer instead.
	if err := inst.runInstrumentEvidencePhase(ctx); err != nil {
		return fail("evidence phase %s: %w", name, err)
	}

	// Step 6: tear down (suppressed by --keep / --keep-on-failure through the owner's own gate).
	// Cleanup is part of the acceptance contract, and on THIS path a teardown failure fails the
	// bed — the failure tail only warns, because there the step error is the one to read. A
	// teardown-phase instrument's stop runs AFTER the teardown steps (its capture window
	// IS the teardown); the bracket pairs with the start above on the same keep gate.
	// The SUCCESS tail reads keepVenueOnSuccess — the pre-change gate exactly: `--keep-on-failure`
	// keeps the venue of a FAILED run and must not keep the venue of a run that passed.
	if err := bedVenueTeardown(venue, keepVenueOnSuccess(opts), cleanup); err != nil {
		return fail("clean up %s: %w", name, err)
	}
	if !opts.Keep {
		if err := inst.runInstrumentBracket(ctx, phaseTeardown, "stop"); err != nil {
			return fail("instruments (teardown stop) %s: %w", name, err)
		}
	}

	// The evidence envelope lands next to summary.yml. written BEFORE the deferred verdict
	// writer runs, so the summary the writer emits can reference it (the writer is the last
	// thing to touch the run dir; the earlier ad-hoc success-tail write is gone — #779).
	_ = inst.writeRunEvidence()

	if !res.OK {
		return res, fmt.Errorf("bed %s: one or more steps failed", name)
	}
	return res, nil
}

func cliStepLog(reply spec.CliReply) string {
	output := reply.Stdout
	if reply.Error == "" {
		return output
	}
	if output != "" && output[len(output)-1] != '\n' {
		output += "\n"
	}
	return output + reply.Error + "\n"
}

// checkStepCommandSummary returns enough context to identify a blocked HostBuild("cli")
// boundary without echoing arbitrary command arguments (which may contain credentials).
func checkStepCommandSummary(argv []string) string {
	if len(argv) == 0 {
		return "charly <missing-command>"
	}
	words := []string{"charly", argv[0]}
	if len(argv) > 1 {
		switch argv[0] {
		case "check", "box", "deploy", "vm":
			words = append(words, argv[1])
		}
	}
	return strings.Join(words, " ")
}

// printDebugRetentionNotice tells the operator that a FAILED bed's venue was deliberately LEFT
// RUNNING for inspection, with the target-appropriate inspect + destroy commands. It is printed
// only on the retention path: when the failure tail tears the venue down (the default, see
// keepVenueOnFailure) there is nothing left running to point at. repoOverride is the
// bed's own auto-superproject `<repo>=<dir>` pair (res.RepoOverride, captured from the
// session — not process env, which the roster no longer mutates): it is carried in the
// inspect hint so the command reproduces the bed's actual LOCAL-candy state.
func printDebugRetentionNotice(w io.Writer, name string, d spec.CheckBedReply, repoOverride string) {
	live := "charly check live " + name
	if repoOverride != "" {
		live = proc.RepoOverrideEnv + "='" + repoOverride + "' " + live
	}
	switch {
	case d.IsVM:
		// Both hints are keyed by the per-deploy DOMAIN IDENTITY (d.BedDomain), never by the
		// shared kind:vm entity (d.VMTemplate). charly-<BedDomain> is the live libvirt domain
		// AND the managed ssh alias (see waitReady above, and `charly vm destroy --domain`,
		// whose own help says "keyed by the DEPLOY not the entity"). Printing the entity here
		// emitted commands that CANNOT run: for bed check-omarchy-desktop-vm on entity
		// omarchy-vm it said `charly vm ssh omarchy-vm`, which resolves the alias
		// charly-omarchy-vm — a host that does not exist — so the one command an operator
		// reaches for at the exact moment a bed fails died with NXDOMAIN. The cleanup path in
		// this same file already passes `--domain d.BedDomain`; only this operator-facing
		// message was left behind.
		fmt.Fprintf(w, "\n[charly check run] bed %q FAILED — VM %q left running for debugging.\n"+
			"  inspect: %s | charly vm ssh %s\n"+
			"  destroy: charly vm destroy %s --domain %s\n",
			name, "charly-"+d.BedDomain, live, d.BedDomain, d.VMTemplate, d.BedDomain)
	case d.IsLocal:
		// A local apply has no container to remove: its teardown is the deploy-tree verb,
		// the same one the cleanup path issues (bedRootTeardownArgs).
		fmt.Fprintf(w, "\n[charly check run] bed %q FAILED — local apply left in place for debugging.\n"+
			"  destroy: charly deploy del %s\n", name, name)
	case d.IsExternal:
		fmt.Fprintf(w, "\n[charly check run] bed %q FAILED — external deploy apply left in place for debugging.\n"+
			"  destroy: charly deploy del %s\n", name, name)
	default: // pod
		fmt.Fprintf(w, "\n[charly check run] bed %q FAILED — pod left running for debugging.\n"+
			"  inspect: %s | podman exec charly-%s sh\n"+
			"  destroy: charly remove %s\n", name, live, name, name)
	}
}

// rollupStepDiagnostics folds the per-step diagnostics into the run-level rollup the summary
// reports. It exists as ONE helper so a counter that exists at step level cannot silently fail to
// reach the run level — which is exactly how the advisory tier shipped: counted per step
// (advisories: 1) and structurally 0 in the run rollup, because this fold listed every other
// counter and not this one. A tier that is invisible at run level is not a reported tier.
func rollupStepDiagnostics(steps []stepResult) stepDiagnostics {
	var run stepDiagnostics
	for _, s := range steps {
		run.Errors += s.Diag.Errors
		run.Warnings += s.Diag.Warnings
		run.Advisories += s.Diag.Advisories
		run.Allowlisted += s.Diag.Allowlisted
		run.CacheSteps += s.Diag.CacheSteps
		run.CacheHits += s.Diag.CacheHits
		// Findings travel too, not just the counters: the run rollup reports WHICH exemption
		// suppressed what, and it can only do that from the findings themselves.
		run.Findings = append(run.Findings, s.Diag.Findings...)
	}
	return run
}

// writeBedSummary emits a YAML summary alongside the per-step logs. Hand-rolled to
// keep the file dependency-free and diff-friendly.
func writeBedSummary(dir string, res *bedRunResult) {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "bed: %s\n", res.Bed)
	fmt.Fprintf(&buf, "calver: %s\n", res.CalVer)
	// The driver is recorded so that a run dir NAMES the binary that produced it: without it a
	// worktree/dev build and an installed /usr/bin/charly are indistinguishable after the fact,
	// which is what made the runs behind opencharly/charly#779 unreproducible.
	if res.Driver.Path != "" {
		fmt.Fprintf(&buf, "driver: %s\n", res.Driver.Path)
		if res.Driver.Version != "" {
			// The driver's `charly version` identity. Path+size+mtime says WHICH FILE ran it; this
			// says WHICH BUILD, which is the string a bug report quotes and the only field that
			// separates a dev/worktree build from a released one by value (#779 item 2).
			fmt.Fprintf(&buf, "driver_version: %s\n", yamlScalar(res.Driver.Version))
		}
		if res.Driver.Size > 0 {
			fmt.Fprintf(&buf, "driver_size: %d\n", res.Driver.Size)
		}
		if res.Driver.MTime != "" {
			fmt.Fprintf(&buf, "driver_mtime: %s\n", res.Driver.MTime)
		}
	}
	// A stopped verdict is the diagnosability record #779 asks for: the run did not reach any of
	// its own exit paths, and in_flight_step names where it died. Emitted ONLY when stopped, so
	// its absence on a normal run is itself the statement that the run finished normally.
	if res.Stopped {
		fmt.Fprint(&buf, stoppedLine(res.StoppedReason))
		if res.InFlightStep != "" {
			fmt.Fprintf(&buf, "in_flight_step: %s\n", yamlScalar(res.InFlightStep))
		}
	}
	if res.RepoOverride != "" {
		fmt.Fprintf(&buf, "repo_override: %s\n", res.RepoOverride)
	}
	if res.SkippedPrereq && res.SkipReason != "" {
		// The prereq-skip reason was previously reachable only from the returned error; the run
		// dir itself could not say why nothing ran.
		fmt.Fprintf(&buf, "skip_reason: %s\n", yamlScalar(res.SkipReason))
	}
	// The capture-session evidence envelope (Cutover A) sits beside the summary when the
	// run's instruments produced rows; the reference is truthful — the file exists.
	if _, err := os.Stat(filepath.Join(dir, "evidence.yml")); err == nil {
		fmt.Fprintln(&buf, "evidence: evidence.yml")
	}
	// The stderr mirror (bed_stderr.go) sits beside the summary whenever the run installed one.
	// Same truthful-reference rule as `evidence:` above, and for the same reason: a run dir that
	// names a file it did not write is worse than one that names nothing. On the panic path this
	// is the ONLY place the stack trace survives — the runtime prints its own copy after every
	// defer has restored fd 2 (#779 item 3).
	if _, err := os.Stat(filepath.Join(dir, bedStderrLogName)); err == nil {
		fmt.Fprintf(&buf, "runner_stderr: %s\n", bedStderrLogName)
	}
	fmt.Fprintln(&buf, "steps:")
	var total time.Duration
	for _, s := range res.Step {
		status := stepStatus(&s)
		fmt.Fprintf(&buf, "  - name: %s\n", s.Name)
		fmt.Fprintf(&buf, "    duration_seconds: %d\n", int(s.Duration.Round(time.Second)/time.Second))
		// `ok:` keeps ONE meaning across every record this plugin has ever written: NO FAILURE.
		// A skip is a deliberate, documented non-run, not a failure, so a skipped step reads
		// `ok: true` beside its `skip_reason:` (opencharly/plugin-check#110). The verdict itself
		// is the `status:` line below — a skipped step is not "ok" in the sense of "it proved
		// something"; it is "ok" in the sense of "it did not break", and `status:` says which.
		fmt.Fprintf(&buf, "    ok: %t\n", s.OK)
		// The step's own verdict, in the run's three-state vocabulary. Emitted for EVERY step,
		// like `ok:` itself: a reader must be able to tell "this step skipped nothing" from "this
		// record predates the field", and an absent line cannot say which.
		fmt.Fprintf(&buf, "    status: %s\n", status)
		// Emitted for EVERY step, like `ok:` itself: a reader must be able to tell "this step skipped
		// nothing" from "this record predates the field", and an absent line cannot say which.
		fmt.Fprintf(&buf, "    skipped: %d\n", s.Skipped)
		// A step that SKIPPED says so by NAME, not by count: its `skipped:` may be 0 because no
		// inner step skipped — nothing was resolved to skip. Present only when the step skipped, so
		// the key's presence IS the marker and `ok: true` beside it cannot read as "this phase
		// asserted something and it passed" (opencharly/plugin-check#110). The second cause is a
		// DECLARED CHECK that did not run (opencharly/plugin-check#132).
		if s.SkipReason != "" {
			fmt.Fprintf(&buf, "    skip_reason: %s\n", yamlScalar(s.SkipReason))
		}
		// The per-check record: every declared check this step ran, with the status it resolved
		// to. It is what makes the acceptance predicate checkable FROM THE RECORD — "every
		// declared check id resolved to PASS, and no declared check id resolved to SKIP" — which
		// the run-level `ok:` alone could never say (opencharly/plugin-check#132). Present only
		// when the step ran checks, so its absence is not a claim that none ran.
		if len(s.Checks) > 0 {
			fmt.Fprintln(&buf, "    checks:")
			for _, c := range s.Checks {
				fmt.Fprintf(&buf, "      - id: %s\n", yamlScalar(c.ID))
				fmt.Fprintf(&buf, "        status: %s\n", c.Status)
				if c.Text != "" {
					fmt.Fprintf(&buf, "        text: %s\n", yamlScalar(c.Text))
				}
				if c.Reason != "" {
					fmt.Fprintf(&buf, "        reason: %s\n", yamlScalar(c.Reason))
				}
			}
		}
		writeStepDiagnostics(&buf, "    ", s.Diag)
		total += s.Duration
	}
	run := rollupStepDiagnostics(res.Step)
	fmt.Fprintf(&buf, "total_seconds: %d\n", int(total.Round(time.Second)/time.Second))
	writeRunDiagnostics(&buf, run)
	// How many DECLARED CHECKS across the run resolved to SKIP — the number the acceptance
	// predicate counts, and the number the headline quotes. Always emitted, for the same reason
	// the per-step `skipped:` always is: an absent line cannot say "zero" apart from "the record
	// predates the field".
	fmt.Fprintf(&buf, "skipped_checks: %d\n", runSkippedChecks(res))
	// The run's verdict, in the three-state vocabulary. `ok:` keeps its one meaning — NO
	// FAILURE — so the record a reader greps for `ok: true` still finds it on a skipped run, and
	// `status:` beside it says the run PROVED NOTHING (opencharly/plugin-check#132). The exit code
	// the run returns is the third voice, and it says SKIP (3).
	fmt.Fprintf(&buf, "ok: %t\n", res.OK)
	fmt.Fprintf(&buf, "status: %s\n", runStatus(res))

	// The summary IS the run's machine-readable verdict, so it is written ATOMICALLY: a
	// partial write (a full filesystem, a killed process) must leave either the previous
	// document or none — never a truncated file that no YAML reader can parse
	// (opencharly/charly#1308: a run whose summary ended mid-scalar at line 218 could not be
	// graded at all, and its failing step's stderr was lost with it).
	path := filepath.Join(dir, "summary.yml")
	if err := writeFileAtomic(path, buf.Bytes()); err != nil {
		fmt.Fprintf(os.Stderr, "charly check run %s: writing %s: %v\n", res.Bed, path, err)
	}
}

// writeFileAtomic writes data to path atomically: temp file in the SAME directory, fsync,
// then rename. A short or interrupted write therefore never replaces the target with a
// truncated document, and the caller's error is the real one (not a silently swallowed
// ENOSPC). Same-directory is required: rename(2) is only atomic within one filesystem.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp.*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }() // no-op after a successful rename
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// vmDomainIdentity normalizes a deploy/deploy name into its per-deploy VM DOMAIN
// IDENTITY (the plugin-local alias for vmshared.VmDomainIdentity), used by the
// iterate VM-sandbox dispatch (`charly vm ssh <identity>`).
func vmDomainIdentity(deployName string) string {
	return vmshared.VmDomainIdentity(deployName)
}
