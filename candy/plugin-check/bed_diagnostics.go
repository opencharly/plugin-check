package check

// bed_diagnostics.go — the R10 "a warning is not a pass" gate over the retained step logs.
//
// WHY THIS EXISTS. bed_run.go's step() recorded ONLY the child's exit code. That is not
// sufficient: pacman treats a refused install scriptlet / post-transaction hook as
// NON-fatal, so a `charly box build` whose log carried 33 `warning:` lines and 56
// `error:` lines still exited 0 and summary.yml reported `image-build ok: true`. Fifty-one
// unexecuted scriptlets shipped in every CachyOS image that way, unnoticed, until a human
// grepped the logs by hand. CLAUDE.md R10 requires zero warnings — but nothing measured it,
// and a rule nothing measures is a rule that silently regresses.
//
// WHAT IT DOES. Every step log written by step() is scanned once, line by line, by the
// anchored pattern table below. Findings are partitioned by SEVERITY and by whether an
// explicit allowlist entry claims them, and the counts + the distinct shapes + the
// allowlist verdicts are written into summary.yml so a reader can audit the verdict
// without re-grepping the logs.
//
// THE DISPOSITION, and why the two tiers differ. The split is not a taste call — it was
// MEASURED before it was chosen. Scanning the newest retained run of all 61 beds in the
// reference tree, counting only steps that PASSED on exit code:
//
//	error tier   → 48 beds clean, 13 dirty. Every one of the 13 is a genuine swallowed
//	               failure: pacman's refused scriptlets (the RCA case, 3 pod beds), mkinitcpio's
//	               `==> ERROR: failed to detect root filesystem` (3 VM beds), grub-probe on an
//	               overlay root, and charly's OWN `charly: error: starting VM …: domain is
//	               already running` printed and then continued past (7 VM beds).
//	warning tier → ~18 beds dirty, and — decisively — several of them are beds the error tier
//	               leaves GREEN (check-ubuntu-coder-pod at 27 warnings and 0 errors;
//	               check-k8s-deploy, check-migrate-local, check-exampledeploy at 1 each).
//
// So:
//
//	severityError   → FATAL from this first iteration. It has real teeth (13 beds red, the RCA
//	                  case among them) without reding the roster (48 stay green), and every red
//	                  is a defect CLAUDE.md R1/R2 already require fixing. The error allowlist holds
//	                  exactly ONE entry, and it is CONDITIONAL — see diagnosticAllowlist below for
//	                  why the premise that kept it empty turned out to have a counter-example, and
//	                  why a conditional exemption does not weaken the tier.
//	severityWarning → counted and reported, NOT fatal yet. Promoting it today would red beds
//	                  that are otherwise perfectly green, on two enumerable upstream/config
//	                  classes — pacman's `<pkg> is up to date -- skipping` and the
//	                  `could not isolate the network` sandbox residue whose ROOT CAUSE is the
//	                  same defect the error tier now catches. That is a bounded, named
//	                  promotion condition, not an open-ended "someday" (CLAUDE.md R2: the
//	                  non-blocking find joins the next thematic batch, planned and begun now).
//
// What keeps the warning stage from being a permanent weakening: the tier is ONE field —
// diagnosticPolicy.WarningsFatal — and the matcher, the allowlist, the per-shape report and
// the failure path are ALREADY wired through it, so promotion is a flag flip plus allowlist
// curation, never a new feature. TestPromotedWarningTierGoesRed proves the flip turns a real
// captured log red, and TestWarningTierIsReportedEvenWhenNotFatal proves the count is never
// silently dropped in the meantime.
//
// WHY ANCHORED PATTERNS, NOT A SUBSTRING SCAN. A build log's final stage carries the baked
// `ai.opencharly.description` LABEL — one enormous line of candy prose and plan JSON that
// contains the literal words "error" and "stderr" many times over. Check output likewise
// carries step descriptions such as "check invoking relay-wrapper with no port argument
// prints a usage error". A `grep -i error` gate would fire on all of it and be switched off
// within a day. Every pattern below is therefore anchored at line start (after a bounded,
// enumerated emitter prefix), which excludes those shapes structurally — no length cutoff,
// no magic number.

import (
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
)

// diagnosticSeverity is the tier a matched line belongs to. The tier — not the emitting
// tool — decides the disposition.
type diagnosticSeverity string

const (
	severityWarning diagnosticSeverity = "warning"
	severityError   diagnosticSeverity = "error"
	// severityAdvisory is the THIRD, explicitly NON-GATING tier: a performance-degradation
	// advisory (e.g. the podman store-size nudge) that the emitter itself documents as
	// fail-soft. It is counted and REPORTED so the degradation stays visible and fixable,
	// but it never contributes to Warnings/Errors and therefore never fails a step — the
	// separation between "a failure that MUST hard-fail" and "a warning about a
	// performance degradation that should be fixed but cannot fail anything silently".
	severityAdvisory diagnosticSeverity = "advisory"
)

// diagnosticPattern is one anchored recognizer in the table below. Name travels into
// summary.yml with every finding so a reader can tell WHICH recognizer fired.
type diagnosticPattern struct {
	Name string
	Re   *regexp.Regexp
}

// emitterPrefix matches the optional `<tool> : ` / `<tool>: ` producer prefix some tools put
// ahead of the severity word (`update-alternatives: warning: …`, `xorriso : WARNING : …`).
// Bounded to a single non-space token so it cannot swallow a sentence and turn the anchor
// into a substring scan.
const emitterPrefix = `(?:[A-Za-z0-9_.+/-]{1,40}[ \t]*:[ \t]*)?`

// markerPrefix matches the decoration makepkg / mkinitcpio / apk-style emitters put ahead of
// a severity word (`==> ERROR:`, `>>> error:`, `--> WARNING:`).
const markerPrefix = `(?:(?:==>|-->|>>>|\*\*\*)[ \t]+)?`

// diagnosticPatterns is the recognizer table, in evaluation order. FIRST match wins, so a
// line is attributed to exactly one recognizer.
//
// Every entry is anchored with ^ — see the file header for why a substring scan is not an
// option. Adding a recognizer is a deliberate, reviewed widening of what the gate sees.
var diagnosticPatterns = []struct {
	diagnosticPattern
	Severity diagnosticSeverity
}{
	// The dominant shape: pacman, dnf, rpm, cargo, gcc, git — `error: …` / `ERROR: …`,
	// optionally behind one marker and/or one emitter token.
	{diagnosticPattern{"severity-prefix", regexp.MustCompile(`^[ \t]*` + markerPrefix + emitterPrefix + `(?i:error|fatal)[ \t]*:`)}, severityError},
	// The ADVISORY tier is matched FIRST so an emitter that labels its non-gating nudge
	// `notice:`/`advisory:` is never swept up by the warning recognizer below.
	{diagnosticPattern{"advisory-prefix", regexp.MustCompile(`^[ \t]*` + markerPrefix + emitterPrefix + `(?i:notice|advisory)[ \t]*:`)}, severityAdvisory},
	{diagnosticPattern{"severity-prefix", regexp.MustCompile(`^[ \t]*` + markerPrefix + emitterPrefix + `(?i:warning|warn)[ \t]*:`)}, severityWarning},

	// logrus (podman / buildah / conmon): `time="…" level=error msg="…"`. Anchored on the
	// leading time= field so the same text QUOTED inside a failing check's report line — which
	// the exit code already covers — does not double-count here.
	{diagnosticPattern{"logrus-level", regexp.MustCompile(`^[ \t]*time="[^"]*"[ \t]+level=(?:error|fatal)\b`)}, severityError},
	{diagnosticPattern{"logrus-level", regexp.MustCompile(`^[ \t]*time="[^"]*"[ \t]+level=warning\b`)}, severityWarning},

	// hclog (go-plugin): `2026-07-04T23:45:34.336+0200 [WARN]  plugin: …`.
	{diagnosticPattern{"hclog-level", regexp.MustCompile(`^[ \t]*\S+[ \t]+\[(?:ERROR|FATAL)\][ \t]`)}, severityError},
	{diagnosticPattern{"hclog-level", regexp.MustCompile(`^[ \t]*\S+[ \t]+\[WARN\][ \t]`)}, severityWarning},
}

