package scenario

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/Git-Hospital/helmbulance/internal/execx"
	"github.com/Git-Hospital/helmbulance/internal/kube"
	"github.com/Git-Hospital/helmbulance/internal/oracle"
)

// ChartUpgrade installs an earlier version of the chart and upgrades it to the chart under test,
// with the same values, the way users upgrade.
//
// Control: an upgrade from the earlier version to itself. Secrets that change there are
// regenerated on every upgrade and are not blamed on the new version. Treatment: the upgrade to
// the new version. It reports an upgrade that fails, Secret values the new version changes or
// drops, and workloads that are not healthy afterwards.
type ChartUpgrade struct{}

const chartUpgradeNamespace = "hb-chart-upgrade"

func (ChartUpgrade) Name() string { return "chart-upgrade" }

func (ChartUpgrade) Description() string {
	return "Installs an earlier chart version (--from-version) and upgrades to the chart under test with the same values."
}

func (s ChartUpgrade) Run(ctx context.Context, env *Env) (res Result) {
	res.Scenario = s.Name()
	if env.FromVersion == "" {
		res.Verdict = Skipped
		res.Summary = "no earlier version: give --from-version to say which version users upgrade from"
		return res
	}
	from := env.From
	if from == "" {
		from = env.Chart
	}
	const release, ns = "hb-chart", chartUpgradeNamespace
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
	mark := len(env.Runner.Transcript())
	if err := install(ctx, env, ChartUpgrade{}.Name(), release, ns, from, "--version", env.FromVersion); err != nil {
		return inconclusive(res, "the earlier version did not install"+installWaiting(ctx, env, ns, err), err)
	}
	repro := []string{execx.ReproLine(env.Runner.Transcript()[mark].Line)}
	// fromV is the version helm resolved, which differs from --from-version for a range like ~1.2.
	fromV, err := installedFrom(ctx, env, release, ns)
	if err != nil {
		return inconclusive(res, "could not confirm the earlier version", err)
	}

	secrets := newSecretReader(ctx, env, release, ns)
	snapshot := secrets.snapshot
	installed, err := snapshot()
	if err != nil {
		return secretsInconclusive(res, "after install", err)
	}

	// Control: same version again.
	if err := env.Helm.Upgrade(ctx, release, ns, from, env.Values, "--version", env.FromVersion); err != nil {
		return inconclusive(res, "upgrading the earlier version to itself failed", err)
	}
	control, err := snapshot()
	if err != nil {
		return secretsInconclusive(res, "after the control upgrade", err)
	}
	podsBefore, err := env.Kube.Pods(ctx, ns)
	if err != nil {
		return inconclusive(res, "could not read pods", err)
	}
	jobsBefore, err := env.Kube.FailedJobs(ctx, ns)
	if err != nil {
		return inconclusive(res, "could not read Jobs", err)
	}
	// Each container's restarts and state before the upgrade, so a --wait timeout blames only
	// crashes that came after it.
	containersBefore, err := env.Kube.Containers(ctx, ns)
	containersKnown := err == nil
	if err != nil {
		fmt.Fprintf(env.Log, "could not read containers before the upgrade: %v\n", err)
	}

	// Treatment: the version under test.
	mark = len(env.Runner.Transcript())
	// Who reads which key on the earlier version, so a workload the new version points at a new
	// key can be told from one that only gained a key (#54).
	readersBefore, err := env.Kube.SecretConsumers(ctx, ns)
	if err != nil {
		fmt.Fprintf(env.Log, "could not map Secret consumers before the upgrade: %v\n", err)
		readersBefore = nil
	}
	upgradeErr := env.Helm.Upgrade(ctx, release, ns, env.Chart, env.Values)
	repro = append(repro, execx.ReproLine(env.Runner.Transcript()[mark].Line))
	// A new version whose pods crash ends in the same `--wait` timeout as a slow machine. The
	// release was applied, so its containers say which it was: a crash or a container that cannot
	// start is the chart's failure (D4); anything else stays INCONCLUSIVE (#28).
	if timedOutWaiting(ctx, upgradeErr) {
		if crashes := crashesAfterTimeout(ctx, env, ns, podsBefore, containersBefore, containersKnown); len(crashes) > 0 {
			return upgradeFails(res, fromV, repro,
				append([]string{"`helm upgrade --wait` timed out while containers of the new version crashed or could not start: " + helmMessage(upgradeErr)}, crashes...),
				"Keep the cluster with --keep-cluster, run the Reproduce commands on it, then read the crashed container's logs (`kubectl logs --previous`) and the pod events "+
					"(`kubectl get events`). Typical causes are a setting the new version requires, a changed command "+
					"or port, a probe that fails, or a Secret or ConfigMap key the new version reads but the "+
					"chart does not create.")
		}
	}
	if IsEnvironmentError(ctx, upgradeErr) {
		return inconclusive(res, "the upgrade did not finish", upgradeErr)
	}
	if upgradeErr != nil {
		return upgradeFails(res, fromV, repro, []string{"`helm upgrade` failed: " + helmMessage(upgradeErr)},
			"If the error names an immutable field (selector, StatefulSet volumeClaimTemplates or "+
				"serviceName), keep it unchanged or document the migration (for example deleting the "+
				"StatefulSet with --cascade=orphan). If it is a values or schema error, accept the old "+
				"value or document the change in the release notes.")
	}

	// Read pods before the Secret snapshot, which can take seconds to settle: a new pod gets its
	// restart baseline here, so a crash in that wait still counts as after the upgrade.
	podsUpgraded, err := env.Kube.Pods(ctx, ns)
	if err != nil {
		fmt.Fprintf(env.Log, "could not read pods right after the upgrade: %v\n", err)
	}
	upgraded, err := snapshot()
	if err != nil {
		return secretsInconclusive(res, "after the upgrade", err)
	}
	consumers, err := env.Kube.SecretConsumers(ctx, ns)
	if err != nil {
		fmt.Fprintf(env.Log, "could not map Secret consumers: %v\n", err)
	}
	stateful, err := env.Kube.StatefulWorkloads(ctx, ns)
	if err != nil {
		fmt.Fprintf(env.Log, "could not find stateful workloads: %v\n", err)
	}
	statefulKnown := err == nil

	regenerated := oracle.Diff(installed, control)
	// A new version adding keys is normal; only changed and removed keys break existing data.
	// A renamed Secret whose value is carried over loses nothing either.
	rest, moved := oracle.Moved(control, upgraded, withoutRefs(oracle.Diff(control, upgraded), regenerated))
	moved, back := unpairStillRead(moved, consumers)
	changes, added := splitAdded(append(rest, back...))
	switched, added := switchedTo(added, readersBefore, consumers, stateful)
	changes = append(changes, switched...)
	changes, rotated := splitExpected(changes, env.ExpectedRotation)
	if len(changes) > 0 {
		res.Findings = append(res.Findings, Finding{
			ID:       "HB-CU-002",
			Title:    "The new version changes or drops Secret values of an existing release",
			Severity: worstSeverity(changes, consumers, stateful, statefulKnown),
			Evidence: describe(changes, consumers),
			Impact: "After the upgrade the application gets different credentials or keys than the " +
				"ones its data was created with, or loses them." + switchedImpact(switched, "such as a key the new version reads in place of the old one"),
			Fix: "Keep the Secret names and keys of earlier versions, or migrate the stored value " +
				"(read the old Secret with `lookup` and carry it over) and say so in the release notes.",
			Reproduce: repro,
		})
	}

	unhealthy, healthErr := unhealthyAfter(ctx, env, ns, podsBefore, podsUpgraded, jobsBefore)
	if len(unhealthy) > 0 {
		res.Findings = append(res.Findings, Finding{
			ID:        "HB-CU-003",
			Title:     "Workloads are not healthy after the upgrade",
			Severity:  "high",
			Evidence:  unhealthy,
			Impact:    "The upgrade completed, but parts of the application are not ready or keep restarting.",
			Fix:       "Keep the cluster with --keep-cluster, run the Reproduce commands on it, then read the pod logs and events (`kubectl logs`, `kubectl get events`); typical causes are a removed setting the app still needs, a migration that fails, or a changed port or probe.",
			Reproduce: repro,
		})
	}

	if len(regenerated) > 0 {
		fmt.Fprintf(env.Log, "note: %d Secret key(s) change on every upgrade of %s; see upgrade-without-values\n", len(regenerated), fromV)
	}
	if len(res.Findings) > 0 {
		res.Verdict = Fail
		res.Summary = fmt.Sprintf("%d problem(s) upgrading from %s%s", len(res.Findings), fromV, toVersion(ctx, env, release, ns))
	} else {
		res.Verdict = Pass
		res.Summary = "upgraded from " + fromV + toVersion(ctx, env, release, ns) + " with Secrets kept and workloads healthy"
		if noKeys(installed, control, upgraded) {
			res.Summary = "upgraded from " + fromV + toVersion(ctx, env, release, ns) + " with workloads healthy; " + noSecretsTested
		}
	}
	res.Summary = withNotes(res.Summary,
		note("keys added by the new version, not a finding", describe(added, consumers)),
		note("values moved to another key, not a finding", describe(moved, consumers)),
		note("rotated as expected (--expected-rotation)", describe(rotated, consumers)),
		note("not compared, since they change on every upgrade of "+fromV+" too (upgrade-without-values)", describe(regenerated, consumers)),
		unknownStatefulNote(statefulKnown, changes),
		secrets.notComparedNote())
	if healthErr != nil {
		return healthUnread(res, healthErr)
	}
	return res
}

