package scenario

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Git-Hospital/helmbulance/internal/kube"
	"github.com/Git-Hospital/helmbulance/internal/oracle"
)

// Reinstall checks what comes back after `helm uninstall` and `helm install` with the same values,
// the way operators recover a broken release. It writes a sentinel into every volume, reinstalls,
// and compares the volumes and the release's Secrets. The dangerous case is data that survives
// while the credentials it was written with do not.
type Reinstall struct{}

const reinstallNamespace = "hb-reinstall"

func (Reinstall) Name() string { return "reinstall" }

func (Reinstall) Description() string {
	return "Uninstalls and installs again with the same values, and checks volumes and Secrets."
}

// volume is one PersistentVolumeClaim and what happened to its sentinel.
type volume struct {
	claim, uid, value string
	// state is "kept", "missing" or "replaced" after the reinstall; "deleted" when the claim went
	// away with the release, and "recreated" when the reinstall made a new claim with the same
	// name; "unwritable" when no sentinel could be written.
	state string
}

func (s Reinstall) Run(ctx context.Context, env *Env) (res Result) {
	res.Scenario = s.Name()
	const release, ns = "hb-reinstall", reinstallNamespace
	defer func() {
		// Clean up after cancellation, with the bounded cleanup context (#58).
		cleanup, cancel := cleanupContext(ctx)
		defer cancel()
		cleanUp(cleanup, env, release, ns)
	}()

	// Runs before the cleanup above, while the release still exists (#115).
	defer recordPodSecurity(ctx, env, ns, &res)

	if err := startClean(ctx, env, release, ns); err != nil {
		return inconclusive(res, "could not clear what an earlier run left", err)
	}
	mark := len(env.Runner.Transcript())
	// A first install whose `--wait` ran out with the release applied still has Secrets to compare:
	// a chart that needs something outside the cluster, such as an external database, never becomes
	// ready in a sandbox, yet its kept credentials can still be replaced by the reinstall.
	firstInstall := env.Helm.Install(ctx, release, ns, env.Chart, env.Values)
	if firstInstall != nil && !timedOutWaiting(ctx, firstInstall) {
		return inconclusive(res, "the chart did not install", firstInstall)
	}
	var repro []string
	for _, c := range env.Runner.Transcript()[mark:] {
		repro = append(repro, c.Repro)
	}

	secrets := newSecretReader(ctx, env, release, ns)
	before, err := secrets.snapshot()
	if err != nil {
		return secretsInconclusive(res, "after install", err)
	}
	volumes, err := s.writeSentinels(ctx, env, ns)
	if err != nil {
		return inconclusive(res, "could not write the sentinels", err)
	}
	// Control: read every sentinel back before anything changes, so a read path that does not work
	// cannot later look like lost data.
	if err := s.readSentinels(ctx, env, ns, volumes, false); err != nil {
		return inconclusive(res, "could not read the sentinels back before the uninstall", err)
	}
	if lost := append(claimsIn(volumes, "missing"), claimsIn(volumes, "replaced")...); len(lost) > 0 {
		return inconclusive(res, "a sentinel did not read back before the uninstall",
			fmt.Errorf("check %s: something rewrites the volume while the release runs", strings.Join(lost, ", ")))
	}

	mark = len(env.Runner.Transcript())
	if err := env.Helm.Uninstall(ctx, release, ns); err != nil {
		return inconclusive(res, "the uninstall failed", err)
	}
	secrets.readKept()
	if secrets.keptErr != nil {
		fmt.Fprintf(env.Log, "could not list the Secrets left after the uninstall: %v\n", secrets.keptErr)
	}
	secondInstall := env.Helm.Install(ctx, release, ns, env.Chart, env.Values)
	// Write a marker into each volume before the uninstall, and read it back after the reinstall. A
	// release with no volumes gets no such steps (#43 review item 6).
	repro = concat(repro, sentinelRepro(volumes, "echo marker > /pvc/marker")...)
	repro = concat(repro, transcriptRepro(env, mark)...)
	repro = concat(repro, sentinelRepro(volumes, "cat /pvc/marker")...)
	ran := firstInstall == nil
	if secondInstall != nil {
		// A `helm install --wait` that timed out still applied the release; its pods just never
		// became ready, which is exactly how a reinstall that broke the credentials behind kept data
		// shows up. Collect the evidence before the verdict, so HB-RI-001 is not hidden behind
		// INCONCLUSIVE. Other failures (a render refusal, the chart's webhook, a pull or tool error)
		// are not this case and go to installFailed.
		if timedOutWaiting(ctx, secondInstall) {
			res = s.analyze(ctx, env, res, release, ns, secrets, before, volumes, ran, true, repro)
			switch {
			case len(res.Findings) > 0:
				res.Findings[0].Evidence = append([]string{
					"The reinstall's `helm install --wait` timed out before the release was ready: " + helmMessage(secondInstall),
				}, res.Findings[0].Evidence...)
				return unreadyFirstInstall(res, firstInstall)
			case res.Verdict == Inconclusive:
				return res
			default:
				return inconclusive(res, "the reinstall did not finish, and no credential change was proven", secondInstall)
			}
		}
		return unreadyFirstInstall(s.installFailed(ctx, res, secondInstall, repro), firstInstall)
	}
	return unreadyFirstInstall(s.analyze(ctx, env, res, release, ns, secrets, before, volumes, ran, false, repro), firstInstall)
}

