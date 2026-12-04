// schema/checkrun.cue — the declared deadlines of a check bed run (D-PROTO-8: "Every call
// carries a deadline: the step's `timeout` …, or the deadline the command's argument definition
// declares"). `charly check run` runs each bed step as a `charly <argv>` call through the host
// cli seam, and each call carries the deadline of its phase. One `check run` flag per phase
// overrides it (`--deadline-build`, `--deadline-realize`, `--deadline-check`,
// `--deadline-teardown`). SELF-CONTAINED: it references no base def.
//
// The defaults are measured phase times with 3–4x headroom: a CachyOS pacstrap `vm build`
// took 465 s, a layer-krun `deploy add` about 600 s, a `check live` 30 s to 3 min, a teardown
// about 15 s.
#CheckRunDeadlines: {
	// build — building an artifact: `box build`, `vm build`.
	build: *"30m" | #CheckRunDuration @go(Build)
	// realize — bringing a deployment to life or changing it: `vm create`, `deploy add`,
	// `update`, `config`, `start`, a snapshot capture or revert.
	realize: *"30m" | #CheckRunDuration @go(Realize)
	// check — observing it: `check live`, `check box`, a feature run.
	check: *"10m" | #CheckRunDuration @go(Check)
	// teardown — removing it: `vm destroy`, `remove`, `deploy del`, `vm stop`.
	teardown: *"5m" | #CheckRunDuration @go(Teardown)
}

// #CheckRunDuration — a Go duration (`90s`, `30m`, `1h30m`).
#CheckRunDuration: =~"^([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$"
