package scenario

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Git-Hospital/helmbulance/internal/execx"
	"github.com/Git-Hospital/helmbulance/internal/kube"
)

// fakePodReads puts a kubectl on PATH whose n-th "get pods" prints reads[n] (then the last one),
// with no Jobs, and returns an Env that uses it.
func fakePodReads(t *testing.T, reads ...string) *Env {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	for i, r := range reads {
		if err := os.WriteFile(filepath.Join(dir, "pods."+strconv.Itoa(i)), []byte(r), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
case "$*" in
  *"get jobs"*) if [ -n "$FAKE_JOBS" ]; then echo "$FAKE_JOBS"; else echo '{"items":[]}'; fi ;;
  *"get pods"*)
    n=$(cat "$FAKE_DIR/n" 2>/dev/null || echo 0)
    f="$FAKE_DIR/pods.$n"; [ -f "$f" ] || f="$FAKE_DIR/pods.` + strconv.Itoa(len(reads)-1) + `"
    cat "$f"; echo $((n+1)) > "$FAKE_DIR/n" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", dir)
	runner := &execx.Runner{}
	return &Env{Runner: runner, Kube: &kube.Client{Runner: runner}, Log: io.Discard}
}

func podsJSON(uid string, restarts int) string {
	return `{"items":[{"metadata":{"name":"web-` + uid + `","uid":"` + uid + `","ownerReferences":[{"kind":"ReplicaSet","name":"web-1"}]},` +
		`"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"restartCount":` + strconv.Itoa(restarts) + `}]}}]}`
}

func TestUnhealthyAfterRestartBaseline(t *testing.T) {
	cases := []struct {
		name     string
		before   []kube.Pod
		upgraded []kube.Pod
		reads    []string
		want     string
	}{
		// Row F: a new pod that restarted once during its own startup, before helm --wait returned.
		{"new pod, restart before the first read", nil, nil, []string{podsJSON("new", 1)}, ""},
		// Row D: a new pod that crashes after helm --wait returned.
		{"new pod, restart while watched", nil, nil, []string{podsJSON("new", 0), podsJSON("new", 2)}, "restarted 2 more time(s)"},
		// A new pod read right after the upgrade, which crashes while the Secrets settle, before
		// the first Settle read.
		{"new pod, restart before Settle but after the upgrade", nil, []kube.Pod{{UID: "new", Restarts: 0}}, []string{podsJSON("new", 1)}, "restarted 1 more time(s)"},
		// A pod that survived the upgrade keeps its count from before the upgrade.
		{"surviving pod", []kube.Pod{{UID: "old", Restarts: 0}}, nil, []string{podsJSON("old", 1)}, "restarted 1 more time(s)"},
		// Row F: v1's pod also crashed once on its first start, so the new pod's first-start crash is
		// the app's, even when the early read saw it at 0 (review round 3).
		{"new pod, first-start crash its workload had before", []kube.Pod{{UID: "old", Owner: "ReplicaSet/web-0", Restarts: 1}},
			[]kube.Pod{{UID: "new", Owner: "ReplicaSet/web-1", Restarts: 0}}, []string{podsJSON("new", 1)}, ""},
		// Row I: v1's pod never restarted, so the same crash is the new version's.
		{"new pod, crash its workload never had", []kube.Pod{{UID: "old", Owner: "ReplicaSet/web-0", Restarts: 0}},
			[]kube.Pod{{UID: "new", Owner: "ReplicaSet/web-1", Restarts: 0}}, []string{podsJSON("new", 1)}, "restarted 1 more time(s)"},
		// The read after the upgrade does not reset a pod that survived it.
		{"surviving pod, read again after the upgrade", []kube.Pod{{UID: "old", Restarts: 0}}, []kube.Pod{{UID: "old", Restarts: 1}}, []string{podsJSON("old", 1)}, "restarted 1 more time(s)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			shortSettle(t, 500*time.Millisecond, 50*time.Millisecond)
			env := fakePodReads(t, c.reads...)
			problems, err := unhealthyAfter(t.Context(), env, chartUpgradeNamespace, c.before, c.upgraded, nil)
			got := strings.Join(problems, "; ")
			if err != nil || c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
				t.Errorf("unhealthyAfter = %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

// A Job that had already failed before the upgrade is the earlier version's, not this upgrade's.
func TestUnhealthyAfterSkipsJobsThatFailedBefore(t *testing.T) {
	shortSettle(t, 500*time.Millisecond, 50*time.Millisecond)
	env := fakePodReads(t, podsJSON("p", 0))
	t.Setenv("FAKE_JOBS", `{"items":[{"metadata":{"name":"old"},"status":{"conditions":[{"type":"Failed","status":"True","reason":"BackoffLimitExceeded"}]}}]}`)
	before := []kube.Pod{{UID: "p"}}
	if got, err := unhealthyAfter(t.Context(), env, chartUpgradeNamespace, before, nil, []string{"Job/old: BackoffLimitExceeded"}); len(got) != 0 || err != nil {
		t.Errorf("unhealthyAfter = %q, %v; want nothing for a Job that failed before", got, err)
	}
	if got, err := unhealthyAfter(t.Context(), env, chartUpgradeNamespace, before, nil, nil); len(got) != 1 || err != nil {
		t.Errorf("unhealthyAfter = %q, %v; want the Job when it is new", got, err)
	}
}

// After an install's --wait timed out, the INCONCLUSIVE message names the containers that wait, so
// an image that cannot be pulled shows (the helm error alone only says the deadline passed).
func TestInstallWaitingNamesThePullFailure(t *testing.T) {
	pods := `{"items":[{"metadata":{"name":"web-1"},"status":{"phase":"Pending","containerStatuses":[` +
		`{"name":"web","state":{"waiting":{"reason":"ImagePullBackOff"}}}]}}]}`
	env := fakePodReads(t, pods)
	timeout := errors.New("Error: INSTALLATION FAILED: context deadline exceeded")
	if got, want := installWaiting(t.Context(), env, "ns", timeout), " (container web waiting: ImagePullBackOff)"; got != want {
		t.Errorf("installWaiting after a timeout = %q, want %q", got, want)
	}
	if got := installWaiting(t.Context(), env, "ns", errors.New("Error: rendered manifests contain a resource that already exists")); got != "" {
		t.Errorf("installWaiting for another error = %q, want none", got)
	}
}

// A pod whose container runs but never passes its readiness probe has no waiting reason; the
// message still names it, or a timed-out install would not say which container held --wait.
func TestInstallWaitingNamesAContainerThatIsNotReady(t *testing.T) {
	pods := `{"items":[{"metadata":{"name":"writer-1"},"status":{"phase":"Running","containerStatuses":[` +
		`{"name":"writer","ready":false,"state":{"running":{}}}]}}]}`
	env := fakePodReads(t, pods)
	timeout := errors.New("Error: INSTALLATION FAILED: context deadline exceeded")
	if got, want := installWaiting(t.Context(), env, "ns", timeout), " (container writer running, not ready)"; got != want {
		t.Errorf("installWaiting after a timeout = %q, want %q", got, want)
	}
}
