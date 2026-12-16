package check

// live_gather.go — K1-unblock wave, arm 1 (the "live" check-run mode): pluginCheckRunLive, the
// plugin-resident port of the former core hostCheckRunLive (which wrapped the former core
// checkLiveGather + checkLivePod/VM/Local/Group). Mirrors the DELETE-AS-YOU-WIRE contract: this
// file's wiring commit (command.go's hostCheckRun dispatching Mode:"live" here) deletes the core
// originals in the SAME commit.
//
// Every core-only dependency the original arm had is now either (a) already ported by Unit A
// (venue.go's resolveCheckVenue/checkVmTarget/checkLocalTarget/nodeTraits/resolveLeafVenue,
// members.go's resolveHostVarsForSteps/liveTargetResolver, live_image.go's
// liveDeployMetadata (the deployment's image identity), cmd_helpers.go's resolveNestedNode/candyAddDescriptions/
// candyDirsFromEnvelope), (b) already sdk-portable (deploykit.*/kit.*/vmshared.* — confirmed by
// grep before writing a line here), or (c) resolvable straight off the resolved-project envelope's
// existing fields (rp.Templates.VM/.Local carry the SAME raw JSON body a fresh core decode would
// produce — vmshared.VmSpec IS spec.ResolvedVm, and a local template body decodes into the
// contract's own spec.ResolvedLocal envelope, the shape findLocalSpec used to return —
// so no NEW envelope field was needed for either). The ONE genuine gap — connecting an
// out-of-process plugin candy a live plan's verb words reference, the M-mechanism the boundary law
// keeps core-side — got the new thin "check-load-plugins" HostBuild seam (checkLoadPlugins,
// command.go), mirroring exactly what resolveCheckRunnerContext already did in-core. It is invoked
// ONCE at the top of pluginCheckRunLive before the per-kind dispatch, so EVERY arm (pod/vm/local/
// group) connects the out-of-process check-verb plugins its live plan references — restoring the
// pre-P12 in-core shape, where CheckLiveCmd.Run's pod path (and every other arm) reached
// attachCheckRunnerContext → loadProjectPlugins at COMMAND scope. (Task #62: an interim port split
// this into per-arm calls present on the vm/group arms but MISSING on pod/local, so pod/local beds
// never connected any out-of-process check verb — mcp/cdp/vnc/dbus/spice — and failed "no provider
// registered". The single pre-dispatch call is the R3-clean restoration.)

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strconv"
	"strings"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/sdk/loaderkit"
	"github.com/opencharly/sdk/vmshared"
	"github.com/opencharly/spec/spec"
)

// pluginCheckRunLive classifies req.Name via the SAME shared checkVmTarget/checkLocalTarget
// classifiers Unit A's resolveCheckVenue uses (R3) and runs the matching per-kind gather.

// wrapStepsFileSet returns the steps-file override set when steps are injected
// (`charly check live --steps-file`: an isolated live invocation runs ONLY the injected
// steps instead of the baked plan — the per-invocation set-replacement seam); otherwise
// the given set unchanged. One canonical implementation shared by every live arm
// (pod/vm/local) so the seam cannot drift per arm (R3).
func wrapStepsFileSet(set *kit.LabelDescriptionSet, steps []spec.Step, origin string) *kit.LabelDescriptionSet {
	if len(steps) == 0 {
		return set
	}
	return &kit.LabelDescriptionSet{
		Deploy: []kit.LabeledDescription{{Origin: "steps-file", Plan: steps}},
	}
}

func pluginCheckRunLive(ex *sdk.Executor, ctx context.Context, req spec.CheckRunRequest) (kit.CheckRunReply, error) {
	dir, _ := os.Getwd()
	// The deploy's own add_candy: refs ride the envelope request — the scan is reachability-scoped,
	// so a pinned coordinate the image closure never reaches is otherwise never materialized and
	// this phase asserts another coordinate's plan (opencharly/plugin-check#112).
	rp, err := resolvedProject(ex, ctx, dir, addCandyRefsForEntity(ctx, ex, dir, req.Name))
	if err != nil {
		return kit.CheckRunReply{}, err
	}
	tree := checkClassificationTree(ctx, ex, dir, rp)
	if req.BedActions {
		if err := bedActionsAuthorized(tree, req.Name); err != nil {
			return kit.CheckRunReply{}, err
		}
	}
	// Connect the out-of-process check-verb plugins (mcp/cdp/vnc/dbus/spice/…) the live plan
	// references — ONCE, at command scope, before the per-kind dispatch, so every arm (pod/vm/
	// local) has them connected (task #62; the M-mechanism seam, args uniform across arms; the
	// former group arm is gone with the group kind — spec #105).
	checkLoadPlugins(ex, ctx, req.Name, dir)
	switch liveGatherArm(tree, req.Name) {
	case armKubeVirt:
		return pluginCheckLiveKubeVirt(ex, ctx, rp, tree, dir, req)
	case armLocal:
		return pluginCheckLiveLocal(ex, ctx, rp, tree, dir, req)
	case armVM:
		return pluginCheckLiveVM(ex, ctx, rp, tree, dir, req)
	}
	return pluginCheckLivePod(ex, ctx, rp, tree, dir, req)
}

