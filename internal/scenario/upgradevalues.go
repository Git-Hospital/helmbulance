package scenario

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/Git-Hospital/helmbulance/internal/execx"
	"github.com/Git-Hospital/helmbulance/internal/helm"
	"github.com/Git-Hospital/helmbulance/internal/kube"
	"github.com/Git-Hospital/helmbulance/internal/oracle"
)

// UpgradeValues checks what happens to Secrets when the release is upgraded the way operators
// really upgrade it.
//
// Helm reuses the previous release's values when an upgrade gets no values flags at all, so that
// upgrade is the control: nothing should change. Then it upgrades with only the values files,
// leaving out every --set given at install, which is what happens when someone upgrades months
// later from the values file in git. A Secret key that changes or disappears there means the chart
// does not keep a value once it has been set.
type UpgradeValues struct{}

const upgradeNamespace = "hb-upgrade-values"

func (UpgradeValues) Name() string { return "upgrade-without-values" }

func (UpgradeValues) Description() string {
	return "Upgrades with reused values (control), then with the values files only, and compares the Secrets the release renders."
}

func (s UpgradeValues) Run(ctx context.Context, env *Env) (res Result) {
	res.Scenario = s.Name()
	const release, ns = "hb-upgrade", upgradeNamespace
	defer func() {
		ctx, cancel := cleanupContext(ctx)
		defer cancel()
		cleanUp(ctx, env, release, ns)
	}()

	// Runs before the cleanup above, while the release still exists (#115).
	defer recordPodSecurity(ctx, env, ns, &res)

	if err := startClean(ctx, env, release, ns); err != nil {
		return inconclusive(res, "could not clear what an earlier run left", err)
	}
	start := len(env.Runner.Transcript())
	if err := install(ctx, env, UpgradeValues{}.Name(), release, ns, env.Chart); err != nil {
		return inconclusive(res, "the chart did not install"+installWaiting(ctx, env, ns, err), err)
	}
	installCmd := env.Runner.Transcript()[start:]

	secrets := newSecretReader(ctx, env, release, ns)
	snapshot := secrets.snapshot

	installed, err := snapshot()
	if err != nil {
		return secretsInconclusive(res, "after install", err)
	}

	podsBefore, err := env.Kube.Pods(ctx, ns)
	if err != nil {
		return inconclusive(res, "could not read pods after install", err)
	}

	// Control: Helm reuses the install values.
	mark := len(env.Runner.Transcript())
	reuseErr := env.Helm.Upgrade(ctx, release, ns, env.Chart, helm.Values{})
	if reuseErr != nil && !timedOutWaiting(ctx, reuseErr) {
		return inconclusive(res, "the upgrade with reused values failed", reuseErr)
	}
	reuseCmd := env.Runner.Transcript()[mark:]
	reused, err := snapshot()
	if err != nil {
		return secretsInconclusive(res, "after the control upgrade", err)
	}
	if reuseErr != nil {
		res, notes := s.verdict(ctx, res, installed, reused, nil, installCmd, reuseCmd, nil, env, nil)
		res = afterTimeout(res, "HB-UV-001", "the upgrade with reused values", reuseErr,
			crashesAfterTimeout(ctx, env, ns, podsBefore, nil, false))
		if res.Verdict == Fail {
			res.Summary += "; the upgrade with the values files did not run"
		}
		res.Summary = withNotes(res.Summary, append(notes, secrets.notComparedNote())...)
		return res
	}
	podsAfter, err := env.Kube.Pods(ctx, ns)
	if err != nil {
		return inconclusive(res, "could not read pods after the control upgrade", err)
	}
	restarted := restarts{owners: replacedPods(podsBefore, podsAfter)}
	if len(restarted.owners) > 0 {
		// A second no-op upgrade tells a restart on the first upgrade after install from one on
		// every upgrade.
		restarted.again = "unknown"
		if err := env.Helm.Upgrade(ctx, release, ns, env.Chart, helm.Values{}); err == nil {
			if podsAgain, err := env.Kube.Pods(ctx, ns); err == nil {
				restarted.again = "no"
				if len(replacedPods(podsAfter, podsAgain)) > 0 {
					restarted.again = "yes"
				}
			}
		}
	}

	// HB-UV-003 comes from the control, so every result from here on carries it, an
	// inconclusive treatment included.
	defer func() { res = withRestarts(res, restarted, installCmd, reuseCmd) }()

	// Treatment: values files only. Without any --set or values file it would repeat the control.
	if len(env.Values.Sets) == 0 && len(env.Values.Files) == 0 {
		res, notes := s.verdict(ctx, res, installed, reused, nil, installCmd, reuseCmd, nil, env, nil)
		res.Summary = withNotes(res.Summary, append(notes, secrets.notComparedNote())...)
		return res
	}
	podsTreated, err := env.Kube.Pods(ctx, ns)
	if err != nil {
		fmt.Fprintf(env.Log, "could not read pods before the upgrade with the values files: %v\n", err)
	}
	// Who reads which key before the upgrade, so a workload that moves to a newly generated
	// credential can be told from one that only gained a key (#54).
	readersBefore, err := env.Kube.SecretConsumers(ctx, ns)
	if err != nil {
		fmt.Fprintf(env.Log, "could not map Secret consumers before the upgrade with the values files: %v\n", err)
		readersBefore = nil
	}
	mark = len(env.Runner.Transcript())
	// --reset-values: without any values flag Helm would reuse the install values, --set included.
	filesErr := env.Helm.Upgrade(ctx, release, ns, env.Chart, helm.Values{Files: env.Values.Files}, "--reset-values")
	if filesErr != nil && !timedOutWaiting(ctx, filesErr) {
		res, notes := s.verdict(ctx, res, installed, reused, nil, installCmd, reuseCmd, nil, env, nil)
		// --set a=1 --set a=2 drops one key, not two.
		dropped := len(slices.Compact(slices.Sorted(slices.Values(execx.SetKeys(env.Values.Sets)))))
		res = filesUpgradeFailed(ctx, res, filesErr, dropped)
		res.Summary = withNotes(res.Summary, append(notes, secrets.notComparedNote())...)
		return res
	}
	filesCmd := env.Runner.Transcript()[mark:]
	filesOnly, err := snapshot()
	if err != nil {
		return secretsInconclusive(res, "after the upgrade", err)
	}

	res, notes := s.verdict(ctx, res, installed, reused, filesOnly, installCmd, reuseCmd, filesCmd, env, readersBefore)
	if filesErr != nil {
		res = afterTimeout(res, "HB-UV-002", "the upgrade with the values files", filesErr,
			crashesAfterTimeout(ctx, env, ns, podsTreated, nil, false))
	}
	res.Summary = withNotes(res.Summary, append(notes, secrets.notComparedNote())...)
	return res
}