// diagnosticAllowance is ONE reviewed exemption for upstream residue charly cannot fix.
//
// The bar for an entry is deliberately high, and every field below is part of the bar:
// the Match regexp is anchored and names the exact package / exact message (never a broad
// shape that would swallow an unrelated finding), Severity scopes it to the one tier it may
// claim, and Why is PRINTED VERBATIM into summary.yml so the exemption is audited on every
// single run rather than reviewed once and forgotten.
type diagnosticAllowance struct {
	ID       string
	Severity diagnosticSeverity
	Match    *regexp.Regexp
	Why      string

	// RecoveredBy makes an entry CONDITIONAL: the line is exempt only if the same log later
	// PROVES the operation recovered. Match's first capture group is substituted for %s in this
	// pattern, so the proof is tied to the specific subject that failed — not to "something
	// somewhere succeeded". An entry without it is unconditional. The warning tier's entries
	// are unconditional except the dnf-commandline one, which is conditional on dnf's own
	// transaction-completion line — the one warning whose benign-ness is only proven by the
	// transaction actually completing.
	//
	// The %s subject-tie is OPTIONAL. An entry whose subject names no recoverable token — pip's
	// resolver-conflict notice names no package — omits the placeholder and the recovery pattern
	// is used as-is: still conditional on the same step log proving the operation recovered,
	// just not token-tied. allowanceRecovered implements both forms.
	//
	// This exists so the error tier can hold an entry WITHOUT weakening into "errors we tolerate".
	// A conditional error exemption still fails the step when the recovery is absent, which is the
	// property the unconditional form would have thrown away.
	RecoveredBy string

	// ProofEndsOnLine binds a conditional proof to the CLAIMED LINE, for entries whose
	// RecoveredBy chain TERMINATES IN the subject itself (the wording Match matches on).
	// When set, the proof's match must END on the line being claimed, not merely appear
	// somewhere in the step log. Without it a proof is LOG-scoped: pacman prints ONE
	// wrapper wording for EVERY failing post-transaction hook, so "the chain is in this
	// log" would discharge a SECOND hook's identically-worded error too. Only the
	// container-systemd entry needs it today (its chain ends with the wrapper error);
	// entries whose proof is a SEPARATE recovery line (mkinitcpio's success line, dnf's
	// transaction-completion line) legitimately sit at a different line and leave it off.
	ProofEndsOnLine bool
}