// The arms pluginCheckRunLive dispatches to, in the order the tree decides them.
const (
	armKubeVirt = "kubevirt"
	armLocal    = "local"
	armVM       = "vm"
	armPod      = "pod"
)

// liveGatherArm returns the arm that gathers `name`'s live plan. A `local:` LEAF decides before
// its parent's venue does: a `local:` node nested in a `vm:` applies its candies to that venue,
// and its own `plan:` is the acceptance spec that runs there. `checkLocalTarget` dispatches on
// the resolved leaf's venue (opencharly/plugin-check#86); `checkVmTarget` still falls back to the
// ROOT's venue for a dotted name whose leaf is not ssh, so testing the VM arm first gathered a
// `local:` member as the VM and resolved its plan to nothing (opencharly/plugin-check#191).
func liveGatherArm(tree map[string]spec.DeployNode, name string) string {
	if isKubeVirtNode(tree, name) {
		return armKubeVirt
	}
	if _, isLocal := checkLocalTarget(tree, name); isLocal {
		return armLocal
	}
	if _, isVM := checkVmTarget(tree, name); isVM {
		return armVM
	}
	return armPod
}

// bedActionsAuthorized: bed actions execute a deployment's own run: steps (#CheckRunRequest
// bed_actions), which D-DEP-3 authorizes only on a `disposable: true` deployment. A request
// for them on any other deployment is refused loudly, never silently skipped.
//
// A NESTED (in-substrate) member runs its bed actions INSIDE its ROOT deployment's venue, so
// the ROOT's disposability authorizes them: a nested child of a `disposable: true` parent is
// part of the same disposable tree and need not repeat the flag. The resolved leaf does NOT
// carry the parent's flag (FoldMembers propagates it onto the folded top-level entry, not onto
// the nested node), which is why checking only the leaf refused charly's `check-group` bed
// (opencharly/charly#1299).
func bedActionsAuthorized(tree map[string]spec.DeployNode, name string) error {
	node, ok := tree[name]
	nested := false
	if n := resolveNestedNode(tree, name); n != nil {
		node, ok = *n, true
		nested = true
	}
	authorized := ok && node.IsDisposable()
	if !authorized && nested {
		// Root of the dotted path — the deployment whose venue the member runs inside.
		if i := strings.IndexByte(name, '.'); i > 0 {
			if root, rok := tree[name[:i]]; rok && root.IsDisposable() {
				authorized = true
			}
		}
	}
	if !authorized {
		return fmt.Errorf("check live %s: --bed-actions executes the deployment's own run: steps, which only a `disposable: true` deployment authorizes (D-DEP-3)", name)
	}
	return nil
}

// pluginVenueResolver adapts members.go's liveTargetResolver into the kit.VenueResolver shape a
// live RunnerConfig.TargetResolver needs — the plugin-side counterpart of
// charly/planrun_adapter.go's venueResolver.
func pluginVenueResolver(ex *sdk.Executor, ctx context.Context, dir, instance string) kit.VenueResolver {
	resolve := liveTargetResolver(ex, ctx, dir, instance)
	return func(venue string) (kit.Executor, map[string]string, bool, error) {
		res, exec, err := resolve(venue)
		if err != nil {
			return nil, nil, false, err
		}
		env := map[string]string{}
		hasRuntime := false
		if res != nil {
			if res.Env != nil {
				env = res.Env
			}
			hasRuntime = res.HasRuntime
		}
		return exec, env, hasRuntime, nil
	}
}

