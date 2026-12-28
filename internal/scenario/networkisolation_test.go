package scenario

import (
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Git-Hospital/helmbulance/internal/execx"
	"github.com/Git-Hospital/helmbulance/internal/helm"
	"github.com/Git-Hospital/helmbulance/internal/kube"
)

// fakeIsolationTools are helm, kubectl and nc for NetworkIsolation. The client pods' probe scripts
// run in a real shell against the fake nc, which connects to <ip> <port> when $FAKE_DIR/open holds
// "ip port", or $FAKE_DIR/control does once the policies are deleted. The canary's server is
// 10.244.9.9, closed once its policy is applied unless $FAKE_DIR/unenforced exists. A pod's socket
// table is $FAKE_DIR/ports.<pod>; view.json holds the pods, EndpointSlices and NetworkPolicies, and
// pods.json the pods alone. A file fail.<word> makes any call containing that word fail, and
// fail2.<word> only once the policies are deleted.
const fakeIsolationTools = `#!/bin/sh
echo "$(basename "$0") $*" >> "$FAKE_DIR/calls"
if [ "$(basename "$0")" = nc ]; then
  if [ "$3" = 10.244.9.9 ]; then [ ! -e "$FAKE_DIR/applied" ] || [ -e "$FAKE_DIR/unenforced" ]; exit; fi
  grep -qx "$3 $4" "$FAKE_DIR/open" && exit 0
  [ -e "$FAKE_DIR/unpoliced" ] && grep -qx "$3 $4" "$FAKE_DIR/control"
  exit
fi
for f in "$FAKE_DIR"/fail.* "$FAKE_DIR"/fail2.*; do
  [ -e "$f" ] || continue
  case "$f" in *fail2.*) [ -e "$FAKE_DIR/unpoliced" ] || continue ;; esac
  w=${f##*/fail*.}
  case "$*" in *"$w"*) echo "fake: $w failed" >&2; exit 1 ;; esac
done
case "$(basename "$0") $*" in
  "kubectl"*" apply -f "*) touch "$FAKE_DIR/applied" ;;
  "kubectl"*"jsonpath={.status.podIP}"*) printf 10.244.9.9 ;;
  "kubectl"*" exec client "*) for a in "$@"; do last=$a; done; sh -c "$last" ;;
  "kubectl"*" delete networkpolicies "*) touch "$FAKE_DIR/unpoliced" ;;
  "kubectl"*"ephemeralContainerStatuses"*) echo '{"terminated":{"exitCode":0}}' ;;
  "kubectl"*" logs "*) for a in "$@"; do [ -e "$FAKE_DIR/ports.$a" ] && cat "$FAKE_DIR/ports.$a"; done; true ;;
  "kubectl"*"get pods,endpointslices,networkpolicies"*) cat "$FAKE_DIR/view.json" ;;
  "kubectl"*"get pods"*) cat "$FAKE_DIR/pods.json" ;;
  "kubectl"*"get"*) echo '{"items":[]}' ;;
esac
`

// isolationPod is a ready pod for view.json; its name is also its app label.
func isolationPod(name, ip, image string) map[string]any {
	return map[string]any{
		"kind":     "Pod",
		"metadata": map[string]any{"name": name, "uid": name, "labels": map[string]string{"app": name}},
		"spec":     map[string]any{"containers": []any{map[string]any{"name": "c", "image": image}}},
		"status": map[string]any{"phase": "Running", "podIPs": []any{map[string]any{"ip": ip}},
			"conditions":        []any{map[string]any{"type": "Ready", "status": "True"}},
			"containerStatuses": []any{map[string]any{"name": "c", "ready": true, "state": map[string]any{"running": map[string]any{}}}}},
	}
}

func isolationSlice(service, ip string, port int) map[string]any {
	return map[string]any{
		"kind":      "EndpointSlice",
		"metadata":  map[string]any{"name": service + "-x", "labels": map[string]string{"kubernetes.io/service-name": service}},
		"endpoints": []any{map[string]any{"addresses": []string{ip}}},
		"ports":     []any{map[string]any{"port": port, "protocol": "TCP"}},
	}
}

func isolationPolicy(app string) map[string]any {
	return map[string]any{
		"kind":     "NetworkPolicy",
		"metadata": map[string]any{"name": app},
		"spec": map[string]any{"podSelector": map[string]any{"matchLabels": map[string]string{"app": app}},
			"policyTypes": []string{"Ingress"}},
	}
}

