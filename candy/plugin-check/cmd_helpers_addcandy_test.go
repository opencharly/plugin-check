package check

import (
	"slices"
	"strings"
	"testing"

	"github.com/opencharly/sdk/vmshared"
	"github.com/opencharly/spec/spec"
)

// addedSteps is every step candyAddDescriptions collects, in walk order.
func addedSteps(rp *spec.ResolvedProject, refs []string) ([]spec.Step, error) {
	descs, err := candyAddDescriptions(rp, refs)
	var out []spec.Step
	for _, ld := range descs {
		out = append(out, ld.Plan...)
	}
	return out, err
}

// TestCandyAddStepsIncludesRemoteRefs is the regression test for a bed's `add_candy:`
// silently dropping the candy's baked check: steps when the candy is pinned by @github ref.
//
// A remote ref is the NORMAL way a bed pins a candy since the de-submodule cutover, and the
// old code skipped it outright (`if IsRemoteCandyRef(ref) { continue }`). The bed then ran
// only its own plan steps — and passed, asserting almost nothing, which is worse than
// failing. rp.CandyModels keys a fetched candy by its BareRef, so the local and remote
// lookups are the same lookup.
func TestCandyAddStepsIncludesRemoteRefs(t *testing.T) {
	// Only a check: step. A run: step would route BakeableSteps through
	// spec.OpInContext, which needs the verb catalog the real binary initialises — and
	// the bakeable-vs-not split is not what this test is about.
	plan := []spec.Step{
		{Check: "the candy's own baked assertion", Op: spec.Op{Command: "true"}},
	}
	rp := &spec.ResolvedProject{CandyModels: map[string]spec.CandyModel{
		// Exactly how a FETCHED candy is keyed: no @ prefix, no :version.
		"github.com/opencharly/layer-probe": {Plan: plan},
		"local-probe":                       {Plan: plan},
	}}

	for name, ref := range map[string]string{
		"remote @github ref": "@github.com/opencharly/layer-probe:v2026.242.1200",
		"local bare name":    "local-probe",
	} {
		got, err := addedSteps(rp, []string{ref})
		if err != nil {
			t.Errorf("%s (%q): unexpected error: %v", name, ref, err)
			continue
		}
		if len(got) == 0 {
			t.Errorf("%s (%q): no steps collected — the candy's baked checks were dropped", name, ref)
			continue
		}
		found := false
		for _, s := range got {
			if s.Check == "the candy's own baked assertion" {
				found = true
			}
		}
		if !found {
			t.Errorf("%s (%q): collected %d step(s) but not the candy's check", name, ref, len(got))
		}
	}
}

// TestCandyAddStepsUnknownRefIsSkipped — a ref with no scanned candy must not panic or
// invent steps; it is simply contributed nothing.
func TestCandyAddStepsUnknownRefIsSkipped(t *testing.T) {
	rp := &spec.ResolvedProject{CandyModels: map[string]spec.CandyModel{}}
	got, err := addedSteps(rp, []string{"@github.com/opencharly/layer-absent:v1.2.3", "nope"})
	if err != nil {
		t.Fatalf("unknown refs are contributed nothing, not an error; got %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("unknown refs contributed %d step(s), want 0", len(got))
	}
}

// TestCandyAddStepsRejectsAPinTheModelCannotHonour — the VERSION GUARD
// (opencharly/plugin-check#112).
//
// rp.CandyModels is keyed by candy IDENTITY (BareRef), so when the same repo is pinned at two
// coordinates in one project the scan's arbiter keeps ONE winner and this lookup returns it
// whatever the deploy pinned. Before the guard, that silently ran the OTHER version's plan: the
// measured case is `distro-arch`'s bed pinning layer-direnv:v2026.287.2155 while
// layer-agent-forwarding transitively pins :v2026.272.0057, and the child `check live` ran the
// old 9-step plan (no `context:` steps) while the fetched artifact carried the pinned one.
//
// The stamp is what makes this detectable: sdk/loaderkit's scan writes the winning source git
// tag onto the model (`ws.Model.Version = winner.GitTag`), so a model whose Version differs from
// the ref's is provably from another coordinate.
func TestCandyAddStepsRejectsAPinTheModelCannotHonour(t *testing.T) {
	plan := []spec.Step{
		{Check: "the candy's own baked assertion", Op: spec.Op{Command: "true"}},
	}
	rp := &spec.ResolvedProject{CandyModels: map[string]spec.CandyModel{
		"github.com/opencharly/layer-probe": {Plan: plan, Version: "v2026.272.0057"},
	}}
	got, err := addedSteps(rp, []string{"@github.com/opencharly/layer-probe:v2026.287.2155"})
	if err == nil {
		t.Fatalf("a pinned ref the resolution cannot honour must FAIL LOUDLY, not resolve to another version's plan; got %d step(s) and no error", len(got))
	}
	for _, want := range []string{"v2026.287.2155", "v2026.272.0057", "github.com/opencharly/layer-probe", "plugin-check#112"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error must name %q so the collision is diagnosable; got: %v", want, err)
		}
	}
	if len(got) != 0 {
		t.Errorf("no steps may be contributed from an unresolvable pin; got %d", len(got))
	}
}

