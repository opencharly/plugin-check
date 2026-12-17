package check

// checkproject.go — the AI-harness check-project PROJECTION, computed PLUGIN-SIDE off the
// resolved-project envelope (K5-U2/3, the check-config seam's death). The former host "check-config"
// host seam is GONE: the plugin fetches the generic resolved-project envelope
// (InvokeProvider("build","project") — candy/plugin-build's build:project word, #55 step3 unit 3b)
// and derives every field the harness leaves consume —
// bed-vs-iterate classification, the iterate sandbox class, the scored plan, and
// the kind:agent catalog — directly from it. The ONE fact the envelope cannot carry (the per-host
// pod-overlay disposability) rides the thin retained "pod-disposable" host seam.
//
import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/loaderkit"
	"github.com/opencharly/spec/spec"
)

// checkProjection is the resolved check-project projection (the former spec.CheckConfigReply).
// IsBed/HasNode/HasIterate classify `charly check run <name>` into the deterministic bed path vs the
// AI iterate loop; SandboxKind/SandboxName are the iterate sandbox target ("pod"|"vm"|"host");
// PodTargetDisposable is the per-run pod-restart gate; IterateJSON/Plan/Project feed the iterate
// orchestration. Fields absent for a non-iterate entity / no-project stay zero.
type checkProjection struct {
	IsBed               bool
	HasNode             bool
	HasIterate          bool
	SandboxKind         string
	SandboxName         string
	PodTargetDisposable bool
	IterateJSON         json.RawMessage
	Plan                []spec.Step
	Project             *spec.ResolvedProject
	AgentBodies         map[string]json.RawMessage
}

// resolveCheckProjection resolves the check-project projection for entity (empty = catalog-only) off
// the resolved-project envelope. It replaces the former host check-project HostBuild seam: the plugin
// self-derives the projection from the generic envelope the host already serves.
func resolveCheckProjection(ex *sdk.Executor, ctx context.Context, entity, dir string) (checkProjection, error) {
	if ex == nil {
		return checkProjection{}, fmt.Errorf("charly check requires compiled-in placement (the resolved-project host seam is unavailable out-of-process)")
	}
	// No ExtraCandyRefs here: this projection classifies the entity and hands the ITERATE harness its
	// own scored plan; it builds no add_candy: plan. The plan-building arms (live/feature-live) are
	// where the deploy's refs must ride the request (addCandyRefsForEntity).
	rp, err := resolvedProject(ex, ctx, dir, nil)
	if err != nil {
		return checkProjection{}, err
	}

	proj := checkProjection{Project: rp, AgentBodies: rp.AgentBodies}
	if entity == "" {
		return proj, nil
	}

	// Bed resolution via the ONE namespace-aware resolver (spec.UnifiedFile.ResolveBed,
	// sdk#281) — NOT rp.Deploy[entity], which projects ROOT-scope deploys only and made a
	// qualified bed (`ns.check-foo`) validate-but-not-run ("no entity"; plan RCA issue #3).
	// The loader is reachable plugin-side (the same path bedSetup/isRosterEntity use), so
	// validate = resolve = run share one lookup. A load failure degrades to an unresolved
	// entity (the caller reports "no entity"), never a wrong root-scope match.
	var uf *spec.UnifiedFile
	if loaded, ufOK, ufErr := loaderkit.LoadUnifiedViaExecutor(ctx, ex, dir); ufErr == nil && ufOK {
		uf = loaded
	}
	node, hasNode, isBed, hasIterate := classifyCheckProjection(uf, rp, entity)
	proj.HasNode = hasNode
	proj.IsBed = isBed
	proj.HasIterate = hasIterate
	if !proj.HasIterate {
		return proj, nil
	}

	// Iterate orchestration inputs — only for an iterate entity.
	tk, tn := resolveIterateSandbox(rp, node.Iterate.Sandbox)
	proj.SandboxKind = tk
	proj.SandboxName = tn
	if ij, mErr := json.Marshal(node.Iterate); mErr == nil {
		proj.IterateJSON = ij
	}
	// The per-run pod-restart gate: is the pod sandbox target disposable (per-host overlay)?
	if tk == targetKindPod {
		if disp, dErr := podDisposable(ex, ctx, tn); dErr == nil {
			proj.PodTargetDisposable = disp
		}
	}
	proj.Plan = slices.Clone(node.Step)
	return proj, nil
}

// classifyCheckProjection resolves entity to its bed node and classification. The loader's ONE
// namespace-aware resolver (uf.ResolveBed) wins — it reaches a QUALIFIED bed (`ns.check-foo`) that
// rp.Deploy (root-scope only) cannot, which is what makes a namespaced bed classify as a bed
// instead of "no entity" (plan RCA issue #3). rp.Deploy is a fallback for a NON-bed root entity
// (an iterate entity that is not disposable, or the legacy projection). Pure, so the qualified-bed
// branch is unit-testable without a live executor.
func classifyCheckProjection(uf *spec.UnifiedFile, rp *spec.ResolvedProject, entity string) (node spec.DeployNode, hasNode, isBed, hasIterate bool) {
	if uf != nil {
		if n, ok := uf.ResolveBed(entity); ok {
			node, hasNode = n, true
		}
	}
	if !hasNode {
		if rn, ok := rp.Deploy[entity]; ok && rn != nil {
			node, hasNode = *rn, true
		}
	}
	isBed = hasNode && node.IsDisposable() && node.MemberOf == ""
	hasIterate = hasNode && node.Iterate != nil
	return node, hasNode, isBed, hasIterate
}