// filesUpgradeFailed is the result when the upgrade with the values files fails without a --wait
// timeout. The chart refusing at render time (`fail`, `required`) keeps its values safe, which is
// what HB-UV-002's fix asks for: a PASS (D4), but only when one --set key was dropped (#77). With
// more, the refusal is about one of them and says nothing of the others, which the upgrade never
// got to render. Any other failure leaves the treatment unproven. A finding the control already
// proved stands, with the failure in its summary; without one the result is INCONCLUSIVE (#49).
func filesUpgradeFailed(ctx context.Context, res Result, err error, dropped int) Result {
	refused := RefusedAtRender(ctx, err)
	safe := refused && dropped <= 1
	const untested = "; the other --set values it dropped were not tested"
	switch {
	case res.Verdict == Fail && safe:
		res.Summary += "; the upgrade with the values files refuses safely: " + helmMessage(err)
	case res.Verdict == Fail && refused:
		res.Summary += "; the upgrade with the values files is refused: " + helmMessage(err) + untested
	case res.Verdict == Fail:
		res.Summary += "; the upgrade with the values files failed: " + helmMessage(err)
	case safe:
		res.Verdict = Pass
		res.Summary = "refuses safely when the release is upgraded from its values files only: " + helmMessage(err)
	case refused:
		res.Verdict = Inconclusive
		res.Summary = "the chart refuses the upgrade from its values files only: " + helmMessage(err) + untested
	default:
		return inconclusive(res, "the upgrade with the values files failed", err)
	}
	return res
}