// socketTable is what the ephemeral container prints for sockets listening on 0.0.0.0, or on
// 127.0.0.1 for a negative port.
func socketTable(ports ...int) string {
	var b strings.Builder
	b.WriteString("== tcp\n  sl  local_address rem_address   st\n")
	for i, p := range ports {
		addr := "00000000"
		if p < 0 {
			addr, p = "0100007F", -p
		}
		fmt.Fprintf(&b, "   %d: %s:%04X 00000000:0000 0A 00000000:00000000\n", i, addr, p)
	}
	b.WriteString("== tcp6\n")
	return b.String()
}

// isolationRelease is an app (Service port 8080, admin port 9090, 6060 on localhost) and its Redis
// behind a Service. With policies, each pod has one.
func isolationRelease(policies bool) map[string]string {
	pods := []any{isolationPod("web", "10.244.0.8", "example/app"), isolationPod("redis", "10.244.0.7", "redis:7")}
	items := append(slices.Clone(pods), isolationSlice("web", "10.244.0.8", 8080), isolationSlice("redis", "10.244.0.7", 6379))
	if policies {
		items = append(items, isolationPolicy("web"), isolationPolicy("redis"))
	}
	list := func(items []any) string {
		b, err := json.Marshal(map[string]any{"items": items})
		if err != nil {
			panic(err)
		}
		return string(b)
	}
	return map[string]string{
		"view.json": list(items), "pods.json": list(pods), "ports.web": socketTable(8080, 9090, -6060), "ports.redis": socketTable(6379),
		"open": "10.244.0.8 8080\n", "control": "10.244.0.8 9090\n10.244.0.7 6379\n",
	}
}