// pluginCheckLivePod gathers the pod (running-container) live check — the port of
// charly/check_cmd.go's checkLivePod.
func pluginCheckLivePod(ex *sdk.Executor, ctx context.Context, rp *spec.ResolvedProject, tree map[string]spec.DeployNode, dir string, req spec.CheckRunRequest) (kit.CheckRunReply, error) {
	var localPlan, projectPlan []spec.Step
	var deployOverlay *spec.DeployNode
	treeNode := tree[req.Name]
	if node := resolveNestedNode(tree, req.Name); node != nil {
		projectPlan = node.Plan
	} else {
		projectPlan = treeNode.Plan
	}
	// (Loaded BEFORE the container resolve — moved up from below it — so the
	// deliberately-stopped-root discriminator reads the same overlay the plan merge consumes.)
	if dc, derr := loaderkit.LoadHostDeployConfigViaExecutor(ctx, ex); derr == nil && dc != nil {
		if entry, ok := dc.Deploy[spec.DeployKey(req.Name, req.Instance)]; ok {
			localPlan = entry.Plan
			deployOverlay = &entry
		} else if entry, ok := dc.Deploy[req.Name]; ok {
			localPlan = entry.Plan
			deployOverlay = &entry
		}
	}
	overlayPlan := append(append([]spec.Step(nil), projectPlan...), localPlan...)
	// include: steps splice at collect time (the include primitive's contract) — same
	// expansion the VM arm applies; a residual include: step would no-op as a skip.
	if expanded, eErr := expandPlanIncludes(rp, overlayPlan); eErr == nil {
		overlayPlan = expanded
	}

	engine, containerName, err := resolveBedContainer(ctx, req.Name, req.Instance)
	declaredStopped := false
	if err != nil {
		// THE DELIBERATELY-STOPPED ROOT (the preempt semantics, post-unroll): the migrate unroll
		// promotes the first member to the BED ROOT — for the preempt beds that root IS the
		// preemptible holder, gracefully stopped by the claimant member's own `charly start`
		// DURING bring-up. The old-world group root had NO container, so check-live's
		// running-root requirement below never fired on it; the unroll made it fire on every
		// converted preempt bed. A DECLARED holder root (Preemptible.Holds, authored on the
		// converted tree node and seeded into the per-host overlay) whose container still
		// EXISTS is stopped BY DESIGN — the stopped state is the bed's assertion target, not a
		// broken bed: re-resolve WITHOUT the running gate and gather the declared state. Every
		// other resolve failure — a crashed undeclared root, a missing container — stays a hard
		// error, never a silent skip.
		if !stoppedHolderRoot(&treeNode, deployOverlay) {
			return kit.CheckRunReply{}, err
		}
		engine, containerName, err = resolveContainerDeclared(ctx, req.Name, req.Instance)
		if err != nil {
			return kit.CheckRunReply{}, err
		}
		declaredStopped = true
	}

	// The baked plan comes from the image this container is RUNNING (live_image.go) — never from a
	// re-resolution of the box's short name, which elects some other local build of the same box.
	// (The inspect-based read answers for the deliberately-stopped holder root too — container
	// inspect works on exited containers — so the declared-state gather keeps the REAL image
	// identity for the distros + header.)
	meta, err := liveDeployMetadata(engine, containerName)
	if err != nil {
		return kit.CheckRunReply{}, err
	}
	if meta == nil {
		// A running non-opencharly image bakes no plan; the deploy-scope overlay is still this
		// deployment's own acceptance spec, so it runs against empty metadata.
		meta = &spec.BoxMetadata{}
	}
	header := fmt.Sprintf("Image: %s (container: %s)", meta.Box, containerName)
	if declaredStopped {
		header = fmt.Sprintf("Image: %s (container: %s, stopped — declared preemptible holder: the preemption target state)", meta.Box, containerName)
	}
	// Whole-run recording wrap seam: --steps-file injected steps run INSTEAD of
	// the baked plan (an isolated live invocation with only the record start/stop
	// steps, so the recording session brackets the phases). Everything else (no
	// --steps-file) is the standard baked + overlay merge.
	// A DELIBERATELY-STOPPED holder root is NOT in its running acceptance state: the baked set
	// is the box's RUNNING acceptance (live_image.go's contract), so the declared-state gather
	// merges the AUTHORED plans only (tree node + per-host overlay). In the preempt shape the
	// root authors none — the honest NoSteps outcome; the bed's preemption assertions run on
	// the member gathers.
	baked := podLiveGatherBakedSet(meta, declaredStopped)
	set := kit.MergeDeployDescriptions(baked, overlayPlan, req.Name)
	set = wrapStepsFileSet(set, req.Plan, "pod:"+req.Name)
	if set == nil || set.IsEmpty() {
		return kit.CheckRunReply{NoSteps: true, Header: header}, nil
	}
	resolver, _ := kit.ResolveCheckVarsRuntime(meta, deployOverlay, engine, req.Name, containerName, req.Instance)
	resolver = kit.StampCharlyBin(resolver)

	env, hasRuntime := pluginResolverEnv(resolver)
	env = withRunVars(env, req.Vars)
	hostVars := map[string]string{}
	var hostCleanups []func()
	for _, sec := range [][]kit.LabeledDescription{set.Candy, set.Box, set.Deploy} {
		for _, ld := range sec {
			v, cl := resolveHostVarsForSteps(ex, ctx, dir, ld.Plan, req.Instance)
			maps.Copy(hostVars, v)
			hostCleanups = append(hostCleanups, cl...)
		}
	}
	defer kit.CloseHostCleanups(hostCleanups)

	execChain := deploykit.ContainerChain(engine, containerName)
	runner := newPluginCheckRunner(ex, ctx, spec.CheckEnv{
		Mode:      "live",
		Box:       req.Name,
		Instance:  req.Instance,
		Distros:   meta.Distro,
		VenueKind: execChain.Kind(),
	}, kit.RunnerConfig{
		Exec:           execChain,
		Mode:           kit.ModeLive,
		Env:            env,
		HasRuntime:     hasRuntime,
		Distros:        meta.Distro,
		Box:            req.Name,
		Instance:       req.Instance,
		VerifyOnly:     true,
		BedActions:     req.BedActions,
		CandyDirs:      candyDirsFromEnvelope(rp),
		HostVars:       hostVars,
		TargetResolver: pluginVenueResolver(ex, ctx, dir, req.Instance),
	}, declaredVarNames(rp))
	results := kit.RunPlan(ctx, runner, set, false)
	return kit.CheckRunReply{Steps: results, Header: header}, nil
}