// unreadyFirstInstall qualifies a result whose first install was applied but never became ready.
// Findings stand, with the timeout as context. Without one the run proves nothing, since the
// release never ran: that includes a reinstall that refuses at render time (#43 review item 7).
// What the run saw stays in the summary.
func unreadyFirstInstall(res Result, firstInstall error) Result {
	if firstInstall == nil {
		return res
	}
	switch {
	case len(res.Findings) > 0:
		res.Findings[0].Evidence = append([]string{
			"The first `helm install --wait` ran out before the release was ready; the release was applied all the same: " + helmMessage(firstInstall),
		}, res.Findings[0].Evidence...)
		return res
	case res.Verdict == Inconclusive:
		return res
	default:
		seen := res.Summary
		res = inconclusive(res, "the release never became ready, and no change to its kept Secrets was proven", firstInstall)
		res.Summary = withNotes(res.Summary, note("seen all the same", []string{seen}))
		return res
	}
}

// unobservedCredentials drops HB-RI-001 when the first install never became ready. HB-RI-001 says
// data written with the old credentials now meets new ones, but a release that never ran wrote
// nothing with them; only Helmbulance's sentinel was there (#43 review item 2). It returns the
// changes HB-RI-001 covered, so they can still be checked as kept Secrets (HB-RI-004, which needs no
// running reader) and are otherwise named in the summary. HB-RI-002 stays: the sentinel is ours, so
// a lost one is seen.
func unobservedCredentials(findings []Finding, changes, unrelated, certs []oracle.Change) ([]Finding, []oracle.Change) {
	rest := slices.DeleteFunc(slices.Clone(findings), func(f Finding) bool { return f.ID == "HB-RI-001" })
	if len(rest) == len(findings) {
		return findings, nil
	}
	return rest, withoutRefs(changes, append(slices.Clone(unrelated), certs...))
}

