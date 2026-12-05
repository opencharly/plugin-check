package check

import (
	"slices"
	"strings"
	"testing"

	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// A bed run's live stage asks for bed actions (#153): without the flag, the bed's own run:
// steps -- its scenario actions -- were skipped as verify-only, so a bed could only express
// an action as a check: step, a verb changing state (against D-VERB-1).
func TestCheckLiveArgvAsksForBedActions(t *testing.T) {
	argv := checkLiveArgv("check-kde-cstream-pod", map[string]string{"BED": "pod"})
	if !slices.Contains(argv, "--bed-actions") {
		t.Fatalf("check-live argv %v must carry --bed-actions", argv)
	}
	if strings.Join(argv[:3], " ") != "check live check-kde-cstream-pod" {
		t.Errorf("argv = %v, want it to start with: check live check-kde-cstream-pod", argv)
	}
}

// Bed actions are refused on anything that is not disposable (D-DEP-3), and allowed on a
// disposable deployment and an ephemeral one (ephemeral implies disposable).
func TestBedActionsAuthorizedOnlyOnADisposableDeployment(t *testing.T) {
	yes := true
	tree := map[string]spec.DeployNode{
		"bed":       {Disposable: &yes},
		"ephemeral": {Ephemeral: &spec.EphemeralLifetime{}},
		"prod":      {},
	}
	for name, wantOK := range map[string]bool{"bed": true, "ephemeral": true, "prod": false, "absent": false} {
		err := bedActionsAuthorized(tree, name)
		if (err == nil) != wantOK {
			t.Errorf("bedActionsAuthorized(%q) = %v, want ok=%v", name, err, wantOK)
		}
		if err != nil && !strings.Contains(err.Error(), "disposable") {
			t.Errorf("the refusal must name the rule, got: %v", err)
		}
	}
}

// A NESTED (in-substrate) member of a `disposable: true` parent runs its bed actions INSIDE
// the parent's venue, so the PARENT's disposability authorizes it (D-DEP-3) — the nested
// member need not repeat `disposable: true`. This reproduces the charly `check-group` failure
// (opencharly/charly#1299): `check-group-member` under a disposable `eval-vm` root was refused
// because only the resolved LEAF node was checked, and the leaf does not carry the parent's
// flag.
func TestBedActionsAuthorizedNestedMemberOfDisposableParent(t *testing.T) {
	yes := true
	mkNode := func(disposable bool) *spec.Deploy {
		n := &spec.Deploy{Target: "local"}
		if disposable {
			n.Disposable = &yes
		}
		return n
	}
	tree := map[string]spec.DeployNode{
		// Disposable parent, non-disposable nested member → authorized via the parent.
		"bed": {
			Disposable: &yes,
			Member:     []spec.Member{{Name: "child", Position: spec.PositionInSubstrate, Node: mkNode(false)}},
		},
		// Non-disposable parent, non-disposable nested member → refused.
		"prod": {
			Member: []spec.Member{{Name: "child", Position: spec.PositionInSubstrate, Node: mkNode(false)}},
		},
		// Non-disposable parent, nested member that IS itself disposable → authorized (leaf).
		"half": {
			Member: []spec.Member{{Name: "child", Position: spec.PositionInSubstrate, Node: mkNode(true)}},
		},
	}
	for name, wantOK := range map[string]bool{
		"bed.child":  true,
		"prod.child": false,
		"half.child": true,
		"bed.absent": false,
	} {
		err := bedActionsAuthorized(tree, name)
		if (err == nil) != wantOK {
			t.Errorf("bedActionsAuthorized(%q) = %v, want ok=%v", name, err, wantOK)
		}
		if err != nil && !strings.Contains(err.Error(), "disposable") {
			t.Errorf("the refusal must name the rule, got: %v", err)
		}
	}
}

// A VM bed's add_candy: steps are the added candies' install timeline, which the deploy already
// applied: the staged walk runs only the Deploy section's run: steps as bed actions, so those
// steps belong in Candy. They are root build steps (layer-krun's, in check-krun-host-vm), which
// fail as the ssh user that runs a check live, so they are never bed actions (D-DEP-3).
func TestVmCheckPlansSectionAddCandyStepsOutOfBedActions(t *testing.T) {
	own := spec.Step{Run: "the bed's own action", Op: spec.Op{ID: "bed-action"}}
	added := spec.Step{Run: "an added candy's install step", Op: spec.Op{ID: "candy-install"}}
	plans := vmCheckPlans{Deploy: []spec.Step{own}, Candy: []kit.LabeledDescription{{Origin: "candy:added", Plan: []spec.Step{added}}}}

	set := plans.Set("vm:check-x")
	if len(set.Deploy) != 1 || len(set.Deploy[0].Plan) != 1 || set.Deploy[0].Plan[0].ID != "bed-action" {
		t.Fatalf("Deploy must hold only the deployment's own steps, got %+v", set.Deploy)
	}
	if len(set.Candy) != 1 || len(set.Candy[0].Plan) != 1 || set.Candy[0].Plan[0].ID != "candy-install" {
		t.Fatalf("Candy must hold the add_candy steps, got %+v", set.Candy)
	}
	// All is the whole plan in its one order: the deployment's own steps, then the added
	// candies'.
	if all := plans.All(); len(all) != 2 || all[0].ID != "bed-action" || all[1].ID != "candy-install" {
		t.Errorf("All() = %+v, want the deployment's step then the added candy's", all)
	}
	if none := (vmCheckPlans{Deploy: []spec.Step{own}}).Set("vm:check-x"); len(none.Candy) != 0 {
		t.Errorf("a bed without add_candy: steps carries no Candy section, got %+v", none.Candy)
	}
}
