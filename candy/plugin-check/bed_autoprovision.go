package check

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// provisionBaseGoldenRun runs the base bed's FRESH lane (captures the golden) with the
// binary that runs this bed (findCharlyForCheck: CHARLY_BIN, else this process), never a
// `charly` looked up on PATH: the base run is part of this bed's proof, so it is driven by the
// same build (C10). A var so a unit test can substitute a fake.
var provisionBaseGoldenRun = func(baseBed string) error {
	cmd := exec.Command(findCharlyForCheck(), "check", "run", baseBed)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	last := baseRunProgress(baseBed)
	var stall time.Time
	for {
		select {
		case err := <-done:
			return err // the base run concluded (its steps are individually bounded)
		case <-tick.C:
			p := baseRunProgress(baseBed)
			if p.After(last) {
				last = p
				stall = time.Time{}
				continue
			}
			if stall.IsZero() {
				stall = time.Now()
				continue
			}
			if time.Since(stall) > 2*time.Minute {
				_ = cmd.Process.Kill()
				return fmt.Errorf("auto-provision of base bed %s STALLED (no phase progress for 2m) — failing fast", baseBed)
			}
		}
	}
}

// baseRunProgress returns the newest phase-log mtime for a bed's run (durable
// stall detection for the auto-provision: the nested run must keep advancing
// phases; a stall beyond the bound fails fast instead of waiting on nothing).
// Also treats a freshly-created summary.yml as progress (the run concluded).
func baseRunProgress(bed string) time.Time {
	newest := time.Time{}
	entries, err := os.ReadDir(filepath.Join(".check", bed))
	if err != nil {
		return newest
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		logs, err := os.ReadDir(filepath.Join(".check", bed, e.Name()))
		if err != nil {
			continue
		}
		for _, l := range logs {
			if fi, err := l.Info(); err == nil && fi.ModTime().After(newest) {
				newest = fi.ModTime()
			}
		}
	}
	return newest
}

// baseIsProvablyBed is the REAL disposable guard predicate (B17): the auto-provision
// may only target a bed-shaped name (beds follow the project check-* convention);
// charly check run itself REFUSES non-disposable beds, so the subprocess is the
// enforceable backstop — the guard prevents even spawning it for non-beds.
func baseIsProvablyBed(name string) bool { return strings.HasPrefix(name, "check-") }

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