// analyze compares the release's Secrets and the volume sentinels after the reinstall and builds the
// verdict. It runs after a clean reinstall and, for the evidence it can still gather, after a
// `--wait` timeout, since the release is applied in both. ran is false when the first install never
// became ready.
func (s Reinstall) analyze(ctx context.Context, env *Env, res Result, release, ns string,
	secrets *secretReader, before oracle.SecretSnapshot, volumes []volume, ran, timedOut bool, repro []string) Result {
	after, err := secrets.snapshot()
	if err != nil {
		return secretsInconclusive(res, "after the reinstall", err)
	}
	if err := s.readSentinels(ctx, env, ns, volumes, true); err != nil {
		return inconclusive(res, "could not read the sentinels", err)
	}

	consumers, consumersErr := env.Kube.SecretConsumers(ctx, ns)
	if consumersErr != nil {
		fmt.Fprintf(env.Log, "could not map Secret consumers: %v\n", consumersErr)
	}
	stateful, statefulErr := env.Kube.StatefulWorkloads(ctx, ns)
	if statefulErr != nil {
		fmt.Fprintf(env.Log, "could not find stateful workloads: %v\n", statefulErr)
	}
	statefulKnown := statefulErr == nil
	changes, added := splitAdded(oracle.Diff(before, after))
	changes, rotated := splitExpected(changes, env.ExpectedRotation)
	// A claim that could not be written to leaves it unknown whether it kept old data. An unbound
	// claim was never mounted, so it holds none and needs no such check (review item 5).
	if unwritable := claimsIn(volumes, "unwritable"); len(unwritable) > 0 && len(changes) > 0 {
		return inconclusive(res, "Secrets changed, and no sentinel could be written to "+strings.Join(unwritable, ", "),
			fmt.Errorf("without one it is unknown whether those volumes kept data written with the old values"))
	}
	var keptClaims []string
	for _, v := range volumes {
		if v.state == "kept" {
			keptClaims = append(keptClaims, v.claim)
		}
	}
	claimUsers, claimUsersErr := env.Kube.ClaimUsers(ctx, ns, keptClaims)
	if claimUsersErr != nil {
		fmt.Fprintf(env.Log, "could not map claims to workloads: %v\n", claimUsersErr)
	}
	// If a kept volume's readers could not be mapped while Secrets changed, relatedness is unknown,
	// so the result is INCONCLUSIVE, not a PASS that never checked (review item 2).
	if (consumersErr != nil || claimUsersErr != nil) && len(keptClaims) > 0 && len(changes) > 0 {
		return inconclusive(res, "could not tell which kept volumes read the changed Secrets",
			fmt.Errorf("mapping Secret readers or claim users failed, so a credential change next to kept data cannot be ruled in or out"))
	}

	var unrelated, certs, unobserved []oracle.Change
	res.Findings, unrelated, certs = reinstallFindings(volumes, changes, consumers, stateful, statefulKnown, claimUsers, repro)
	if !ran {
		res.Findings, unobserved = unobservedCredentials(res.Findings, changes, unrelated, certs)
	} else if !timedOut {
		// A reinstall whose --wait timed out already showed the release failing. After a clean
		// one, the workloads are watched: a lockout shows as pods that stop being ready or restart
		// (#53).
		for i := range res.Findings {
			if res.Findings[i].ID == "HB-RI-001" {
				observeLockout(ctx, env, ns, &res.Findings[i])
			}
		}
	}
	kept := secrets.kept
	if f, ok := keptSecretReplaced(append(slices.Clone(unrelated), unobserved...), kept, consumers, stateful, statefulKnown, repro); ok {
		res.Findings = append(res.Findings, f)
		unrelated = slices.DeleteFunc(unrelated, func(c oracle.Change) bool { return kept[secretOf(c)] })
		unobserved = slices.DeleteFunc(unobserved, func(c oracle.Change) bool { return kept[secretOf(c)] })
	}
	// Without the list of Secrets left after the uninstall, a changed one might have been kept, and
	// HB-RI-004 was never checked: that is not a PASS (#43 review item 3).
	var unchecked []oracle.Change
	if secrets.keptErr != nil {
		for _, c := range append(slices.Clone(unrelated), unobserved...) {
			if keyClass(c) != oracle.ClassTLS {
				unchecked = append(unchecked, c)
			}
		}
		if len(unchecked) > 0 && len(res.Findings) == 0 {
			return inconclusive(res, "could not tell which Secrets outlived the uninstall", secrets.keptErr)
		}
	}
	if len(keptClaims) == 0 {
		unrelated = nil // the summary already says new Secrets are expected
	}

	if len(res.Findings) > 0 {
		res.Verdict = Fail
		res.Summary = fmt.Sprintf("%d problem(s) after uninstall and install", len(res.Findings))
	} else {
		res.Verdict = Pass
		res.Summary = reinstallPassSummary(volumes, changes, !noKeys(before, after))
	}
	res.Summary = withNotes(res.Summary,
		note("keys added by the reinstall, not a finding", describe(added, consumers)),
		note("certificates reissued, read by a workload that kept data, not a finding", describe(certs, consumers)),
		note("changed, but read by no workload whose volume kept its data", describe(unrelated, consumers)),
		note("changed next to a volume that kept its data, but the release never became ready, so nothing was written with the old values (not HB-RI-001)", describe(unobserved, consumers)),
		note("not checked as kept Secrets, since the Secrets left after the uninstall could not be listed", describe(unchecked, consumers)),
		note("rotated as expected (--expected-rotation)", describe(rotated, consumers)),
		note("no sentinel could be written to", claimsIn(volumes, "unwritable")),
		note("not bound, so not checked", claimsIn(volumes, "unbound")),
		secrets.notComparedNote())
	return res
}