// healthUnread is the result when the workloads could not be watched until they settled: the run
// was interrupted, or the cluster could not be read. A finding the Secrets already proved stands,
// with the summary naming what was not checked; without one the result is INCONCLUSIVE, never PASS.
func healthUnread(res Result, err error) Result {
	if len(res.Findings) > 0 {
		res.Summary += "; workload health was not checked: " + err.Error()
		return res
	}
	return inconclusive(res, "the workloads were not checked until they settled", err)
}

// upgradeFails is the HB-CU-001 result: the upgrade to the version under test did not succeed.
func upgradeFails(res Result, fromV string, repro, evidence []string, fix string) Result {
	res.Verdict = Fail
	res.Summary = "the upgrade from " + fromV + " fails"
	res.Findings = append(res.Findings, Finding{
		ID:       "HB-CU-001",
		Title:    "Upgrading from " + fromV + " fails",
		Severity: "high",
		Evidence: evidence,
		Impact: "Users on " + fromV + " cannot upgrade with their existing values. A " +
			"failed upgrade can leave the release in a failed state that needs a manual rollback.",
		Fix:       fix,
		Reproduce: repro,
	})
	return res
}

// unhealthyAfter waits for the release to settle and lists pods that are not ready or restarted
// more than before the upgrade, and Jobs that gave up since. A pod that survived the upgrade is
// compared with its count from before it. A new pod is compared with its count at the first read
// that sees it (upgraded, read as soon as helm --wait returned, or else the first Settle read), and
// no lower than its workload's pods before the upgrade, since restarts during its own startup are
// not the upgrade's doing; matrix counts the same way.
func unhealthyAfter(ctx context.Context, env *Env, ns string, before, upgraded []kube.Pod, jobsBefore []string) ([]string, error) {
	baseline := map[string]int{}
	// A new pod starts no lower than its workload's pods did before the upgrade: a pod that crashes
	// once on its first start in both versions is the app's startup, however early it is read.
	floor := map[string]int{}
	for _, p := range before {
		baseline[p.UID] = p.Restarts
		floor[workload(p.Owner)] = max(floor[workload(p.Owner)], p.Restarts)
	}
	firstSeen := func(pods []kube.Pod) {
		for _, p := range pods {
			if _, seen := baseline[p.UID]; !seen {
				baseline[p.UID] = max(p.Restarts, floor[workload(p.Owner)])
			}
		}
	}
	firstSeen(upgraded)
	return Settle(ctx, func() ([]string, error) {
		pods, err := env.Kube.Pods(ctx, ns)
		if err != nil {
			return nil, fmt.Errorf("could not read pods: %w", err)
		}
		firstSeen(pods)
		jobs, err := env.Kube.FailedJobs(ctx, ns)
		if err != nil {
			return nil, fmt.Errorf("could not read Jobs: %w", err)
		}
		return append(podProblems(pods, baseline), newlyFailed(jobs, jobsBefore)...), nil
	})
}

