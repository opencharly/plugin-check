package check

import (
	"context"
	"testing"

	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// testSubstrateTraits mirrors candy/plugin-substrate/plugin.go's substrateTraits table (the
// per-word #DeployTraits every substrate word declares over Describe) — this package cannot
// reach the core registry-coupled deployTraitsFor charly/deploy_chain_test.go's
// stampTestDescents used, so tests here stamp Descent via the SAME sdk/kit.StampDescent
// mechanism fed this literal copy of the declared traits instead.
func testSubstrateTraits(word string) *spec.DeployTraits {
	traits := map[string]*spec.DeployTraits{
		"pod":        {Venue: "container", ImageBacked: true, ImageContext: true},
		"vm":         {Venue: "ssh", MachineVenue: true, ExclusiveVenue: true},
		"local":      {Venue: "shell", MachineVenue: true},
		"kubernetes": {Venue: "shell", ImageContext: true, LeafOnly: true},
		"android":    {Venue: "parent"},
	}
	return traits[word]
}

// stampTestDescents stamps Descent on every root + its nested Children/Members via
// kit.StampDescent, the SAME generic mechanism the production loader uses.
func stampTestDescents(roots map[string]spec.DeployNode) map[string]spec.DeployNode {
	out := make(map[string]spec.DeployNode, len(roots))
	for k, v := range roots {
		n := v
		kit.StampDescent(&n, testSubstrateTraits)
		out[k] = n
	}
	return out
}

// TestPluginRunCheckLive_EmptyInputReturnsEarly ports
// charly/check_runner_live_test.go's TestRunCheckLive_EmptyInputReturnsEarly — a regression on
// the empty-plan fast path.
func TestPluginRunCheckLive_EmptyInputReturnsEarly(t *testing.T) {
	res, err := pluginRunCheckLive(nil, context.Background(), "test-score", nil)
	if err != nil {
		t.Fatalf("nil plan should not error: %v", err)
	}
	if res == nil || len(res.Step) != 0 {
		t.Errorf("nil plan should yield empty result; got %v", res)
	}
}

// TestPluginResolveScoringChain_Local ports charly/check_local_test.go's
// TestResolveScoringChain_Local: a flat score/bed target that resolves to a `target: local` node
// must run on the host venue, NOT a fabricated charly-<pod> container.
func TestPluginResolveScoringChain_Local(t *testing.T) {
	roots := stampTestDescents(map[string]spec.DeployNode{
		"localbed": {Target: "local"},
		"podbed":   {Target: "pod"},
	})
	exec, err := pluginResolveScoringChain(roots, "localbed")
	if err != nil {
		t.Fatalf("local bed: %v", err)
	}
	if _, ok := exec.(kit.ShellExecutor); !ok {
		t.Errorf("local bed → %T, want ShellExecutor (host venue, not a container)", exec)
	}
	// A pod target still routes to a container chain (no regression).
	exec, err = pluginResolveScoringChain(roots, "podbed")
	if err != nil {
		t.Fatalf("pod bed: %v", err)
	}
	if _, ok := exec.(*kit.NestedExecutor); !ok {
		t.Errorf("pod bed → %T, want *NestedExecutor (container chain)", exec)
	}
}

// TestPluginResolveDottedAgentProvisionedVenue (Risk 5b) ports
// charly/node_fleet_venue_test.go's TestResolveDottedAgentProvisionedVenue's
// resolveScoringChain half: pluginResolveScoringChain must reach a 3-level agent-provisioned
// venue (vm → pod → pod) written into a scratch deploy-tree map — without a live connection
// (the chain is built, not dialed). The ResolveDeployChain half of the original test stays in
// charly/node_fleet_venue_test.go (that sdk-portable function never moved).
func TestPluginResolveDottedAgentProvisionedVenue(t *testing.T) {
	roots := stampTestDescents(map[string]spec.DeployNode{
		"nested-check-vm": {
			Target:           "vm",
			From:             "nested-check-vm",
			AgentProvisioned: true,
			Member: []spec.Member{
				{Name: "inner-app-pod", Position: spec.PositionInSubstrate, Node: &spec.DeployNode{
					Target:           "pod",
					AgentProvisioned: true,
					Member: []spec.Member{
						{Name: "nested-redis-pod", Position: spec.PositionInSubstrate, Node: &spec.DeployNode{
							Target:           "pod",
							AgentProvisioned: true,
						}},
					},
				}},
			},
		},
	})
	const dotted = "nested-check-vm.inner-app-pod.nested-redis-pod"

	sc, err := pluginResolveScoringChain(roots, dotted)
	if err != nil {
		t.Fatalf("pluginResolveScoringChain(%q): %v", dotted, err)
	}
	if sc == nil {
		t.Fatalf("pluginResolveScoringChain(%q): nil chain", dotted)
	}
}

// TestPluginResolveBareAgentProvisionedVenue ports
// charly/node_fleet_venue_test.go's TestResolveBareAgentProvisionedVenue: a bare
// agent-provisioned venue (the common iterate-bench case, e.g. `os`) resolves via
// pluginResolveScoringChain's bare-name fallback to the `charly-<name>` container the agent
// deploys — without any top-level deploy entry (agent-provisioned members are not folded).
func TestPluginResolveBareAgentProvisionedVenue(t *testing.T) {
	roots := stampTestDescents(map[string]spec.DeployNode{}) // os is NOT a top-level entry (not folded)
	sc, err := pluginResolveScoringChain(roots, "os")
	if err != nil {
		t.Fatalf("pluginResolveScoringChain(os): %v", err)
	}
	if sc == nil {
		t.Fatalf("pluginResolveScoringChain(os): nil chain (bare-name fallback failed)")
	}
}

// A scored bucket's runner env carries the venue as IMAGE and the active charly's path and build
// (kit's runtime resolver), so a scored `${CHARLY_BIN} …` / `${CHARLY_VERSION}` probe resolves.
func TestScoreRunnerEnvStampsTheActiveCharly(t *testing.T) {
	origExe, origVer := kit.CurrentCharlyExecutable, kit.CharlyVersionOf
	t.Cleanup(func() { kit.CurrentCharlyExecutable, kit.CharlyVersionOf = origExe, origVer })
	const bin = "/score-runner-env-test/bin/charly"
	kit.CurrentCharlyExecutable = func() (string, error) { return bin, nil }
	kit.CharlyVersionOf = func(string) (string, error) { return "2026.339.0234", nil }

	env, hasRuntime := scoreRunnerEnv("check-preflight-local")
	if !hasRuntime {
		t.Fatal("scoreRunnerEnv: hasRuntime = false, want a runtime resolver")
	}
	want := map[string]string{"IMAGE": "check-preflight-local", "CHARLY_BIN": bin, "CHARLY_VERSION": "2026.339.0234"}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("scoreRunnerEnv env[%s] = %q, want %q", k, env[k], v)
		}
	}
}
