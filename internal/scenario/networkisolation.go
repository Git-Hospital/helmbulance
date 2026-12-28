package scenario

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/Git-Hospital/helmbulance/internal/execx"
	"github.com/Git-Hospital/helmbulance/internal/kube"
)

const networkIsolationNamespace = "hb-isolation"

// listenersTimeout bounds reading one pod's socket tables: the ephemeral container's image is
// small and usually on the node already.
const listenersTimeout = 2 * time.Minute

// NetworkIsolation installs the chart and tries every TCP port its pods listen on from a pod in
// another namespace (#182).
//
// Treatment: the release with the NetworkPolicies it ships. A bundled datastore's port that opens
// is HB-NI-001, and a port no Service exposes that opens is HB-NI-002 (isolationFindings). Control:
// the ports that stayed closed, tried again with the policies deleted. One that opens then was
// closed by a policy that selects its pod, and is reachable when none does; one that does not open
// was not closed by any, so a PASS does not credit the policies with it, and there is no PASS when
// it would be a finding if open. The CNI canary runs first, since a cluster that does not enforce NetworkPolicy
// shows nothing about the chart's.
type NetworkIsolation struct{}

func (NetworkIsolation) Name() string { return "network-isolation" }

func (NetworkIsolation) Description() string {
	return "Tries every TCP port the pods listen on from another namespace, and finds bundled datastores and unexposed ports that are open to it."
}

