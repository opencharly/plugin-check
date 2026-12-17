package check

// Scored plans retain declaration order and group only adjacent steps in the
// same venue. The helpers here do not launch a runner.

import (
	"fmt"
	"os"

	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// scoredStep pairs a plan step with its stable declaration-order id so the ids stay consistent
// across the baseline and live pass.
type scoredStep struct {
	id   string
	step spec.Step
}

// scoredSteps wraps a plan with stable ids by declaration order.
func scoredSteps(plan []spec.Step) []scoredStep {
	out := make([]scoredStep, len(plan))
	for i := range plan {
		out[i] = scoredStep{id: kit.EffectiveStepID(&plan[i], scoredPlanOrigin, i), step: plan[i]}
	}
	return out
}

// groupScoredByPod splits declaration-ordered steps into maximal same-pod runs.
func groupScoredByPod(entries []scoredStep) [][]scoredStep {
	if len(entries) == 0 {
		return nil
	}
	var buckets [][]scoredStep
	cur := []scoredStep{entries[0]}
	curPod := entries[0].step.Venue
	for _, e := range entries[1:] {
		if e.step.Venue == curPod {
			cur = append(cur, e)
			continue
		}
		buckets = append(buckets, cur)
		cur = []scoredStep{e}
		curPod = e.step.Venue
	}
	buckets = append(buckets, cur)
	return buckets
}

func bucketSteps(b []scoredStep) []spec.Step {
	out := make([]spec.Step, len(b))
	for i, e := range b {
		out[i] = e.step
	}
	return out
}

// isEphemeralDeploy reports whether the named pod resolves to a charly.yml entry marked
// ephemeral.
func isEphemeralDeploy(roots map[string]spec.DeployNode, pod string) bool {
	if pod == "" {
		return false
	}
	if node, ok := roots[pod]; ok {
		return node.IsEphemeral()
	}
	if node, _, err := deploykit.ResolveNodePath(roots, pod); err == nil && node != nil {
		return node.IsEphemeral()
	}
	return false
}

// ephemeralKeepOnFailure returns the keep_on_failure flag from the named ephemeral deploy's
// lifetime block.
func ephemeralKeepOnFailure(roots map[string]spec.DeployNode, pod string) bool {
	if pod == "" {
		return false
	}
	resolve := func(node *spec.DeployNode) bool {
		if node == nil || node.Ephemeral == nil {
			return false
		}
		return node.Ephemeral.KeepOnFailure
	}
	if node, ok := roots[pod]; ok {
		return resolve(&node)
	}
	if node, _, err := deploykit.ResolveNodePath(roots, pod); err == nil {
		return resolve(node)
	}
	return false
}
