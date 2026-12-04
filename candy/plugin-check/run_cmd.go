package check

// run_cmd.go — `charly check run <name>` host-side dispatcher (P12: relocated from
// charly/check_runner_cmd.go).
//
// Overloaded by the kind the name resolves to (classified off the resolved-project
// envelope): a check bed (a `disposable: true` deploy without an iterate: block)
// runs the full R10 sequence (runCheckBed → the "check-bed" session seam +
// HostBuild("cli")); an iterate: entity drives the AI iteration loop (dispatched into
// the sandbox target). ONE bed / one entity per invocation.

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/opencharly/plugin-check/candy/plugin-check/params"
	"github.com/opencharly/spec/proc"
	"github.com/opencharly/spec/spec"
)

// Target-kind strings the plugin's resolveIterateSandbox returns — the plugin classifies
// the iterate sandbox by these (over the resolved-project envelope's Deploy tree) instead
// of a core TargetKind type.
const (
	targetKindPod  = "pod"
	targetKindVM   = "vm"
	targetKindHost = "host"
)

// CheckRunCmd is `charly check run <name>` — a check bed runs the full R10 sequence
// (build → check box → deploy → check live → fresh update → tear down); an iterate:
// entity drives the AI iteration loop. The globally-unique node names keep a bed and
// an iterate entity disjoint.
type CheckRunCmd struct {
	Name  string `arg:"" optional:"" help:"disposable check bed (full R10 sequence) or iterate: entity (AI loop)."`
	Agent string `name:"agent" help:"Pick which agent to run (required if the entity's agent has more than one entry)"`

	// bed-path flags (ignored on the iterate: path).
	Keep      bool `name:"keep" help:"check beds: don't tear the bed down after the run"`
	NoRebuild bool `name:"no-rebuild" help:"check beds: skip the fresh-update R10 re-verify step (R10 acceptance gate)"`
	// Retention of a FAILED bed's venue is an explicit opt-in: without this flag the failure tail
	// disposes of the deployed target (and its members) exactly as a passing run does, so an
	// aborted bed cannot leave a live disposable target behind (opencharly/plugin-check#75).
	KeepOnFailure bool `name:"keep-on-failure" help:"check beds: keep the deployed target (and its members) running when the run FAILS, for inspection (default: tear it down)"`
	// §5.3 snapshot-anchored mode (VM beds): revert the named golden-disk
	// snapshot before the checks (the operator's FRESH lane — a run without
	// --anchor — captures it on_finalize), keep the venue between batch runs, and
	// pass per-run vars into the check-run env.
	Anchor    string   `name:"anchor" help:"check beds (VM): snapshot-anchored mode — revert this golden-disk snapshot before the checks (fresh lane captures it on_finalize)"`
	KeepVenue bool     `name:"keep-venue" help:"check beds (VM): keep the VM venue between batch runs (forces --keep)"`
	Vars      []string `name:"var" help:"check beds: per-run variable passthrough (key=value; repeatable)"`

	// The per-phase deadlines of a bed run (D-PROTO-8). Empty takes the default
	// schema/checkrun.cue declares; a value is a Go duration the same schema checks.
	DeadlineBuild    string `name:"deadline-build" help:"check beds: the deadline of each build step (box build, vm build); default from schema/checkrun.cue"`
	DeadlineRealize  string `name:"deadline-realize" help:"check beds: the deadline of each realize step (vm create, deploy add, update, …); default from schema/checkrun.cue"`
	DeadlineCheck    string `name:"deadline-check" help:"check beds: the deadline of each check step (check live, check box, …); default from schema/checkrun.cue"`
	DeadlineTeardown string `name:"deadline-teardown" help:"check beds: the deadline of each teardown step (vm destroy, remove, …); default from schema/checkrun.cue"`

	// Mutually-exclusive target overrides (iterate: path).
	Pod  string `name:"on-pod" xor:"target" help:"Override the iterate target with this pod deployment"`
	VM   string `name:"on-vm" xor:"target" help:"Override the iterate target with this VM"`
	Host bool   `name:"on-host" xor:"target" help:"Override the iterate target to run on the host directly"`

	PlateauIteration int    `name:"plateau-iteration" help:"Override plateau_iteration"`
	MaxStep          int    `name:"max-step" help:"Cap the pending input set"`
	Tag              string `name:"tag" help:"Override the tag expression"`
	DryRun           bool   `name:"dry-run" help:"Render scope+prompt without rebuild"`
	SkipRebuild      bool   `name:"skip-rebuild" help:"Source-only steps"`
	KeepRepo         bool   `name:"keep-repo" help:"Don't delete the per-run repo clone after the run (~100MB; debugging only)"`
	Format           string `name:"format" enum:"text,yaml" default:"text" help:"Output format"`
}