// keptSecretReplaced reports the changes to Secrets that outlived `helm uninstall` because they carry
// helm.sh/resource-policy: keep, plain or as a hook, and that the next install replaced.
// The chart keeps them so whatever was set up with them works again after a reinstall: an external
// database, a client, a value the operator edited in. Reissued certificates are left out, as in
// HB-RI-001. Changes HB-RI-001 already reports are not passed in.
func keptSecretReplaced(changes []oracle.Change, survivors map[string]bool, consumers map[string][]string,
	stateful map[string]bool, statefulKnown bool, repro []string) (Finding, bool) {
	var replaced []oracle.Change
	var kept []string
	for _, c := range changes {
		if !survivors[secretOf(c)] || keyClass(c) == oracle.ClassTLS {
			continue
		}
		replaced = append(replaced, c)
		if name := "`" + secretOf(c) + "`"; !slices.Contains(kept, name) {
			kept = append(kept, name)
		}
	}
	if len(replaced) == 0 {
		return Finding{}, false
	}
	return Finding{
		ID:       "HB-RI-004",
		Title:    "A Secret that outlives `helm uninstall` is replaced by the next install",
		Severity: worstSeverity(replaced, consumers, stateful, statefulKnown),
		Evidence: append([]string{"Still there after the uninstall: " + strings.Join(kept, ", ") + "."}, describe(replaced, consumers)...),
		Impact: "The chart keeps this Secret on uninstall, so whatever was set up with it expects it " +
			"back: an external database, a client, or credentials the operator edited in. The next " +
			"install wrote new values over it (seen on the cluster). Anything still holding the old " +
			"values no longer matches; the run does not check whether a reader then fails, since " +
			"what it talks to is often outside the release.",
		Fix: "Reuse the kept values with `lookup` when the Secret exists. A pre-install hook is " +
			"deleted and created again on every install, so it needs this too. Or let users pass an " +
			"existing Secret.",
		Reproduce: repro,
	}, true
}

// secretOf is the Secret a change refers to.
func secretOf(c oracle.Change) string {
	secret, _, _ := strings.Cut(c.Ref, "/")
	return secret
}

// writeSentinels writes a fresh sentinel into every PersistentVolumeClaim in ns.
func (Reinstall) writeSentinels(ctx context.Context, env *Env, ns string) ([]volume, error) {
	claims, err := env.Kube.PVCs(ctx, ns)
	if err != nil {
		return nil, err
	}
	var volumes []volume
	for i, claim := range claims {
		if claim.Phase != "Bound" {
			// Mounting an unbound claim would bind it: the check would change what it measures.
			volumes = append(volumes, volume{claim: claim.Name, uid: claim.UID, state: "unbound"})
			continue
		}
		value, err := newSentinel()
		if err != nil {
			return nil, err
		}
		out, err := env.Kube.RunWithPVC(ctx, ns, sentinelPod("w", i), sentinelImage, claim.Name,
			writeSentinelScript(value), sentinelTimeout)
		if err != nil {
			return nil, err
		}
		v := volume{claim: claim.Name, uid: claim.UID, value: value}
		if strings.TrimSpace(out) != "written" {
			v.state = "unwritable"
		}
		volumes = append(volumes, v)
	}
	return volumes, nil
}

// readSentinels sets each written volume's state from what its sentinel reads back; remove deletes
// the sentinel after reading it.
func (Reinstall) readSentinels(ctx context.Context, env *Env, ns string, volumes []volume, remove bool) error {
	claims, err := env.Kube.PVCs(ctx, ns)
	if err != nil {
		return err
	}
	uids := map[string]string{}
	for _, c := range claims {
		uids[c.Name] = c.UID
	}
	for i := range volumes {
		v := &volumes[i]
		uid, present := uids[v.claim]
		switch {
		case v.state == "unwritable" || v.state == "unbound":
			continue
		case !present:
			v.state = "deleted"
			continue
		case uid != v.uid:
			// helm uninstall deleted the claim and the reinstall made a new, empty one.
			v.state = "recreated"
			continue
		}
		out, err := env.Kube.RunWithPVC(ctx, ns, sentinelPod("r", i), sentinelImage, v.claim,
			readSentinelScript(remove), sentinelTimeout)
		if err != nil {
			return err
		}
		v.state = sentinelState(out, v.value)
	}
	return nil
}

