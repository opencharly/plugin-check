package check

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/opencharly/plugin-check/candy/plugin-check/params"
)

func mustDefaultDeadlines(t *testing.T) bedDeadlines {
	t.Helper()
	d, err := resolveBedDeadlines(params.CheckRunDeadlines{})
	if err != nil {
		t.Fatalf("resolveBedDeadlines: %v", err)
	}
	return d
}

// The defaults are schema/checkrun.cue's, read from the schema the plugin serves.
func TestResolveBedDeadlinesTakesTheDeclaredDefaults(t *testing.T) {
	d := mustDefaultDeadlines(t)
	if d.Build != 30*time.Minute || d.Realize != 30*time.Minute || d.Check != 10*time.Minute || d.Teardown != 5*time.Minute {
		t.Fatalf("defaults = %+v, want build 30m, realize 30m, check 10m, teardown 5m", d)
	}
}

// A `check run` flag overrides one phase; the others keep their declared default.
func TestResolveBedDeadlinesTakesAFlagOverride(t *testing.T) {
	d, err := resolveBedDeadlines(params.CheckRunDeadlines{Build: "60s"})
	if err != nil {
		t.Fatalf("resolveBedDeadlines: %v", err)
	}
	if d.Build != time.Minute || d.Realize != 30*time.Minute {
		t.Fatalf("deadlines = %+v, want build 60s and the other defaults", d)
	}
}

// A value that is not a duration is refused by the schema that declares the defaults.
func TestResolveBedDeadlinesRefusesANonDuration(t *testing.T) {
	for _, bad := range []string{"soon", "30", "-5m", "5 m"} {
		if _, err := resolveBedDeadlines(params.CheckRunDeadlines{Check: bad}); err == nil {
			t.Errorf("deadline %q was accepted, want it refused", bad)
		}
	}
}

// Each bed step's `charly <argv>` carries the deadline of its phase.
func TestBedDeadlinesForPhase(t *testing.T) {
	d := bedDeadlines{Build: 1, Realize: 2, Check: 3, Teardown: 4}
	for argv, want := range map[string]time.Duration{
		"vm build cachyos-vm":                1,
		"box build check-pod":                1,
		"vm create cachyos-vm --domain x":    2,
		"deploy add check-pod":               2,
		"update check-pod":                   2,
		"check live check-pod --bed-actions": 3,
		"check box check-pod":                3,
		"vm destroy cachyos-vm --domain x":   4,
		"remove check-pod":                   4,
	} {
		if got := d.forPhase(strings.Fields(argv)); got != want {
			t.Errorf("forPhase(%q) = %d, want %d", argv, got, want)
		}
	}
}

// A clone's base provision is a whole nested bed run, so its deadline is the sum of the base
// run's own phase deadlines — derived, not a separate value.
func TestBedDeadlinesWholeRunIsTheSumOfThePhases(t *testing.T) {
	if got := mustDefaultDeadlines(t).wholeRun(); got != 75*time.Minute {
		t.Fatalf("wholeRun = %s, want 75m (30m + 30m + 10m + 5m)", got)
	}
}

// At its deadline the nested base run is ended and the provision fails naming the deadline.
func TestProvisionBaseGoldenRunEndsAHungBaseAtItsDeadline(t *testing.T) {
	dir := t.TempDir()
	driver := filepath.Join(dir, "driver")
	if err := os.WriteFile(driver, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHARLY_BIN", driver)
	d, err := resolveBedDeadlines(params.CheckRunDeadlines{Build: "100ms", Realize: "100ms", Check: "100ms", Teardown: "100ms"})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = provisionBaseGoldenRun("check-base", d)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the provision returned after %s; the hung base outlived its 400ms deadline", took)
	}
	if err == nil || !strings.HasPrefix(err.Error(), "deadline: the base bed check-base did not finish by its deadline 400ms") {
		t.Fatalf("err = %v, want a deadline error naming the base and its derived deadline", err)
	}
}
