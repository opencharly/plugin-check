package check

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"

	"github.com/opencharly/plugin-check/candy/plugin-check/params"
)

// bedDeadlines is a check bed run's per-phase deadlines (D-PROTO-8): the defaults
// schema/checkrun.cue declares, unified with the `check run` per-phase flags.
type bedDeadlines struct {
	Build, Realize, Check, Teardown time.Duration
	// declared is the unified #CheckRunDeadlines, forwarded as flags to a nested
	// `charly check run` (a clone's base provision), so the base runs under the same values.
	declared params.CheckRunDeadlines
}

// resolveBedDeadlines unifies the flag overrides (empty = not given) with the schema's
// #CheckRunDeadlines, so a value is either the operator's or the declared default, and a
// value that is not a duration is refused by the same schema that declares the defaults.
func resolveBedDeadlines(overrides params.CheckRunDeadlines) (bedDeadlines, error) {
	src, err := schemaFS.ReadFile("schema/checkrun.cue")
	if err != nil {
		return bedDeadlines{}, fmt.Errorf("reading schema/checkrun.cue: %w", err)
	}
	cctx := cuecontext.New()
	schema := cctx.CompileBytes(src)
	if err := schema.Err(); err != nil {
		return bedDeadlines{}, fmt.Errorf("compiling schema/checkrun.cue: %w", err)
	}
	given := map[string]string{}
	for k, v := range map[string]string{"build": overrides.Build, "realize": overrides.Realize, "check": overrides.Check, "teardown": overrides.Teardown} {
		if v != "" {
			given[k] = v
		}
	}
	givenJSON, err := json.Marshal(given)
	if err != nil {
		return bedDeadlines{}, err
	}
	v := schema.LookupPath(cue.ParsePath("#CheckRunDeadlines")).Unify(cctx.CompileBytes(givenJSON))
	if err := v.Validate(cue.Concrete(true)); err != nil {
		return bedDeadlines{}, fmt.Errorf("check run deadlines: %w", err)
	}
	var declared params.CheckRunDeadlines
	if err := v.Decode(&declared); err != nil {
		return bedDeadlines{}, fmt.Errorf("check run deadlines: %w", err)
	}
	out := bedDeadlines{declared: declared}
	for _, f := range []struct {
		name string
		val  string
		dst  *time.Duration
	}{{"build", declared.Build, &out.Build}, {"realize", declared.Realize, &out.Realize}, {"check", declared.Check, &out.Check}, {"teardown", declared.Teardown, &out.Teardown}} {
		d, err := time.ParseDuration(f.val)
		if err != nil {
			return bedDeadlines{}, fmt.Errorf("check run deadline %s: %w", f.name, err)
		}
		*f.dst = d
	}
	return out, nil
}

// forPhase returns the deadline of the phase a bed step's `charly <argv>` belongs to:
// build (`box build`, `vm build`), check (any `check …`), teardown (`vm destroy`,
// `vm stop`, `remove`, `deploy del`), and realize for every other lifecycle call.
func (d bedDeadlines) forPhase(argv []string) time.Duration {
	verb := strings.Join(argv[:min(2, len(argv))], " ")
	switch {
	case verb == "box build" || verb == "vm build":
		return d.Build
	case len(argv) > 0 && argv[0] == "check":
		return d.Check
	case verb == "vm destroy" || verb == "vm stop" || verb == "deploy del" || (len(argv) > 0 && argv[0] == "remove"):
		return d.Teardown
	default:
		return d.Realize
	}
}

// wholeRun is the deadline of a whole nested bed run (a clone's base provision runs
// `charly check run <base>`): the sum of the base run's own phase deadlines, which its
// steps carry in turn. It is derived, never a separate value.
func (d bedDeadlines) wholeRun() time.Duration {
	return d.Build + d.Realize + d.Check + d.Teardown
}

// flags renders the deadlines as `check run` flags, for a nested run that must use the
// same values.
func (d bedDeadlines) flags() []string {
	return []string{
		"--deadline-build", d.declared.Build,
		"--deadline-realize", d.declared.Realize,
		"--deadline-check", d.declared.Check,
		"--deadline-teardown", d.declared.Teardown,
	}
}

// withPhaseDeadline bounds one bed step's call by its phase deadline.
func (d bedDeadlines) withPhaseDeadline(ctx context.Context, argv []string) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d.forPhase(argv))
}
