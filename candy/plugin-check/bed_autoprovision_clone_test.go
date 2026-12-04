package check

import (
	"errors"
	"strings"
	"testing"
)

// A clone bed whose base holds no snapshot provisions the base FIRST and builds ONCE. The
// retry this replaces built, failed on the missing snapshot, provisioned and built again;
// the failed first build stayed a step of the bed, so check-vm-clone's summary was FAIL
// (`vm-build FAIL … snapshot "golden" does not exist`) even after every later step passed.
func TestBuildCloneVm_ProvisionsTheMissingBaseThenBuildsOnce(t *testing.T) {
	var asked, provisioned []string
	builds := 0
	hasSnapshot := func(vm, snapshot string) (bool, error) {
		asked = append(asked, vm+":"+snapshot)
		return false, nil
	}
	provision := func(base string) error { provisioned = append(provisioned, base); return nil }
	build := func() error { builds++; return nil }

	if err := buildCloneVm("check-base-bed", "golden", hasSnapshot, provision, build); err != nil {
		t.Fatalf("buildCloneVm: %v", err)
	}
	if strings.Join(asked, ",") != "check-base-bed:golden" {
		t.Errorf("asked %v, want the base's golden once", asked)
	}
	if strings.Join(provisioned, ",") != "check-base-bed" {
		t.Errorf("provisioned %v, want the base bed once", provisioned)
	}
	if builds != 1 {
		t.Errorf("built %d times, want exactly one build (no failed first attempt)", builds)
	}
}

// A base that already holds the snapshot is not provisioned again.
func TestBuildCloneVm_PresentSnapshotBuildsWithoutProvisioning(t *testing.T) {
	builds := 0
	err := buildCloneVm("check-base-bed", "golden",
		func(string, string) (bool, error) { return true, nil },
		func(string) error { t.Fatal("a base holding the snapshot must not be provisioned"); return nil },
		func() error { builds++; return nil })
	if err != nil || builds != 1 {
		t.Fatalf("err=%v builds=%d, want nil and one build", err, builds)
	}
}

// A vm built from no snapshot never asks and never provisions.
func TestBuildCloneVm_NoSnapshotJustBuilds(t *testing.T) {
	builds := 0
	err := buildCloneVm("cachyos-vm", "",
		func(string, string) (bool, error) { t.Fatal("no snapshot: nothing to ask"); return false, nil },
		func(string) error { t.Fatal("no snapshot: nothing to provision"); return nil },
		func() error { builds++; return nil })
	if err != nil || builds != 1 {
		t.Fatalf("err=%v builds=%d, want nil and one build", err, builds)
	}
}

// Only a check bed may be provisioned unattended; a missing snapshot on any other vm is an
// error naming it, and nothing is built.
func TestBuildCloneVm_RefusesToProvisionANonBed(t *testing.T) {
	err := buildCloneVm("omarchy-vm", "golden",
		func(string, string) (bool, error) { return false, nil },
		func(string) error { t.Fatal("a non-bed base must not be provisioned"); return nil },
		func() error { t.Fatal("nothing is built when the base cannot be provisioned"); return nil })
	if err == nil || !strings.Contains(err.Error(), "omarchy-vm") {
		t.Fatalf("err=%v, want an error naming the base", err)
	}
}

// A failed provision fails the build step it guards, naming the base.
func TestBuildCloneVm_ProvisionFailureNamesTheBase(t *testing.T) {
	err := buildCloneVm("check-base-bed", "golden",
		func(string, string) (bool, error) { return false, nil },
		func(string) error { return errors.New("base run failed") },
		func() error { t.Fatal("nothing is built after a failed provision"); return nil })
	if err == nil || !strings.Contains(err.Error(), "check-base-bed") {
		t.Fatalf("err=%v, want an error naming the base", err)
	}
}

// snapshotListed reads `charly vm snapshot list` as printed: a NAME table, or a
// `no snapshots` line.
func TestSnapshotListed(t *testing.T) {
	table := "NAME    MODE      CREATED               REFCOUNT  DESCRIPTION\ngolden  external  2026-12-04T01:40:21Z  2\n"
	if !snapshotListed(table, "golden") {
		t.Error("the golden row must be found")
	}
	if snapshotListed(table, "other") {
		t.Error("an unlisted snapshot must not be found")
	}
	if snapshotListed(`vm "check-vm-clone-base": no snapshots`+"\n", "golden") {
		t.Error("a vm without snapshots lists none")
	}
}

// TestBaseIsProvablyBed_RefusesNonBedNames: the guard refuses non-bed-shaped bases.
func TestBaseIsProvablyBed_RefusesNonBedNames(t *testing.T) {
	if baseIsProvablyBed("omarchy-vm") {
		t.Fatal("a non-bed entity must be refused by the guard")
	}
	if !baseIsProvablyBed("check-omarchy-pr-10138-vm") {
		t.Fatal("a bed-shaped name must pass the guard")
	}
}