func (c *CheckRunCmd) Run() error {
	ex, ctx := cmdExec, cmdCtx
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}

	// Reusable-artifact retention: after the run completes (any path), trim .check to the local
	// document's section.operations.retention.check_run via candy/plugin-clean's verb:retention
	// (hostRetention). NOTES.md is always preserved; an absent check_run disables the prune.
	defer func() {
		if reply, e := hostRetention(ex, ctx, spec.RetentionRequest{Check: true, Dir: cwd}); e == nil && len(reply.CheckPaths) > 0 {
			fmt.Fprintf(os.Stderr, "Pruned %d old check run artifact(s) (retention.check_run=%d)\n", len(reply.CheckPaths), appliedCheckRuns(reply))
		}
	}()

	if c.Name == "" {
		// A whole roster is declared by a `check-roster` entity and run by name; a
		// bare invocation names neither a bed nor a roster.
		return fmt.Errorf("charly check run: provide a check bed name, an iterate: entity, or a check-roster entity name")
	}

	// A `check-roster` entity drives many beds as one gate; a plain bed / iterate
	// entity drives one. Resolve which the name is.
	if isRosterEntity(ex, ctx, c.Name, cwd) {
		return c.runCheckRoster(ex, ctx, c.Name, cwd)
	}

	reply, err := resolveCheckProjection(ex, ctx, c.Name, cwd)
	if err != nil {
		return err
	}
	if !reply.HasNode && !reply.IsBed {
		return fmt.Errorf("charly check run: no entity %q in %s", c.Name, cwd)
	}

	// Dispatch: an entity carrying an iterate: block → the AI loop; a plain check bed
	// → the deterministic R10 sequence.
	if (!reply.HasNode || !reply.HasIterate) && reply.IsBed {
		opts, optsErr := checkRunBedOpts(c)
		if optsErr != nil {
			return optsErr
		}
		res, runErr := runCheckBed(ctx, ex, c.Name, opts)
		err := bedRunOutcomeError(c.Name, res, runErr)
		// A bed that never ran (an absent host prereq) says so in the error alone; every
		// other run gets the verdict line, which carries the three-state verdict and what
		// did not run.
		if res != nil && !res.SkippedPrereq {
			fmt.Fprintln(os.Stderr, bedVerdictLine(c.Name, res))
		}
		return err
	}

	return c.runIterateEntity(reply, cwd)
}

// bedRunOutcomeError maps a finished bed run to the error the command returns — and the
// error's TYPE carries the exit code.
//
//	3 (CheckSkippedError) — the run proved NOTHING: the bed never ran (an absent host
//	    prereq), or a phase asserted nothing (a declared check that did not run —
//	    opencharly/plugin-check#132). A skip is not a failure (R8) and not a pass (R7).
//	2 (CheckFailedError) — the bed failed at a check step.
//	1 — an infra failure (the run's own error).
//	nil — the run proved what it declared.
//
// A FAIL always wins over a SKIP: the failure is the louder truth about the run, and a
// bed that both failed and skipped is a FAIL.
func bedRunOutcomeError(name string, res *bedRunResult, runErr error) error {
	if res != nil && res.SkippedPrereq {
		return &CheckSkippedError{Msg: fmt.Sprintf("charly check run %s: skipped (%s)", name, res.SkipReason)}
	}
	if runErr != nil {
		if res != nil && res.FailExitCode == CheckFailExitCode {
			return &CheckFailedError{Msg: fmt.Sprintf("charly check run %s: checks failed", name)}
		}
		return runErr
	}
	if res != nil && runStatus(res) == verdictSkip {
		return &CheckSkippedError{Msg: fmt.Sprintf("charly check run %s: skipped (%s)", name, runSkipDetail(res))}
	}
	return runErr
}