// stoppedHolderRoot reports whether the bed ROOT is a DECLARED preemptible holder — the bed's
// own authored statement that this root may be gracefully stopped by a requires_exclusive
// claimant (the preempt semantics). Both surfaces carry the declaration: the converted tree
// node (the unroll promotes the holder member to the bed root, keeping its authored
// preemptible: block) and the per-host overlay entry (persistBedDeployOverrides seeds member
// arbitration fields so the member's own `charly start` drives the arbiter). Either is an
// honest declaration; a root with NO holder declaration that stops is a crashed bed, and its
// live-gather stays a hard failure.
func stoppedHolderRoot(treeNode, overlay *spec.DeployNode) bool {
	declares := func(n *spec.DeployNode) bool {
		return n != nil && n.Preemptible != nil && len(n.Preemptible.Holds) > 0
	}
	return declares(treeNode) || declares(overlay)
}

// resolveContainerDeclared is the deliberately-stopped-root twin of deploykit.ResolveContainer:
// the SAME engine + container-name synthesis, gated on kit.ContainerExists (RUNNING OR STOPPED)
// instead of the running gate. A declared holder root's stopped container still exists — its
// image identity stays readable via container inspect (liveDeployMetadata) — while a container
// that does not exist at all stays a hard error. Mirrors sdk/deploykit/container_resolve.go
// line-for-line except for that one gate (R3: one synthesis, one gate difference, both visible
// side by side).
func resolveContainerDeclared(ctx context.Context, box, instance string) (engine, name string, err error) {
	rt, err := kit.ResolveRuntime()
	if err != nil {
		return "", "", err
	}
	boxName := kit.ResolveBoxName(box)
	runEngine := deploykit.ResolveBoxEngineForDeploy(ctx, boxName, instance, rt.RunEngine)
	engine = kit.EngineBinary(runEngine)
	name = kit.ContainerNameInstance(boxName, instance)
	if !kit.ContainerExists(engine, name) {
		return "", "", fmt.Errorf("container %s does not exist", name)
	}
	return engine, name, nil
}

// podLiveGatherBakedSet returns the baked LabelDescriptionSet the pod live-gather merges: the
// image's baked running-acceptance set for a RUNNING root; nil for a DELIBERATELY-STOPPED
// holder root — the stopped state IS the bed's assertion target, and the baked set is the
// box's RUNNING acceptance (live_image.go's contract), which a stopped root cannot answer.
func podLiveGatherBakedSet(meta *spec.BoxMetadata, declaredStopped bool) *kit.LabelDescriptionSet {
	if declaredStopped {
		return nil
	}
	return meta.Description
}

// pluginResolveVmTarget resolves the VM check request (name) to its kind:vm entity name, an
// optional nested-leaf node (for a dotted "parent.child" path), and the per-deploy domain
// identity — the port of charly/check_cmd.go's CheckLiveCmd.resolveVmTarget, off the envelope
// tree instead of *UnifiedFile.
func pluginResolveVmTarget(tree map[string]spec.DeployNode, name string) (vmName, domainID string, nestedLeaf *spec.DeployNode) {
	vmName = name
	domainKey := name
	if entry, ok := tree[name]; ok && nodeTraits(&entry).Venue == "ssh" && entry.From != "" {
		vmName = entry.From
		// The from: name:tag deploy-hop (Phase 3): the from: may name the clone-base
		// BED (a deploy whose own from: names the terminal kind:vm template), so
		// the live spec lookup (templateBody) would still miss. Hop the chain once:
		// an entry.From that is itself a bed resolves to THE BED's from: (the
		// terminal template); an entry.From NOT in the tree IS the template already
		// (the tree lookup misses, no hop) — exactly the single-hop semantics of
		// the ONE chain resolver (sdk/loaderkit DeployTargetEntity).
		if base, ok := tree[vmName]; ok && base.From != "" {
			vmName = base.From
		}
	} else if idx := strings.Index(name, "."); idx > 0 {
		if leaf, venue, ok := resolveLeafVenue(tree, name); ok && venue == "ssh" {
			if leaf.From != "" {
				vmName = leaf.From
			}
			leafCopy := leaf
			nestedLeaf = &leafCopy
		} else {
			root := name[:idx]
			if parent, present := tree[root]; present && nodeTraits(&parent).Venue == "ssh" {
				if parent.From != "" {
					vmName = parent.From
				}
				domainKey = root
				nestedLeaf = resolveNestedNode(tree, name)
			}
		}
	}
	domainID = vmshared.VmDomainIdentity(domainKey)
	return vmName, domainID, nestedLeaf
}

// vmCheckDistros is the guest's distro tag chain — the one the deploy compiled its candies against
// (deploykit.VmDistroTags) — so a check's package_map resolves the name the deploy installed.
// nil when the VM's spec or source distro is unknown.
func vmCheckDistros(sp *vmshared.VmSpec, rp *spec.ResolvedProject) []string {
	if sp == nil || rp == nil {
		return nil
	}
	return deploykit.VmDistroTags(sp.Source.Distro, rp.Distro)
}

