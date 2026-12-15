package scenario

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Git-Hospital/helmbulance/internal/kube"
)

// timedOutWaiting reports whether a helm command failed because `--wait` timed out with the
// release applied, as opposed to a cancelled run, a helm call stopped at our own deadline (helm may
// not have applied anything yet), the chart's own webhook, or a pull or tool error. Only then is it
// worth reading the release's pods for what kept it from being ready.
func timedOutWaiting(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "failed calling webhook") {
		return false
	}
	// A pre-install or pre-upgrade hook that failed or timed out ends before the manifest is applied,
	// with the same waiter's words: Helm 4 wraps it as "failed pre-install: resource Job/ns/x not
	// ready. status: Failed" (#43 review item 5).
	if strings.Contains(msg, "failed pre-install") || strings.Contains(msg, "failed pre-upgrade") {
		return false
	}
	// Helm 4's kstatus wait stops as soon as a resource reports Failed, such as a pod that exited,
	// without waiting out the timeout; the release is applied all the same.
	return strings.Contains(msg, "timed out waiting for the condition") ||
		strings.Contains(msg, "context deadline exceeded") ||
		strings.Contains(msg, "not ready. status: failed")
}

// TimedOutWaiting is timedOutWaiting for matrix, which reads the release after an install's
// `--wait` timeout as chart-upgrade does (#49).
func TimedOutWaiting(ctx context.Context, err error) bool { return timedOutWaiting(ctx, err) }

// StartFailures lists the containers of a release installed just now that crash or cannot start.
// Every pod is new and has no count from before, so restarts alone do not count: a container that
// is only slow, or still pulling its image, is not listed. A startFailures waiting reason counts,
// and so does a container that ended with an error more than once (repeatCrashes): between two
// crashes it is starting or running, not CrashLoopBackOff, and a read at that moment would miss it
// (matrix-crashes-on-1-37 under Helm 4 on 10 December: "running, 4 restart(s), last run Error
// (exit 1)" at all three reads, #169).
func StartFailures(containers []kube.Container) []string {
	crashed := crashedSince(containers, nil, nil, false)
	for _, c := range containers {
		if !startFailures[c.Waiting] && c.Restarts >= repeatCrashes && c.LastReason != "" && c.LastExit != 0 {
			crashed = append(crashed, describeContainer(c))
		}
	}
	return crashed
}

// repeatCrashes is how many restarts, the last one after an error, make a new container one that
// crashes rather than one that failed once on its first start, as an app waiting for its database
// does.
const repeatCrashes = 2

// startFailures are waiting reasons that come from the pod spec the chart renders, not from the
// cluster: the container crashed, or its command, config or image name cannot work. Image pulls
// (ErrImagePull, ImagePullBackOff) are left out: a registry or network can cause those.
var startFailures = map[string]bool{
	"CrashLoopBackOff":           true,
	"CreateContainerConfigError": true,
	"CreateContainerError":       true,
	"RunContainerError":          true,
	"InvalidImageName":           true,
}

// crashedSince lists the containers that crashed or could not start since before the upgrade.
//   - A container of a new pod counts if it waits with a startFailures reason, or if it restarted
//     more often than the same container (by name, init containers apart) did in any pod of its
//     workload before the upgrade. A container that crashes once on its first start in both
//     versions is the app's startup, as in unhealthyAfter's floor. Without the containers from
//     before (beforeKnown false) there is no such count, so only the waiting reason counts.
//   - A container of a pod from before counts only if that pod was Ready then and the container
//     was not already failing, and only for restarts beyond its own count then (matched by pod
//     UID and container name, init containers apart). So an init container that restarted while
//     v1 started, or a crash loop v1 already had, is not blamed on the upgrade. Without the
//     containers from before, pods from before are left out.
func crashedSince(containers, beforeContainers []kube.Container, beforePods []kube.Pod, beforeKnown bool) []string {
	key := func(c kube.Container) string { return fmt.Sprintf("%s/%t/%s", c.PodUID, c.Init, c.Name) }
	floorKey := func(c kube.Container) string { return fmt.Sprintf("%s/%t/%s", workload(c.Owner), c.Init, c.Name) }
	was, floor := map[string]kube.Container{}, map[string]int{}
	for _, c := range beforeContainers {
		was[key(c)] = c
		floor[floorKey(c)] = max(floor[floorKey(c)], c.Restarts)
	}
	old, ready := map[string]bool{}, map[string]bool{}
	for _, p := range beforePods {
		old[p.UID], ready[p.UID] = true, p.Ready
	}
	var crashed []string
	for _, c := range containers {
		if !old[c.PodUID] {
			if startFailures[c.Waiting] || beforeKnown && c.Restarts > floor[floorKey(c)] {
				crashed = append(crashed, describeContainer(c))
			}
			continue
		}
		b, had := was[key(c)]
		if !beforeKnown || !ready[c.PodUID] || had && startFailures[b.Waiting] {
			continue
		}
		if c.Restarts > b.Restarts || startFailures[c.Waiting] {
			crashed = append(crashed, describeContainer(c))
		}
	}
	return crashed
}

