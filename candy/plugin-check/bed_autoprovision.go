package check

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/opencharly/spec/spec"
)

// provisionBaseGoldenRun realizes a clone's captured base (D-CAPTURE-2) by running the base
// bed's FRESH lane, which captures its snapshot, with the binary that runs this bed
// (findCharlyForCheck: CHARLY_BIN, else this process), never a `charly` looked up on PATH
// (C10). The nested run is a whole bed run, so its deadline is the sum of its own phase
// deadlines, and it gets the same per-phase deadlines as flags, which each of its steps then
// carries (D-PROTO-8). At the deadline the run is ended and the provision fails naming it. A var
// so a unit test can substitute a fake.
var provisionBaseGoldenRun = func(baseBed string, deadlines bedDeadlines) error {
	ctx, cancel := context.WithTimeout(context.Background(), deadlines.wholeRun())
	defer cancel()
	args := append([]string{"check", "run", baseBed}, deadlines.flags()...)
	cmd := exec.CommandContext(ctx, findCharlyForCheck(), args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	err := cmd.Run()
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("deadline: the base bed %s did not finish by its deadline %s (the sum of its phase deadlines)", baseBed, deadlines.wholeRun())
	}
	return err
}

// baseIsProvablyBed is the REAL disposable guard predicate (B17): the auto-provision
// may only target a bed-shaped name (beds follow the project check-* convention);
// charly check run itself REFUSES non-disposable beds, so the subprocess is the
// enforceable backstop — the guard prevents even spawning it for non-beds.
func baseIsProvablyBed(name string) bool { return strings.HasPrefix(name, "check-") }

// buildBedVm builds a vm bed's VM. For a clone (`from: <base>:<snapshot>`) the loader splits
// the ref: d.VMTemplate is the base vm entity, the one `vm build <base> --from-snapshot
// <snapshot>` builds the clone from, and d.FromSnapshot is the bare snapshot name. The base
// is asked for its snapshot through list (`charly vm snapshot list <base>`) before the build.
func buildBedVm(d spec.CheckBedReply, list func(argv ...string) (spec.CliReply, error), provision func(string) error, build func() error) error {
	hasSnapshot := func(vm, snapshot string) (bool, error) {
		reply, err := list("vm", "snapshot", "list", vm)
		if err != nil {
			return false, err
		}
		if reply.ExitCode != 0 {
			return false, fmt.Errorf("charly vm snapshot list %s exited %d", vm, reply.ExitCode)
		}
		return snapshotListed(reply.Stdout, snapshot), nil
	}
	return buildCloneVm(d.VMTemplate, d.FromSnapshot, hasSnapshot, provision, build)
}

// buildCloneVm is the production seam (bed_run.go calls it) for a vm bed built from a base
// bed's snapshot (`from: <base>:<snapshot>`): it asks whether the base holds the snapshot
// BEFORE the build, provisions the base bed when it does not, and then builds ONCE. A build
// that fails for a missing snapshot and is retried would record that failed attempt as a step
// of this bed, so a bed that provisions its base could never pass; asking first keeps the
// one build the bed records (D-CODE-1: no retry). A vm built from no snapshot just builds.
func buildCloneVm(base, snapshot string, hasSnapshot func(vm, snapshot string) (bool, error), provision func(string) error, build func() error) error {
	if snapshot != "" {
		present, err := hasSnapshot(base, snapshot)
		if err != nil {
			return fmt.Errorf("asking whether %q holds snapshot %q: %w", base, snapshot, err)
		}
		if !present {
			if !baseIsProvablyBed(base) {
				return fmt.Errorf("%q holds no snapshot %q, and %q is not a check bed this run may provision", base, snapshot, base)
			}
			if err := provision(base); err != nil {
				return fmt.Errorf("provisioning base bed %q for snapshot %q: %w", base, snapshot, err)
			}
		}
	}
	return build()
}

// snapshotListed reports whether `charly vm snapshot list <vm>` output lists the snapshot:
// a table row whose first field is its name (the header row is NAME …; a vm without
// snapshots prints a `no snapshots` line, which lists none).
func snapshotListed(listing, snapshot string) bool {
	for _, line := range strings.Split(listing, "\n") {
		f := strings.Fields(line)
		if len(f) > 0 && f[0] == snapshot {
			return true
		}
	}
	return false
}