// installFailed is the result when the second install fails.
//   - The chart refusing at render time (`fail`, `required`) is safe behaviour, a PASS (D4): it may
//     be asking for an existingSecret, which is what HB-RI-001's fix recommends.
//   - An error IsEnvironmentError gives to the run (a timeout, a killed helm, a pull error, the
//     cluster or chart host not answering) is INCONCLUSIVE. A failing call to the chart's own
//     webhook is the chart's fault, though, whatever words it carries.
//   - Anything else is a release that cannot be recreated.
func (Reinstall) installFailed(ctx context.Context, res Result, err error, repro []string) Result {
	if RefusedAtRender(ctx, err) {
		res.Verdict = Pass
		res.Summary = "refuses safely on reinstall: " + helmMessage(err)
		return res
	}
	if IsEnvironmentError(ctx, err) {
		return inconclusive(res, "the reinstall did not finish", err)
	}
	res.Verdict = Fail
	res.Summary = "the release does not install again after an uninstall"
	res.Findings = []Finding{{
		ID:       "HB-RI-003",
		Title:    "The release does not install again after `helm uninstall`",
		Severity: "high",
		Evidence: []string{"The second `helm install` failed: " + helmMessage(err)},
		Impact: "Reinstalling is the usual way out of a broken release. Here it fails, often because " +
			"something kept from the first install (a Secret with `helm.sh/resource-policy: keep`, a " +
			"cluster-scoped object) conflicts with the new one.",
		Fix: "Make kept objects adoptable by the same release (keep Helm's ownership labels and " +
			"annotations), or document the manual cleanup before a reinstall.",
		Reproduce: repro,
	}}
	return res
}

// reinstallFindings turns the volumes and the Secret changes into findings. A changed key matters
// only when a workload that mounts a volume which kept its data reads it; the other changes are
// returned apart, to be named in the summary.
func reinstallFindings(volumes []volume, changes []oracle.Change, consumers map[string][]string,
	stateful map[string]bool, statefulKnown bool, claimUsers map[string][]string, repro []string) (findings []Finding, unrelated, certs []oracle.Change) {
	keepers := map[string]bool{}
	var kept []string
	for _, v := range volumes {
		if v.state != "kept" {
			continue
		}
		line := "`" + v.claim + "`"
		if users := claimUsers[v.claim]; len(users) > 0 {
			line += " (mounted by " + strings.Join(users, ", ") + ")"
		}
		kept = append(kept, line)
		for _, w := range claimUsers[v.claim] {
			keepers[w] = true
		}
	}
	var related []oracle.Change
	for _, c := range changes {
		reads := false
		for _, w := range readers(c, consumers) {
			reads = reads || keepers[w]
		}
		switch {
		case !reads:
			unrelated = append(unrelated, c)
		case keyClass(c) == oracle.ClassTLS:
			// A reissued certificate a keeper reads does not lock it out of its kept data; it is a
			// rotation, not a credential mismatch, so it is named in a note, not reported (item 3).
			certs = append(certs, c)
		default:
			related = append(related, c)
		}
	}
	if len(related) > 0 {
		changes := related
		evidence := []string{"Volumes that kept their data: " + strings.Join(kept, ", ") + "."}
		findings = append(findings, Finding{
			ID:       "HB-RI-001",
			Title:    "Data survives a reinstall, but the credentials it was written with do not",
			Severity: worstSeverity(changes, consumers, stateful, statefulKnown),
			Evidence: append(evidence, describe(changes, consumers)...),
			Impact: "After `helm uninstall` and `helm install` the volumes still hold the old data, " +
				"but the chart generated new credentials. A database initialised with the old " +
				"password refuses the new one, and data encrypted with an old key cannot be read.",
			Fix: "Keep generated credentials across a reinstall: add `helm.sh/resource-policy: keep` " +
				"to the Secret and reuse its value with `lookup`, or require an existingSecret for " +
				"anything a volume depends on.",
			Reproduce: repro,
		})
	}
	if lost := append(claimsIn(volumes, "missing"), claimsIn(volumes, "replaced")...); len(lost) > 0 {
		findings = append(findings, Finding{
			ID:       "HB-RI-002",
			Title:    "A volume that survives the reinstall comes back without its data",
			Severity: "medium",
			Evidence: []string{"The sentinel written before the uninstall is gone from: " + strings.Join(lost, ", ") + "."},
			Impact: "The claim was kept, so users expect their data back, but something emptied or " +
				"replaced it during the reinstall, such as an init container or a job that formats it.",
			Fix:       "Only initialise a volume that is empty, and never on an install that finds existing data.",
			Reproduce: repro,
		})
	}
	return findings, unrelated, certs
}