// afterTimeout keeps the finding a `--wait` timeout would hide (#35). A regenerated password
// usually shows up as exactly that: the app cannot log in to data initialised with the old one and
// never gets ready. The upgrade was applied, so its Secrets were compared anyway. When they prove
// finding id, the timeout and the containers that crashed are its first evidence. Without it the
// timeout is unexplained: another finding stands with the timeout in the summary, and none at all
// is INCONCLUSIVE. Crashes come without a restart baseline, since the Secret change is the proof:
// only containers of new pods that wait in a crash loop or cannot start are named.
func afterTimeout(res Result, id, what string, err error, crashes []string) Result {
	for i, f := range res.Findings {
		if f.ID == id {
			res.Findings[i].Evidence = concat(append([]string{
				"`helm upgrade --wait` timed out before the release was ready, in " + what + ": " + helmMessage(err),
			}, crashes...), f.Evidence...)
			return res
		}
	}
	if len(res.Findings) > 0 {
		res.Summary += "; " + what + " did not finish: " + helmMessage(err)
		return res
	}
	return inconclusive(res, what+" did not finish, and no Secret change was proven", err)
}

// replacedPods lists the workloads that rolled out a new pod template between two readings: an
// owner with a pod whose revision it did not have before. The owner is matched by UID, so a
// workload deleted and created again from the same template counts too. Pods without a revision
// (Jobs, bare pods) and pods that went away without a new revision (finished, scaled down, a
// pod deleted and recreated by its controller) are not restarts.
func replacedPods(before, after []kube.Pod) []string {
	had := map[string]bool{}
	for _, p := range before {
		if p.Revision != "" {
			had[ownerKey(p)+"@"+p.Revision] = true
		}
	}
	seen := map[string]bool{}
	var owners []string
	for _, p := range after {
		owner := workload(p.Owner)
		if p.Revision == "" || had[ownerKey(p)+"@"+p.Revision] || seen[owner] {
			continue
		}
		seen[owner] = true
		owners = append(owners, owner)
	}
	sort.Strings(owners)
	return owners
}

// ownerKey identifies a pod's owner by UID, or by workload name when the UID is unknown.
func ownerKey(p kube.Pod) string {
	if p.OwnerUID != "" {
		return p.OwnerUID
	}
	return workload(p.Owner)
}

// workload names a Deployment rather than its ReplicaSet (<deployment>-<hash>), so that two
// revisions of one Deployment have one name.
func workload(owner string) string {
	if strings.HasPrefix(owner, "ReplicaSet/") {
		if i := strings.LastIndex(owner, "-"); i > len("ReplicaSet/") {
			return "Deployment/" + owner[len("ReplicaSet/"):i]
		}
	}
	return owner
}

// restarts is what the no-op upgrades showed: the workloads the first one restarted, and whether
// a second one restarted pods again ("yes", "no", or "unknown" when it could not run).
type restarts struct {
	owners []string
	again  string
}

// withRestarts adds HB-UV-003 when an upgrade that changed nothing replaced pods. The control
// showed it, so it stands even when the treatment could not run; the summary then says why.
func withRestarts(res Result, restarted restarts, installCmd, reuseCmd []execx.Command) Result {
	if len(restarted.owners) == 0 {
		return res
	}
	incomplete := ""
	if res.Verdict == Inconclusive {
		incomplete = "; the rest did not run: " + res.Summary
	}
	var repro []string
	for _, c := range installCmd {
		repro = append(repro, execx.ReproLine(c.Line))
	}
	var evidence []string
	for _, o := range restarted.owners {
		evidence = append(evidence, "`"+o+"`: its pods were replaced by an upgrade that changed no values")
	}
	title := "An upgrade that changes nothing restarts pods"
	when := "A no-op `helm upgrade`, such as one from a GitOps sync, restarted these workloads"
	switch restarted.again {
	case "yes":
		title = "Every upgrade, even one that changes nothing, restarts pods"
		when = "Every `helm upgrade`, even a no-op one from a GitOps sync, restarts these workloads"
		evidence = append(evidence, "A second upgrade that changed nothing replaced pods again.")
	case "no":
		title = "The first upgrade after install restarts pods, even when it changes nothing"
		when = "The first `helm upgrade` after an install, even a no-op one from a GitOps sync, restarts these workloads"
		evidence = append(evidence, "A second upgrade that changed nothing replaced no pods.")
	}
	res.Findings = append(res.Findings, Finding{
		ID:       "HB-UV-003",
		Title:    title,
		Severity: "medium",
		Evidence: evidence,
		Impact: when + ": a short outage for single replicas, lost in-memory or emptyDir state, and " +
			"noise in alerts.",
		Fix: "Usually a pod-template annotation that changes on every render, such as a checksum of a " +
			"Secret with a generated value, a timestamp or randAlphaNum. Keep generated values stable " +
			"(see HB-UV-001) and hash only inputs that come from values.",
		Reproduce: concat(repro, execx.ReproLine(reuseCmd[0].Line)),
	})
	res.Verdict = Fail
	res.Summary = fmt.Sprintf("%d problem(s) across upgrades", len(res.Findings)) + incomplete
	return res
}