func runIsolation(t *testing.T, files map[string]string) (Result, string) {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	for _, name := range []string{"helm", "kubectl", "nc"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(fakeIsolationTools), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", dir)
	runner := &execx.Runner{}
	res := NetworkIsolation{}.Run(t.Context(), &Env{
		Runner: runner, Helm: &helm.Client{Runner: runner, Timeout: time.Minute}, Kube: &kube.Client{Runner: runner},
		Chart: "testchart", Log: io.Discard,
	})
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if s := string(calls); strings.LastIndex(s, "delete namespace hb-isolation ") < strings.Index(s, "helm install") {
		t.Errorf("the release's namespace was not deleted after the install; calls:\n%s", s)
	}
	return res, string(calls)
}

func ids(res Result) string {
	var out []string
	for _, f := range res.Findings {
		out = append(out, f.ID)
	}
	return strings.Join(out, " ")
}

// No policy: the bundled Redis and the admin port open, the Service port is no finding, and the
// port on localhost is never tried.
func TestNetworkIsolationFindsOpenPorts(t *testing.T) {
	files := isolationRelease(false)
	files["open"] = "10.244.0.8 8080\n10.244.0.8 9090\n10.244.0.7 6379\n"
	res, calls := runIsolation(t, files)
	if res.Verdict != Fail || ids(res) != "HB-NI-001 HB-NI-002" {
		t.Fatalf("%s %q: %s; want FAIL with both findings", res.Verdict, ids(res), res.Summary)
	}
	if ev := res.Findings[0].Evidence; len(ev) != 1 || !strings.Contains(ev[0], "`redis` port 6379") || !strings.Contains(ev[0], "exposed by Service redis; no NetworkPolicy selects the pod") {
		t.Errorf("HB-NI-001 evidence %q", ev)
	}
	if ev := res.Findings[1].Evidence; len(ev) != 1 || !strings.Contains(ev[0], "`web` port 9090") {
		t.Errorf("HB-NI-002 evidence %q, want only the admin port", ev)
	}
	for _, f := range res.Findings {
		if len(f.Reproduce) == 0 || !strings.HasPrefix(f.Reproduce[0], "helm install hb-isolation") {
			t.Errorf("%s reproduce %q, want the install that ran first", f.ID, f.Reproduce)
		}
	}
	if strings.Contains(calls, "6060") {
		t.Error("a port bound to localhost was probed")
	}
	if strings.Contains(calls, "delete networkpolicies") {
		t.Error("the control ran with nothing closed")
	}
}

// The policies close Redis and the admin port, and the control shows that they do.
func TestNetworkIsolationPolicies(t *testing.T) {
	res, calls := runIsolation(t, isolationRelease(true))
	if !strings.Contains(calls, "--namespace hb-isolation delete networkpolicies --all") {
		t.Errorf("the control did not delete the policies of the release's namespace; calls:\n%s", calls)
	}
	if res.Verdict != Pass || !strings.Contains(res.Summary, "reaches 1 of 3 listening port(s)") || !strings.Contains(res.Summary, "NetworkPolicies close 2") {
		t.Errorf("%s: %s; want PASS, 1 of 3 reached, 2 closed by the policies", res.Verdict, res.Summary)
	}
}

// A policy that lets the traffic in is named in the evidence.
func TestNetworkIsolationPolicyThatAllows(t *testing.T) {
	files := isolationRelease(true)
	files["open"] += "10.244.0.7 6379\n"
	res, _ := runIsolation(t, files)
	if res.Verdict != Fail || ids(res) != "HB-NI-001" || !strings.Contains(res.Findings[0].Evidence[0], "the NetworkPolicies that select the pod (redis) allow it") {
		t.Errorf("%s %+v; want HB-NI-001 naming the policy", res.Verdict, res.Findings)
	}
}

// An app makes the Redis beside it a bundled one, also when nobody saw the app listen. A Job does
// not: a chart that is only the datastore runs its setup in one.
func TestNetworkIsolationAppThatDoesNotListen(t *testing.T) {
	for name, c := range map[string]struct {
		change func(files map[string]string)
		want   string
	}{
		"a worker":            {func(f map[string]string) { f["ports.web"] = socketTable() }, "HB-NI-001"},
		"an app on localhost": {func(f map[string]string) { f["ports.web"] = socketTable(-6060) }, "HB-NI-001"},
		"a hostNetwork app":   {func(f map[string]string) { onHostNetwork(t, f, "web") }, "HB-NI-001"},
		"a Job of the datastore": {func(f map[string]string) {
			f["ports.web"] = socketTable()
			f["view.json"] = strings.Replace(f["view.json"], `"name":"web","uid"`, `"ownerReferences":[{"kind":"Job","name":"setup","controller":true}],"name":"web","uid"`, 1)
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			files := isolationRelease(false)
			files["open"] = "10.244.0.7 6379\n"
			c.change(files)
			res, _ := runIsolation(t, files)
			if ids(res) != c.want || (res.Verdict == Fail) != (c.want != "") || (c.want == "") != strings.Contains(res.Summary, "the chart is the datastore") {
				t.Errorf("%s %q: %s; want findings %q", res.Verdict, ids(res), res.Summary, c.want)
			}
		})
	}
}

// A port that opens only in the control was closed by a policy only if one selects its pod for
// ingress. Otherwise it is open to other namespaces, and judged so.
func TestNetworkIsolationControlOpensAnUnselectedPod(t *testing.T) {
	for name, c := range map[string]struct{ old, new, want string }{
		"no policy selects redis": {`"matchLabels":{"app":"redis"}`, `"matchLabels":{"app":"other"}`, "HB-NI-001"},
		"egress only":             {`"policyTypes":["Ingress"]`, `"policyTypes":["Egress"]`, "HB-NI-001 HB-NI-002"},
	} {
		t.Run(name, func(t *testing.T) {
			files := isolationRelease(true)
			files["view.json"] = strings.ReplaceAll(files["view.json"], c.old, c.new)
			res, _ := runIsolation(t, files)
			if res.Verdict != Fail || ids(res) != c.want || !strings.Contains(res.Findings[0].Evidence[0], "no NetworkPolicy selects the pod") {
				t.Errorf("%s %q: %s; want FAIL with %s", res.Verdict, ids(res), res.Summary, c.want)
			}
		})
	}
}

// A Service port that stays closed without the policies is not credited to them.
func TestNetworkIsolationControl(t *testing.T) {
	files := isolationRelease(true)
	files["open"] = ""
	res, _ := runIsolation(t, files)
	if res.Verdict != Pass || !strings.Contains(res.Summary, "NetworkPolicies close 2;") ||
		!strings.Contains(res.Summary, "closed even without the chart's NetworkPolicies, so not credited to them: `web` port 8080") {
		t.Errorf("%s: %s; want 8080 named as not closed by a policy", res.Verdict, res.Summary)
	}
}

// A port that would be a finding if open, and that never opened though no policy closed it, was not
// shown to be closed to other namespaces: no PASS, whatever else opened.
func TestNetworkIsolationNeverOpened(t *testing.T) {
	for name, c := range map[string]struct {
		policies bool
		control  string
		want     string
	}{
		"no policy, nothing to take away": {false, "", "kept out: `web` port 9090, `redis` port 6379"},
		"the datastore":                   {true, "10.244.0.8 9090\n", "kept out: `redis` port 6379"},
		"the port behind no Service":      {true, "10.244.0.7 6379\n", "kept out: `web` port 9090"},
	} {
		t.Run(name, func(t *testing.T) {
			files := isolationRelease(c.policies)
			files["control"] = c.control
			res, calls := runIsolation(t, files)
			if res.Verdict != Inconclusive || !strings.HasSuffix(res.Summary, c.want) || len(res.Findings) != 0 {
				t.Errorf("%s: %s; want INCONCLUSIVE ending in %q", res.Verdict, res.Summary, c.want)
			}
			if strings.Contains(calls, "delete networkpolicies") != c.policies {
				t.Errorf("policies deleted: %v, want %v", !c.policies, c.policies)
			}
		})
	}
}

// When nothing opened, the summary still says which pods were not read.
func TestNetworkIsolationNothingOpenedNamesUnreadPods(t *testing.T) {
	files := isolationRelease(true)
	files["open"], files["control"], files["fail.debug redis"] = "", "", ""
	res, _ := runIsolation(t, files)
	if res.Verdict != Inconclusive || !strings.Contains(res.Summary, "none of the 2 listening port(s) opened") || !strings.Contains(res.Summary, "ports of pod `redis` could not be read") {
		t.Errorf("%s: %s; want INCONCLUSIVE naming redis as unread", res.Verdict, res.Summary)
	}
}

// Runs that prove nothing are INCONCLUSIVE, never PASS or FAIL.
func TestNetworkIsolationInconclusive(t *testing.T) {
	for name, c := range map[string]struct {
		change func(files map[string]string)
		want   string
	}{
		"the CNI enforces nothing": {func(f map[string]string) { f["unenforced"] = "" }, "does not enforce NetworkPolicy"},
		"the canary fails":         {func(f map[string]string) { f["fail.hb-canary-server"] = "" }, "could not tell whether"},
		"the install fails":        {func(f map[string]string) { f["fail.install hb-isolation"] = "" }, "the chart did not install"},
		"the view fails":           {func(f map[string]string) { f["fail.endpointslices"] = "" }, "could not read the pods, Services"},
		"the probe fails":          {func(f map[string]string) { f["fail.create namespace hb-reach"] = "" }, "could not try the ports"},
		"the control fails":        {func(f map[string]string) { f["fail.delete networkpolicies"] = "" }, "could not try the closed ports"},
		"the control's probe fails": {func(f map[string]string) { f["fail2.create namespace hb-reach"] = "" },
			"could not try the closed ports"},
		"a pod's ports are unread": {func(f map[string]string) { f["fail.debug redis"] = "" }, "ports of pod `redis` could not be read"},
		"no pod's ports are read":  {func(f map[string]string) { f["fail.debug"] = "" }, "could not be read"},
		"nothing ever opens":       {func(f map[string]string) { f["open"], f["control"] = "", "" }, "none of the 3 listening port(s) opened"},
		"a pod is not ready": {func(f map[string]string) {
			f["pods.json"] = strings.Replace(f["pods.json"], `"status":"True"`, `"status":"False"`, 1)
		}, "is not ready"},
	} {
		t.Run(name, func(t *testing.T) {
			files := isolationRelease(true)
			c.change(files)
			res, _ := runIsolation(t, files)
			if res.Verdict != Inconclusive || !strings.Contains(res.Summary, c.want) || len(res.Findings) != 0 {
				t.Errorf("%s: %s; want INCONCLUSIVE with %q", res.Verdict, res.Summary, c.want)
			}
		})
	}
}

// What was seen open is a finding even when the rest of the run could not be finished, and the
// summary says what is missing.
func TestNetworkIsolationKeepsAFinding(t *testing.T) {
	for name, c := range map[string]struct{ file, want string }{
		"a pod's ports are unread": {"fail.debug web", "not checked: the listening ports of pod `web` could not be read"},
		"the control fails":        {"fail.delete networkpolicies", "the closed ports were not tried without the policies"},
	} {
		t.Run(name, func(t *testing.T) {
			files := isolationRelease(true)
			files["ports.redis"] = socketTable(6379, 7070)
			files["open"] += "10.244.0.7 7070\n"
			files[c.file] = ""
			res, _ := runIsolation(t, files)
			if res.Verdict != Fail || ids(res) != "HB-NI-002" || !strings.Contains(res.Summary, c.want) {
				t.Errorf("%s %q: %s; want FAIL with HB-NI-002 and %q", res.Verdict, ids(res), res.Summary, c.want)
			}
		})
	}
}

func TestNetworkIsolationSkipped(t *testing.T) {
	files := isolationRelease(false)
	files["ports.web"], files["ports.redis"] = socketTable(-6060), socketTable()
	if res, _ := runIsolation(t, files); res.Verdict != Skipped {
		t.Errorf("%s: %s; want SKIPPED, nothing listens beyond localhost", res.Verdict, res.Summary)
	}
}

// onHostNetwork puts the named pods of view.json on the node's network.
func onHostNetwork(t *testing.T, files map[string]string, names ...string) {
	t.Helper()
	var view struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(files["view.json"]), &view); err != nil {
		t.Fatal(err)
	}
	for _, item := range view.Items {
		if name, _ := item["metadata"].(map[string]any)["name"].(string); item["kind"] == "Pod" && slices.Contains(names, name) {
			item["spec"].(map[string]any)["hostNetwork"] = true
		}
	}
	b, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	files["view.json"] = string(b)
}