// pluginResolveVmSpec decodes the vmName's kind:vm template off the envelope's opaque
// rp.Templates.VM map — the plugin-side replacement for charly/check_cmd.go's
// resolveVmViaPlugin(uf.VM[vmName]): the raw JSON body is byte-identical to what a fresh core
// decode of the SAME template would produce, and vmshared.VmSpec IS spec.ResolvedVm (the wire
// type ResolveCloudInitSSHUser/vmHostdevCount already consume), so no new
// mechanism is needed — a direct decode.
func pluginResolveVmSpec(rp *spec.ResolvedProject, vmName string) *vmshared.VmSpec {
	raw, ok := templateBody(rp, "vm", vmName)
	if !ok {
		return nil
	}
	var vm vmshared.VmSpec
	if err := json.Unmarshal(raw, &vm); err != nil {
		return nil
	}
	return &vm
}

// pluginResolveVmMcpProvide returns the VM template's mcp_provide declarations (P4,
// substrate-neutral mcp: verb resolution) off the envelope's RAW template body — the same
// source pluginResolveVmSpec decodes. The resolved vm envelope this package consumes
// (vmshared.VmSpec = spec.ResolvedVm) mirrors #Vm's fields explicitly and does NOT carry
// mcp_provide (spec #ResolvedVm drifted from #Vm when P4 added the field — a spec-side
// mirror gap, no plugin-check blocker: the raw body is the authored deployment metadata,
// the exact source charly/provider_checkenv.go's host-side snapshotCheckEnv reads), so the
// raw decode into spec.Vm (which carries MCPProvide, same pattern as checkproject.go's
// include-plan vm decode) is the canonical read.
func pluginResolveVmMcpProvide(rp *spec.ResolvedProject, vmName string) []spec.CandyMCPProvide {
	raw, ok := templateBody(rp, "vm", vmName)
	if !ok {
		return nil
	}
	// spec.Vm was deleted with the vm body (opencharly/spec#304 unit 8), and `mcp_provide` is the
	// authored body's own field that the resolve envelope does not carry - so the decode names
	// exactly the one field this collector reads.
	var vm struct {
		MCPProvide []spec.CandyMCPProvide `json:"mcp_provide"`
	}
	if err := json.Unmarshal(raw, &vm); err != nil {
		return nil
	}
	return vm.MCPProvide
}

// pluginVmHostdevCount returns how many <hostdev> passthrough devices the VM spec declares — the
// port of charly/check_cmd.go's vmHostdevCount (pure field reads, nil-safe throughout).
func pluginVmHostdevCount(sp *vmshared.VmSpec) int {
	if sp == nil || sp.Libvirt == nil || sp.Libvirt.Devices == nil {
		return 0
	}
	return len(sp.Libvirt.Devices.Hostdevs)
}

// vmCheckPlans is a VM deployment's live plan in its two sections. Deploy is the deployment's
// own steps (the project tree's and the per-machine overlay's): a bed-actions run executes its
// run: steps (D-DEP-3). Candy is the deploy-scope steps of the candies it adds (add_candy:),
// one description per candy carrying that candy's `var:` (candyAddDescriptions): their run:
// steps are the install timeline the deploy already applied, which a verify-only walk skips
// with or without bed actions (kit.PlanContext.BedActions).
type vmCheckPlans struct {
	Deploy []spec.Step
	Candy  []kit.LabeledDescription
}

// All is every step of both sections, the deployment's own first and then the added
// candies', for the readers that look at the whole plan (the empty-plan test and the
// host-variable resolution).
func (p vmCheckPlans) All() []spec.Step {
	all := append([]spec.Step(nil), p.Deploy...)
	for _, ld := range p.Candy {
		all = append(all, ld.Plan...)
	}
	return all
}

// Set sections the plan for the staged walk: the added candies' descriptions in Candy, the
// deployment's own steps in Deploy.
func (p vmCheckPlans) Set(origin string) *kit.LabelDescriptionSet {
	return &kit.LabelDescriptionSet{Candy: p.Candy, Deploy: []kit.LabeledDescription{{Origin: origin, Plan: p.Deploy}}}
}