// resolvedProjectRequest builds the envelope request. Its ONE non-obvious field is ExtraCandyRefs:
// it is what puts a deploy's pinned add_candy: coordinate INTO the scan (see addCandyRefsForEntity).
// Pure so the request shape — the half a unit test can decide without a live host — is testable.
func resolvedProjectRequest(dir string, extra []spec.ExtraCandyRef) spec.ResolvedProjectRequest {
	return spec.ResolvedProjectRequest{Dir: dir, LocalSuperproject: true, ExtraCandyRefs: extra}
}

// resolvedProject fetches + decodes the generic resolved-project envelope over the reverse channel.
//
// extra carries the entity's own `add_candy:` refs. The envelope's candy scan is reachability-scoped
// — it walks the project's IMAGE closure and nothing else — so without them the coordinate a deploy
// pinned is never materialized and rp.CandyModels holds another coordinate of the same repo (or no
// entry at all). See addCandyRefsForEntity (cmd_helpers.go) for the mechanism and the measurement;
// the request field is part of the cache key (candy/plugin-build's projectCacheKey), so a widened
// resolve is a separate, correctly-keyed envelope rather than a stale hit.
func resolvedProject(ex *sdk.Executor, ctx context.Context, dir string, extra []spec.ExtraCandyRef) (*spec.ResolvedProject, error) {
	reqJSON, err := json.Marshal(resolvedProjectRequest(dir, extra))
	if err != nil {
		return nil, err
	}
	out, err := ex.InvokeProvider(ctx, "build", "project", sdk.OpResolve, reqJSON, nil, sdk.InvokeProviderOpts{})
	if err != nil {
		return nil, err
	}
	var rp spec.ResolvedProject
	if err := json.Unmarshal(out, &rp); err != nil {
		return nil, fmt.Errorf("resolved-project: decode reply: %w", err)
	}
	return &rp, nil
}

// podDisposable resolves a per-host pod deploy overlay entry's disposability by reading the
// per-host overlay PLUGIN-SIDE via the cycle-free loaderkit.LoadHostDeployConfigViaExecutor read
// (the SAME path candy/plugin-fleet uses — #55 coneC-dsh, the pod-disposable host seam is DELETED).
// A missing/unreadable overlay means the sandbox has no entry: not disposable, not an error (the
// harness then skips its fresh-per-run restart) — the same graceful degradation the former host leg
// made. The ONE check-project fact the resolved-project envelope cannot carry (Mode Purity keeps
// the per-host overlay out of the build-mode projection).
func podDisposable(ex *sdk.Executor, ctx context.Context, name string) (bool, error) {
	cfg, err := loaderkit.LoadHostDeployConfigViaExecutor(ctx, ex)
	if err != nil || cfg == nil {
		return false, nil
	}
	if entry, ok := cfg.Deploy[name]; ok {
		return entry.IsDisposable(), nil
	}
	return false, nil
}

// ---------------------------------------------------------------------------
// Iterate sandbox classification (relocated from charly/check_score_kind.go, rewritten over the
// envelope's Deploy tree). A bare sandbox ("") → host; an ssh-venue deploy → vm; a host-rooted
// deploy → host; everything else (the default container venue) → pod. The returned name is the
// sandbox deploy name (empty for a host sandbox).
// ---------------------------------------------------------------------------

func resolveIterateSandbox(rp *spec.ResolvedProject, sandbox string) (kind, name string) {
	if sandbox == "" {
		return targetKindHost, ""
	}
	if rp != nil {
		if node, ok := rp.Deploy[sandbox]; ok && node != nil {
			return targetKindForDeploy(node), sandbox
		}
	}
	return targetKindPod, sandbox
}

// targetKindForDeploy reads the deploy node's stamped descent traits (venue/host_rooted) — the SAME
// descriptor the core deploy chain branches on — instead of switching on the substrate kind word.
func targetKindForDeploy(node *spec.Deploy) string {
	d := node.Descent
	switch {
	case d != nil && d.Venue == "ssh":
		return targetKindVM
	case d != nil && d.HostRooted:
		return targetKindHost
	default:
		return targetKindPod
	}
}

// templateBody returns the raw pod:/vm: template body from the envelope's opaque template maps.
func templateBody(rp *spec.ResolvedProject, kind, name string) (json.RawMessage, bool) {
	if rp == nil || rp.Templates == nil {
		return nil, false
	}
	var m map[string]spec.RawBody
	switch kind {
	case "pod":
		m = rp.Templates.Pod
	case "vm":
		m = rp.Templates.VM
	}
	raw, ok := m[name]
	return raw, ok
}