// observeLockout watches the release after a clean reinstall and adds what it saw to an HB-RI-001.
// The D5 severity stays even when nothing failed: readiness probes may never attempt a login,
// so a healthy PostgreSQL pod does not show whether clients can use the new credential (#53).
func observeLockout(ctx context.Context, env *Env, ns string, f *Finding) {
	pods, err := env.Kube.Pods(ctx, ns)
	var problems []string
	if err == nil {
		problems, err = unhealthyAfter(ctx, env, ns, nil, pods, nil)
	}
	switch {
	case err != nil:
		f.Evidence = append(f.Evidence, "The workloads could not be watched after the reinstall, so whether they failed is unknown: "+err.Error())
	case len(problems) > 0:
		f.Evidence = append(f.Evidence, append([]string{"After the reinstall:"}, problems...)...)
	default:
		f.Title = "Data survives a reinstall with new credentials, but no workload failed in the sandbox"
		f.Evidence = append(f.Evidence, "Not observed: after the reinstall every pod was ready and none restarted while Helmbulance watched. A readiness probe often does not log in, so this does not prove the new credential works.")
		f.Impact = "The volumes still hold the old data and the chart generated new credentials. Nothing " +
			"failed here, so the app may set the credential again at every start (Redis or Valkey with " +
			"requirepass), or the sandbox did not exercise it. A store that keeps the password it was " +
			"initialised with, such as PostgreSQL or MySQL, refuses the new one."
	}
}

// reinstallPassSummary says what was checked, including volumes deleted with the release, which
// depend on the StorageClass and the chart and are not a finding on their own.
func reinstallPassSummary(volumes []volume, changes []oracle.Change, compared bool) string {
	summary := "Secrets came back unchanged after uninstall and install"
	if !compared {
		// No key was read before or after, so nothing came back unchanged (#59).
		summary = noSecretsTested
	}
	switch {
	case len(volumes) == 0 && len(changes) > 0:
		return "the release has no volumes, so new Secrets after a reinstall lose nothing"
	case len(changes) > 0 && len(claimsIn(volumes, "kept")) > 0:
		// The notes say why each change is not a finding (#59, item 2).
		summary = "some Secrets changed, and none of the changes is a finding"
	case len(changes) > 0:
		summary = "no volume kept its data, so new Secrets are expected"
	}
	if kept := claimsIn(volumes, "kept"); len(kept) > 0 {
		summary += fmt.Sprintf("; %d volume(s) kept their data", len(kept))
	}
	if deleted := append(claimsIn(volumes, "deleted"), claimsIn(volumes, "recreated")...); len(deleted) > 0 {
		summary += "; deleted with the release (depends on the StorageClass reclaim policy): " + strings.Join(deleted, ", ")
	}
	if len(volumes) == 0 {
		summary += "; the release has no volumes"
	}
	return summary
}

func claimsIn(volumes []volume, state string) []string {
	var claims []string
	for _, v := range volumes {
		if v.state == state {
			claims = append(claims, "`"+v.claim+"`")
		}
	}
	return claims
}

// transcriptRepro returns the reproduction lines of the commands run since mark.
func transcriptRepro(env *Env, mark int) []string {
	var lines []string
	for _, c := range env.Runner.Transcript()[mark:] {
		lines = append(lines, c.Repro)
	}
	return lines
}

// sentinelRepro returns the reproduction steps for a sentinel: for each volume, the pod the scenario
// runs, mounting its claim. Every line is a command on its own: an interactive zsh, the default shell
// on macOS, runs a "# note" line as a command and fails on it. --attach and not -i, which would
// read the lines pasted after it.
func sentinelRepro(volumes []volume, cmd string) []string {
	var lines []string
	for _, v := range volumes {
		if v.state == "unwritable" || v.state == "unbound" {
			continue // the scenario wrote none there either
		}
		overrides, err := kube.PVCPodOverrides("marker", sentinelImage, v.claim, cmd)
		if err != nil {
			return nil // a map of strings always encodes
		}
		lines = append(lines, `kubectl -n `+reinstallNamespace+` run marker --rm --attach --restart Never --image `+sentinelImage+` --overrides '`+overrides+`'`)
	}
	return lines
}