// TestCandyAddStepsToleratesAnUnpinnedRefAndAnUnstampedModel — the guard's two documented
// boundaries: a version-less ref has no pin to honour (identity lookup is correct), and an
// UNSTAMPED model is the deliberate local-shadow case (sdk/loaderkit gives a local candy of the
// same name precedence, as INFO, and a local candy carries no git tag).
func TestCandyAddStepsToleratesAnUnpinnedRefAndAnUnstampedModel(t *testing.T) {
	plan := []spec.Step{
		{Check: "the candy's own baked assertion", Op: spec.Op{Command: "true"}},
	}
	rp := &spec.ResolvedProject{CandyModels: map[string]spec.CandyModel{
		"github.com/opencharly/layer-stamped":  {Plan: plan, Version: "v2026.287.2155"},
		"github.com/opencharly/layer-shadowed": {Plan: plan},
	}}
	for name, ref := range map[string]string{
		"version-less ref, stamped model": "@github.com/opencharly/layer-stamped",
		"pinned ref, unstamped model":     "@github.com/opencharly/layer-shadowed:v2026.287.2155",
		"pinned ref, matching model":      "@github.com/opencharly/layer-stamped:v2026.287.2155",
	} {
		got, err := addedSteps(rp, []string{ref})
		if err != nil {
			t.Errorf("%s (%q): must not be gated; got %v", name, ref, err)
			continue
		}
		if len(got) == 0 {
			t.Errorf("%s (%q): no steps collected", name, ref)
		}
	}
}

// TestCandyAddStepsWalksTheAppliedClosure. A deploy applies an
// add_candy ref's whole closure: the candies it composes (candy:) and requires (require:). The
// checks of that closure are the applied candies' checks, so a composed candy (a bed's candy
// composing layer-charly) has its checks run in the venue it is installed into. A plugin candy rides
// add_candy for a HOST-side provider and applies nothing to the venue, so it contributes none.
func TestCandyAddStepsWalksTheAppliedClosure(t *testing.T) {
	check := func(text string) []spec.Step {
		return []spec.Step{{Check: text, Op: spec.Op{Command: "true", Context: []spec.Context{spec.Context(spec.CtxRuntime)}}}}
	}
	rp := &spec.ResolvedProject{
		CandyModels: map[string]spec.CandyModel{
			"core":        {Plan: check("core's own check")},
			"toolchain":   {Plan: check("the composed candy's check")},
			"runtime-dep": {Plan: check("the required candy's check")},
			"host-plugin": {Plan: check("a host-side plugin's check")},
		},
		Candies: map[string]spec.CandyView{
			"core":        {Name: "core", IncludedCandy: []spec.CandyRef{"toolchain"}},
			"toolchain":   {Name: "toolchain", Require: []spec.CandyRef{"runtime-dep"}},
			"runtime-dep": {Name: "runtime-dep"},
			"host-plugin": {Name: "host-plugin", IsPlugin: true},
		},
	}
	got, err := addedSteps(rp, []string{"core", "host-plugin"})
	if err != nil {
		t.Fatalf("candyAddDescriptions: %v", err)
	}
	var texts []string
	for _, s := range got {
		texts = append(texts, s.Check)
	}
	for _, want := range []string{"core's own check", "the composed candy's check", "the required candy's check"} {
		if !slices.Contains(texts, want) {
			t.Errorf("collected %q, missing %q — an applied candy's checks were dropped", texts, want)
		}
	}
	if slices.Contains(texts, "a host-side plugin's check") {
		t.Errorf("collected %q, want no check of a host-side plugin candy (it is not applied to the venue)", texts)
	}
}

// TestCandyAddStepsRunsArtifactChecksInTheVenue — DESIGN §16.5. A
// candy applied to a machine venue has no artifact of its own, so its artifact (build-context)
// checks run in the venue: the gather adds the runtime context the live walk runs in. A check
// already at runtime and a run: step are unchanged.
func TestCandyAddStepsRunsArtifactChecksInTheVenue(t *testing.T) {
	build := []spec.Context{spec.Context(spec.CtxBuild)}
	runtime := []spec.Context{spec.Context(spec.CtxRuntime)}
	rp := &spec.ResolvedProject{CandyModels: map[string]spec.CandyModel{"applied": {Plan: []spec.Step{
		{Check: "an artifact check", Op: spec.Op{Command: "true", Context: build}},
		{Check: "a runtime check", Op: spec.Op{Command: "true", Context: runtime}},
	}}}}
	got, err := addedSteps(rp, []string{"applied"})
	if err != nil {
		t.Fatalf("candyAddDescriptions: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("collected %d step(s), want 2", len(got))
	}
	if want := []spec.Context{spec.Context(spec.CtxBuild), spec.Context(spec.CtxRuntime)}; !slices.Equal(got[0].Context, want) {
		t.Errorf("artifact check context = %v, want %v (it runs in the venue it was applied to)", got[0].Context, want)
	}
	if !slices.Equal(got[1].Context, runtime) {
		t.Errorf("runtime check context = %v, want it unchanged %v", got[1].Context, runtime)
	}
	if !slices.Equal(rp.CandyModels["applied"].Plan[0].Context, build) {
		t.Errorf("the envelope's own step was mutated to %v; the gather must work on its copy", rp.CandyModels["applied"].Plan[0].Context)
	}
}

// TestVmCheckDistrosIsTheGuestChain. A VM check resolves a
// package_map against the guest's distro chain, inheritance included, so a CachyOS guest's
// `arch: libvirt` row is the name checked — the one the deploy installs, never the bare fallback
// name.
func TestVmCheckDistrosIsTheGuestChain(t *testing.T) {
	rp := &spec.ResolvedProject{Distro: map[string]*spec.ResolvedDistro{
		"arch":    {},
		"cachyos": {Inherits: "arch", InheritPackages: true},
	}}
	sp := &vmshared.VmSpec{}
	sp.Source.Distro = "cachyos"
	if got := vmCheckDistros(sp, rp); !slices.Equal(got, []string{"cachyos", "arch"}) {
		t.Errorf("vmCheckDistros = %v, want [cachyos arch]", got)
	}
	if got := vmCheckDistros(nil, rp); got != nil {
		t.Errorf("vmCheckDistros(nil spec) = %v, want nil", got)
	}
}
