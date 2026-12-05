package check

import (
	"context"
	"testing"

	"github.com/opencharly/sdk/checkkit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// live_candy_vars_test.go — opencharly/plugin-check#183: a VM deployment's add_candy check
// step reads its candy's `var:`.
//
// layer-nodejs declares PNPM_VERSION (and the allowBuilds band) under `var:`, and its check
// step reads them from its environment; on check-arch-vm the step failed with "these pnpm pin
// band vars are not exported". The VM gather now hands the walk one description per applied
// candy carrying that candy's Vars, and the walk supplies them to that candy's steps only.

// recordingCheckVerbs records every op the walk dispatches, in order, and passes it.
type recordingCheckVerbs struct{ ops []spec.Op }

func (r *recordingCheckVerbs) RunVerb(_ context.Context, op *spec.Op) (spec.CheckResult, bool) {
	r.ops = append(r.ops, *op)
	return spec.CheckResult{Status: kit.StatusPass}, true
}

func (r *recordingCheckVerbs) RunProvisionAct(context.Context, *spec.Op, string) (spec.CheckResult, bool) {
	return spec.CheckResult{}, false
}

func runtimeCommandCheck(text, command string) spec.Step {
	return spec.Step{Check: text, Op: spec.Op{
		Plugin:      "command",
		PluginInput: map[string]any{"command": command},
		Context:     []spec.Context{spec.Context(spec.CtxRuntime)},
	}}
}

func TestVmCheckPlansSupplyEachAddedCandyItsOwnVars(t *testing.T) {
	rp := &spec.ResolvedProject{
		CandyModels: map[string]spec.CandyModel{
			"nodejs": {Vars: map[string]string{"PNPM_VERSION": "10.33.4", "SHARED": "nodejs"}, Plan: []spec.Step{
				runtimeCommandCheck("the pnpm pin band is exported", "printenv PNPM_VERSION"),
				runtimeCommandCheck("the pnpm pin resolves in the step text", "test ${PNPM_VERSION} = 10.33.4"),
			}},
			"other": {Vars: map[string]string{"SHARED": "other"}, Plan: []spec.Step{
				runtimeCommandCheck("another candy's step sees its own value", "echo ${SHARED}"),
			}},
		},
		Candies: map[string]spec.CandyView{"nodejs": {Name: "nodejs"}, "other": {Name: "other"}},
	}
	descs, err := candyAddDescriptions(rp, []string{"nodejs", "other"})
	if err != nil {
		t.Fatalf("candyAddDescriptions: %v", err)
	}
	plans := vmCheckPlans{Candy: descs}

	rec := &recordingCheckVerbs{}
	runner := kit.NewRunner(kit.RunnerConfig{
		Exec:       kit.ShellExecutor{},
		Mode:       kit.ModeLive,
		Env:        map[string]string{"IMAGE": "check-x"},
		HasRuntime: true,
		VerifyOnly: true,
		Verbs:      rec,
		Grammar:    checkkit.PlanGrammar{},
	})
	results := kit.RunPlan(context.Background(), runner, plans.Set("vm:check-x"), false)
	for _, r := range results {
		if r.Result.Status != kit.StatusPass {
			t.Errorf("%s %q: %s %q, want pass", r.Origin, r.Text, r.Result.Status, r.Result.Message)
		}
	}
	if len(rec.ops) != 3 {
		t.Fatalf("the walk dispatched %d of 3 steps", len(rec.ops))
	}
	if got := rec.ops[0].Env["PNPM_VERSION"]; got != "10.33.4" {
		t.Errorf("the candy's var: did not reach its check step's environment: %v", rec.ops[0].Env)
	}
	if got := rec.ops[1].PluginInput["command"]; got != "test 10.33.4 = 10.33.4" {
		t.Errorf("${PNPM_VERSION} was not substituted from the candy's var: %q", got)
	}
	if got := rec.ops[2].PluginInput["command"]; got != "echo other" {
		t.Errorf("a step saw another candy's value for a name its own candy declares: %q", got)
	}
	if got := rec.ops[0].Origin; got != "candy:nodejs" {
		t.Errorf("an added candy's step origin = %q, want candy:nodejs (the origin the box bake gives it)", got)
	}
}