// diagnosticAllowlist is the complete set of reviewed exemptions.
//
// THE ERROR TIER WAS EMPTY, AND THE PREMISE THAT KEPT IT EMPTY TURNED OUT TO HAVE A COUNTER-
// EXAMPLE. That premise was: "an `error:` line emitted under a zero exit code is a swallowed
// failure by construction." pacman falsifies it. Its mirror fallback emits one `error: failed
// retrieving file …` PER MIRROR it cannot reach, then fetches from the next one and installs
// normally — observed live, three 404/connect errors for libyuv followed by `installing libyuv...`
// in the same log. That is a documented retry reporting its attempts, not a swallowed failure.
//
// The response is NOT an unconditional error exemption, which would be the weakening the empty
// tier existed to prevent. It is a CONDITIONAL one: the entry carries RecoveredBy, so the line is
// exempt only when the same log proves that specific subject recovered, and still fails the step
// otherwise. The gate keeps its teeth for the case it was built for — an error with no recovery —
// and stops firing on a mechanism that is working as designed.
var diagnosticAllowlist = []diagnosticAllowance{
	{
		ID:       "cachyos-zstd-local-newer-than-repo",
		Severity: severityWarning,
		Match:    regexp.MustCompile(`^warning: zstd: local \([^)]+\) is newer than [A-Za-z0-9_.-]+ \([^)]+\)$`),
		Why: "CachyOS publishes its own image with a zstd BUILD NEWER than the zstd its own " +
			"repos serve, so every pacman transaction in a cachyos box reports the local copy as " +
			"newer. RCA re-confirmed this against a freshly published image; no pin charly can " +
			"choose removes it, because both sides of the comparison are upstream's.",
	},
	{
		ID:       "cachyos-pacman-contrib-local-newer-than-repo",
		Severity: severityWarning,
		Match:    regexp.MustCompile(`^warning: pacman-contrib: local \([^)]+\) is newer than [A-Za-z0-9_.-]+ \([^)]+\)$`),
		Why: "Identical upstream skew to the zstd entry, for pacman-contrib: the published " +
			"CachyOS image installs a newer build than the CachyOS repos carry. Listed as its own " +
			"entry rather than folded into one alternation so that exempting a THIRD package is a " +
			"visible, separately reviewed diff.",
	},
	{
		ID:       "cachyos-binutils-local-newer-than-repo",
		Severity: severityWarning,
		Match:    regexp.MustCompile(`^warning: binutils: local \([^)]+\) is newer than [A-Za-z0-9_.-]+ \([^)]+\)$`),
		Why: "Identical upstream skew to the zstd entry, for binutils: the published " +
			"CachyOS image installs a newer build than the CachyOS repos carry (surfaced live by " +
			"the check-instrument-cachyos-vm deploy-add/update, RCA 2026-09-06). Listed as its " +
			"own entry per the documented one-package-per-entry pattern.",
	},
	{
		ID:       "cachyos-libtool-local-newer-than-repo",
		Severity: severityWarning,
		Match:    regexp.MustCompile(`^warning: libtool: local \([^)]+\) is newer than [A-Za-z0-9_.-]+ \([^)]+\)$`),
		Why: "Identical upstream skew to the zstd entry, for libtool: the published " +
			"CachyOS image installs a newer build than the CachyOS repos carry (surfaced live by " +
			"the check-instrument-cachyos-vm deploy-add/update, RCA 2026-09-06). Listed as its " +
			"own entry per the documented one-package-per-entry pattern.",
	},
	{
		ID:       "cachyos-xz-local-newer-than-repo",
		Severity: severityWarning,
		Match:    regexp.MustCompile(`^warning: xz: local \([^)]+\) is newer than [A-Za-z0-9_.-]+ \([^)]+\)$`),
		Why: "Identical upstream skew to the zstd entry, for xz: the published CachyOS " +
			"image installs a newer build than the CachyOS repos carry (surfaced live by the " +
			"distro-cachyos check-dsh-cachyos-vm deploy-add, RCA 2026-10-06 — the SAME " +
			"transaction that reports binutils/libtool/zstd, whose entries already exist). " +
			"Listed as its own entry per the documented one-package-per-entry pattern.",
	},
	{
		ID:       "cachyos-openssh-local-newer-than-repo",
		Severity: severityWarning,
		Match:    regexp.MustCompile(`^warning: openssh: local \([^)]+\) is newer than [A-Za-z0-9_.-]+ \([^)]+\)$`),
		Why: "Identical upstream skew to the zstd entry, for openssh: the published CachyOS " +
			"image installs a newer build than the CachyOS repos serve, so every pacman " +
			"transaction reports the local copy as newer (surfaced live by the distro-cachyos " +
			"check-dsh-cachyos-vm deploy-add/update 2026.279.2005, RCA 2026-10-06 — the SAME " +
			"transaction that reports binutils/libtool/xz/zstd, whose entries already exist). " +
			"Listed as its own entry per the documented one-package-per-entry pattern.",
	},
	{
		ID:       "pacman-repo-serves-older-than-installed",
		Severity: severityWarning,
		// Scoped to the exact single-package sentence, like the --needed entry above, so a
		// multi-line pacman warning cannot hide behind it. The class includes `:` because
		// pacman renders an EPOCH as `<epoch>:<ver>-<rel>`.
		Match: regexp.MustCompile(`^warning: [A-Za-z0-9_.+-]+: downgrading from version [A-Za-z0-9_.+:-]+ to version [A-Za-z0-9_.+:-]+$`),
		Why: "pacman prints this when a CONFIGURED REPOSITORY serves an older version than the " +
			"one installed, and the transaction was asked to allow that (-Syuu). For a distro " +
			"whose identity IS a frozen snapshot of an upstream repository, that is the " +
			"intended and correct outcome, not a fault: the base container image ships " +
			"packages at upstream's current versions, the distro pins an older set on purpose, " +
			"and aligning the image onto it necessarily downgrades. Omarchy is the case in " +
			"hand — layer-omarchy-base repoints pacman at stable-mirror.omarchy.org and then " +
			"runs -Syuu precisely so the image IS that snapshot rather than a MIX of two, and " +
			"a build producing none of these lines would mean that alignment had not run. " +
			"There is nothing for charly to fix at either end: refusing the downgrade would " +
			"leave the image a version mix, which is the silent failure the alignment exists " +
			"to remove, and pacman has no quieter way to say it did what it was asked. " +
			"NOTE the narrowness: this claims only the per-package downgrade sentence. It " +
			"does NOT claim `error:` lines, and it does not claim a downgrade that FAILS — " +
			"a failed transaction still reports its own error and still reds the step.",
	},
	{
		ID:       "pacman-needed-package-already-current",
		Severity: severityWarning,
		Match:    regexp.MustCompile(`^warning: [A-Za-z0-9_.+:-]+ is up to date -- skipping$`),
		Why: "pacman prints this for every package an install names that is ALREADY at the " +
			"target version, and it prints it because of `--needed` — the flag that makes a " +
			"repeated install idempotent instead of a reinstall (R4). A candy declares the " +
			"packages it depends on regardless of what a particular base image happens to ship, " +
			"so on a base that already carries one the two correct behaviours meet and pacman " +
			"says so. There is nothing for charly to fix at either end: dropping --needed would " +
			"trade a message for a reinstall, and filtering the list would mean predicting the " +
			"image's package state at generate time, which is exactly the decision --needed " +
			"exists to make at run time. Scoped to the exact single-package sentence so a " +
			"multi-line pacman warning cannot hide behind it. The class includes `:` because " +
			"pacman renders an EPOCH as `<name>-<epoch>:<ver>-<rel>` (rust-1:1.98.0-1.1): " +
			"without it every epoch-versioned package fell through this allowance and surfaced " +
			"as an un-allowlisted warning, which is a diagnostic about pacman's version syntax " +
			"rather than about the box.",
	},
	{
		ID:       "pacman-package-reinstalled-already-current",
		Severity: severityWarning,
		// The SAME pacman sentence as the entry above, with the OTHER verb pacman can print in
		// it: when `--needed` is NOT passed, naming a package that is already at the target
		// version does not skip it, it REINSTALLS it, and the sentence ends `-- reinstalling`.
		// Two entries rather than one widened alternation, so claiming the reinstall half is its
		// own visible, separately reviewed line.
		//
		// The capture group is the package NAME, not the token pacman prints in the warning: the
		// warning names `<name>-<pkgver>-<pkgrel>` (`glibc-2.44+r24+g16be1518495f-1`, and with an
		// EPOCH `rust-1:1.98.0-1.1`), while the recovery line names the NAME alone
		// (`reinstalling glibc...`). A pkgver may not contain a hyphen and a pkgrel is only
		// `<int>[.<int>]`, so the two trailing hyphen-separated fields are exactly the
		// version and the rel, and the greedy class keeps a hyphenated name
		// (`nvidia-container-toolkit`) whole — the same greedy discipline the error-tier mirror
		// entry further down documents for package FILENAMES.
		Match: regexp.MustCompile(`^warning: (.+)-[^-]+-[^-]+ is up to date -- reinstalling$`),
		// CONDITIONAL on pacman's OWN per-package progress line for that package — the same
		// proof the error-tier mirror entry ties to. The warning is pacman's PLAN;
		// `reinstalling <name>...` is pacman EXECUTING it. Without that line the entry claims
		// nothing, so a transaction that stopped before the reinstall is still counted and still
		// goes red when the warning tier is promoted.
		RecoveredBy: `(?m)^reinstalling %s\.\.\.$`,
		Why: "pacman prints this when a transaction names a package that is ALREADY at the target " +
			"version and `--needed` was not passed: instead of skipping the package, pacman " +
			"reinstalls it, and this sentence is pacman's only report of that plan. It is the same " +
			"sentence the neighbouring entry claims with the `-- skipping` verb, and like the " +
			"error-tier mirror entry it is CONDITIONAL — on pacman's own `reinstalling <name>...` " +
			"line for the package the warning names — so the exemption holds only when pacman " +
			"actually reinstalled it. Where it appears: any plan that asks for an explicit " +
			"reinstall, and the committed mirror-abandoned reproducer " +
			"(testdata/pacman-mirror-abandoned/reproducer/), which must ask for one to make pacman " +
			"fetch payloads into a fresh --cachedir instead of skipping packages the base image " +
			"already carries. There is nothing for charly to fix at either end: the reinstall was " +
			"requested, pacman performed it, and the sentence reports the plan — suppressing it " +
			"would mean not doing what the plan asked. Observed live: 5 lines in the " +
			"check-cachyos-immich-ml-pod image-build (calver 2026.255.2145), emitted by the " +
			"committed reproducer composed into that bed — the run this PR pastes as its live " +
			"proof, where this entry claims all five lines. The verb is the image's repository " +
			"state, not a property of the reproducer: the committed reproducer's own standalone " +
			"build takes the `upgrading ...` branch (its build.log is committed beside it), and " +
			"both verbs are recovery lines the error-tier mirror entry accepts.",
	},
	{
		ID:       "pacman-mirror-retrieval-recovered",
		Severity: severityError,
		// An Arch package filename is <name>-<version>-<rel>-<arch>.pkg.tar.<ext>, and the NAME
		// itself routinely contains hyphens (nvidia-container-toolkit, pacman-contrib). So the
		// capture must be GREEDY and anchored by the three trailing hyphen-separated fields —
		// a non-greedy class that includes `-` stops at the first hyphen and captures `nvidia`
		// out of `nvidia-container-toolkit`, which is how the first version of this entry let a
		// DIFFERENT package's install line discharge the error.
		Match: regexp.MustCompile(`^error: failed retrieving file '(.+)-[^-']+-[^-']+-[^-']+\.pkg\.tar\.[a-z]+' from `),
		// The recovery is pacman's own line for THAT package, in ANY of the four verbs that end
		// with the package installed. alpm's ALPM_EVENT_PACKAGE_OPERATION_START enumerates five
		// operations — INSTALL, UPGRADE, REINSTALL, DOWNGRADE, REMOVE — and only REMOVE leaves the
		// package absent, so the other four are exactly the lines that prove it arrived. Measured
		// across every retained bed image-build.log in this tree: installing 2285, upgrading 109,
		// reinstalling 23, downgrading 0. Naming only `installing` made the entry too TIGHT in the
		// same edit that made it too LOOSE — a recovered `reinstalling` would have failed a step
		// for a package that demonstrably arrived, on wording that occurs 23 times already.
		// `downgrading` closes the enumeration rather than waiting for the run that proves it.
		RecoveredBy: `(?m)^(installing|upgrading|reinstalling|downgrading) %s\.\.\.`,
		Why: "pacman tries mirrors in order and prints one `error: failed retrieving file …` for " +
			"each one it cannot reach, then fetches from the next and installs normally. Observed " +
			"live: three errors for libyuv (two 404s from CachyOS CDNs whose index still " +
			"referenced a superseded build, one connect timeout) followed by `installing " +
			"libyuv...` in the same log. CONDITIONAL on that recovery — if the package never " +
			"installs, this entry does not claim the line and the step still fails. That is what " +
			"keeps an error-tier exemption from becoming a tolerated error.",
	},
	{
		ID:       "pip-resolver-conflict-recovered",
		Severity: severityError,
		// pip's dependency resolver prints this notice when the environment ALREADY carries
		// packages that conflict with the install's requirements, then installs anyway and
		// exits 0. The message is a fixed sentence, constant across pip versions. The capture
		// group exists to satisfy TestErrorTierEntriesAreConditional (an error-tier entry must
		// carry one); the notice names no package, so there is no token to tie — the recovery
		// is pip's own success line for the SAME install invocation, and a step log is one pip
		// invocation, so the step boundary is the tie.
		Match: regexp.MustCompile(`^ERROR: (pip's dependency resolver does not currently take into account all the packages that are installed\. This behaviour is the source of the following dependency conflicts\.)$`),
		// The recovery is pip's own success line for the same invocation. No %s placeholder:
		// the notice names no package to tie to, so the pattern is used as-is (see
		// allowanceRecovered). The step's exit code already confirms the install exited 0, and
		// this line is the log-side corroboration.
		RecoveredBy: `(?m)^Successfully installed `,
		Why: "pip's dependency resolver prints this notice when the environment already " +
			"carries packages that conflict with the install's requirements, then installs " +
			"anyway and exits 0 — observed live in the jupyter-ml image-build (vllm's pinned " +
			"requirements vs the pixi.toml loose pins). It is a description of the " +
			"environment, not a swallowed failure. CONDITIONAL on the same log proving the " +
			"install completed (`Successfully installed ...`); if pip never reports success, " +
			"this entry does not claim the line and the step still fails. That is what keeps " +
			"an error-tier exemption from becoming a tolerated error.",
	},
	{
		ID:       "dnf-commandline-skipped-gpgcheck",
		Severity: severityWarning,
		// dnf skips OpenPGP verification for packages passed on the command line
		// (@commandline repository) because a locally-built RPM has no signature to check.
		// The charly package is built from source in the check bed and installed as a local
		// RPM, so this warning is expected on every fresh build. The capture group wraps the
		// whole message (the count names no recoverable token); the recovery is dnf's own
		// transaction-completion line, and a step log is one `charly box build` invocation,
		// so the step boundary is the tie.
		Match: regexp.MustCompile(`^Warning: (skipped OpenPGP checks for \d+ packages? from repository: @commandline)$`),
		// The recovery is dnf's own success line for the transaction. No %s placeholder: the
		// message names no package to tie to, so the pattern is used as-is (see
		// allowanceRecovered). The step's exit code already confirms dnf exited 0, and this
		// line is the log-side corroboration.
		RecoveredBy: `(?m)^Complete!$`,
		Why: "dnf skips OpenPGP verification for packages passed on the command line " +
			"(@commandline repository) because a locally-built RPM has no signature to " +
			"check — observed live in the check-charly-fedora-pod image-build, where the " +
			"charly package built from source is installed as a local RPM. It is a " +
			"description of the install source, not a swallowed failure. CONDITIONAL on the " +
			"same log proving the transaction completed (`Complete!`); if dnf never " +
			"completes, this entry does not claim the line and the step still fails.",
	},
	{
		ID:       "update-rc-d-chroot-fallback",
		Severity: severityWarning,
		Match:    regexp.MustCompile(`^update-rc\.d: warning: start and stop actions are no longer supported; falling back to defaults$`),
		Why: "Debian-family packages with init scripts (grub-common, dbus, qemu-guest-agent, " +
			"...) run update-rc.d from their postinst; inside the debootstrap chroot (no " +
			"policy-rc.d denying) update-rc.d prints this warning and falls back to its " +
			"defaults — the standard debootstrap behavior, same postinst that then prints " +
			"'Running in chroot, ignoring request'. Inherent to ANY debootstrap base build " +
			"(the vm-build composing debootstrap-builder); the postinst completes and the " +
			"service is configured by systemd at first boot. There is no pin or candy the " +
			"box can choose that removes it, and suppressing it would mean shipping a " +
			"policy-rc.d deny into the chroot, which would break the very init-script " +
			"configuration the postinst is performing.",
	},
	{
		ID:       "systemd-unit-file-daemon-reload",
		Severity: severityWarning,
		Match:    regexp.MustCompile(`^[ \t]*(?:==>|-->|>>>|\*\*\*)[ \t]+Warning: The unit file, source configuration file or drop-ins of `),
		Why: "Fedora/Arch RPM scriptlets print this when a package ships or modifies a " +
			"systemd unit (nfs-utils/gssproxy, qatlib-service, nbdkit, ...). It is systemd's " +
			"standard 'unit file changed on disk' notice telling the operator to run " +
			"`systemctl daemon-reload` — informational, not a failure: the unit is installed " +
			"correctly and systemd picks it up at next daemon reload / boot. Inherent to ANY " +
			"fedora-family package install; the deploy log shows the RPM %triggerin scriptlet " +
			"completes right after (Finished %triggerin scriptlet) and the install proceeds. " +
			"The dnf progress display truncates the line at the package name (…gssproxy.se), " +
			"so the allowance matches the stable prefix. There is no pin or candy that removes " +
			"the notice, and silencing it would mean suppressing systemd's own reload hint.",
	},
	{
		ID:       "limine-esp-not-mounted-in-chroot",
		Severity: severityError,
		// limine's alpm hook (80-limine-efi-deploy.hook, shipped by limine-mkinitcpio-hook)
		// deploys the bootloader to the ESP after any kernel/limine package install. Inside
		// the pacstrap chroot the target's ESP is NOT mounted and /etc/default/limine does
		// not exist yet — charly's own bootloader phase writes it AFTER the package
		// transaction — so limine-entry-tool falls back to its default ESP_PATH, finds no
		// FAT32 filesystem there, and errors. The capture group holds the error TEXT,
		// satisfying the conditional-allowance capture-group requirement.
		Match: regexp.MustCompile(`^ERROR: (FAT32 boot partition not found)\. Make sure it is mounted or configure ESP_PATH in /etc/default/limine\.\s*$`),
		// The recovery is charly's bootloader phase doing the job properly against the REAL,
		// mounted ESP later in the same build: limine's config is written to /boot. Observed
		// live in the check-omarchy-pacstrap-vm base-image build — the hook errors at the
		// package transaction, then `Updated: /boot/limine.conf` lands ~110 lines later,
		// alongside the EFI boot entry (`Boot000F* Omarchy …\EFI\BOOT\BOOTX64.EFI`) and the
		// unified kernel image (`Copied: … -> /boot/EFI/Linux/omarchy_linux.efi`).
		RecoveredBy: `(?m)^Updated: /boot/limine\.conf$`,
		Why: "A distro that manages its own bootloader through alpm hooks (Omarchy: limine + " +
			"limine-mkinitcpio-hook + limine-snapper-sync) runs those hooks during the " +
			"pacstrap transaction, where by construction no ESP is mounted and charly has " +
			"not yet written /etc/default/limine — that happens in the bootloader phase, " +
			"after the packages are installed. The hook therefore cannot succeed, and " +
			"cannot be configured into succeeding: limine-entry-tool requires a genuinely " +
			"mounted FAT32 partition, which a chroot does not have. Suppressing it would " +
			"mean either masking the distro's own hooks (which the machine images need " +
			"intact for kernel updates) or faking an ESP in the chroot. Inherent to ANY " +
			"pacstrap bootstrap VM whose distro deploys a bootloader from a package hook. " +
			"CONDITIONAL on charly's bootloader phase actually succeeding afterwards — if " +
			"/boot/limine.conf is never written, this entry does not claim the line and the " +
			"step still fails, which is the difference between a chroot artifact and a " +
			"genuinely broken bootloader install.",
	},
	{
		ID:       "mkinitcpio-chroot-autodetect-fallback",
		Severity: severityError,
		// mkinitcpio's autodetect hook reads the kernel command line / fstab to learn the
		// guest's root device. Inside the pacstrap chroot (arch-chroot during the bootstrap
		// VM's base-image build) there is no booted kernel and no root device, so the hook
		// prints this error and falls back to a full-featured (non-autodetect) initramfs —
		// which is exactly what a bootstrapped VM needs (the real root device is supplied at
		// boot by the kernel command line). The capture group holds the error TEXT
		// (failed to detect root filesystem), satisfying the conditional-allowance
		// capture-group requirement; RecoveredBy carries no %s so the pattern is used as-is.
		Match: regexp.MustCompile(`^==> ERROR: (failed to detect root filesystem)$`),
		// The recovery is mkinitcpio's success line: the initramfs image was created despite
		// the autodetect fallback. No %s placeholder — the error names no package/device to
		// tie to, so the pattern is used as-is (see allowanceRecovered). The step log is one
		// mkinitcpio invocation, so the step boundary is the tie.
		RecoveredBy: `(?m)^==> Initcpio image generation successful$`,
		Why: "mkinitcpio's autodetect hook cannot find a root filesystem inside the " +
			"pacstrap chroot (no booted kernel, no /proc/cmdline root device) and falls back " +
			"to a full initramfs — the standard chroot behavior, and the correct initramfs " +
			"for a booting VM whose real root device is supplied by the kernel cmdline at " +
			"boot. Observed live in the check-cachyos-vm base-image build: the ERROR is " +
			"immediately followed by '==> Creating zstd-compressed initcpio image' and " +
			"'==> Initcpio image generation successful' in the same log. Inherent to ANY " +
			"pacstrap bootstrap VM build; suppressing it would mean faking a root device in " +
			"the chroot, which autodetect would then bake into every boot. CONDITIONAL on " +
			"mkinitcpio proving the image was created — if the initramfs never builds, this " +
			"entry does not claim the line and the step still fails.",
	},
	{
		ID:       "pacman-hook-failed-mkinitcpio-recovered",
		Severity: severityError,
		// pacman runs package install hooks (mkinitcpio's install hook regenerates the
		// initramfs); the hook wraps mkinitcpio which prints the allowlisted autodetect
		// chroot error, and pacman then reports the hook's nonzero exit as
		// `error: command failed to execute correctly`. The initramfs IS still created
		// (mkinitcpio falls back to a full image), so the recovery is the same
		// `Initcpio image generation successful` line.
		Match:       regexp.MustCompile(`^error: (command failed to execute correctly)$`),
		RecoveredBy: `(?m)^==> Initcpio image generation successful$`,
		Why: "pacman's install hooks (mkinitcpio regenerating the initramfs after a " +
			"kernel/initramfs package install) wrap the allowlisted chroot autodetect " +
			"failure: the hook's mkinitcpio invocation exits nonzero (autodetect cannot " +
			"find a root device inside the pacstrap chroot) and pacman reports the hook " +
			"failure as 'error: command failed to execute correctly'. The image IS " +
			"created despite the autodetect fallback (Initcpio image generation " +
			"successful in the same log) — the same recovery as " +
			"mkinitcpio-chroot-autodetect-fallback. Observed live in the " +
			"check-cachyos-vm deploy-add (a guest-side pacman -Syu triggering the kernel " +
			"hook). Inherent to ANY pacstrap bootstrap VM; CONDITIONAL on the image being " +
			"created — if mkinitcpio never succeeds, this entry does not claim the line " +
			"and the step still fails.",
	},
	{
		ID:       "pacman-pre-transaction-hook-container-systemd-sshd-restart",
		Severity: severityError,
		// The sibling of `pacman-post-transaction-hook-container-systemd` (which sits BELOW this
		// entry), for the other hook in the same class. The two are different phases and the IDs
		// say so: that one is a POST-transaction hook that calls systemd, this one is the PRE-
		// transaction openssh hook that asks systemd to mark sshd.service for restart. Inside a
		// container build systemd refuses, the hook exits nonzero, and pacman reports it as the
		// same generic wrapper error. The banner asserted here is that hook's own, so the same
		// reasoning applies line for line: a wrapper error from any OTHER hook stays fatal.
		Match: regexp.MustCompile(`^error: (command failed to execute correctly)$`),
		// The proof binds the claim to THIS hook, in order: the sshd restart banner, systemd's
		// container-init refusal that it triggers, and the wrapper error that follows. Marking a
		// unit for restart is meaningless in a build container -- there is no systemd to restart
		// it, and no running sshd to restart -- so the refusal IS the proof that this failure is
		// the class and not a real one. Bounded to three intervening lines, as its sibling is.
		RecoveredBy: `(?s)\(\s*\d+/\d+\) Marking sshd\.service for restart\.\.\.\n.*?` +
			`System has not been booted with systemd as init system \(PID 1\)\.[^\n]*\n` +
			`(?:[^\n]*\n){0,3}` +
			`error: command failed to execute correctly`,
		// Its chain also TERMINATES IN the wrapper error it names, so the proof is LINE-BOUND for
		// the same reason: a SECOND wrapper error in the log is a different line and stays fatal.
		ProofEndsOnLine: true,
		Why: "Measured 2026-10-14 on a COLD build of openclaw.check-openclaw-pod: the openssh " +
			"pre-transaction hook 'Marking sshd.service for restart' calls systemd, which refuses " +
			"because the build container has no PID 1, and pacman reports the hook's nonzero exit " +
			"as 'error: command failed to execute correctly'. The build EXITS 0 and the transaction " +
			"completes (the log goes on to ':: Processing package changes...' and upgrades tzdata, " +
			"glibc, ...), but the step failed on the one error line. Only COLD builds reach it -- a " +
			"warm run skips the transaction ('cache=138/148') and therefore cannot reproduce it, " +
			"which is why this reads as intermittent and is not. Reproduced in " +
			"opencharly/plugin-check#103: the COLD failure at " +
			".check/openclaw.check-openclaw-pod/2026.287.1227/image-build.log:1320-1324 (the wrapper error is line 1323), and the LIVE " +
			"confirmation on a 58-layer rebuild at .check/openclaw.check-openclaw-pod/2026.287.1353, " +
			"where this entry claims that same wrapper error and the step reads errors: 0 " +
			"allowlisted: 7 and PASSES (chain re-printed at lines 473-477).",
	},
	{
		ID:       "pacman-post-transaction-hook-container-systemd",
		Severity: severityError,
		// pacman runs every installed package's post-transaction hooks and reports a hook that
		// exits nonzero as this ONE generic wrapper error — the same wording mkinitcpio's
		// autodetect hook failure produces, which is why this entry and the mkinitcpio one both
		// match it. The container case has a DIFFERENT hook and a different proof: e.g.
		// `( 6/10) Loading new kernel modules...` calls systemd, systemd refuses because it is
		// not PID 1, and the hook's nonzero exit becomes the wrapper error. The capture group
		// satisfies the error-tier conditional requirement; the init refusal IS the proof (see
		// RecoveredBy).
		Match: regexp.MustCompile(`^error: (command failed to execute correctly)$`),
		// The proof BINDS the claim to the hook that names this class, in order. pacman prints
		// this ONE wrapper wording for EVERY failing post-transaction hook, so "a systemd
		// refusal is somewhere in the log" is NOT sufficient: another hook can fail in the
		// same step while the modules-load hook is separately refused, and that other failure
		// would then be claimed. The anchor therefore requires the whole chain — the
		// modules-load hook's OWN banner (`( N/M) Loading new kernel modules...`), systemd's
		// container-init refusal that it triggers, and the wrapper error that follows — so a
		// refusal printed by a DIFFERENT hook (device-manager, fontconfig, …) leaves the
		// wrapper error FATAL — and because this chain TERMINATES IN the wrapper error it
		// names, ProofEndsOnLine binds the proof to THAT line, so a SECOND wrapper error in
		// the same log (a different hook failing alongside) is a different line and stays
		// fatal too. Both the banner and the refusal sentences are asserted up to
		// the point that NAMES the cause; their tails are not, so a line-wrapped or
		// width-padded rendering of the SAME sentences still proves the class.
		RecoveredBy: `(?s)\(\s*\d+/\d+\) Loading new kernel modules\.\.\.\n.*?` +
			`System has not been booted with systemd as init system \(PID 1\)\.[^\n]*\n` +
			`(?:[^\n]*\n){0,3}` +
			`error: command failed to execute correctly`,
		// The chain ENDS on the subject line, so the proof is LINE-BOUND: the match must end
		// on the line being claimed (allowanceRecovered). Every other hook's wrapper error is
		// a different line, and therefore stays fatal even in a log that carries this chain.
		ProofEndsOnLine: true,
		Why: "pacman reports a post-transaction HOOK that exits nonzero as the generic " +
			"'error: command failed to execute correctly'. Inside a container build the " +
			"kernel-modules hook calls systemd, and systemd refuses because it is not PID 1 — " +
			"observed live in the check-githubrunner-pod image-build (RCA 2026-09-12): " +
			"'( 6/10) Loading new kernel modules...', 'System has not been booted with " +
			"systemd as init system (PID 1). Can't operate.', 'Failed to connect to system " +
			"scope bus via local transport: Host is down', then the wrapper error — while the " +
			"SAME log ends with the image successfully tagged, so the hook noise is the ONLY " +
			"finding. Every image that runs pacman without systemd as PID 1 hits this, and there " +
			"is nothing to fix at either end: the hook is doing what it was packaged to do, in a " +
			"container it cannot succeed in. CONDITIONAL and BOUND TO THIS HOOK: the claim " +
			"requires the modules-load hook's OWN '( N/M) Loading new kernel modules...' banner, " +
			"the systemd refusal it triggers, and the wrapper error that follows them, in that " +
			"order, and the proof is LINE-BOUND: it must END on the very line it claims. So a " +
			"wrapper error belonging to a DIFFERENT failing hook is FATAL even in a log where " +
			"the modules-load hook is also refused (it is a different line, and this entry's " +
			"chain does not end there), and a genuine failure prints its OWN diagnostic line, " +
			"which this entry does not claim.",
	},
	{
		ID:       "podman-nested-rootfs-not-shared-mount",
		Severity: severityWarning,
		// podman (logrus) prints this when the root filesystem it is about to bind a rootless
		// container against is not a SHARED mount — private roots do not propagate bind mounts.
		// In a CONTAINER the rootfs IS private by construction: the OCI runtime mounts it
		// MS_PRIVATE, so the nested podman a build step runs (the container-nesting candy)
		// always sees this and prints it once per invocation, then goes on to populate the
		// nested store. The capture group names the mount the advisory is about (`/`); the
		// image being tagged is the proof the advisory stayed an advisory (see RecoveredBy).
		Match:       regexp.MustCompile(`^[ \t]*time="[^"]*"[ \t]+level=warning[ \t]+msg="\\"(/)\\" is not a shared mount, this could cause issues or missing mounts with rootless containers"$`),
		RecoveredBy: `(?m)^Successfully tagged `,
		Why: "podman warns when the root it will bind a rootless container against is not a " +
			"SHARED mount. Inside a build container the rootfs is PRIVATE — the OCI runtime " +
			"mounts it MS_PRIVATE — so the nested rootless podman the container-nesting candy " +
			"runs cannot see a shared root and reports it once per invocation. Observed live in " +
			"check-githubrunner-pod's image-build (RCA 2026-09-12) at the STEP 56/99 RUN that " +
			"prefetches quay.io/libpod/alpine into the nested store: the advisory is followed by " +
			"the pull completing, by the remaining steps, and by 'Successfully tagged " +
			"ghcr.io/opencharly/githubrunner:...'. The HOST is not the source: findmnt reports " +
			"/ shared and a host-side podman run prints no such line, so this is container " +
			"structure, not host mis-setup — and no mount went missing, which is what the tag " +
			"proves. Inherent to ANY nested-podman build step; suppressing it would mean setting " +
			"shared propagation on an isolated container rootfs, which its mount namespace makes " +
			"meaningless. CONDITIONAL on the same log proving the image was tagged; a build that " +
			"never tags does not claim the line.",
	},
	{
		ID:       "mkinitcpio-chroot-warnings",
		Severity: severityWarning,
		// The pacstrap bootstrap VM's mkinitcpio/grub build emits these warning lines that
		// are the same chroot artifact family as the allowlisted autodetect error: the
		// chroot has no /etc/vconsole.conf (sd-vconsole falls back), no os-prober (grub
		// skips other-OS detection), no fsck helpers (mkinitcpio skips fsck-on-boot), and
		// the aggregate 'errors were encountered' that summarizes the autodetect fallback.
		// grub emits TWO os-prober-absent lines: the "will not be executed" line always,
		// and a second "is not installed; EFI BootNext entries will not be filtered" line
		// on the grub 2.12+ EFI path (the check-dsh-cachyos-vm bed, 2026-10-06).
		Match: regexp.MustCompile(`^==> WARNING: sd-vconsole: "/etc/vconsole\.conf" not found, will use default values$|^Warning: os-prober will not be executed to detect other bootable partitions\.$|^Warning: os-prober is not installed; EFI BootNext entries will not be filtered against detected OSes, so non-OS entries \(e\.g\. firmware updaters\) may appear in the menu\.$|^==> WARNING: No fsck helpers found\. fsck will not be run on boot\.$|^==> WARNING: errors were encountered during the build\. The image may not be complete\.$`),
		Why: "The pacstrap bootstrap VM base-image build runs mkinitcpio and grub inside the " +
			"chroot, which by construction lacks the guest runtime's /etc/vconsole.conf " +
			"(sd-vconsole falls back to defaults), os-prober (grub skips other-OS detection — " +
			"the expected boot config is authored declaratively), and fsck helpers (no " +
			"fsck-on-boot until the guest's own package set installs them at first boot). The " +
			"two os-prober lines are the same absent-in-chroot condition on grub's two code " +
			"paths — the unconditional 'will not be executed' notice and the EFI-only 'is not " +
			"installed; EFI BootNext entries will not be filtered' notice — and the guest boots " +
			"from the declaratively authored config either way. A further line is mkinitcpio's " +
			"aggregate warning that summarizes the allowlisted autodetect fallback — the image " +
			"IS created (Initcpio image generation successful) and the guest boots from the " +
			"kernel-cmdline root device. Observed live in every retained check-cachyos-vm " +
			"vm-build log; all are informational chroot defaults with no failure behind them. " +
			"Inherent to ANY pacstrap bootstrap VM build; suppressing them would mean seeding " +
			"chroot config that the guest would then inherit incorrectly.",
	},
	{
		ID:       "pacman-pacnew-config-notice",
		Severity: severityWarning,
		// pacman's standard .pacnew safety mechanism: when a package's config file differs
		// from the previously-installed version during a transaction (here the VM's
		// freshly-pulled base image updating locale.gen and the tpm2-tss fapi profiles),
		// pacman installs the new file as <name>.pacnew rather than overwriting the admin's
		// copy. Emitted on every pacstrap bootstrap VM deploy-add (a guest-side
		// pacman -Syu). Informational, deliberate pacman behavior — not an error.
		Match: regexp.MustCompile(`^warning: .+ installed as .+\.pacnew$`),
		Why: "pacman's documented .pacnew mechanism: a config file the package ships differs " +
			"from what the image already carries, so pacman preserves the existing file and " +
			"saves the new one as <name>.pacnew for the admin to diff/merge. Observed live in " +
			"every check-charly-vm / check-cachyos-vm deploy-add (guest-side pacman -Syu " +
			"updating locale.gen and the tpm2-tss fapi profiles on a freshly-pulled base). " +
			"Inherent to ANY pacstrap bootstrap VM build; suppressing them would mean " +
			"silently overwriting config the guest admin's layer owns.",
	},
	{
		ID:       "dev-worktree-binary-notice",
		Severity: severityWarning,
		// A dev/worktree charly binary (not installed at /usr/bin or /usr/local/bin)
		// deliberately does NOT load the installed package's plugins from /usr/lib/charly/plugins
		// — they were built against a different charly version (issue #328) — and says so once
		// per process. Every charly check bed runs the in-development binary from
		// candy/charly-dev/bin/charly, so this informational line appears in every host-side
		// step log. It is the documented dev-build behavior, not an error.
		Match: regexp.MustCompile(`^WARNING: charly is a dev/worktree build \(not installed at /usr/bin or /usr/local/bin\); NOT loading the installed package's plugins from /usr/lib/charly/plugins`),
		Why: "A dev/worktree charly binary (the in-development build every charly check bed " +
			"installs via the charly-dev candy) is not at the FHS location that owns " +
			"/usr/lib/charly/plugins, so it deliberately skips the installed package's plugins " +
			"(built against a different charly version, issue #328) and says so once per process. " +
			"Observed live in every check-charly-vm step log when the host has a packaged charly " +
			"install. Informational dev-build behavior — not an error; suppressing it would mean " +
			"silently loading plugins built against a different API version.",
	},
	{
		ID:       "grub-probe-fuse-overlayfs-recovered",
		Severity: severityError,
		// Debian-family package postinsts (grub-common, mdadm) run grub-probe during the
		// image build; inside the container the root is fuse-overlayfs, which grub-probe
		// cannot canonicalize, so it prints this error and the postinst continues. The
		// build completes and the image is tagged (the recovery). The capture group
		// satisfies the error-tier conditional requirement; the recovery names no token
		// to tie to, so the pattern is used as-is (see allowanceRecovered).
		// GNU quoting: the OPENING delimiter is a BACKTICK (U+0060) and the closing one a
		// straight apostrophe — `overlay' — so a pattern anchored on '...' never matches.
		// Captured byte-for-byte with od -c from a cold debian-coder build; the subject is
		// `overlay` (the storage driver), not `fuse-overlayfs`. The line also ends CRLF, so
		// the trailing \r is tolerated rather than left to break the $ anchor.
		Match:       regexp.MustCompile("^/usr/sbin/grub-probe: error: failed to get canonical path of [`']([^']+)'\\.\\r?$"),
		RecoveredBy: `(?m)^Successfully tagged `,
		Why: "Debian-family package postinsts (grub-common, mdadm) run grub-probe during " +
			"the image build; inside the container the root is fuse-overlayfs, which " +
			"grub-probe cannot canonicalize, so it prints this error and the postinst " +
			"continues. The build completes and the image is tagged (the recovery). " +
			"CONDITIONAL on the same log proving the image was tagged; if the build never " +
			"tags, this entry does not claim the line and the step still fails.",
	},
	{
		ID:       "pacman-mirror-abandoned-transaction-recovered",
		Severity: severityWarning,
		// pacman's own sentence when it stops using ONE mirror for the rest of a transaction:
		// `warning: too many errors from <host>, skipping for the remainder of this transaction`.
		// The capture group holds the mirror host — the sentence's only variable token, and the
		// one no recovery line can name — so it satisfies the conditional-allowance capture
		// requirement while the recovery stays tied to pacman's own progress (see RecoveredBy).
		// The class is `\S+`, not a host list: the CDN a given build talks to is upstream's
		// choice and changes between runs (cdn77.cachyos.org, us.cachyos.org, ...).
		Match: regexp.MustCompile(`^warning: too many errors from (\S+), skipping for the remainder of this transaction$`),
		// The recovery is pacman's next STAGE line, `checking keyring...`, which it prints only
		// after EVERY payload of the transaction has been retrieved — so reaching it is exactly
		// the proof that abandoning this mirror cost the transaction nothing: the files came
		// from another one. `checking keyring...` is pacman's normal stage on this platform rather
		// than an artefact of one image, and both committed artifacts carry it right after the
		// sentence, on transactions that completed: the retained excerpt and the committed
		// reproducer's build.log (the tests assert the stage in both). No %s
		// placeholder: the sentence names a MIRROR, and no recovery line names a mirror, so the
		// pattern is used as-is (see allowanceRecovered) and the step log is the tie — the same
		// step-boundary tie the pip and dnf entries use.
		RecoveredBy: `(?m)^checking keyring\.\.\.$`,
		Why: "pacman tries mirrors in order, and a package it cannot fetch from one of them " +
			"does not fail the transaction: after repeated retrieval failures for the packages " +
			"it is fetching pacman abandons that mirror for the remainder of the transaction " +
			"and continues on the next, saying so once in this sentence. Observed live in the " +
			"check-cachyos-immich-ml-pod image-build (calver 2026.255.0001, cold layer cache): " +
			"seven `error: failed retrieving file … : The requested URL returned error: 404` " +
			"lines for glibc/gcc/libgfortran/libpulse/libasyncns/libyuv, then this warning, then " +
			"`checking keyring...` and a transaction that completed — the step exits 0 and the " +
			"summary reports 0 errors, and yet 1 warning, because the per-file `error:` lines " +
			"are ALREADY exempt (pacman-mirror-retrieval-recovered, CONDITIONAL on the package " +
			"installing) while their summary sentence had no entry at all. On a host whose " +
			"CachyOS CDNs still index a superseded build every cold build emits it, so R10's " +
			"zero-warning bar was unreachable on such a run. There is nothing for charly to fix " +
			"at either end: pacman MUST abandon a mirror that 404s and has no quieter way to " +
			"report it. CONDITIONAL on the same log reaching pacman's keyring check — the stage " +
			"it enters only once every payload was retrieved — so an abandonment whose " +
			"transaction never got that far is still counted, and still goes red when the " +
			"warning tier is promoted. A genuinely failing transaction cannot hide here: pacman " +
			"exits nonzero and prints its own `error: failed to retrieve some files` / " +
			"`error: failed to commit transaction …`, both error-tier and fatal, so the step " +
			"still fails on its own line.",
	},
	{
		ID:       "ca-certificates-rehash-bundle",
		Severity: severityWarning,
		Match:    regexp.MustCompile(`^rehash: warning: skipping ca-certificates\.crt, it does not contain exactly one certificate or CRL$`),
		Why: "Debian/Ubuntu's update-ca-certificates runs `openssl rehash` over /etc/ssl/certs, " +
			"which also holds the multi-certificate bundle ca-certificates.crt that the same " +
			"script writes; rehash names every file it cannot hash, so it prints this line " +
			"whenever it re-hashes a directory that already contains the bundle — an upgrade of " +
			"the ca-certificates package that adds or removes certificates (every cloud-image " +
			"guest whose deploy upgrades it), or `update-ca-certificates --fresh`. A first " +
			"install and a no-change run do not print it. The bundle is the package's own " +
			"output and the hashes of every real certificate are written; nothing charly or a " +
			"candy chooses removes the line short of not upgrading the package. Narrowly " +
			"scoped to the exact sentence about the bundle, so a rehash warning naming any " +
			"other file is still counted.",
	},
	{
		ID:       "kubectl-node-role-master-deprecation",
		Severity: severityWarning,
		Match:    regexp.MustCompile(`^Warning: spec\.template\.spec\.affinity\.nodeAffinity\.requiredDuringSchedulingIgnoredDuringExecution\.nodeSelectorTerms\[[0-9]+\]\.matchExpressions\[[0-9]+\]\.key: node-role\.kubernetes\.io/master is use "node-role\.kubernetes\.io/control-plane" instead$`),
		Why: "kubectl prints this API-deprecation warning when applying the stock k3s addon manifests " +
			"(Traefik / local-path-provisioner), which still select the legacy " +
			"`node-role.kubernetes.io/master` node label. The manifests are k3s's, not charly's, so " +
			"charly cannot fix it at the source without forking the k3s addon set; the apply exits 0. " +
			"Measured as the single un-allowlisted warning (`warnings=1`, `allowlisted=7`) on the " +
			"deploy-add step of check-kubevirt-operator runs 2026.276.0239 / .0810 / .0904 " +
			"(opencharly/plugin-check#71). Narrowly scoped to the exact kubectl sentence so a real " +
			"manifest warning is still counted.",
	},
}