// pluginLoadVmCheckPlans aggregates the VM deployment's check plan from the project tree, the
// per-machine deploy overlay, and add_candy deploy-scope steps — the port of
// charly/check_cmd.go's CheckLiveCmd.loadVmCheckPlans. The guest's ssh host port is the
// deployment's recorded `ssh` publication (D-PUB-3); a vm with none is refused here, once for
// every caller, and only AFTER the plan (add_candy pins included) has composed. domainID names
// the deployment in that refusal.
func pluginLoadVmCheckPlans(ctx context.Context, ex *sdk.Executor, rp *spec.ResolvedProject, tree map[string]spec.DeployNode, name, vmName string, nestedLeaf *spec.DeployNode, user, domainID string) (plans vmCheckPlans, outUser string, outPort int, err error) {
	outUser = user
	var projectPlan, localPlan []spec.Step
	var addCandies []string
	if nestedLeaf != nil {
		projectPlan = nestedLeaf.Plan
		addCandies = nestedLeaf.AddCandy
	} else {
		entry, ok, ferr := deploykit.FindVmDeployNode(tree, name, vmName)
		if ferr != nil {
			return vmCheckPlans{}, "", 0, fmt.Errorf("resolving project vm deploy plan for %q: %w", name, ferr)
		}
		if ok {
			projectPlan = entry.Plan
			addCandies = entry.AddCandy
		}
	}
	if dc, derr := loaderkit.LoadHostDeployConfigViaExecutor(ctx, ex); derr == nil && dc != nil {
		entry, ok, ferr := deploykit.FindVmDeployNode(dc.Deploy, name, vmName)
		if ferr != nil {
			return vmCheckPlans{}, "", 0, fmt.Errorf("resolving local vm deploy state for %q: %w", name, ferr)
		}
		if ok {
			localPlan = entry.Plan
			if entry.VmState != nil {
				if entry.VmState.SSHUser != "" {
					outUser = entry.VmState.SSHUser
				}
			}
			if rec, published := entry.Publication["ssh"]; published && rec.Port > 0 {
				outPort = rec.Port
			}
		}
	}
	plans.Deploy = append(append([]spec.Step(nil), projectPlan...), localPlan...)
	addDescs, addErr := candyAddDescriptions(rp, addCandies)
	if addErr != nil {
		// An unresolvable add_candy pin is an INFRA failure (the check never produced a
		// verdict), not a failing check: the child's plan cannot be built from what this
		// deployment named. See candyAddDescriptions' version guard.
		return vmCheckPlans{}, "", 0, addErr
	}
	plans.Candy = addDescs
	// include: steps splice at collect time (the include primitive's contract) — the
	// check-project projection expands them, and the live gather must too, or a residual
	// include: step reaches the walk and no-ops as a skip ("include expanded at collect
	// time") with its referenced steps never executing. Best-effort like the projection:
	// an unresolvable include keeps the raw plan (the residual step then skips as before).
	sections := []*[]spec.Step{&plans.Deploy}
	for i := range plans.Candy {
		sections = append(sections, &plans.Candy[i].Plan)
	}
	for _, sec := range sections {
		if expanded, eErr := expandPlanIncludes(rp, *sec); eErr == nil {
			*sec = expanded
		}
	}
	if outPort == 0 {
		return vmCheckPlans{}, "", 0, fmt.Errorf("vm %q has no recorded ssh publication — deploy it first (`charly deploy add`)", domainID)
	}
	return plans, outUser, outPort, nil
}