// describeContainer is one line of evidence: which container, why it waits, how its last run ended.
func describeContainer(c kube.Container) string {
	kind := "container"
	if c.Init {
		kind = "init container"
	}
	var state []string
	if c.Waiting != "" {
		state = append(state, c.Waiting)
	}
	if c.LastReason != "" {
		state = append(state, fmt.Sprintf("last run %s (exit %d)", c.LastReason, c.LastExit))
	}
	if c.Restarts > 0 {
		state = append(state, fmt.Sprintf("%d restart(s)", c.Restarts))
	}
	return fmt.Sprintf("pod `%s` (%s), %s `%s`: %s", c.Pod, c.Owner, kind, c.Name, strings.Join(state, ", "))
}

// crashesAfterTimeout reads the release's containers after a `--wait` timeout and lists the ones
// that crashed since before. An error reading them is logged and lists nothing, so the result
// stays INCONCLUSIVE.
func crashesAfterTimeout(ctx context.Context, env *Env, ns string, beforePods []kube.Pod, beforeContainers []kube.Container, beforeKnown bool) []string {
	return ReadCrashes(ctx, env.Kube, ns, env.Log, func(containers []kube.Container) []string {
		return crashedSince(containers, beforeContainers, beforePods, beforeKnown)
	})
}

// A crash-looping container waits as CrashLoopBackOff for most of its back-off, but between two
// runs it is starting, running or just ended, and a read at that moment lists nothing: the timeout
// stays INCONCLUSIVE though the container crashes (matrix-crashes-on-1-37 on Helm 4). So the
// containers are read again, crashReadGap apart, up to crashReads times, until one is listed.
var (
	crashReads   = 3
	crashReadGap = 3 * time.Second
)

// ReadCrashes reads the containers of ns after a `--wait` timeout until crashed lists one, at most
// crashReads times. An error reading them is logged and lists nothing.
func ReadCrashes(ctx context.Context, k *kube.Client, ns string, log io.Writer, crashed func([]kube.Container) []string) []string {
	for i := 1; ; i++ {
		containers, err := k.Containers(ctx, ns)
		if err != nil {
			fmt.Fprintf(log, "could not read containers after the timeout: %v\n", err)
			return nil
		}
		c := crashed(containers)
		if len(c) == 0 && i == crashReads {
			logStates(log, containers)
		}
		if len(c) > 0 || i == crashReads {
			return c
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(crashReadGap):
		}
	}
}

// logStates writes what each container was doing when no read listed a crash, so a timeout that
// stays INCONCLUSIVE says why in the run's log: still pulling its image, running, or between two
// crashes (matrix-crashes-on-1-37 under Helm 3 and 4, 12 November).
func logStates(log io.Writer, containers []kube.Container) {
	if len(containers) == 0 {
		fmt.Fprintln(log, "after the timeout the release has no containers yet")
		return
	}
	for _, c := range containers {
		state := "running"
		if c.Waiting != "" {
			state = "waiting " + c.Waiting
		}
		last := ""
		if c.LastReason != "" {
			last = fmt.Sprintf(", last run %s (exit %d)", c.LastReason, c.LastExit)
		}
		fmt.Fprintf(log, "after the timeout, pod %s container %s: %s, %d restart(s)%s\n", c.Pod, c.Name, state, c.Restarts, last)
	}
}

// installWaiting names the containers still waiting after an install's `--wait` timed out, such as
// " (container busybox waiting: ImagePullBackOff)", and those that run but are not ready, for the
// INCONCLUSIVE message: helm's own error only says the deadline passed, not whether an image could
// not be pulled or a readiness probe kept failing. It is empty for any other error or when every
// container waits for nothing.
func installWaiting(ctx context.Context, env *Env, ns string, err error) string {
	if !timedOutWaiting(ctx, err) {
		return ""
	}
	// timedOutWaiting saw ctx live, so a Ctrl-C or the run deadline stops this read too.
	containers, cerr := env.Kube.Containers(ctx, ns)
	if cerr != nil {
		return ""
	}
	note := kube.NotReadyNote(containers)
	if note == "" {
		return ""
	}
	return " (" + strings.TrimPrefix(note, "; ") + ")"
}
