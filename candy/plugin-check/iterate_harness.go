package check

import (
	"fmt"

	"github.com/opencharly/spec/spec"
)

// readIterateHarness preserves the iterate selection rules and reads the one
// already-resolved harness body from the typed project envelope.
func readIterateHarness(project *spec.ResolvedProject, iterate *spec.Iterate, score, requested string) (string, *spec.Harness, error) {
	if project == nil || iterate == nil {
		return "", nil, fmt.Errorf("check: iterate %q has no resolved project or iterate input", score)
	}
	if requested == "" {
		switch len(iterate.Agent) {
		case 1:
			requested = iterate.Agent[0]
		case 0:
			return "", nil, fmt.Errorf("iterate entity %q has empty agent: list", score)
		default:
			return "", nil, fmt.Errorf("iterate entity %q has multiple eligible agents (%v); pass --agent NAME", score, iterate.Agent)
		}
	}
	if requested == "" {
		return "", nil, fmt.Errorf("iterate entity %q has an empty harness name", score)
	}
	return readHarnessTemplate(project.Templates.ByKind("harness"), requested)
}

func harnessTextArgs(args []spec.Text) []string {
	if args == nil {
		return nil
	}
	out := make([]string, len(args))
	for i, value := range args {
		out[i] = string(value)
	}
	return out
}

func harnessTextEnv(env map[string]spec.Text) map[string]string {
	if env == nil {
		return nil
	}
	out := make(map[string]string, len(env))
	for name, value := range env {
		out[name] = string(value)
	}
	return out
}