// regeneratedAdvice is HB-UV-001's impact and fix for the keys that changed with the same values.
func regeneratedAdvice(regenerated []oracle.Change) (impact, fix string) {
	impact = "Every `helm upgrade` replaces these values. Passwords that a database stored at " +
		"its first start stop matching, and anything encrypted or signed with the old value " +
		"can no longer be read."
	fix = "Generate the value only when it does not exist yet: read the current Secret with " +
		"`lookup` and reuse its value, and add `helm.sh/resource-policy: keep`. `lookup` " +
		"returns nothing under `helm template` (Argo CD), so also support an existingSecret."
	if onlyTLS(regenerated) {
		impact = "Every `helm upgrade` issues new certificates. Anything that trusts the old CA (a " +
			"webhook's caBundle, a client that pins the CA, a sidecar that cached it) fails until " +
			"it gets the new one."
		fix = "If the rotation is not meant to happen on every upgrade, keep the certificate with " +
			"`lookup` like any generated value, or let cert-manager issue it. If it is on purpose, " +
			"make sure every consumer is updated in the same upgrade."
	}
	if refs := htpasswdRefs(regenerated); len(refs) > 0 {
		what := " is an htpasswd line"
		if len(refs) > 1 {
			what = " are htpasswd lines"
		}
		fix += " " + strings.Join(refs, ", ") + what + ": `htpasswd` draws a new bcrypt salt on every " +
			"render, and a template cannot check an old hash against the password, so reusing the old " +
			"line as it is would silently ignore a password change. Reuse it only while the password " +
			"is unchanged: `lookup` the Secret that already holds the password, compare its `b64dec`'d " +
			"value with the one in values, and render a new line only when they differ. Or let users " +
			"pass a precomputed line, or take both from an existingSecret."
	}
	return impact, fix
}

// htpasswdRefs are the changes whose key is named for an htpasswd file, such as Harbor's
// REGISTRY_HTPASSWD. The name is all there is to go on: values are never read, and an
// ingress-nginx basic-auth Secret's "auth" key is not recognised.
func htpasswdRefs(changes []oracle.Change) []string {
	var refs []string
	for _, c := range changes {
		_, key, _ := strings.Cut(c.Ref, "/")
		if strings.Contains(strings.ToLower(key), "htpasswd") {
			refs = append(refs, "`"+c.Ref+"`")
		}
	}
	return refs
}