// allowanceRecovered reports whether a claimed line really is exempt. An unconditional entry
// always is. A conditional one is exempt only when the log carries the entry's RecoveredBy proof
// for the SUBJECT that failed — Match's first capture group substituted into the pattern — so a
// retry that never succeeded still fails its step.
//
// The %s subject-tie is optional: an entry whose subject names no recoverable token omits the
// placeholder and the recovery pattern is used as-is. Both forms are still conditional on the
// same step log proving the operation recovered — and an entry whose chain TERMINATES IN its
// subject sets ProofEndsOnLine, which additionally requires the proof's match to END ON the
// line being claimed rather than somewhere in the log.
func allowanceRecovered(a *diagnosticAllowance, text, log string, line int) bool {
	if a.RecoveredBy == "" {
		return true
	}
	m := a.Match.FindStringSubmatch(text)
	if len(m) < 2 || m[1] == "" {
		return false
	}
	pattern := a.RecoveredBy
	if strings.Contains(pattern, "%s") {
		pattern = fmt.Sprintf(pattern, regexp.QuoteMeta(m[1]))
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return false
	}
	loc := re.FindStringIndex(log)
	if loc == nil {
		return false
	}
	if !a.ProofEndsOnLine {
		return true
	}
	// LINE-BOUND proofs (ProofEndsOnLine): the chain must END on the line being claimed.
	// A proof that merely APPEARS SOMEWHERE in the step log discharges every other line
	// carrying the same wording, and several hooks share pacman's one wrapper wording — so
	// "this chain is in the log" is NOT the same claim as "THIS line is the chain's end",
	// which is the claim the entry makes. Lines before the match end cannot be inside it.
	return strings.Count(log[:loc[1]], "\n")+1 == line
}

