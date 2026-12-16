package kube

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Git-Hospital/helmbulance/internal/execx"
)

// fakeKubectl puts a kubectl that prints out first on PATH. With FAKE_ARGS set, it also writes
// its arguments to that file.
func fakeKubectl(t *testing.T, out string) *Client {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "out"), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n[ -n \"$FAKE_ARGS\" ] && echo \"$*\" > \"$FAKE_ARGS\"\ncat " + filepath.Join(bin, "out") + "\n"
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &Client{Runner: &execx.Runner{}}
}

func TestServicesReadsTypeAndAddresses(t *testing.T) {
	c := fakeKubectl(t, `{"items":[
		{"metadata":{"name":"web"},"spec":{"type":"ClusterIP","clusterIP":"10.96.0.10","selector":{"app":"web"},"ports":[{"name":"http","port":80,"appProtocol":"http"}]}},
		{"metadata":{"name":"ext"},"spec":{"type":"ExternalName","externalIPs":["203.0.113.5"],"selector":{"app":"web"}}},
		{"metadata":{"name":"manual"},"spec":{"type":"ClusterIP","clusterIP":"10.96.0.11"}}
	]}`)
	got, err := c.Services(t.Context(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	want := []Service{
		{Name: "web", Selector: map[string]string{"app": "web"}, Ports: []ServicePort{{Name: "http", Port: 80, AppProtocol: "http"}},
			Type: "ClusterIP", ClusterIP: "10.96.0.10"},
		{Name: "ext", Selector: map[string]string{"app": "web"}, Type: "ExternalName", ExternalIPs: []string{"203.0.113.5"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Services =\n%+v\nwant\n%+v", got, want)
	}
}

// Workloads lists DaemonSets too, with one pod per scheduled node, so a rolling restart replaces
// them and the report counts their pods (#10).
func TestWorkloadsIncludeDaemonSets(t *testing.T) {
	c := fakeKubectl(t, `{"items":[
		{"kind":"Deployment","metadata":{"name":"web"},"spec":{"replicas":2,"strategy":{"type":"RollingUpdate"}}},
		{"kind":"DaemonSet","metadata":{"name":"agent"},"spec":{"updateStrategy":{"type":"RollingUpdate","rollingUpdate":{"maxSurge":0}}},"status":{"desiredNumberScheduled":3}}
	]}`)
	args := filepath.Join(t.TempDir(), "args")
	t.Setenv("FAKE_ARGS", args)
	got, err := c.Workloads(t.Context(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	want := []Workload{
		{Kind: "Deployment", Name: "web", Replicas: 2, Strategy: "RollingUpdate"},
		{Kind: "DaemonSet", Name: "agent", Replicas: 3, Strategy: "RollingUpdate", MaxSurge: "0"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Workloads =\n%+v\nwant\n%+v", got, want)
	}
	if a, _ := os.ReadFile(args); !strings.Contains(string(a), "get deployments,statefulsets,daemonsets ") {
		t.Errorf("kubectl args = %q, want DaemonSets asked for", a)
	}
}

// The parsing rules zero-downtime depends on (#96): an absent replicas means 1 and an explicit 0
// stays 0, maxUnavailable may be a number or a percent, a StatefulSet takes its strategy from
// updateStrategy, and readiness and preStop count on any container.
func TestWorkloadsParsing(t *testing.T) {
	c := fakeKubectl(t, `{"items":[
		{"kind":"Deployment","metadata":{"name":"percent"},"spec":{"replicas":3,"strategy":{"type":"RollingUpdate","rollingUpdate":{"maxUnavailable":"25%","maxSurge":"25%"}},
			"template":{"metadata":{"labels":{"app":"web","tier":"front"}},"spec":{"containers":[{"name":"a"},{"name":"b","readinessProbe":{"httpGet":{"path":"/"}},"lifecycle":{"preStop":{"exec":{"command":["sleep","5"]}}}}]}}}},
		{"kind":"Deployment","metadata":{"name":"number"},"spec":{"replicas":2,"strategy":{"type":"RollingUpdate","rollingUpdate":{"maxUnavailable":1}}}},
		{"kind":"Deployment","metadata":{"name":"zero"},"spec":{"replicas":0,"strategy":{"type":"Recreate"}}},
		{"kind":"Deployment","metadata":{"name":"unset"},"spec":{}},
		{"kind":"StatefulSet","metadata":{"name":"db"},"spec":{"replicas":1,"strategy":{"type":"Ignored"},"updateStrategy":{"type":"OnDelete"},
			"template":{"metadata":{"labels":{"app":"db"}},"spec":{"containers":[{"name":"db","readinessProbe":{"exec":{"command":["true"]}}}]}}}}
	]}`)
	got, err := c.Workloads(t.Context(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	want := []Workload{
		{Kind: "Deployment", Name: "percent", Replicas: 3, Strategy: "RollingUpdate", MaxUnavailable: "25%", MaxSurge: "25%",
			HasReadiness: true, HasPreStop: true, PodLabels: map[string]string{"app": "web", "tier": "front"}},
		{Kind: "Deployment", Name: "number", Replicas: 2, Strategy: "RollingUpdate", MaxUnavailable: "1"},
		{Kind: "Deployment", Name: "zero", Replicas: 0, Strategy: "Recreate"},
		{Kind: "Deployment", Name: "unset", Replicas: 1},
		{Kind: "StatefulSet", Name: "db", Replicas: 1, Strategy: "OnDelete", HasReadiness: true, PodLabels: map[string]string{"app": "db"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Workloads =\n%+v\nwant\n%+v", got, want)
	}
}

func TestWorkloadServes(t *testing.T) {
	w := Workload{PodLabels: map[string]string{"app": "web", "tier": "front"}}
	for _, c := range []struct {
		name     string
		selector map[string]string
		want     bool
	}{
		{"no selector", nil, false},
		{"empty selector", map[string]string{}, false},
		{"subset of the pod labels", map[string]string{"app": "web"}, true},
		{"all of the pod labels", map[string]string{"app": "web", "tier": "front"}, true},
		{"a different value", map[string]string{"app": "db"}, false},
		{"a key the pods lack", map[string]string{"app": "web", "zone": "a"}, false},
	} {
		if got := w.Serves(Service{Selector: c.selector}); got != c.want {
			t.Errorf("%s: Serves = %v, want %v", c.name, got, c.want)
		}
	}
	if (Workload{}).Serves(Service{Selector: map[string]string{"app": "web"}}) {
		t.Error("a workload without pod labels serves a Service with a selector")
	}
}

// RestartWorkload restarts one workload and waits for its rollout before it returns, so the next
// one starts only after it (#10).
func TestRestartWorkloadWaitsForItsRollout(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte("#!/bin/sh\necho \"$*\" >> "+calls+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &Client{Runner: &execx.Runner{}}
	for _, w := range []Workload{{Kind: "Deployment", Name: "web"}, {Kind: "DaemonSet", Name: "agent"}} {
		if err := c.RestartWorkload(t.Context(), "ns", w, "2m"); err != nil {
			t.Fatal(err)
		}
	}
	log, _ := os.ReadFile(calls)
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(string(log)), "\n") {
		_, cmd, _ := strings.Cut(line, "--namespace ns ")
		got = append(got, cmd)
	}
	want := []string{"rollout restart deployment/web", "rollout status deployment/web --timeout 2m",
		"rollout restart daemonset/agent", "rollout status daemonset/agent --timeout 2m"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("kubectl calls =\n%q\nwant\n%q", got, want)
	}
}

func TestStatefulWorkloads(t *testing.T) {
	c := fakeKubectl(t, `{"items":[
		{"kind":"StatefulSet","metadata":{"name":"db"},"spec":{"volumeClaimTemplates":[{"metadata":{"name":"data"}}]}},
		{"kind":"StatefulSet","metadata":{"name":"cache"},"spec":{"template":{"spec":{"volumes":[{"name":"tmp","emptyDir":{}}]}}}},
		{"kind":"Deployment","metadata":{"name":"single-db"},"spec":{"template":{"spec":{"volumes":[{"name":"data","persistentVolumeClaim":{"claimName":"d"}}]}}}},
		{"kind":"Deployment","metadata":{"name":"web"},"spec":{"template":{"spec":{"volumes":[{"name":"cfg","secret":{"secretName":"s"}}]}}}},
		`+claimJobs+`
	]}`)
	args := filepath.Join(t.TempDir(), "args")
	t.Setenv("FAKE_ARGS", args)
	got, err := c.StatefulWorkloads(t.Context(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"StatefulSet/db": true, "Deployment/single-db": true, "CronJob/backup": true, "Job/restore": true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("StatefulWorkloads = %v, want %v", got, want)
	}
	if a, _ := os.ReadFile(args); !strings.Contains(string(a), "get deployments,statefulsets,daemonsets,jobs,cronjobs ") {
		t.Errorf("kubectl args = %q, want every workload kind", a)
	}
}

// claimJobs are Jobs and CronJobs that mount the claim app-data (#80): a CronJob's pod template is
// under spec.jobTemplate; a Job a CronJob started is that CronJob, and a finished Job mounts nothing
// any more, so neither is listed on its own.
const claimJobs = `{"kind":"CronJob","metadata":{"name":"backup"},"spec":{"jobTemplate":{"spec":{"template":{"spec":{"volumes":[{"name":"d","persistentVolumeClaim":{"claimName":"app-data"}}]}}}}}},
		{"kind":"Job","metadata":{"name":"restore"},"spec":{"template":{"spec":{"volumes":[{"name":"d","persistentVolumeClaim":{"claimName":"app-data"}}]}}}},
		{"kind":"Job","metadata":{"name":"backup-29000000","ownerReferences":[{"kind":"CronJob","name":"backup"}]},"spec":{"template":{"spec":{"volumes":[{"name":"d","persistentVolumeClaim":{"claimName":"app-data"}}]}}}},
		{"kind":"Job","metadata":{"name":"migrate"},"spec":{"template":{"spec":{"volumes":[{"name":"d","persistentVolumeClaim":{"claimName":"app-data"}}]}}},"status":{"conditions":[{"type":"Complete","status":"True"}]}}`

// Secrets reads helm.sh/resource-policy the way Helm does, and leaves out Helm's release records.
func TestSecretsReadKeep(t *testing.T) {
	c := fakeKubectl(t, `{"items":[
		{"metadata":{"name":"kept","annotations":{"helm.sh/resource-policy":" Keep "}},"type":"Opaque","data":{"k":"dg=="}},
		{"metadata":{"name":"hook","annotations":{"helm.sh/hook":"pre-install"}},"type":"Opaque","data":{}},
		{"metadata":{"name":"sh.helm.release.v1.hb.v1"},"type":"helm.sh/release.v1","data":{}}]}`)
	got, err := c.Secrets(t.Context(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	want := []Secret{{Name: "hook", Data: map[string][]byte{}}, {Name: "kept", Data: map[string][]byte{"k": []byte("v")}, Keep: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Secrets = %+v, want %+v", got, want)
	}
}

func TestPVCs(t *testing.T) {
	c := fakeKubectl(t, `{"items":[
		{"metadata":{"name":"data-db-0","uid":"u1"},"status":{"phase":"Bound"}},
		{"metadata":{"name":"cache","uid":"u2"},"status":{"phase":"Pending"}}]}`)
	got, err := c.PVCs(t.Context(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	if want := []PVC{{Name: "cache", UID: "u2", Phase: "Pending"}, {Name: "data-db-0", UID: "u1", Phase: "Bound"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("PVCs = %v, want %v", got, want)
	}
}

func TestRunWithPVC(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	// Records every call; "logs" prints what the pod wrote.
	script := "#!/bin/sh\necho \"$*\" >> " + calls + "\ncase \"$*\" in *\" logs \"*) echo sentinel=abc ;; *jsonpath=*) printf Succeeded ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &Client{Runner: &execx.Runner{}}
	out, err := c.RunWithPVC(t.Context(), "ns", "hb-sentinel", "busybox", "data-db-0", "cat /pvc/x", time.Minute)
	if err != nil || out != "sentinel=abc\n" {
		t.Fatalf("RunWithPVC = %q, %v", out, err)
	}
	log, _ := os.ReadFile(calls)
	for _, want := range []string{`"claimName":"data-db-0"`, `"mountPath":"/pvc"`, `"automountServiceAccountToken":false`,
		`"drop":["ALL"]`, `"add":["CHOWN","DAC_OVERRIDE","FOWNER"]`, `"readOnlyRootFilesystem":true`,
		"get pod hb-sentinel -o jsonpath={.status.phase}", "delete pod hb-sentinel"} {
		if !strings.Contains(string(log), want) {
			t.Errorf("kubectl calls do not contain %q:\n%s", want, log)
		}
	}
}

func TestClaimUsers(t *testing.T) {
	c := fakeKubectl(t, `{"items":[
		{"kind":"StatefulSet","metadata":{"name":"db"},"spec":{"volumeClaimTemplates":[{"metadata":{"name":"data"}}]}},
		{"kind":"Deployment","metadata":{"name":"app"},"spec":{"template":{"spec":{"volumes":[{"name":"d","persistentVolumeClaim":{"claimName":"app-data"}}]}}}},
		{"kind":"Deployment","metadata":{"name":"web"},"spec":{"template":{"spec":{"volumes":[{"name":"c","emptyDir":{}}]}}}},
		`+claimJobs+`
	]}`)
	args := filepath.Join(t.TempDir(), "args")
	t.Setenv("FAKE_ARGS", args)
	got, err := c.ClaimUsers(t.Context(), "ns", []string{"data-db-0", "app-data", "orphan"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"data-db-0": {"StatefulSet/db"}, "app-data": {"Deployment/app", "CronJob/backup", "Job/restore"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ClaimUsers = %v, want %v", got, want)
	}
	if a, _ := os.ReadFile(args); !strings.Contains(string(a), "get deployments,statefulsets,daemonsets,jobs,cronjobs ") {
		t.Errorf("kubectl args = %q, want every workload kind", a)
	}
}

func TestRunWithPVCStopsOnAFailedPod(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *jsonpath=*) printf Failed ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &Client{Runner: &execx.Runner{}}
	start := time.Now()
	_, err := c.RunWithPVC(t.Context(), "ns", "hb-sentinel", "busybox", "data", "true", time.Minute)
	if err == nil || !strings.Contains(err.Error(), "is Failed") || time.Since(start) > 10*time.Second {
		t.Errorf("RunWithPVC on a failed pod = %v after %s; want a quick error naming the phase", err, time.Since(start))
	}
}

// Each way a pod template can read a Secret, in each kind of workload SecretConsumers lists (#46).
// A volume with items mounts only those keys; the Job a CronJob started is that CronJob.
func TestSecretConsumersSeesEveryReader(t *testing.T) {
	out := `{"items": [
	  {"kind": "Deployment", "metadata": {"name": "web"}, "spec": {"template": {"spec": {
	    "containers": [{"env": [{"name": "P", "valueFrom": {"secretKeyRef": {"name": "a", "key": "password"}}}]}]}}}},
	  {"kind": "StatefulSet", "metadata": {"name": "db"}, "spec": {"template": {"spec": {
	    "initContainers": [{"envFrom": [{"secretRef": {"name": "b"}}]}],
	    "volumes": [{"name": "s", "secret": {"secretName": "c"}},
	                {"name": "t", "secret": {"secretName": "g", "items": [{"key": "ca.crt", "path": "ca"}]}}]}}}},
	  {"kind": "StatefulSet", "metadata": {"name": "mq"}, "spec": {"template": {"spec": {
	    "volumes": [{"name": "p", "projected": {"sources": [
	      {"secret": {"name": "d", "items": [{"key": "password", "path": "pw"}]}},
	      {"configMap": {"name": "not-a-secret"}},
	      {"secret": {"name": "e"}}]}}]}}}},
	  {"kind": "Job", "metadata": {"name": "migrate"}, "spec": {"template": {"spec": {
	    "containers": [{"env": [{"name": "P", "valueFrom": {"secretKeyRef": {"name": "a", "key": "password"}}}]}]}}}},
	  {"kind": "CronJob", "metadata": {"name": "backup"}, "spec": {"jobTemplate": {"spec": {"template": {"spec": {
	    "volumes": [{"name": "p", "projected": {"sources": [{"secret": {"name": "f"}}]}}]}}}}}},
	  {"kind": "Job", "metadata": {"name": "init"}, "spec": {"template": {"spec": {
	    "containers": [{"env": [{"name": "P", "valueFrom": {"secretKeyRef": {"name": "h", "key": "password"}}}]}]}}},
	   "status": {"conditions": [{"type": "Complete", "status": "True"}]}},
	  {"kind": "Job", "metadata": {"name": "broken"}, "spec": {"template": {"spec": {
	    "containers": [{"env": [{"name": "P", "valueFrom": {"secretKeyRef": {"name": "h", "key": "password"}}}]}]}}},
	   "status": {"conditions": [{"type": "Failed", "status": "True"}]}},
	  {"kind": "Job", "metadata": {"name": "retrying"}, "spec": {"template": {"spec": {
	    "containers": [{"env": [{"name": "P", "valueFrom": {"secretKeyRef": {"name": "i", "key": "password"}}}]}]}}},
	   "status": {"conditions": [{"type": "Failed", "status": "False"}]}},
	  {"kind": "Job", "metadata": {"name": "backup-29351234", "ownerReferences": [{"kind": "CronJob", "name": "backup"}]},
	   "spec": {"template": {"spec": {
	    "volumes": [{"name": "p", "projected": {"sources": [{"secret": {"name": "f"}}]}}]}}}}
	]}`
	// The fake prints every item whatever was asked for, so check that Jobs and CronJobs are asked
	// for: without them the real kubectl would not return the last two items.
	args := filepath.Join(t.TempDir(), "args")
	t.Setenv("FAKE_ARGS", args)
	got, err := fakeKubectl(t, out).SecretConsumers(t.Context(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(args); !strings.Contains(string(b), "get deployments,statefulsets,daemonsets,jobs,cronjobs ") {
		t.Errorf("kubectl %s, want Jobs and CronJobs listed", strings.TrimSpace(string(b)))
	}
	want := map[string][]string{
		"a/password": {"Deployment/web", "Job/migrate"},
		"b/*":        {"StatefulSet/db"},
		"c/*":        {"StatefulSet/db"},
		"g/ca.crt":   {"StatefulSet/db"}, // items mount only the listed keys
		"d/password": {"StatefulSet/mq"},
		"e/*":        {"StatefulSet/mq"},
		"f/*":        {"CronJob/backup"}, // not again as the Job the CronJob started
		"i/password": {"Job/retrying"},   // a finished Job (init, broken) reads nothing again
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SecretConsumers =\n%v\nwant\n%v", got, want)
	}
}

// How each workload reads a key decides whether a rotation reaches it without a restart: only a
// volume mounted whole is rewritten in a running container (#187).
func TestSecretReadsTellsHowAKeyIsRead(t *testing.T) {
	out := `{"items": [
	  {"kind": "Deployment", "metadata": {"name": "web"}, "spec": {"template": {"spec": {
	    "containers": [{"env": [{"name": "P", "valueFrom": {"secretKeyRef": {"name": "a", "key": "password"}}}],
	                    "envFrom": [{"secretRef": {"name": "b"}}],
	                    "volumeMounts": [{"name": "whole", "mountPath": "/etc/c"},
	                                     {"name": "one", "mountPath": "/etc/d/token", "subPath": "token"}]}],
	    "volumes": [{"name": "whole", "secret": {"secretName": "c"}},
	                {"name": "one", "secret": {"secretName": "d"}}]}}}},
	  {"kind": "StatefulSet", "metadata": {"name": "db"}, "spec": {"template": {"spec": {
	    "initContainers": [{"volumeMounts": [{"name": "creds", "mountPath": "/init", "subPath": "./auth"}]}],
	    "containers": [{"volumeMounts": [{"name": "creds", "mountPath": "/creds"}]}],
	    "volumes": [{"name": "creds", "secret": {"secretName": "e", "items": [
	      {"key": "user", "path": "auth/user"}, {"key": "pass", "path": "auth/pass"}, {"key": "ca.crt", "path": "ca.crt"}]}}]}}}},
	  {"kind": "DaemonSet", "metadata": {"name": "agent"}, "spec": {"template": {"spec": {
	    "containers": [{"volumeMounts": [{"name": "p", "mountPath": "/p/pw", "subPath": "pw"},
	                                     {"name": "x", "mountPath": "/x", "subPathExpr": "$(POD_NAME)"}]}],
	    "volumes": [{"name": "p", "projected": {"sources": [
	                  {"secret": {"name": "f", "items": [{"key": "password", "path": "pw"}, {"key": "other", "path": "other"}]}},
	                  {"configMap": {"name": "not-a-secret"}}]}},
	                {"name": "x", "secret": {"secretName": "g"}},
	                {"name": "unmounted", "secret": {"secretName": "h"}}]}}}}
	]}`
	got, err := fakeKubectl(t, out).SecretReads(t.Context(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	web, db, agent := "Deployment/web", "StatefulSet/db", "DaemonSet/agent"
	want := map[string][]SecretRead{
		"a/password": {{web, ViaEnv}},
		"b/*":        {{web, ViaEnvFrom}},
		"c/*":        {{web, ViaVolume}},
		"d/token":    {{web, ViaSubPath}}, // a subPath into a Secret without items is one key
		// The init container mounts the auth directory by subPath, the main container all of it.
		"e/user":     {{db, ViaSubPath}, {db, ViaVolume}},
		"e/pass":     {{db, ViaSubPath}, {db, ViaVolume}},
		"e/ca.crt":   {{db, ViaVolume}},
		"f/password": {{agent, ViaSubPath}}, // other is in the volume, but not under the subPath
		"g/*":        {{agent, ViaSubPath}}, // subPathExpr: any key, resolved per pod
		"h/*":        {{agent, ViaVolume}},  // declared and not mounted counts as whole, as before
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SecretReads =\n%v\nwant\n%v", got, want)
	}
	consumers, err := fakeKubectl(t, out).SecretConsumers(t.Context(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(consumers["e/user"], []string{db}) || consumers["d/*"] != nil {
		t.Errorf("SecretConsumers lists e/user as %v and d/* as %v; want each workload once, and only the key a subPath mounts",
			consumers["e/user"], consumers["d/*"])
	}
}

// A pod that stays Pending says why in the error: the container's waiting reason, which the pod's
// phase alone never shows (an image that cannot be pulled looks like a slow start).
func TestRunWithPVCNamesTheWaitingReason(t *testing.T) {
	bin := t.TempDir()
	script := `#!/bin/sh
case "$*" in
  *jsonpath=*) printf Pending ;;
  *"get pods"*) echo '{"items":[
    {"metadata":{"name":"other"},"status":{"phase":"Pending","containerStatuses":[{"name":"x","state":{"waiting":{"reason":"CrashLoopBackOff"}}}]}},
    {"metadata":{"name":"hb-sentinel"},"status":{"phase":"Pending","containerStatuses":[{"name":"hb-sentinel","state":{"waiting":{"reason":"ImagePullBackOff"}}}]}}]}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &Client{Runner: &execx.Runner{}}
	_, err := c.RunWithPVC(t.Context(), "ns", "hb-sentinel", "busybox", "data-db-0", "true", 0)
	want := "pod hb-sentinel is Pending after 0s (mounting data-db-0; container hb-sentinel waiting: ImagePullBackOff)"
	if err == nil || err.Error() != want {
		t.Errorf("RunWithPVC on a pod stuck pulling = %v, want %q", err, want)
	}
}

func TestWaitingNote(t *testing.T) {
	cs := []Container{
		{Pod: "a", Name: "app", Waiting: "ImagePullBackOff"},
		{Pod: "a", Name: "sidecar"},
		{Pod: "b", Name: "init", Init: true, Waiting: "PodInitializing"},
	}
	for _, c := range []struct {
		pod, want string
	}{
		{"a", "; container app waiting: ImagePullBackOff"},
		{"", "; container app waiting: ImagePullBackOff; container init waiting: PodInitializing"},
		{"none", ""},
	} {
		if got := WaitingNote(cs, c.pod); got != c.want {
			t.Errorf("WaitingNote(%q) = %q, want %q", c.pod, got, c.want)
		}
	}
}

// A container that runs but fails its readiness probe keeps --wait waiting with no waiting reason;
// NotReadyNote names it next to the waiting ones. A running init container is still starting the
// pod, not failing a probe, and a ready one is fine.
func TestNotReadyNote(t *testing.T) {
	cs := []Container{
		{Pod: "a", Name: "app", Waiting: "ImagePullBackOff"},
		{Pod: "b", Name: "writer", Running: true},
		{Pod: "b", Name: "sidecar", Running: true, Ready: true},
		{Pod: "c", Name: "migrate", Init: true, Running: true},
		{Pod: "d", Name: "done", LastReason: "Completed"},
	}
	want := "; container app waiting: ImagePullBackOff; container writer running, not ready"
	if got := NotReadyNote(cs); got != want {
		t.Errorf("NotReadyNote = %q, want %q", got, want)
	}
	if got := NotReadyNote(cs[2:]); got != "" {
		t.Errorf("NotReadyNote with every container ready or done = %q, want none", got)
	}
}
