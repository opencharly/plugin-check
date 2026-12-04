package check

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The base bed's golden is provisioned by the binary that runs THIS bed, never a `charly` on
// PATH (findCharlyForCheck: CHARLY_BIN, else this process): a worktree build has no `charly` on
// PATH, and an installed charly is a different build, so the base is proven by the same build
// that proves this bed (C10).
func TestProvisionBaseGoldenRunUsesTheBedDriver(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	driver := filepath.Join(dir, "driver")
	script := "#!/bin/sh\necho \"$@\" > " + argsFile + "\n"
	if err := os.WriteFile(driver, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHARLY_BIN", driver)
	t.Setenv("PATH", dir+"/no-such-dir")
	t.Chdir(dir)
	deadlines := mustDefaultDeadlines(t)
	if err := provisionBaseGoldenRun("check-base", deadlines); err != nil {
		t.Fatalf("provisionBaseGoldenRun: %v", err)
	}
	got, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("the bed driver was not run: %v", err)
	}
	want := "check run check-base --deadline-build 30m --deadline-realize 30m --deadline-check 10m --deadline-teardown 5m"
	if strings.TrimSpace(string(got)) != want {
		t.Errorf("driver argv = %q, want %q (the base runs under the same phase deadlines)", strings.TrimSpace(string(got)), want)
	}
}