// pluginCheckLiveVM gathers the VM live check over SSH — the port of charly/check_cmd.go's
// checkLiveVM (nested-in-VM pod delegation, readiness gate, plan run).
func pluginCheckLiveVM(ex *sdk.Executor, ctx context.Context, rp *spec.ResolvedProject, tree map[string]spec.DeployNode, dir string, req spec.CheckRunRequest) (kit.CheckRunReply, error) {
	vmName, domainID, nestedLeaf := pluginResolveVmTarget(tree, req.Name)
	sp := pluginResolveVmSpec(rp, vmName)

	user := vmshared.ResolveCloudInitSSHUser(sp)
	// The guest's ssh host port is the deployment's realized `ssh` publication (D-PUB-1), read
	// from its state by pluginLoadVmCheckPlans — a check reads it, never resolves a new one.
	plans, user, port, err := pluginLoadVmCheckPlans(ctx, ex, rp, tree, req.Name, vmName, nestedLeaf, user, domainID)
	if err != nil {
		return kit.CheckRunReply{}, err
	}
	plan := plans.All()

	// The deployment's realized publications (guest port → host port, D-PUB-3): the source of
	// the VM venue's HOST_PORT:<guest> runtime vars and the mcp_provide URL host-port rewrite.
	// Nil on a missing overlay (the check degrades to the pre-forwarded-var behaviour). Keyed by
	// the deploy identity (domainID).
	forwards := vmForwardedPortAllocations(ex, ctx, domainID, vmAuthoredProvide(tree, nestedLeaf, req.Name, vmName))

	host := "127.0.0.1"
	var executor deploykit.DeployExecutor = &kit.SSHExecutor{Host: kit.VmSshAlias(domainID), ConnectTimeout: 10}
	if strings.Contains(req.Name, ".") {
		if _, chain, chainErr := deploykit.ResolveDeployChain(tree, req.Name, kit.ShellExecutor{}); chainErr == nil && chain != nil {
			executor = chain
		}
	}

	gate := &kit.SSHExecutor{Host: kit.VmSshAlias(domainID), ConnectTimeout: 5}
	if gerr := gate.WaitForSSH(ctx); gerr != nil {
		return kit.CheckRunReply{}, fmt.Errorf("vm %q is not up / SSH-reachable — is the domain running? %w", domainID, gerr)
	}
	if gerr := gate.WaitForCloudInit(ctx); gerr != nil {
		return kit.CheckRunReply{}, fmt.Errorf("vm %q cloud-init did not settle (still running or restarting?): %w", domainID, gerr)
	}

	env := map[string]string{
		"IMAGE":            req.Name,
		"INSTANCE":         req.Instance,
		"HOST_PORT:22":     strconv.Itoa(port),
		"CONTAINER_IP":     host,
		"CONTAINER_NAME":   "charly-" + domainID,
		"USER":             user,
		"HOME":             "/home/" + user,
		"VM_HOSTDEV_COUNT": strconv.Itoa(pluginVmHostdevCount(sp)),
		"DEPLOY_NAME":      kit.SanitizeDeployName("vm:" + vmName),
	}
	mergeVmForwardedHostPortVars(env, forwards)
	resolver := kit.NewRuntimeCheckVarResolver(env)

	if nestedLeaf != nil && nodeTraits(nestedLeaf).Venue == "container" {
		parts := strings.Split(req.Name, ".")
		guestPod := parts[len(parts)-1]
		guestCmd := guestNestedCheckCmd(guestPod, "", req.Section, req.Filter, req.Instance, req.Vars)
		vmSSH := &kit.SSHExecutor{Host: kit.VmSshAlias(domainID), ConnectTimeout: 10}
		header := fmt.Sprintf("VM: %s — nested pod %q evaluated IN the guest (%s)", kit.VmSshAlias(domainID), guestPod, kit.VmSshAlias(domainID))
		stdout, stderr, exit, rerr := vmSSH.RunCapture(ctx, guestCmd)
		pass := &kit.StepPass{Stdout: stdout, Stderr: stderr, ExitCode: exit}
		if rerr != nil {
			return kit.CheckRunReply{Header: header, Passthrough: pass}, fmt.Errorf("delegating nested-pod check to guest %q: %w", vmName, rerr)
		}
		return kit.CheckRunReply{Header: header, Passthrough: pass}, nil
	}

	if len(plan) == 0 && len(req.Plan) == 0 {
		return kit.CheckRunReply{NoSteps: true}, nil
	}
	// Whole-run recording wrap seam: --steps-file injected steps run INSTEAD of
	// the baked VM plan (an isolated live invocation with only the record
	// start/stop steps, bracketing the phases). The runner then executes only
	// the injected steps.
	set := plans.Set("vm:" + vmName)
	set = wrapStepsFileSet(set, req.Plan, "vm:"+vmName)

	// newPluginCheckRunner's VerbResolver reads THIS runner's live Exec() (a back-reference,
	// plugin_runner.go) on every out-of-process verb dispatch, so `executor` — a plain
	// (non-dotted) VM target's *kit.SSHExecutor, or the dotted nested chain above — is
	// automatically threaded as the InvokeProvider S1 VenueDescriptor with no per-site
	// computation needed here (RCA'd live: check-k3s-vm SIGSEGV'd on a nil cc.Exec() inside a
	// `command:` step on a VM target — the former static-venueDesc-at-construction design left
	// the reverse-channel's own ambient-executor fallback in play, which is nil for a top-level
	// `charly check ...` command Invoke).
	envVars, hasRuntime := pluginResolverEnv(resolver)
	envVars = withRunVars(envVars, req.Vars)
	hostVars, hostCleanups := resolveHostVarsForSteps(ex, ctx, dir, plan, req.Instance)
	defer kit.CloseHostCleanups(hostCleanups)
	runner := newPluginCheckRunner(ex, ctx, spec.CheckEnv{
		Mode:      "live",
		Box:       req.Name,
		Instance:  req.Instance,
		Venue:     domainID,
		VenueKind: "vm",
		// P4 substrate-neutral mcp_provide: the VM's declared MCP servers ride the check env
		// (no podman-inspectable OCI label on a VM) so the out-of-process mcp: check verb can
		// resolve the endpoint — spec #CheckEnv.mcp_provide, seeded from the vm template's
		// raw body (mirrors the host-side deployment-metadata read in
		// charly/provider_checkenv.go's snapshotCheckEnv). Loopback URLs whose port has a
		// persisted auto-forward are rewritten to the allocated host port (the host-reachable
		// address — the auto host port is never the guest port).
		MCPProvide: hostRoutableMcpProvide(rp, vmName, forwards),
	}, kit.RunnerConfig{
		Exec:           executor,
		Mode:           kit.ModeLive,
		Env:            envVars,
		HasRuntime:     hasRuntime,
		Box:            req.Name,
		Instance:       req.Instance,
		VmName:         domainID,
		Distros:        vmCheckDistros(sp, rp),
		VerifyOnly:     true,
		BedActions:     req.BedActions,
		CandyDirs:      candyDirsFromEnvelope(rp),
		HostVars:       hostVars,
		TargetResolver: pluginVenueResolver(ex, ctx, dir, req.Instance),
	}, declaredVarNames(rp))
	results := kit.RunPlan(ctx, runner, set, false)
	return kit.CheckRunReply{Steps: results, Header: fmt.Sprintf("VM: charly-%s (ssh %s@%s:%d)", req.Name, user, host, port)}, nil
}