func (s NetworkIsolation) Run(ctx context.Context, env *Env) (res Result) {
	res.Scenario = s.Name()
	const release, ns = "hb-isolation", networkIsolationNamespace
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
	enforced, err := env.Kube.EnforcesNetworkPolicy(ctx, busyboxImage)
	if err != nil {
		return inconclusive(res, "could not tell whether the cluster enforces NetworkPolicy", err)
	}
	if !enforced {
		res.Verdict = Inconclusive
		res.Summary = "the cluster does not enforce NetworkPolicy: a deny-all policy blocked nothing, so the chart's policies cannot be judged here"
		return res
	}

	mark := len(env.Runner.Transcript())
	if err := install(ctx, env, s.Name(), release, ns, env.Chart); err != nil {
		return inconclusive(res, "the chart did not install"+installWaiting(ctx, env, ns, err), err)
	}
	repro := isolationRepro(execx.ReproLine(env.Runner.Transcript()[mark].Line), ns)

	// An app without a readiness probe can open its ports some time after helm --wait returned.
	// What is still not ready then may listen later, so a PASS cannot speak for it.
	unseen, err := Settle(ctx, func() ([]string, error) {
		pods, err := env.Kube.Pods(ctx, ns)
		if err != nil {
			return nil, fmt.Errorf("could not read pods: %w", err)
		}
		var problems []string
		for _, p := range pods {
			if !p.Ready && !p.FinishedJob() {
				problems = append(problems, fmt.Sprintf("pod `%s` is not ready", p.Name))
			}
		}
		return problems, nil
	})
	if err != nil {
		return inconclusive(res, "the workloads were not checked until they settled", err)
	}
	view, err := env.Kube.ReadNetworkView(ctx, ns)
	if err != nil {
		return inconclusive(res, "could not read the pods, Services and NetworkPolicies", err)
	}

	var hostNetwork []string
	for _, pod := range view.HostNetwork {
		hostNetwork = append(hostNetwork, "`"+pod.Name+"`")
	}
	onNode := note("not checked, since they use the node's network", hostNetwork)

	var probes []isolationProbe
	for _, pod := range view.Pods {
		listeners, err := env.Kube.Listeners(ctx, ns, pod.Name, busyboxImage, listenersTimeout)
		if ctx.Err() != nil {
			return inconclusive(res, "interrupted while reading the listening ports", ctx.Err())
		}
		if err != nil {
			fmt.Fprintf(env.Log, "could not read the listening ports of pod %s: %v\n", pod.Name, err)
			unseen = append(unseen, fmt.Sprintf("the listening ports of pod `%s` could not be read", pod.Name))
			continue
		}
		probes = append(probes, isolationProbes(view, pod, listeners)...)
	}
	if len(probes) == 0 {
		if len(unseen) > 0 {
			return notAllSeen(res, unseen)
		}
		res.Verdict = Skipped
		res.Summary = withNotes("no pod with a network of its own listens on a TCP port that other pods could reach", onNode)
		return res
	}

	open, err := env.Kube.Reachable(ctx, busyboxImage, targetsOf(probes))
	if err != nil {
		return inconclusive(res, "could not try the ports from another namespace", err)
	}
	for i := range probes {
		probes[i].Reachable = probes[i].opened(open)
	}
	blocked, neverOpen, controlErr := isolationControl(ctx, env, ns, view, probes)

	reached := 0
	var sockets []isolatedSocket
	for _, p := range probes {
		sockets = append(sockets, p.isolatedSocket)
		if p.Reachable {
			reached++
		}
	}
	app := shipsApp(view)
	findings, notes := isolationFindings(sockets, app)
	for i := range findings {
		findings[i].Reproduce = repro
	}
	res.Findings = findings

	var stayedClosed, unproven []string
	for _, s := range neverOpen {
		name := fmt.Sprintf("`%s` port %d", s.Pod, s.Port)
		stayedClosed = append(stayedClosed, name)
		if defectIfOpen(sockets, app, s) {
			unproven = append(unproven, name)
		}
	}
	notes = append(notes, note("closed even without the chart's NetworkPolicies, so not credited to them", stayedClosed))

	switch {
	case len(findings) > 0:
		res.Verdict = Fail
		res.Summary = fmt.Sprintf("%d of %d listening port(s) are open to other namespaces, some of which should not be", reached, len(sockets))
		if controlErr != nil {
			notes = append(notes, "the closed ports were not tried without the policies: "+controlErr.Error())
		}
		notes = append(notes, note("not checked", unseen))
	case controlErr != nil:
		return inconclusive(res, "could not try the closed ports without the chart's NetworkPolicies", controlErr)
	case reached == 0 && blocked == 0:
		// Nothing ever opened, so the probe itself was never seen to work against this release.
		res.Verdict = Inconclusive
		res.Summary = fmt.Sprintf("none of the %d listening port(s) opened to another namespace, with or without the chart's NetworkPolicies, so nothing shows what keeps them closed", len(sockets))
		res.Summary = withNotes(res.Summary, note("not checked", unseen), onNode)
		return res
	case len(unseen) > 0:
		return notAllSeen(res, unseen)
	case len(unproven) > 0:
		// Closed for a reason the run did not see, such as a pod that crashed after it settled: open,
		// each would be a finding, so a PASS would vouch for what was never tested.
		res.Verdict = Inconclusive
		res.Summary = withNotes("some ports that should not be open stayed closed without a NetworkPolicy to close them, so nothing shows that other namespaces are kept out: "+strings.Join(unproven, ", "), onNode)
		return res
	default:
		res.Verdict = Pass
		res.Summary = fmt.Sprintf("another namespace reaches %d of %d listening port(s), none of them a bundled datastore or a port no Service exposes", reached, len(sockets))
		if blocked > 0 {
			res.Summary += fmt.Sprintf("; the chart's NetworkPolicies close %d", blocked)
		}
	}
	res.Summary = withNotes(res.Summary, append(notes, onNode)...)
	return res
}

// isolationProbe is one listening port of one pod, with the addresses to try it at.
type isolationProbe struct {
	isolatedSocket
	targets []netip.AddrPort
}

func (p isolationProbe) opened(open map[netip.AddrPort]bool) bool {
	return slices.ContainsFunc(p.targets, func(t netip.AddrPort) bool { return open[t] })
}