// bedVerdictLine formats the final `charly check run` verdict. When the bed ran
// with a CHARLY_REPO_OVERRIDE pair, the line names it so a reader knows the
// verdict is about the LOCAL tree, not the PR head (issue #340).
//
// The verdict is THREE-state (bed_status.go): PASS / SKIP / FAIL. The line also carries what
// did not run: the count of declared checks that resolved to SKIP, and — for a run that
// skipped — the reason. A headline that read as a bare `PASS (steps=N)` while a declared
// check skipped WAS the defect (opencharly/charly#904), so the count and the reason are
// here, not only in summary.yml.
func bedVerdictLine(name string, res *bedRunResult) string {
	if res == nil {
		return fmt.Sprintf("charly check run %s: %s (steps=0)", name, verdictFail)
	}
	status := runStatus(res)
	skipped := runSkippedChecks(res)
	verdict := fmt.Sprintf("charly check run %s: %s (steps=%d", name, status, len(res.Step))
	if skipped > 0 {
		verdict += fmt.Sprintf(", skipped_checks=%d", skipped)
	}
	verdict += ")"
	if detail := runSkipDetail(res); detail != "" {
		verdict += " — " + detail
	}
	if res.RepoOverride != "" {
		verdict += fmt.Sprintf(" — repo override active (%s=%s): verdict is about the LOCAL tree, not the PR head", proc.RepoOverrideEnv, res.RepoOverride)
	}
	return verdict
}

// checkRunBedOpts derives the bed-run knobs from the `charly check run` flags.
// --keep-venue forces --keep (a batch loop never tears the venue down between
// runs), and an anchored run forces NoRebuild: the Step-5 fresh-update re-verify
// gate (the `!opts.NoRebuild` block) is meaningless against a reverted
// golden disk — revert IS the freshness mechanism (R10's fresh-rebuild gate,
// replaced).
func checkRunBedOpts(c *CheckRunCmd) (bedRunOpts, error) {
	vars, err := parseRunVars(c.Vars)
	if err != nil {
		return bedRunOpts{}, err
	}
	deadlines, err := resolveBedDeadlines(params.CheckRunDeadlines{
		Build: c.DeadlineBuild, Realize: c.DeadlineRealize, Check: c.DeadlineCheck, Teardown: c.DeadlineTeardown,
	})
	if err != nil {
		return bedRunOpts{}, err
	}
	return bedRunOpts{
		Keep:          c.Keep || c.KeepVenue,
		NoRebuild:     c.NoRebuild || c.Anchor != "",
		KeepOnFailure: c.KeepOnFailure,
		Anchor:        c.Anchor,
		KeepVenue:     c.KeepVenue,
		Vars:          vars,
		Deadlines:     deadlines,
	}, nil
}