// diagnosticFinding is one matched line, resolved against the allowlist.
type diagnosticFinding struct {
	Severity diagnosticSeverity
	Pattern  string // which recognizer fired
	Line     int    // 1-based line number in the step log
	Text     string // the matched line, whitespace-trimmed
	AllowID  string // non-empty when a diagnosticAllowlist entry claimed this line
}

// stepDiagnostics is the scan result for ONE step log.
type stepDiagnostics struct {
	Warnings    int // non-allowlisted warning-tier lines
	Advisories  int // advisory-tier lines: performance/informational; reported, NEVER gating
	Errors      int // non-allowlisted error-tier lines
	Allowlisted int // lines an allowlist entry claimed (excluded from the two counts above)
	Findings    []diagnosticFinding

	// CacheSteps / CacheHits make a zero READABLE. A build-cache hit suppresses the very
	// warnings this gate looks for, so "0 warnings" on a warm cache is not evidence of zero.
	// Both are counted in the same single pass — `STEP n/m:` markers and `--> Using cache`
	// lines the image builder already prints — so the ratio costs nothing extra.
	CacheSteps int
	CacheHits  int
}

// diagnosticPolicy decides what a scan result DOES. Split out from the scan so the
// disposition is one reviewable value rather than a condition scattered through bed_run.go.
type diagnosticPolicy struct {
	// ErrorsFatal fails the step on any non-allowlisted error-tier line.
	ErrorsFatal bool
	// WarningsFatal fails the step on any non-allowlisted warning-tier line. Staged off —
	// see the file header for the promotion condition and why the stage is bounded.
	WarningsFatal bool
}