// pluginCheckLiveLocal gathers a `target: local` deployment's deploy-scope check on its host
// venue — the port of charly/check_cmd.go's checkLiveLocal.
func pluginCheckLiveLocal(ex *sdk.Executor, ctx context.Context, rp *spec.ResolvedProject, tree map[string]spec.DeployNode, dir string, req spec.CheckRunRequest) (kit.CheckRunReply, error) {
	dotted := strings.Contains(req.Name, ".")
	node, rootNode, ok := resolveLocalDeployNode(tree, req.Name)
	if !ok {
		return kit.CheckRunReply{}, fmt.Errorf("check live: local deployment %q not found", req.Name)
	}

	executor, err := deploykit.RootExecutorForDeployNode(rootNode)
	if err != nil {
		return kit.CheckRunReply{}, fmt.Errorf("check live %q: %w", req.Name, err)
	}
	if dotted {
		if _, chain, chainErr := deploykit.ResolveDeployChain(tree, req.Name, executor); chainErr == nil && chain != nil {
			executor = chain
		}
	}

	venue := "host (local)"
	if _, isShell := executor.(kit.ShellExecutor); !isShell {
		venue = executor.Venue()
	}
	header := fmt.Sprintf("Local deploy: %s [%s]", req.Name, venue)

	results, hadPlan, err := pluginRunLocalDeployScopePlan(ex, ctx, rp, dir, node, req.Name, req.Instance, req.Vars, executor, req.Plan, req.BedActions)
	if err != nil {
		return kit.CheckRunReply{}, err
	}
	if !hadPlan {
		return kit.CheckRunReply{Header: header, NoSteps: true}, nil
	}
	return kit.CheckRunReply{Steps: results, Header: header}, nil
}

// pluginRunLocalDeployScopePlan collects a local deployment's deploy-scope plan (the kind:local
// template's plan + the deploy node's plan + the per-host overlay) and runs it — the port of
// charly/check_cmd.go's runLocalDeployScopePlan.
func pluginRunLocalDeployScopePlan(ex *sdk.Executor, ctx context.Context, rp *spec.ResolvedProject, dir string, node *spec.DeployNode, image, instance string, vars map[string]string, exec deploykit.DeployExecutor, stepsOverride []spec.Step, bedActions bool) (results []kit.StepResult, hadPlan bool, err error) {
	var plan []spec.Step
	if node != nil && strings.TrimSpace(node.From) != "" {
		if raw, ok := templateBody(rp, "local", strings.TrimSpace(node.From)); ok {
			// The contract's own resolved envelope, not the authored body type: the authored
			// `#Local` moved into the plugin that serves the kind (opencharly/spec#304 unit 4),
			// and ResolvedLocal carries the same fields this leg reads (plan).
			var lt spec.ResolvedLocal
			if uerr := json.Unmarshal(raw, &lt); uerr == nil {
				plan = append(plan, lt.Plan...)
			}
		}
	}
	if node != nil {
		plan = append(plan, node.Plan...)
	}
	if dc, derr := loaderkit.LoadHostDeployConfigViaExecutor(ctx, ex); derr == nil && dc != nil {
		if entry, ok := dc.Deploy[spec.DeployKey(image, instance)]; ok {
			plan = append(plan, entry.Plan...)
		} else if entry, ok := dc.Deploy[image]; ok {
			plan = append(plan, entry.Plan...)
		}
	}
	// include: steps splice at collect time (the include primitive's contract) — same
	// expansion the VM/pod arms apply; a residual include: step would no-op as a skip.
	if expanded, eErr := expandPlanIncludes(rp, plan); eErr == nil {
		plan = expanded
	}

	user := os.Getenv("USER")
	home, herr := exec.ResolveHome(ctx, user)
	if herr != nil || home == "" {
		home = os.Getenv("HOME")
	}
	resolver := kit.NewRuntimeCheckVarResolver(map[string]string{
		"IMAGE":    image,
		"INSTANCE": instance,
		"USER":     user,
		"HOME":     home,
	})

	if len(plan) == 0 && len(stepsOverride) == 0 {
		return nil, false, nil
	}
	set := &kit.LabelDescriptionSet{Deploy: []kit.LabeledDescription{{Origin: "local:" + image, Plan: plan}}}
	set = wrapStepsFileSet(set, stepsOverride, "local:"+image)
	env, hasRuntime := pluginResolverEnv(resolver)
	env = withRunVars(env, vars)
	hostVars, hostCleanups := resolveHostVarsForSteps(ex, ctx, dir, plan, instance)
	defer kit.CloseHostCleanups(hostCleanups)
	runner := newPluginCheckRunner(ex, ctx, spec.CheckEnv{
		Mode:      "live",
		Box:       image,
		Instance:  instance,
		VenueKind: exec.Kind(),
	}, kit.RunnerConfig{
		Exec:           exec,
		Mode:           kit.ModeLive,
		Env:            env,
		HasRuntime:     hasRuntime,
		Box:            image,
		Instance:       instance,
		VerifyOnly:     true,
		BedActions:     bedActions,
		HostVars:       hostVars,
		TargetResolver: pluginVenueResolver(ex, ctx, dir, instance),
	}, declaredVarNames(rp))
	return kit.RunPlan(ctx, runner, set, false), true, nil
}