// isolationProbes turns a pod's listeners into one probe per port, at the pod addresses the
// listeners accept connections on. A port bound only to loopback gives none.
func isolationProbes(view kube.NetworkView, pod kube.NetPod, listeners []kube.Listener) []isolationProbe {
	var probes []isolationProbe
	for _, l := range listeners {
		i := slices.IndexFunc(probes, func(p isolationProbe) bool { return p.Port == l.Port })
		for _, ip := range pod.IPs {
			if !listensAt(l, ip) {
				continue
			}
			if i < 0 {
				i = len(probes)
				probes = append(probes, isolationProbe{isolatedSocket: isolatedSocket{Pod: pod.Name, Workload: pod.Workload,
					Images: pod.Images, Port: l.Port, Policies: view.Selecting(pod.Labels)}})
			}
			p := &probes[i]
			t := netip.AddrPortFrom(ip, l.Port)
			if slices.Contains(p.targets, t) {
				continue
			}
			p.targets = append(p.targets, t)
			for _, s := range view.ServicesAt(t) {
				if !slices.Contains(p.Services, s) {
					p.Services = append(p.Services, s)
				}
			}
		}
	}
	return probes
}

// listensAt reports whether a connection to ip can arrive at l. A socket on :: also takes IPv4
// unless it is IPv6-only, which the socket table does not say; it is tried, and stays closed then.
func listensAt(l kube.Listener, ip netip.Addr) bool {
	if l.Addr.IsUnspecified() {
		return l.Addr.Is6() || ip.Is4()
	}
	return l.Addr == ip
}

func targetsOf(probes []isolationProbe) []netip.AddrPort {
	var targets []netip.AddrPort
	for _, p := range probes {
		targets = append(targets, p.targets...)
	}
	return targets
}

// isolationControl tries the closed ports again without the namespace's NetworkPolicies. It counts
// those that open now and that a policy had closed, and returns those that stay closed. A port that
// opens now though no policy selects its pod was closed for a moment only, by a restarting container
// say: nothing keeps other namespaces out, so it is marked reachable and judged like the rest. With
// no policy in the namespace there is nothing to take away, and none was closed by one. It runs
// last: the policies are not put back, since the release is removed next.
func isolationControl(ctx context.Context, env *Env, ns string, view kube.NetworkView, probes []isolationProbe) (blocked int, neverOpen []isolatedSocket, err error) {
	var closed []*isolationProbe
	var targets []netip.AddrPort
	for i := range probes {
		if p := &probes[i]; !p.Reachable {
			closed = append(closed, p)
			targets = append(targets, p.targets...)
		}
	}
	open := map[netip.AddrPort]bool{}
	if len(closed) > 0 && len(view.Policies) > 0 {
		if err := env.Kube.DeleteNetworkPolicies(ctx, ns); err != nil {
			return 0, nil, err
		}
		if open, err = env.Kube.Reachable(ctx, busyboxImage, targets); err != nil {
			return 0, nil, err
		}
	}
	for _, p := range closed {
		switch {
		case !p.opened(open):
			neverOpen = append(neverOpen, p.isolatedSocket)
		case len(p.Policies) > 0:
			blocked++
		default:
			p.Reachable = true
		}
	}
	return blocked, neverOpen, nil
}

// defectIfOpen reports whether s, one of sockets, would be a finding if another namespace reached it.
func defectIfOpen(sockets []isolatedSocket, app bool, s isolatedSocket) bool {
	trial := slices.Clone(sockets)
	for i := range trial {
		trial[i].Reachable = trial[i].Pod == s.Pod && trial[i].Port == s.Port
	}
	findings, _ := isolationFindings(trial, app)
	return len(findings) > 0
}

// notAllSeen is the result when nothing wrong was found but part of the release was not checked.
func notAllSeen(res Result, unseen []string) Result {
	res.Verdict = Inconclusive
	res.Summary = "not every pod's listening ports were checked: " + strings.Join(unseen, ", ")
	return res
}

// isolationRepro is the install that ran, and the probe as one command: the scenario's own runs in
// a namespace of its own and tries many ports at once.
func isolationRepro(installLine, ns string) []string {
	return []string{
		installLine,
		"kubectl --kubeconfig $KUBECONFIG --namespace " + ns + " get pods -o wide",
		"POD_IP= PORT= # from the pod list and the evidence",
		"kubectl --kubeconfig $KUBECONFIG --namespace default run hb-probe --rm --attach --restart Never --image " + busyboxImage +
			` --command -- sh -c "if nc -w 2 $POD_IP $PORT </dev/null; then echo open; else echo closed; fi"`,
	}
}