// defaultDiagnosticPolicy is the disposition every bed run uses.
func defaultDiagnosticPolicy() diagnosticPolicy {
	return diagnosticPolicy{ErrorsFatal: true, WarningsFatal: false}
}

var (
	// buildStepMarker counts the image builder's per-instruction markers (`STEP 7/91:`,
	// optionally behind a `[3/11] ` stage prefix).
	buildStepMarker = regexp.MustCompile(`^[ \t]*(?:\[[0-9]+/[0-9]+\][ \t]+)?STEP [0-9]+/[0-9]+:`)
	// buildCacheHit counts the builder's cache-reuse markers. The arrow is "two or more
	// dashes then ONE >" — podman writes `--> Using cache <id>`, docker `---> Using cache`.
	// (Modelling it as "-- then one-or-more >" silently misses docker's form, which reads as
	// a cold 0/N ratio: a missing cache ratio is exactly the thing this counter must not
	// invent, so the arrow is matched by dash count, not by chevron count.)
	buildCacheHit = regexp.MustCompile(`^[ \t]*-{2,}>[ \t]*Using cache\b`)
)

// classifyDiagnosticLine returns the severity and recognizer name for a log line, or
// ok=false when no recognizer claims it.
func classifyDiagnosticLine(line string) (diagnosticSeverity, string, bool) {
	for _, p := range diagnosticPatterns {
		if p.Re.MatchString(line) {
			return p.Severity, p.Name, true
		}
	}
	return "", "", false
}