// runIterateEntity drives the iterate: AI iteration loop for the named entity: it
// resolves the sandbox target (from the check projection), generates a run ID,
// builds the run-local argv, performs the disposable-pod preflight, and dispatches to
// the host / pod / VM runner. The seams it drives (preflight check-run, cred sync,
// self-reentry) use the package cmdExec/cmdCtx, so no executor is threaded here.
func (c *CheckRunCmd) runIterateEntity(reply checkProjection, cwd string) error {
	if !reply.HasNode || !reply.HasIterate {
		return fmt.Errorf("charly check run %s: no iterate: block and no check bed by that name", c.Name)
	}
	tk, tn := reply.SandboxKind, reply.SandboxName

	runID := GenerateRunID()
	args := []string{"check", "run-local", c.Name, "--run-id", runID}
	if c.Agent != "" {
		args = append(args, "--agent", c.Agent)
	}
	if c.PlateauIteration > 0 {
		args = append(args, "--plateau-iteration", fmt.Sprintf("%d", c.PlateauIteration))
	}
	if c.MaxStep > 0 {
		args = append(args, "--max-step", fmt.Sprintf("%d", c.MaxStep))
	}
	if c.Tag != "" {
		args = append(args, "--tag", c.Tag)
	}
	if c.DryRun {
		args = append(args, "--dry-run")
	}
	if c.KeepRepo {
		args = append(args, "--keep-repo")
	}
	if c.SkipRebuild {
		args = append(args, "--skip-rebuild")
	}
	if c.Format != "" {
		args = append(args, "--format", c.Format)
	}

	// Per-run freshness for pod targets: if the harness sandbox is disposable,
	// restart its systemd quadlet so the container is destroyed (`--rm`) and recreated
	// before dispatch. The sandbox pod IS the harness's sole disposable resource;
	// everything inside is the AI's job and is wiped on restart. (PodTargetDisposable
	// is resolved over the thin "pod-disposable" host seam — the per-host overlay read.)
	if tk == targetKindPod && reply.PodTargetDisposable {
		unit := "charly-" + tn + ".service"
		container := "charly-" + tn
		fmt.Fprintf(os.Stderr,
			"harness: preflight restart of disposable harness sandbox %q (fresh-per-run)\n", tn)
		cmd := exec.Command("systemctl", "--user", "restart", unit)
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("preflight restart of %s: %w", unit, err)
		}
		// The restart wipes the container's writable layer. Re-sync the host's fresh
		// charly binary AND AI credentials into the pod.
		ready := exec.Command("podman", "inspect", "--format", "{{.State.Running}}", container)
		_ = ready.Run()
		if exe, err := os.Executable(); err == nil && exe != "" {
			sync := exec.Command("podman", "cp", exe, container+":/usr/local/bin/charly")
			sync.Stdout = os.Stderr
			sync.Stderr = os.Stderr
			if err := sync.Run(); err != nil {
				return fmt.Errorf("preflight sync of charly binary into %s: %w", container, err)
			}
		}
		credSync := exec.Command(findCharlyForCheck(), "check", "sync-credential", c.Name)
		credSync.Stdout = os.Stderr
		credSync.Stderr = os.Stderr
		if err := credSync.Run(); err != nil {
			return fmt.Errorf("preflight sync of credentials for score %q: %w", c.Name, err)
		}
	}

	switch tk {
	case targetKindHost:
		// Test-bed image preflight (host target): the deploy that prepared the host
		// installs candies only; container images that plan steps spawn need pulling /
		// building first. The image-set DISCOVERY (dedup + sort over the include-expanded
		// plan) is pure and runs HERE (preflightImageCandidates, CHECK-cone move); the
		// ENSURE itself runs plugin-side too (pluginCheckRunPreflight — loaderkit project
		// load + spec.VenueIsAgentProvisioned filter + InvokeProvider("build","ensure"),
		// K-wave 2 cone R4), so this leaf just forwards the candidate set.
		if !c.DryRun {
			if images := preflightImageCandidates(reply.Plan); len(images) > 0 {
				if _, err := hostCheckRun(spec.CheckRunRequest{Mode: "preflight", Name: c.Name, Dir: cwd, Filter: images}); err != nil {
					return err
				}
			}
		}
		return runLocalInProcess(args, cwd)
	case targetKindPod:
		// A non-disposable pod sandbox is NOT restarted above, so its container must
		// already be running for the podman exec below to succeed. When it is absent
		// or stopped — typically because the operator has not provisioned the per-host
		// sandbox deploy — fail EARLY with the provisioning remediation instead of the
		// bare exit-125 ("container does not exist") the exec would otherwise emit.
		if !reply.PodTargetDisposable {
			if err := ensureHarnessSandboxRunning(tn, c.Name); err != nil {
				return err
			}
		}
		return dispatchToPod(tn, c.Name, args)
	case targetKindVM:
		return dispatchToVM(tn, c.Name, args)
	}
	return fmt.Errorf("unsupported target kind: %s", tk)
}

