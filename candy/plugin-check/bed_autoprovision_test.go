package check

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The base bed's golden is provisioned by the binary that runs THIS bed, never a `charly` on
// PATH: check-vm-clone failed `exec: "charly": executable file not found in $PATH` on a host
// that runs a worktree build, and on a host with an installed charly it would have proved the
// base with a different build (C10).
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
	if err := provisionBaseGoldenRun("check-base"); err != nil {
		t.Fatalf("provisionBaseGoldenRun: %v", err)
	}
	got, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("the bed driver was not run: %v", err)
	}
	if strings.TrimSpace(string(got)) != "check run check-base" {
		t.Errorf("driver argv = %q, want %q", strings.TrimSpace(string(got)), "check run check-base")
	}
}