// A pod on the node's network is not probed, and every verdict says so.
func TestNetworkIsolationNamesHostNetworkPods(t *testing.T) {
	for name, c := range map[string]struct {
		open string
		host []string
		want string
	}{
		"PASS":    {"10.244.0.8 8080\n", []string{"redis"}, Pass},
		"FAIL":    {"10.244.0.8 8080\n10.244.0.8 9090\n", []string{"redis"}, Fail},
		"SKIPPED": {"", []string{"web", "redis"}, Skipped},
	} {
		t.Run(name, func(t *testing.T) {
			files := isolationRelease(false)
			files["open"] = c.open
			if c.want == Pass {
				files["ports.web"] = socketTable(8080)
			}
			onHostNetwork(t, files, c.host...)
			res, calls := runIsolation(t, files)
			if res.Verdict != c.want || !strings.Contains(res.Summary, "not checked, since they use the node's network: ") || !strings.Contains(res.Summary, "`redis`") {
				t.Errorf("%s: %s; want %s naming redis as not checked", res.Verdict, res.Summary, c.want)
			}
			if strings.Contains(calls, "debug redis") {
				t.Error("the node's sockets were read as the pod's")
			}
		})
	}
}

// Each port is tried at the pod addresses its socket takes connections on, once.
func TestIsolationProbes(t *testing.T) {
	v4, v6 := netip.MustParseAddr("10.244.0.8"), netip.MustParseAddr("fd00::8")
	pod := kube.NetPod{Name: "web", IPs: []netip.Addr{v4, v6}}
	at := func(s string, port uint16) kube.Listener {
		return kube.Listener{Addr: netip.MustParseAddr(s), Port: port}
	}
	view := kube.NetworkView{Services: []kube.ServiceTarget{{Service: "six", Addr: netip.AddrPortFrom(v6, 80)}}}
	got := map[uint16][]netip.AddrPort{}
	for _, p := range isolationProbes(view, pod, []kube.Listener{
		at("0.0.0.0", 80), at("::", 80), at("0.0.0.0", 81), at("::", 82), at("10.244.0.8", 83), at("127.0.0.1", 84), at("::1", 84), at("10.9.9.9", 85),
	}) {
		got[p.Port] = p.targets
		if want := p.Port == 80; want != reflect.DeepEqual(p.Services, []string{"six"}) {
			t.Errorf("port %d Services %q", p.Port, p.Services)
		}
	}
	both := func(port uint16) []netip.AddrPort {
		return []netip.AddrPort{netip.AddrPortFrom(v4, port), netip.AddrPortFrom(v6, port)}
	}
	want := map[uint16][]netip.AddrPort{80: both(80), 81: both(81)[:1], 82: both(82), 83: both(83)[:1]}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("targets %v, want %v", got, want)
	}
}