// readersBefore are the Secret readers just before the upgrade with the values files, nil when
// unknown or when that upgrade did not run.
func (s UpgradeValues) verdict(ctx context.Context, res Result, installed, reused, filesOnly oracle.SecretSnapshot,
	installCmd, reuseCmd, filesCmd []execx.Command, env *Env, readersBefore map[string][]string) (Result, []string) {
	consumers, err := env.Kube.SecretConsumers(ctx, upgradeNamespace)
	if err != nil {
		fmt.Fprintf(env.Log, "could not map Secret consumers: %v\n", err)
	}
	stateful, err := env.Kube.StatefulWorkloads(ctx, upgradeNamespace)
	if err != nil {
		fmt.Fprintf(env.Log, "could not find stateful workloads: %v\n", err)
	}
	statefulKnown := err == nil

	var repro []string
	for _, c := range installCmd {
		repro = append(repro, execx.ReproLine(c.Line))
	}

	control := oracle.Diff(installed, reused)
	regenerated, added := splitAdded(control)
	regenerated, rotated := splitExpected(regenerated, env.ExpectedRotation)
	if len(regenerated) > 0 {
		steps := concat(repro, execx.ReproLine(reuseCmd[0].Line))
		impact, fix := regeneratedAdvice(regenerated)
		res.Findings = append(res.Findings, Finding{
			ID:        "HB-UV-001",
			Title:     "Secrets change on every upgrade, even with the same values",
			Severity:  worstSeverity(regenerated, consumers, stateful, statefulKnown),
			Evidence:  describe(regenerated, consumers),
			Impact:    impact,
			Fix:       fix,
			Reproduce: steps,
		})
	}

	// Keys that already changed in the control are reported there, not again here.
	var changes, switched []oracle.Change
	if filesOnly != nil {
		var more []oracle.Change
		changes, more = splitAdded(withoutRefs(oracle.Diff(reused, filesOnly), control))
		switched, more = switchedTo(more, readersBefore, consumers, stateful)
		changes = append(changes, switched...)
		added = append(added, more...)
		changes, more = splitExpected(changes, env.ExpectedRotation)
		rotated = append(rotated, more...)
	}
	if len(changes) > 0 {
		steps := concat(repro, execx.ReproLine(filesCmd[0].Line))
		title := "Secret values are lost when an upgrade leaves out an install-time --set"
		if len(env.Values.Sets) == 0 {
			title = "Secret values change when the release is upgraded from its values files"
		}
		res.Findings = append(res.Findings, Finding{
			ID:       "HB-UV-002",
			Title:    title,
			Severity: worstSeverity(changes, consumers, stateful, statefulKnown),
			Evidence: describe(changes, consumers),
			Impact: "Upgrading from the values file in git, without repeating every --set used at " +
				"install, silently replaces or removes these values. For an encryption key this " +
				"means new data is written with a different key, or none, and old data cannot be read." +
				switchedImpact(switched, "such as a password the chart generates when an existingSecret is no longer given"),
			Fix: "Once a value is in use, keep it: fall back to the value stored in the Secret (via " +
				"`lookup`) when values no longer provide it, and `fail` the render when a new value " +
				"would make existing data unreadable.",
			Reproduce: steps,
		})
		// Keys that are neither credentials nor TLS material, such as config a user set with --set
		// that the chart renders into a Secret, are not lost encryption keys: they go back to the
		// chart's default, and keeping them with lookup would make them impossible to change (#53).
		if allOther(changes) {
			f := &res.Findings[len(res.Findings)-1]
			f.Impact = "Upgrading from the values files, without repeating every --set used at install, " +
				"sets these values back to the chart's defaults, or drops them. They are not credentials, " +
				"so nothing is locked out, but the release now runs with settings nobody chose."
			f.Fix = "Put the value in the values file the release is upgraded from, or say in the chart's " +
				"documentation that it must be given on every upgrade. List a key that changes on " +
				"purpose with --expected-rotation."
		}
	}

	if len(res.Findings) > 0 {
		res.Verdict = Fail
		res.Summary = fmt.Sprintf("%d problem(s) with Secrets across upgrades", len(res.Findings))
	} else {
		res.Verdict = Pass
		res.Summary = "Secrets stayed the same through both upgrades"
		if noKeys(installed, reused, filesOnly) {
			res.Summary = noSecretsTested
		}
	}
	return res, []string{
		note("keys added by an upgrade, not a finding", describe(added, consumers)),
		note("rotated as expected (--expected-rotation)", describe(rotated, consumers)),
		unknownStatefulNote(statefulKnown, regenerated, changes),
	}
}

// switchedImpact is the sentence an Impact gains when a workload with persistent data moved to a
// new credential key.
func switchedImpact(switched []oracle.Change, example string) string {
	if len(switched) == 0 {
		return ""
	}
	return " A workload that keeps data now reads a new credential instead of the one its data was " +
		"set up with, " + example + "."
}

// allOther reports whether every change is to a key that is neither a credential nor TLS material.
func allOther(changes []oracle.Change) bool {
	for _, c := range changes {
		if keyClass(c) != oracle.ClassOther {
			return false
		}
	}
	return len(changes) > 0
}

func describe(changes []oracle.Change, consumers map[string][]string) []string {
	var lines []string
	for _, c := range changes {
		line := fmt.Sprintf("`%s` %s", c.Ref, c.Kind)
		if class := keyClass(c); class != oracle.ClassOther && c.Kind != oracle.MovedKind {
			line += ", " + class
		}
		if users := readers(c, consumers); len(users) > 0 {
			line += " (read by " + strings.Join(users, ", ") + ")"
		}
		lines = append(lines, line)
	}
	return lines
}

func inconclusive(res Result, why string, err error) Result {
	res.Verdict = Inconclusive
	res.Summary = why + ": " + err.Error()
	return res
}

// concat returns a new slice, so findings never share a backing array.
func concat(base []string, more ...string) []string {
	return append(append([]string{}, base...), more...)
}

// withoutRefs drops changes whose key is already in seen.
func withoutRefs(changes, seen []oracle.Change) []oracle.Change {
	skip := map[string]bool{}
	for _, c := range seen {
		skip[c.Ref] = true
	}
	var out []oracle.Change
	for _, c := range changes {
		if !skip[c.Ref] {
			out = append(out, c)
		}
	}
	return out
}