// allowanceFor returns the FIRST allowlist entry whose anchored pattern fires on this line, or
// nil — the pattern-scoping lookup, in table order and INDEPENDENT of any conditional proof. An
// entry only matches a line in its own severity tier, so a warning-tier exemption can never
// silently absolve an error-tier finding that happens to share wording.
//
// The GATE does not resolve a claim with this: it calls allowanceClaiming, which additionally
// requires the matching entry's own proof to hold against the step log.
func allowanceFor(severity diagnosticSeverity, text string) *diagnosticAllowance {
	for i := range diagnosticAllowlist {
		a := &diagnosticAllowlist[i]
		if a.Severity == severity && a.Match.MatchString(text) {
			return a
		}
	}
	return nil
}

// allowanceClaiming returns the entry that CLAIMS this line in THIS log: the first matching
// entry whose conditional proof holds, or nil.
//
// SEVERAL ENTRIES CAN MATCH ONE LINE, and each brings its own proof. pacman reports EVERY
// failing post-transaction hook as the same generic `error: command failed to execute
// correctly`, and the hook families are indistinguishable from that wrapper text alone — so the
// mkinitcpio entry and the container-systemd entry both match it. The walk therefore CONTINUES
// past a matching entry whose proof is absent from this log instead of letting it shadow a
// later entry whose proof IS there; with a first-match-wins lookup, a second entry for an
// existing wrapper wording could never take effect at all. The claim stays CONDITIONAL
// per-entry either way: a line is discharged only when the CLAIMING entry's own RecoveredBy
// holds against this log.
func allowanceClaiming(severity diagnosticSeverity, text, log string, line int) *diagnosticAllowance {
	for i := range diagnosticAllowlist {
		a := &diagnosticAllowlist[i]
		if a.Severity != severity || !a.Match.MatchString(text) {
			continue
		}
		if allowanceRecovered(a, text, log, line) {
			return a
		}
	}
	return nil
}

// scanStepDiagnostics scans one step log in a single pass.
func scanStepDiagnostics(log string) stepDiagnostics {
	var d stepDiagnostics
	for i, raw := range strings.Split(log, "\n") {
		switch {
		case buildCacheHit.MatchString(raw):
			d.CacheHits++
			continue
		case buildStepMarker.MatchString(raw):
			d.CacheSteps++
			continue
		}
		severity, pattern, ok := classifyDiagnosticLine(raw)
		if !ok {
			continue
		}
		text := strings.TrimSpace(raw)
		finding := diagnosticFinding{Severity: severity, Pattern: pattern, Line: i + 1, Text: text}
		if a := allowanceClaiming(severity, text, log, i+1); a != nil {
			finding.AllowID = a.ID
			d.Allowlisted++
		} else if severity == severityError {
			d.Errors++
		} else if severity == severityAdvisory {
			d.Advisories++
		} else {
			d.Warnings++
		}
		d.Findings = append(d.Findings, finding)
	}
	return d
}

// fails reports whether this scan result fails its step under the given policy.
func (d stepDiagnostics) fails(p diagnosticPolicy) bool {
	return (p.ErrorsFatal && d.Errors > 0) || (p.WarningsFatal && d.Warnings > 0)
}

// failure renders the one-line reason a step failed the diagnostic gate, or "" when it did
// not. The message names the counts and the first offending line so the operator sees the
// actual finding without opening the log.
func (d stepDiagnostics) failure(p diagnosticPolicy, stepName, logPath string) string {
	if !d.fails(p) {
		return ""
	}
	var parts []string
	if p.ErrorsFatal && d.Errors > 0 {
		parts = append(parts, fmt.Sprintf("%d error line(s)", d.Errors))
	}
	if p.WarningsFatal && d.Warnings > 0 {
		parts = append(parts, fmt.Sprintf("%d warning line(s)", d.Warnings))
	}
	first := ""
	for _, f := range d.Findings {
		if f.AllowID != "" {
			continue
		}
		if (f.Severity == severityError && p.ErrorsFatal) || (f.Severity == severityWarning && p.WarningsFatal) {
			first = fmt.Sprintf("; first at line %d: %s", f.Line, trimDiagnosticText(f.Text))
			break
		}
	}
	return fmt.Sprintf("%s exited 0 but its log carries %s%s (log: %s)",
		stepName, strings.Join(parts, " and "), first, logPath)
}

// diagnosticShape is one distinct finding shape, with its occurrence count — the report
// unit. Fifty-one identical scriptlet refusals are ONE shape seen 51 times, which is what a
// reader needs; the raw 51 lines are in the log the summary points at.
type diagnosticShape struct {
	Severity diagnosticSeverity
	Pattern  string
	Text     string
	AllowID  string
	Count    int
	Line     int // first occurrence
}