// podProblems lists pods that are not ready and pods that restarted more than their baseline, by
// pod UID, so a Deployment's new pods are checked too. A finished Job pod is left to the Jobs' own
// status, but a Job pod stuck Pending or crash-looping in place is judged here, since its Job stays
// active with no failure for `Settle` to see.
func podProblems(pods []kube.Pod, restartsBefore map[string]int) []string {
	var problems []string
	for _, p := range pods {
		if p.FinishedJob() {
			continue
		}
		if !p.Ready {
			problems = append(problems, fmt.Sprintf("pod `%s` (%s) is not ready", p.Name, p.Owner))
		}
		if n := p.Restarts - restartsBefore[p.UID]; n > 0 {
			problems = append(problems, fmt.Sprintf("pod `%s` (%s) restarted %d more time(s) after the upgrade", p.Name, p.Owner, n))
		}
	}
	sort.Strings(problems)
	return problems
}

// newlyFailed lists the Jobs in now that had not failed before, by "Job/<name>": the text after
// the name, such as a count of failed attempts, can change.
func newlyFailed(now, before []string) []string {
	had := map[string]bool{}
	for _, j := range before {
		name, _, _ := strings.Cut(j, ":")
		had[name] = true
	}
	var out []string
	for _, j := range now {
		if name, _, _ := strings.Cut(j, ":"); !had[name] {
			out = append(out, j)
		}
	}
	return out
}

// helmMessage keeps the part of a helm error that explains it, without the command line.
func helmMessage(err error) string {
	msg := err.Error()
	if i := strings.LastIndex(msg, "Error: "); i >= 0 {
		msg = msg[i+len("Error: "):]
	}
	if len(msg) > 600 {
		msg = msg[:600] + "…"
	}
	return msg
}
