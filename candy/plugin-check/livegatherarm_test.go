package check

import (
	"testing"

	"github.com/opencharly/spec/spec"
)

// TestLiveGatherArm_LocalLeafWins pins the arm a dotted name takes: a `local:` member nested in a
// `vm:` is gathered by the LOCAL arm, which reads the member's own `plan:` and runs it on the
// root's chain, never by the VM arm that resolves no steps for it (opencharly/plugin-check#191).
func TestLiveGatherArm_LocalLeafWins(t *testing.T) {
	member := spec.DeployNode{Target: "local"}
	tree := stampTestDescents(map[string]spec.DeployNode{
		"bed": {
			Target: "vm",
			Member: []spec.Member{{Name: "recipe", Position: spec.PositionInSubstrate, Node: &member}},
		},
	})

	if got := liveGatherArm(tree, "bed.recipe"); got != armLocal {
		t.Fatalf("a local: member under a vm: took the %q arm, want %q", got, armLocal)
	}
	if got := liveGatherArm(tree, "bed"); got != armVM {
		t.Fatalf("the vm root took the %q arm, want %q", got, armVM)
	}
}