// shapes collapses findings to distinct normalized shapes, ordered errors-first then by
// descending count, so the summary leads with the thing most worth reading.
func (d stepDiagnostics) shapes() []diagnosticShape {
	index := map[string]int{}
	var out []diagnosticShape
	for _, f := range d.Findings {
		key := string(f.Severity) + "\x00" + normalizeDiagnosticText(f.Text)
		if i, seen := index[key]; seen {
			out[i].Count++
			continue
		}
		index[key] = len(out)
		out = append(out, diagnosticShape{
			Severity: f.Severity, Pattern: f.Pattern, Text: normalizeDiagnosticText(f.Text),
			AllowID: f.AllowID, Count: 1, Line: f.Line,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].Severity == severityError) != (out[j].Severity == severityError) {
			return out[i].Severity == severityError
		}
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Line < out[j].Line
	})
	return out
}

// digitRun collapses version / counter digits so `(1/18)`-style progress prefixes and
// version strings do not split one recurring shape into dozens of singletons.
var digitRun = regexp.MustCompile(`[0-9]+`)

// normalizeDiagnosticText folds a finding to its SHAPE for counting.
func normalizeDiagnosticText(text string) string {
	return digitRun.ReplaceAllString(strings.Join(strings.Fields(text), " "), "N")
}

// trimDiagnosticText bounds one reported line so a pathological single-line log (a baked
// LABEL, a minified blob) cannot flood stderr or summary.yml.
func trimDiagnosticText(text string) string {
	const max = 200
	if len(text) <= max {
		return text
	}
	return text[:max] + "…"
}

// ---------------------------------------------------------------------------
// Reporting. CLAUDE.md R1 makes a warning an INCIDENT, and an incident nobody can
// read is an incident nobody acts on: the gate reports what it saw and what it
// forgave on EVERY run, pass or fail, so the verdict is auditable from summary.yml
// without re-grepping the logs by hand — which is exactly the manual step that let
// the original finding sit unnoticed.
// ---------------------------------------------------------------------------

// diagNotice renders the short per-step suffix appended to a PASSING step's console line.
// A pass with a non-zero warning count, or with a warm build cache, is a pass a reader must
// be able to question — so the numbers travel with the PASS, not just with a FAIL.
func diagNotice(d stepDiagnostics) string {
	var parts []string
	if d.Errors > 0 {
		parts = append(parts, fmt.Sprintf("errors=%d", d.Errors))
	}
	if d.Warnings > 0 {
		parts = append(parts, fmt.Sprintf("warnings=%d", d.Warnings))
	}
	if d.Advisories > 0 {
		// A reported tier must be reported where the reader looks: the per-step console suffix
		// is part of the contract that an advisory is never silent.
		parts = append(parts, fmt.Sprintf("advisories=%d", d.Advisories))
	}
	if d.Allowlisted > 0 {
		parts = append(parts, fmt.Sprintf("allowlisted=%d", d.Allowlisted))
	}
	if d.CacheSteps > 0 {
		// The cache ratio is the difference between "this build produced no warnings" and
		// "this build mostly replayed cached layers, which produce no output at all".
		parts = append(parts, fmt.Sprintf("cache=%d/%d", d.CacheHits, d.CacheSteps))
	}
	if len(parts) == 0 {
		return ""
	}
	return " [" + strings.Join(parts, " ") + "]"
}

// printDiagnosticShapes writes the distinct finding shapes to the console on a gate failure.
func printDiagnosticShapes(w io.Writer, d stepDiagnostics) {
	for _, s := range d.shapes() {
		suffix := ""
		if s.AllowID != "" {
			suffix = "  [allowlisted: " + s.AllowID + "]"
		}
		fmt.Fprintf(w, "    %sx%d  %s%s\n", strings.ToUpper(string(s.Severity))[:1], s.Count, trimDiagnosticText(s.Text), suffix)
	}
}

// writeStepDiagnostics appends one step's diagnostics block to summary.yml. Emits nothing
// when the step's log was clean AND carried no cache markers, so an ordinary step keeps its
// existing three-line shape and the diff stays readable.
func writeStepDiagnostics(w io.Writer, indent string, d stepDiagnostics) {
	if len(d.Findings) == 0 && d.CacheSteps == 0 {
		return
	}
	fmt.Fprintf(w, "%sdiagnostics:\n", indent)
	inner := indent + "  "
	fmt.Fprintf(w, "%serrors: %d\n", inner, d.Errors)
	fmt.Fprintf(w, "%swarnings: %d\n", inner, d.Warnings)
	fmt.Fprintf(w, "%sadvisories: %d\n", inner, d.Advisories)
	fmt.Fprintf(w, "%sallowlisted: %d\n", inner, d.Allowlisted)
	if d.CacheSteps > 0 {
		fmt.Fprintf(w, "%scache_hits: %d\n", inner, d.CacheHits)
		fmt.Fprintf(w, "%scache_steps: %d\n", inner, d.CacheSteps)
	}
	if len(d.Findings) == 0 {
		return
	}
	// Distinct SHAPES, not raw lines — 51 identical scriptlet refusals are one shape seen 51
	// times. Deliberately uncapped: shapes are already collapsed, and truncating the report is
	// precisely how a finding gets lost, which is the failure this gate exists to prevent.
	fmt.Fprintf(w, "%sfindings:\n", inner)
	for _, s := range d.shapes() {
		fmt.Fprintf(w, "%s  - severity: %s\n", inner, s.Severity)
		fmt.Fprintf(w, "%s    count: %d\n", inner, s.Count)
		fmt.Fprintf(w, "%s    pattern: %s\n", inner, s.Pattern)
		fmt.Fprintf(w, "%s    first_line: %d\n", inner, s.Line)
		if s.AllowID != "" {
			fmt.Fprintf(w, "%s    allowlisted: %s\n", inner, s.AllowID)
		}
		fmt.Fprintf(w, "%s    text: %s\n", inner, yamlQuote(trimDiagnosticText(s.Text)))
	}
}

// writeRunDiagnostics appends the whole-run rollup to summary.yml: the totals, the cache
// ratio, the CURRENT disposition of each tier, and every allowlist entry this run actually
// used — with its justification printed verbatim, so an exemption is re-read on every run
// instead of being reviewed once and then inherited forever.
func writeRunDiagnostics(w io.Writer, run stepDiagnostics) {
	policy := defaultDiagnosticPolicy()
	fmt.Fprintln(w, "diagnostics:")
	fmt.Fprintf(w, "  errors: %d\n", run.Errors)
	fmt.Fprintf(w, "  warnings: %d\n", run.Warnings)
	// The advisory tier is REPORTED and explicitly NOT fatal: a performance-degradation
	// advisory must stay visible without ever failing a step (see severityAdvisory).
	fmt.Fprintf(w, "  advisories: %d\n", run.Advisories)
	fmt.Fprintf(w, "  allowlisted: %d\n", run.Allowlisted)
	fmt.Fprintf(w, "  errors_fatal: %t\n", policy.ErrorsFatal)
	fmt.Fprintf(w, "  warnings_fatal: %t\n", policy.WarningsFatal)
	fmt.Fprintf(w, "  advisories_fatal: false\n")
	if run.CacheSteps > 0 {
		fmt.Fprintf(w, "  cache_hits: %d\n", run.CacheHits)
		fmt.Fprintf(w, "  cache_steps: %d\n", run.CacheSteps)
	} else {
		// No build markers at all: say so rather than let a reader mistake a missing ratio for
		// a cold-cache zero.
		fmt.Fprintln(w, "  cache_ratio: not-applicable-no-build-steps")
	}
	usage := allowlistUsage(run.Findings)
	if len(usage) == 0 {
		return
	}
	fmt.Fprintln(w, "  allowlist_used:")
	for _, u := range usage {
		fmt.Fprintf(w, "    - id: %s\n", u.entry.ID)
		fmt.Fprintf(w, "      severity: %s\n", u.entry.Severity)
		fmt.Fprintf(w, "      suppressed: %d\n", u.count)
		fmt.Fprintf(w, "      why: %s\n", yamlQuote(u.entry.Why))
	}
}

// allowlistEntryUsage pairs a reviewed exemption with how many lines it claimed this run.
type allowlistEntryUsage struct {
	entry diagnosticAllowance
	count int
}

// allowlistUsage counts, per allowlist entry, how many lines it claimed. Iterates the
// allowlist (not the findings) so the report order is the TABLE's order — stable across runs
// and diffable against the source.
func allowlistUsage(findings []diagnosticFinding) []allowlistEntryUsage {
	counts := map[string]int{}
	for _, f := range findings {
		if f.AllowID != "" {
			counts[f.AllowID]++
		}
	}
	var out []allowlistEntryUsage
	for _, a := range diagnosticAllowlist {
		if n := counts[a.ID]; n > 0 {
			out = append(out, allowlistEntryUsage{entry: a, count: n})
		}
	}
	return out
}

// yamlQuote renders an arbitrary diagnostic line as a YAML double-quoted scalar. Diagnostic
// text is tool output — colons, quotes, backslashes and braces are all routine — so it is
// always quoted rather than heuristically left bare.
func yamlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