// podContainerRunning reports whether a podman container is present AND running. A
// package var so the sandbox-provisioning guard is unit-testable without podman.
var podContainerRunning = func(container string) bool {
	out, err := exec.Command("podman", "container", "inspect", "--format", "{{.State.Running}}", container).Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// ensureHarnessSandboxRunning fails with a provisioning remediation when the iterate
// sandbox's pod container is not running. The sandbox is an OPERATOR-provisioned
// per-host deploy (never shipped with the repo — Mode Purity keeps the overlay out of
// the project), so an absent sandbox is a host-setup gap, not a code fault; surfacing
// the exact `charly` remediation beats the bare exit-125 the downstream `podman exec`
// would emit ("container does not exist").
func ensureHarnessSandboxRunning(sandbox, score string) error {
	if podContainerRunning("charly-" + sandbox) {
		return nil
	}
	return fmt.Errorf(
		"charly check run %s: harness sandbox %q is not running on this host — the iterate "+
			"sandbox is an operator-provisioned per-host deploy. Provision it first:\n"+
			"  charly deploy add %s <ref> --disposable\n"+
			"  charly start %s",
		score, sandbox, sandbox, sandbox)
}

// runLocalInProcess invokes CheckRunLocalCmd as a self-reentry subprocess for host targets.
func runLocalInProcess(args []string, cwd string) error {
	exe, err := os.Executable()
	if err != nil {
		exe = "charly"
	}
	cmd := exec.Command(exe, args...)
	cmd.Dir = cwd
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	return cmd.Run()
}

func dispatchToPod(podName, scoreName string, args []string) error {
	containerName := "charly-" + podName
	full := append([]string{"exec", "-i", containerName, "charly"}, args...)
	cmd := exec.Command("podman", full...)
	if err := runWithPhaseResync(cmd, scoreName); err != nil {
		return fmt.Errorf("podman exec %s: %w", containerName, err)
	}
	return mirrorPodHarnessDir(containerName)
}

func mirrorPodHarnessDir(containerName string) error {
	cmd := exec.Command("podman", "cp", containerName+":/workspace/.check/.", "./.check/")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "harness: mirror artifacts back: %v (non-fatal)\n", err)
	}
	return nil
}

func dispatchToVM(vmName, scoreName string, args []string) error {
	// `vm ssh` addresses the guest by its managed alias charly-<domainIdentity>; the
	// iterate sandbox name IS the deploy name, so resolve its per-deploy domain
	// identity (a no-op for a plain name). A self-reentry subprocess (NOT the cli
	// seam) so runWithPhaseResync can scan the child stderr for phase boundaries.
	exe := findCharlyForCheck()
	full := append([]string{"vm", "ssh", vmDomainIdentity(vmName), "--", "charly"}, args...)
	cmd := exec.Command(exe, full...)
	return runWithPhaseResync(cmd, scoreName)
}

// checkPhaseRe matches the orchestrator's per-phase boundary marker:
//
//	harness: phase N/M — ...
//
// Captures phase number N. Progress lines (`harness: progress [phase N/M iter K]`) are
// deliberately not matched — only the boundary line triggers a credential resync.
var checkPhaseRe = regexp.MustCompile(`^harness: phase (\d+)/\d+ —`)

// phaseResyncFn is the credential-resync hook invoked by runWithPhaseResync at every
// phase boundary (N >= 2). Default spawns `charly check sync-credential <score>`.
var phaseResyncFn = func(scoreName string, phase int) error {
	cmd := exec.Command(findCharlyForCheck(), "check", "sync-credential", scoreName)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// runWithPhaseResync runs cmd, forwarding stdout, while watching stderr for the
// orchestrator's phase-boundary marker. On each new phase number N >= 2 it calls
// phaseResyncFn(scoreName, N) in a goroutine to refresh AI credentials before iter 1
// (Anthropic OAuth tokens are short-lived; a long phase can expire the in-pod token).
// Phase 1 is skipped: the preflight already synced.
func runWithPhaseResync(cmd *exec.Cmd, scoreName string) error {
	cmd.Stdout = os.Stdout
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	seen := map[int]bool{1: true} // preflight already covered phase 1
	// resyncWG tracks per-boundary resync goroutines so the function WAITS for them
	// before returning: each reads phaseResyncFn (a package-var test seam), so leaking
	// one past the return would race + leave a credential sync mid-flight. wg.Wait()
	// establishes the happens-before — a synchronization primitive, never a sleep.
	var resyncWG sync.WaitGroup
	scanner := bufio.NewScanner(stderrPipe)
	scanner.Buffer(make([]byte, 1024*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		fmt.Fprintln(os.Stderr, line)
		m := checkPhaseRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil || seen[n] {
			continue
		}
		seen[n] = true
		resyncWG.Add(1)
		go func(phase int) {
			defer resyncWG.Done()
			fmt.Fprintf(os.Stderr,
				"harness: phase %d boundary — resyncing AI credentials before iter 1\n",
				phase)
			if err := phaseResyncFn(scoreName, phase); err != nil {
				fmt.Fprintf(os.Stderr,
					"harness: credential resync at phase %d failed (continuing): %v\n",
					phase, err)
			}
		}(n)
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "harness: stderr scan stopped early: %v\n", err)
	}
	waitErr := cmd.Wait()
	resyncWG.Wait() // no resync goroutine (nor its phaseResyncFn read) outlives the return
	return waitErr
}
