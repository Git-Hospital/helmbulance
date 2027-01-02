package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Git-Hospital/helmbulance/internal/execx"
	"github.com/Git-Hospital/helmbulance/internal/matrix"
	"github.com/Git-Hospital/helmbulance/internal/report"
	"github.com/Git-Hospital/helmbulance/internal/scenario"
)

// stderrOf runs f and returns what it wrote to os.Stderr.
func stderrOf(t *testing.T, f func()) string { return outputOf(t, &os.Stderr, f) }

func stdoutOf(t *testing.T, f func()) string { return outputOf(t, &os.Stdout, f) }

func outputOf(t *testing.T, file **os.File, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := *file
	*file = w
	f()
	*file = old
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

func TestRefuseRemote(t *testing.T) {
	cases := []struct {
		allow   bool
		refs    []string
		refused bool
		says    string
	}{
		{false, []string{"../../testdata/charts/keeps-secret", ""}, false, ""},
		{false, []string{"oci://x/y"}, true, "pass --allow-remote"},
		{true, []string{"oci://x/y"}, false, "warning: running oci://x/y"},
		{false, []string{"./nonexistent"}, true, "path not found"},
		{true, []string{"~/chart"}, true, "path not found"},
		{false, []string{"../../testdata/charts/keeps-secret", "bitnami/redis"}, true, "bitnami/redis is not a chart on disk"},
		// The ref is printed with its credentials hidden, refused or not.
		{false, []string{"https://bob:hunter2@charts.example/x.tgz"}, true, "https://***@charts.example/x.tgz is not a chart on disk"},
		{true, []string{"https://bob:hunter2@charts.example/x.tgz"}, false, "warning: running https://***@charts.example/x.tgz"},
	}
	for _, c := range cases {
		var refused bool
		out := stderrOf(t, func() { refused = refuseRemote(c.allow, c.refs...) })
		if refused != c.refused || !strings.Contains(out, c.says) {
			t.Errorf("refuseRemote(%v, %q) = %v, %q; want %v and a message with %q", c.allow, c.refs, refused, out, c.refused, c.says)
		}
		if c.says == "" && out != "" {
			t.Errorf("refuseRemote(%v, %q) printed %q, want nothing", c.allow, c.refs, out)
		}
	}
}

// scan takes remote charts, so it refuses only a path that is not on disk (#50).
func TestRefuseMissing(t *testing.T) {
	cases := []struct {
		refs    []string
		refused bool
	}{
		{[]string{"../../testdata/charts/keeps-secret", ""}, false},
		{[]string{"oci://x/y", "bitnami/redis"}, false},
		{[]string{"./nonexistent"}, true},
		{[]string{"~/chart"}, true},
		{[]string{"nonexistent"}, true},
		{[]string{"../../testdata/charts/upgrade-v2-ok", "../../testdata/charts/upgrade-v0"}, true},
	}
	for _, c := range cases {
		var refused bool
		out := stderrOf(t, func() { refused = refuseMissing(c.refs...) })
		if refused != c.refused || refused != strings.Contains(out, "path not found") {
			t.Errorf("refuseMissing(%q) = %v, %q; want %v", c.refs, refused, out, c.refused)
		}
	}
}

// A chart or --from that starts with '-' would reach helm as a flag in the chart's place, so it is
// refused before anything runs, on disk or not. test and matrix check it through refuseRemote,
// scan through refuseMissing.
func TestRefuseDashRef(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("--debug", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, refs := range [][]string{
		{"--kubeconfig=/tmp/x"},
		{"--debug"}, // a directory of that name is on disk
		{"-x"},
		{"./--debug", "--post-renderer=x"},
	} {
		for name, refuse := range map[string]func() bool{
			"refuseMissing": func() bool { return refuseMissing(refs...) },
			"refuseRemote":  func() bool { return refuseRemote(true, refs...) },
		} {
			var refused bool
			out := stderrOf(t, func() { refused = refuse() })
			if !refused || !strings.Contains(out, "which helm reads as a flag") {
				t.Errorf("%s(%q) = %v, %q; want it refused as a flag", name, refs, refused, out)
			}
		}
	}
	// The same directory given as a path is a chart on disk.
	var refused bool
	if out := stderrOf(t, func() { refused = refuseMissing("./--debug") }); refused || out != "" {
		t.Errorf("refuseMissing(./--debug) = %v, %q; want a chart on disk", refused, out)
	}
}

func TestScanExit(t *testing.T) {
	for _, c := range []struct {
		strict      bool
		worst       string
		interrupted bool
		want        int
	}{
		{false, scenario.Fail, false, exitClean},
		{false, scenario.Inconclusive, false, exitClean},
		{false, scenario.Pass, true, exitIncomplete},
		{false, scenario.Fail, true, exitIncomplete},
		{true, scenario.Pass, false, exitClean},
		{true, scenario.Fail, false, exitFindings},
		{true, scenario.Inconclusive, false, exitIncomplete},
		{true, scenario.Pass, true, exitIncomplete},
		{true, scenario.Fail, true, exitFindings},
	} {
		if got := scanExit(c.strict, c.worst, c.interrupted); got != c.want {
			t.Errorf("scanExit(strict %v, %s, interrupted %v) = %d, want %d", c.strict, c.worst, c.interrupted, got, c.want)
		}
	}
}

// Only the tools found on PATH pass; the message names the missing ones, before any cluster (#58).
func TestRefuseMissingTools(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"kind", "helm"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	for _, c := range []struct {
		tools   []string
		refused bool
		missing string
	}{
		{[]string{"helm"}, false, ""},
		{[]string{"kind", "helm"}, false, ""},
		{[]string{"kind", "helm", "kubectl"}, true, "not found in PATH: kubectl."},
		{[]string{"kubectl", "oc"}, true, "not found in PATH: kubectl, oc."},
	} {
		var refused bool
		out := stderrOf(t, func() { refused = refuseMissingTools(c.tools...) })
		if refused != c.refused || !strings.Contains(out, c.missing) || (!refused && out != "") {
			t.Errorf("refuseMissingTools(%q) = %v, %q; want %v with %q", c.tools, refused, out, c.refused, c.missing)
		}
	}
}

// A -f value is a file, a URL or "-", never a chart repository, so a missing file is refused
// even when it has a slash and no "./", which refuseMissing would take for repo/chart (#68).
func TestRefuseMissingValues(t *testing.T) {
	for _, c := range []struct {
		files   []string
		refused bool
	}{
		{nil, false},
		{[]string{"../../testdata/charts/keeps-secret/values.yaml"}, false},
		{[]string{"-"}, false},
		{[]string{"https://example.invalid/values.yaml"}, false},
		{[]string{"valuse.yaml"}, true},
		{[]string{"../../testdata/charts/keeps-secret/values.yaml", "testdata/charts/x/values.yaml"}, true},
	} {
		var refused bool
		out := stderrOf(t, func() { refused = refuseMissingValues(c.files) })
		if refused != c.refused || refused != strings.Contains(out, "values file not found") {
			t.Errorf("refuseMissingValues(%q) = %v, %q; want %v", c.files, refused, out, c.refused)
		}
	}
}

// chart-upgrade named on the command line (or in the Action's scenarios input) with no
// --from-version would test nothing: it is SKIPPED, which counts for nothing, so a run whose other
// scenarios pass would exit 0 and look as if the upgrade was tested. It is refused before any
// cluster starts. Without --scenario the default set leaves chart-upgrade out quietly, as before.
func TestRefuseChartUpgradeWithoutFromVersion(t *testing.T) {
	for _, c := range []struct {
		only        []string
		fromVersion string
		refused     bool
	}{
		{nil, "", false},
		{[]string{"upgrade-without-values"}, "", false},
		{[]string{"upgrade-without-values", "chart-upgrade"}, "", true},
		{[]string{"chart-upgrade"}, "", true},
		{[]string{"chart-upgrade"}, "1.0.0", false},
		{[]string{"rollback"}, "", true},
		{[]string{"rollback"}, "1.0.0", false},
	} {
		var refused bool
		out := stderrOf(t, func() { refused = refuseChartUpgradeWithoutFromVersion(c.only, c.fromVersion) })
		if refused != c.refused || refused != strings.Contains(out, "--from-version") {
			t.Errorf("refuseChartUpgradeWithoutFromVersion(%q, %q) = %v, %q; want %v", c.only, c.fromVersion, refused, out, c.refused)
		}
	}
}

// version1 stands in for helm show chart: every chart is version 1.0.0.
func version1(string) (string, error) { return "1.0.0", nil }

func TestRefuseFromVersionWithoutFrom(t *testing.T) {
	const local = "../../testdata/charts/upgrade-v2-ok"
	cases := []struct {
		chart, from, fromVersion string
		refused                  bool
	}{
		{local, "", "", false},
		{local, "", "1.0.0", true},
		{local, "../../testdata/charts/upgrade-v1", "1.0.0", false},
		{"repo/chart", "", "1.0.0", false},
	}
	for _, c := range cases {
		var refused bool
		out := stderrOf(t, func() { refused = refuseFromVersion(c.chart, c.from, c.fromVersion, version1) })
		if refused != c.refused {
			t.Errorf("refuseFromVersion(%q, %q, %q) = %v, want %v", c.chart, c.from, c.fromVersion, refused, c.refused)
		}
		if refused && !strings.Contains(out, "needs --from") {
			t.Errorf("message %q does not say --from is needed", out)
		}
	}
}

func TestRefuseFromVersionThatALocalFromIsNot(t *testing.T) {
	const v1 = "../../testdata/charts/upgrade-v1"
	var refused bool
	out := stderrOf(t, func() { refused = refuseFromVersion("./chart", v1, "1.2.3", version1) })
	if !refused || !strings.Contains(out, "is version 1.0.0, not --from-version 1.2.3") {
		t.Errorf("refused = %v, %q; want a refusal naming both versions", refused, out)
	}
	out = stderrOf(t, func() {
		refused = refuseFromVersion("./chart", v1, "1.0.0", func(string) (string, error) { return "", errors.New("boom") })
	})
	if !refused || !strings.Contains(out, "could not read the version") {
		t.Errorf("refused = %v, %q; want a refusal when the version cannot be read", refused, out)
	}
	if refuseFromVersion("./chart", v1, "v1.0.0", version1) {
		t.Error("--from-version v1.0.0 was refused for a chart at 1.0.0; helm treats them as the same")
	}
	if refuseFromVersion("./chart", "repo/chart", "1.2.3", version1) {
		t.Error("a remote --from was refused; helm honours --version there")
	}
}

// A traffic flag that cannot work is refused before a cluster exists, not after the control
// traffic fails (#95).
func TestRefuseTraffic(t *testing.T) {
	for _, c := range []struct {
		target, path string
		refused      bool
	}{
		{"", "/", false},
		{"", "/healthz", false},
		{"", "", false},
		{"web:80", "", false},
		{"web:80", "/", false},
		{"web:1", "/", false},
		{"web:65535", "/healthz", false},
		{"", "healthz", true},
		{"", "/health z", true},
		{"", "/a\tb", true},
		{"http://web:80", "/", true},
		{"web:", "/", true},
		{"web:0", "/", true},
		{"web:65536", "/", true},
		{"web:http", "/", true},
		{"web:80:90", "/", true},
	} {
		var refused bool
		out := stderrOf(t, func() { refused = refuseTraffic(c.target, c.path) })
		if refused != c.refused {
			t.Errorf("refuseTraffic(%q, %q) = %v, want %v", c.target, c.path, refused, c.refused)
		}
		if refused && out == "" {
			t.Errorf("refuseTraffic(%q, %q) printed no message", c.target, c.path)
		}
	}
}

// A refusal names the value it rejected, but never the token a query can carry.
func TestRefuseTrafficRedactsTokens(t *testing.T) {
	for _, c := range []struct{ target, path string }{
		{"", "health?token=hunter2"},
		{"web:80?token=hunter2", "/"},
	} {
		var refused bool
		out := stderrOf(t, func() { refused = refuseTraffic(c.target, c.path) })
		if !refused {
			t.Fatalf("refuseTraffic(%q, %q) = false, want a refusal", c.target, c.path)
		}
		if !strings.Contains(out, "token=***") || strings.Contains(out, "hunter2") {
			t.Errorf("refuseTraffic(%q, %q) = %q, want the token hidden", c.target, c.path, out)
		}
	}
}

// A repeated --scenario runs once, in the order first given (#95).
func TestPickOnce(t *testing.T) {
	got, err := pick([]string{"reinstall", "reinstall", "upgrade-without-values"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name() != "reinstall" || got[1].Name() != "upgrade-without-values" {
		t.Errorf("pick = %v, want reinstall then upgrade-without-values", got)
	}
	if _, err := pick([]string{"nope"}); err == nil {
		t.Error("pick accepted an unknown scenario")
	}
}

// An opt-in scenario runs when it is named and is left out of a run that names none (#182).
func TestPickOptIn(t *testing.T) {
	all, err := pick(nil)
	if err != nil || len(all) != len(scenarios)-len(optIn) {
		t.Errorf("pick(nil) = %d scenarios, %v; want %d", len(all), err, len(scenarios)-len(optIn))
	}
	for _, s := range all {
		if optIn[s.Name()] {
			t.Errorf("pick(nil) runs %s, which is opt-in", s.Name())
		}
	}
	for name := range optIn {
		if got, err := pick([]string{name}); err != nil || len(got) != 1 || got[0].Name() != name {
			t.Errorf("pick(%s) = %v, %v", name, got, err)
		}
	}
}

// list-scenarios names every scenario and says which ones a plain run leaves out.
func TestListScenarios(t *testing.T) {
	var out strings.Builder
	listScenarios(&out)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(scenarios) {
		t.Fatalf("%d lines for %d scenarios:\n%s", len(lines), len(scenarios), out.String())
	}
	for i, s := range scenarios {
		if !strings.HasPrefix(lines[i], s.Name()+" ") {
			t.Errorf("line %d is %q, want %s", i, lines[i], s.Name())
		}
		if got := strings.HasSuffix(lines[i], " Runs only with --scenario "+s.Name()+"."); got != optIn[s.Name()] {
			t.Errorf("%s says it is opt-in: %v, want %v", s.Name(), got, optIn[s.Name()])
		}
	}
}

func TestCheckRotations(t *testing.T) {
	for _, ok := range []string{"*-webhook-tls/*", "hb-upgrade-ca/tls.crt", "*/ca.crt"} {
		if err := checkRotations([]string{ok}); err != nil {
			t.Errorf("checkRotations(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"webhook-tls", "/tls.crt", "ca/", "ns/secret/key", "[ca/tls.crt"} {
		if err := checkRotations([]string{bad}); err == nil {
			t.Errorf("checkRotations(%q) = nil, want an error", bad)
		}
	}
}

// #49 (1): a run cut short by Ctrl-C or SIGTERM never exits 0, whatever the scenarios that finished
// before it said. A finding they proved still exits 1.
func TestExitCode(t *testing.T) {
	for _, c := range []struct {
		worst       string
		interrupted bool
		want        int
	}{
		{scenario.Pass, false, exitClean},
		{scenario.Fail, false, exitFindings},
		{scenario.Inconclusive, false, exitIncomplete},
		{scenario.Pass, true, exitIncomplete},
		{scenario.Fail, true, exitFindings},
		{scenario.Inconclusive, true, exitIncomplete},
	} {
		if got := exitCode(c.worst, c.interrupted); got != c.want {
			t.Errorf("exitCode(%s, interrupted %v) = %d, want %d", c.worst, c.interrupted, got, c.want)
		}
	}
}

// Flags count on both sides of the chart, and nothing else is left over silently (#54).
func TestParseArgs(t *testing.T) {
	for _, c := range []struct {
		args   []string
		chart  string
		ok     bool
		strict bool
		files  string
		out    string
	}{
		{[]string{"./c", "--strict"}, "./c", true, true, "", ""},
		{[]string{"--strict", "./c"}, "./c", true, true, "", ""},
		{[]string{"--report-dir", "out", "./c", "--strict"}, "./c", true, true, "", "out"},
		{[]string{"-f", "a.yaml", "./c", "-f", "b.yaml"}, "./c", true, false, "a.yaml,b.yaml", ""},
		{[]string{"--strict"}, "", true, true, "", ""},
		{nil, "", true, false, "", ""},
		// A shell glob after one -f: b.yaml would be dropped, and the flags after it.
		{[]string{"./c", "-f", "a.yaml", "b.yaml", "--strict"}, "", false, false, "", ""},
		{[]string{"--strict", "./c", "./d"}, "", false, false, "", ""},
		{[]string{"./c", "--", "--strict"}, "", false, false, "", ""},
		{[]string{"./c", "--no-such-flag"}, "", false, false, "", ""},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		var files multiFlag
		fs.Var(&files, "f", "")
		strict := fs.Bool("strict", false, "")
		out := fs.String("report-dir", "", "")
		var chart string
		var ok bool
		msg := stderrOf(t, func() { chart, ok = parseArgs(fs, c.args) })
		if ok != c.ok || chart != c.chart {
			t.Errorf("parseArgs(%q) = %q, %v; want %q, %v (stderr %q)", c.args, chart, ok, c.chart, c.ok, msg)
			continue
		}
		if ok && (*strict != c.strict || files.String() != c.files || *out != c.out) {
			t.Errorf("parseArgs(%q): strict %v, -f %q, --report-dir %q; want %v, %q, %q", c.args, *strict, files.String(), *out, c.strict, c.files, c.out)
		}
	}
}

func TestDefaultTimeout(t *testing.T) {
	for name, run := range map[string]func([]string) int{"test": test, "matrix": matrixCmd} {
		if out := stderrOf(t, func() { run([]string{"-h"}) }); !strings.Contains(out, "(default 10m0s)") {
			t.Errorf("%s -h does not name a default timeout of ten minutes:\n%s", name, out)
		}
	}
}

// A values file passed with -f can hold the same secrets as --set, and helm quotes them back in
// schema errors, a chart's fail message or a Kubernetes "Invalid value" (#58 reviews, N3). Values
// under a key that names a credential or TLS material are redacted like --set values; the rest
// of the file is not, so image names and hosts stay readable in error text.
func TestFileSecrets(t *testing.T) {
	dir := t.TempDir()
	values := filepath.Join(dir, "values.yaml")
	if err := os.WriteFile(values, []byte(`
image: nginx-1.27
image: nginx-1.28
1: one
db:
  host: db.example.internal
  password: FileSecret-7f3a91
access:
  users:
    - name: alice
      token: tok-0a1b2c3d
auth:
  username: admin-user
  existingSecret: my-release-pg
  secretKeys:
    userPasswordKey: user-password
    password: pg-password-entry
  tlsSecretName: my-tls-cert
  passwordFile: /run/secrets/db-pass
  rootPasswordKey: root-password-key
apiToken: 12345678
apiKey: 0x1F2E3D4C
secretKey: aws-secret-0a1b
tls:
  key: |
    -----BEGIN PRIVATE KEY-----
    MIIEvQ
    -----END PRIVATE KEY-----
passwordUpdateJob:
  image:
    tag: latest-1001
extraEnv:
  - name: DB_PASSWORD
    value: EnvSecret-55aa
  - name: LOG_LEVEL
    value: debug-level
featureFlags:
  enabled: true
`), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other.yaml")
	if err := os.WriteFile(other, []byte("password: OtherFile-9e8d\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := fileSecrets([]string{values, "-", other + ",https://charts.example/values.yaml", filepath.Join(dir, "missing.yaml")})
	for _, want := range []string{
		"FileSecret-7f3a91", "tok-0a1b2c3d", "EnvSecret-55aa", "aws-secret-0a1b", "OtherFile-9e8d",
		"-----BEGIN PRIVATE KEY-----\nMIIEvQ\n-----END PRIVATE KEY-----\n",
		// As written, and as helm prints a number it read as float64.
		"12345678", "1.2345678e+07", "0x1F2E3D4C", "5.23124044e+08",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("fileSecrets is missing %q: %q", want, got)
		}
	}
	for _, not := range []string{
		"nginx-1.28", "db.example.internal", "alice", "admin-user", "my-release-pg", "user-password",
		"root-password-key", "pg-password-entry", "my-tls-cert", "/run/secrets/db-pass", "latest-1001", "debug-level", "true", "one",
	} {
		if slices.Contains(got, not) {
			t.Errorf("fileSecrets hides %q, which is not a secret: %q", not, got)
		}
	}
	if text := execx.Redact("password FileSecret-7f3a91 rejected", execx.SecretValues(got)); strings.Contains(text, "FileSecret") {
		t.Errorf("Redact left the value: %q", text)
	}
	// helm and Kubernetes quote a value in their errors: the PEM key with escaped line breaks.
	quotedPEM := strconv.Quote("-----BEGIN PRIVATE KEY-----\nMIIEvQ\n-----END PRIVATE KEY-----\n")
	if text := execx.Redact("invalid value "+quotedPEM, execx.SecretValues(got)); strings.Contains(text, "MIIEvQ") {
		t.Errorf("Redact left the quoted key: %q", text)
	}
}

// A summary can carry a chart's fail message. Printed raw, its newline starts a line that the
// Action's log reads as a workflow command, and its escape sequences reach the terminal (#58).
func TestOneLine(t *testing.T) {
	cases := map[string]string{
		"plain summary":                              "plain summary",
		"upgrade failed\n::warning::from chart":      "upgrade failed ::warning::from chart",
		"a\r\nb\tc":                                  "a  b c",
		"title\x1b]0;x\x07 and \x1b[2Jclear":         "title]0;x and [2Jclear",
		"c1 \u009b31m control":                       "c1 31m control",
		"del\x7f and nul\x00":                        "del and nul",
		"bidi \u202egnp.exe\u202c and \u2066x\u2069": "bidi gnp.exe and x",
		"line\u2028sep":                              "line sep",
		// The runner's older command form is read anywhere in a line, not only at its start.
		"x ##[error]from chart": "x ## [error]from chart",
		// Other line breaks become spaces too, so words do not run together.
		"a\u0085b\vc\fd": "a b c d",
		// A byte that is not UTF-8, as a summary cut at 600 bytes can end with, is replaced.
		"cut \xe2\x9c":          "cut \ufffd\ufffd",
		"unicode stays: çğış ✓": "unicode stays: çğış ✓",
	}
	for in, want := range cases {
		if got := oneLine(in); got != want {
			t.Errorf("oneLine(%q) = %q, want %q", in, got, want)
		}
	}
}

// Review of #122: a list under a credential key is a list of credentials (bitnami/mongodb's
// auth.passwords), and values keys such as a toleration's key, topologyKey, externalUrl and
// authType are not credentials, so a Kubernetes "Invalid value" about them keeps the value.
func TestFileSecretsListsAndCommonValuesKeys(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte(`
auth:
  passwords: [MongoPw-in-a-list]
  authType: basic-auth
apiKeys:
  - ApiKey-in-a-list
privateKey: PrivKey-77aa
tolerations:
  - key: node-role.kubernetes.io/control-plane
topologySpreadConstraints:
  - topologyKey: kubernetes.io/hostname
externalUrl: https://grafana.example.com
connectionTimeout: 30s-timeout
ca:
  key: CaKey-0c0c
`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := fileSecrets([]string{values})
	for _, want := range []string{"MongoPw-in-a-list", "ApiKey-in-a-list", "PrivKey-77aa", "CaKey-0c0c"} {
		if !slices.Contains(got, want) {
			t.Errorf("fileSecrets is missing %q: %q", want, got)
		}
	}
	for _, not := range []string{"node-role.kubernetes.io/control-plane", "kubernetes.io/hostname", "https://grafana.example.com", "basic-auth", "30s-timeout"} {
		if slices.Contains(got, not) {
			t.Errorf("fileSecrets hides %q, which is not a secret: %q", not, got)
		}
	}
}

// Second review of #122, checked with Helm v4.3.0: helm 4 merges every document of a values file,
// resolves aliases and merge keys, and reads 012345670 as octal, printing 2.739128e+06. Key names
// that hold a key themselves leak unless they are named, and ssl.key is TLS like tls.key.
func TestFileSecretsDocumentsAliasesKeysAndOctal(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte(`
shared: &pw AliasSecret-3c3c
base: &base
  password: MergedSecret-4d4d
db:
  password: *pw
  <<: *base
airflow:
  fernetKey: Fernet-5e5e
  jwtKey: Jwt-6f6f
storage:
  accountKey: Account-7a7a
  connectionString: Conn-8b8b
ssl:
  key: SslKey-9c9c
env:
  - name: STRIPE_KEY
    value: Stripe-0d0d
  - name: SORT_ORDER
    value: ascending-order
pin:
  apiToken: 012345670
  floatToken: 7654321.5
s3:
  secretAccessKey: S3Secret-2f2f
  secret_key: S3Secret-3a3a
  secret_access_key: S3Secret-4b4b
auth:
  userPasswordKey: user-password-entry
  adminTokenKey: admin-token-entry
tolerations:
  - key: dedicated-node
---
db:
  password: SecondDoc-1e1e
`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := fileSecrets([]string{values})
	for _, want := range []string{
		"AliasSecret-3c3c", "MergedSecret-4d4d", "Fernet-5e5e", "Jwt-6f6f", "Account-7a7a", "Conn-8b8b",
		"SslKey-9c9c", "Stripe-0d0d", "S3Secret-2f2f", "S3Secret-3a3a", "S3Secret-4b4b", "SecondDoc-1e1e", "012345670", "2.739128e+06", "2739128",
		"7654321.5", "7.6543215e+06",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("fileSecrets is missing %q: %q", want, got)
		}
	}
	for _, not := range []string{"12345670", "1.234567e+07", "ascending-order", "user-password-entry", "admin-token-entry", "dedicated-node"} {
		if slices.Contains(got, not) {
			t.Errorf("fileSecrets hides %q, which is not a secret or not how helm prints it: %q", not, got)
		}
	}
}

// After an interrupt no further scenario starts: each one left is INCONCLUSIVE "not run", so the
// sandbox cluster is deleted at once instead of after every remaining scenario's cleanup (#58).
func TestRunEachStopsStartingAfterAnInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var ran []string
	names := []string{"a", "b", "c"}
	got := runEach(ctx, execx.NewSandboxRunner(), names, func(i int) scenario.Result {
		ran = append(ran, names[i])
		if names[i] == "a" {
			cancel() // the interrupt arrives while a runs
		}
		return scenario.Result{Scenario: names[i], Verdict: scenario.Pass}
	}, nil)
	if !reflect.DeepEqual(ran, []string{"a"}) {
		t.Errorf("ran %v, want only a", ran)
	}
	if len(got) != 3 || got[0].Verdict != scenario.Pass {
		t.Fatalf("results %+v, want a's own result first and one per name", got)
	}
	for _, r := range got[1:] {
		if r.Verdict != scenario.Inconclusive || !strings.Contains(r.Summary, "not run") {
			t.Errorf("%s: %+v, want INCONCLUSIVE not run", r.Scenario, r)
		}
	}
}

// An unsupported or empty --k8s is a usage error before any cluster starts (#56).
func TestCheckVersions(t *testing.T) {
	for _, good := range []string{"1.34, 1.37", "1.36,"} {
		if err := checkVersions(good); err != nil {
			t.Errorf("checkVersions(%q): %v", good, err)
		}
	}
	for _, bad := range []string{"1.34,1.30", "", " , "} {
		if err := checkVersions(bad); err == nil {
			t.Errorf("checkVersions(%q) = nil, want an error", bad)
		}
	}
}

// A negative --run-timeout is refused, in test and matrix, before any tool or cluster is touched.
func TestNegativeRunTimeoutIsRefused(t *testing.T) {
	// No kind, helm or kubectl: if the refusal is ever lost, the command stops at the missing tools
	// with another message, instead of creating clusters (review of #175).
	t.Setenv("PATH", "")
	for name, cmd := range map[string]func([]string) int{"test": test, "matrix": matrixCmd} {
		var code int
		out := stderrOf(t, func() { code = cmd([]string{"--run-timeout", "-5m", t.TempDir()}) })
		if code != exitError || !strings.Contains(out, "--run-timeout must be 0 (no limit) or more, got -5m0s") {
			t.Errorf("%s --run-timeout -5m = %d, %q; want exit %d and the refusal", name, code, out, exitError)
		}
	}
	for _, d := range []time.Duration{0, time.Minute} {
		if out := stderrOf(t, func() {
			if refuseRunTimeout(d) {
				t.Errorf("refuseRunTimeout(%s) = true, want false", d)
			}
		}); out != "" {
			t.Errorf("refuseRunTimeout(%s) printed %q", d, out)
		}
	}
}

func TestMatrixRefusesAnUnsupportedVersionBeforeAnyCluster(t *testing.T) {
	if code := matrixCmd([]string{"--k8s", "1.29", t.TempDir()}); code != exitError {
		t.Errorf("exit %d, want %d", code, exitError)
	}
}

// #170: keys from real charts that held a secret and were not hidden, and S3 names with a
// storage prefix. Keys that name a key in a Secret stay readable.
func TestFileSecretsChartKeysAndPrefixedS3Names(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte(`
auth:
  replicaSetKey: RsKey-1a1a
ldap:
  bindpw: BindPw-2b2b
awsSecretAccessKey: AwsSecret-3c3c
aws_secret_access_key: AwsSecret-4d4d
minioSecretKey: MinioSecret-5e5e
s3SecretKey: S3Secret-6f6f
s3:
  passwordSecretKey: password-key-name
  awsSecretKeyName: s3-key-name
  existingSecretKey: existing-key-name
`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := fileSecrets([]string{values})
	for _, want := range []string{"RsKey-1a1a", "BindPw-2b2b", "AwsSecret-3c3c", "AwsSecret-4d4d", "MinioSecret-5e5e", "S3Secret-6f6f"} {
		if !slices.Contains(got, want) {
			t.Errorf("fileSecrets is missing %q: %q", want, got)
		}
	}
	for _, not := range []string{"password-key-name", "s3-key-name", "existing-key-name"} {
		if slices.Contains(got, not) {
			t.Errorf("fileSecrets hides %q, which names a key in a Secret: %q", not, got)
		}
	}
}

// #170, from Kadir's numbers: each key ten aliases of the one before made the walk ten times
// longer per level (5.9s at a8). helm rejects such a file anyway, but the walk must not stall first.
// A password at the bottom, under a credential key, must still be found.
func TestFileSecretsWalksAnAliasTargetOnce(t *testing.T) {
	var b strings.Builder
	b.WriteString("a0: &a0 [x, {password: Nested-7a7a}]\n")
	for i := 1; i <= 8; i++ {
		fmt.Fprintf(&b, "a%d: &a%d [%s]\n", i, i, strings.TrimSuffix(strings.Repeat(fmt.Sprintf("*a%d,", i-1), 10), ","))
	}
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan []string, 1)
	go func() { done <- fileSecrets([]string{values}) }()
	select {
	case got := <-done:
		if !slices.Contains(got, "Nested-7a7a") {
			t.Errorf("fileSecrets = %q, want the password under the aliases", got)
		}
	case <-time.After(time.Second):
		t.Fatal("fileSecrets took more than a second on eight levels of ten aliases")
	}
}

// The same node can hold a secret under one key and not under another: key is TLS material under
// tls, not under an anchor's own name. A node walked once must still be walked under a new parent.
func TestFileSecretsWalksAnAliasAgainUnderAnotherKey(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte("shared: &k {key: TlsKey-8b8b}\ntls: *k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := fileSecrets([]string{values}); !slices.Contains(got, "TlsKey-8b8b") {
		t.Errorf("fileSecrets = %q, want tls.key through the alias", got)
	}
}

// An item of tokens can be an alias. Where the anchor is defined, value is no credential.
func TestFileSecretsWalksAnAliasInAList(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte("ci: &ci {name: ci, value: Token-1a1a}\ntokens: [*ci]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := fileSecrets([]string{values}); !slices.Contains(got, "Token-1a1a") {
		t.Errorf("fileSecrets = %q, want the value of the aliased item", got)
	}
}

// helm resolves merge keys and aliases before a chart sees a value, so a credential has to be found
// however the file puts it together, and in the form helm gives it.
func TestFileSecretsReadsAMappingAsHelmDoes(t *testing.T) {
	for _, c := range []struct{ name, yaml string }{
		{"merge", "b: &b {alice: Pw-6f6f}\npasswords: {<<: *b}"},
		{"merge of a list", "b: &b {alice: Pw-6f6f}\npasswords: {<<: [{carol: x}, *b]}"},
		{"merge of a mapping in a list", "passwords: {<<: [{alice: Pw-6f6f}]}"},
		{"merge in a merge", "b: &b {alice: Pw-6f6f}\nc: &c {<<: [*b]}\npasswords: {<<: [*c]}"},
		{"merge of itself", "passwords: &a {alice: Pw-6f6f, <<: *a}"},
		{"key is an alias", "k: &k password\ndb: {*k : Pw-6f6f}"},
		{"env name from a merge", "n: &n {name: DB_PASSWORD}\nenv: [{<<: *n, value: Pw-6f6f}]"},
		{"env value from a merge", "v: &v {value: Pw-6f6f}\nenv: [{name: DB_PASSWORD, <<: *v}]"},
		// helm takes the last name in the file, merged or not.
		{"env name replaced by a merge", "env: [{name: LOG_LEVEL, value: Pw-6f6f, <<: {name: DB_PASSWORD}}]"},
		{"env name given twice", "env: [{name: LOG_LEVEL, name: DB_PASSWORD, value: Pw-6f6f}]"},
		{"binary", "password: !!binary UHctNmY2Zg=="},
	} {
		values := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(values, []byte(c.yaml+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := fileSecrets([]string{values}); !slices.Contains(got, "Pw-6f6f") {
			t.Errorf("%s: fileSecrets = %q, want the credential", c.name, got)
		}
	}
}

// #170: a map under a plural credential key holds credentials by name, like the list form. Keys in
// it that point at a Secret stay readable.
func TestFileSecretsMapUnderACredentialKey(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte(`
base: &base
  carol: CarolPw-7g7g
auth:
  passwords:
    alice: AlicePw-1a1a
    bob: BobPw-2b2b
    existingSecret: passwords-secret-name
    secretName: passwords-other-name
    key: passwords-key-name
  tokens:
    ci: CiToken-3c3c
    deployKey: DeployKey-4d4d
    usernameKey: username-key-name
    adminPasswordKey: admin-password-key
merged:
  passwords: {<<: *base}
listed:
  tokens:
    - name: ci-runner-name
      host: registry.example.com
      token: ListedToken-8h8h
    - name: other-runner-name
      host: other.example.com
      value: ListedValue-9i9i
      password: ListedPw-0j0j
nested:
  passwords:
    team:
      alice: NestedPw-5e5e
      ops:
        bob: DeepPw-6f6f
      shared: [SharedPw-1k1k]
      existingSecret: team-secret-name
      secretKeyRef: {name: ref-secret-name, key: ref-key-name}
  tokens:
    tls: {key: NestedTlsKey-2l2l}
    envRenderSecret: {DB_USERNAME: RenderUser-3m3m}
db:
  password:
    existingSecret: db-secret-name
    secretName: other-secret-name
    key: password-key
admin:
  secret:
    existingSecret: ""
    userKey: username
    adminUser: admin-user
passwordUpdateJob:
  resourcesPreset: micro-preset
`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := fileSecrets([]string{values})
	for _, want := range []string{"AlicePw-1a1a", "BobPw-2b2b", "CiToken-3c3c", "DeployKey-4d4d", "CarolPw-7g7g", "ListedToken-8h8h",
		"ListedValue-9i9i", "ListedPw-0j0j", "NestedPw-5e5e", "DeepPw-6f6f", "SharedPw-1k1k",
		"NestedTlsKey-2l2l", "RenderUser-3m3m"} {
		if !slices.Contains(got, want) {
			t.Errorf("fileSecrets is missing %q: %q", want, got)
		}
	}
	// A singular key holds a settings block, not credentials by name (review of #170).
	for _, not := range []string{"db-secret-name", "other-secret-name", "password-key", "username-key-name", "username", "admin-user", "micro-preset",
		"passwords-secret-name", "passwords-other-name", "passwords-key-name", "admin-password-key",
		"ci-runner-name", "registry.example.com", "other-runner-name", "other.example.com",
		"team-secret-name", "ref-secret-name", "ref-key-name"} {
		if slices.Contains(got, not) {
			t.Errorf("fileSecrets hides %q, which is no credential: %q", not, got)
		}
	}
}

// apiKeys and the other plural key names hold keys by name, as passwords does. In a list item, key is
// the key itself unless the item names a Secret it is in.
func TestFileSecretsMapOfKeys(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte(`
apiKeys:
  stripe: StripeKey-1a1a
  team: {sendgrid: SendgridKey-2b2b}
  existingSecret: api-keys-secret-name
signing_keys: {current: SigningKey-3c3c}
app:
  apiKeys:
    - name: ci-key-name
      key: ListedKey-4d4d
    - {secretName: listed-secret-name, key: listed-key-name}
    - {secretRef: {name: listed-ref-name}, key: listed-ref-key}
    - {username: listed-user-name, path: /listed-path, key: ListedKey-6f6f}
    - {displayName: listed-display-name, existingSecret: "", key: ListedKey-7a7a}
    - ScalarKey-5e5e
openaiApiKeys: {team: PrefixedKey-8b8b}
s3_secret_access_keys: [{name: prefixed-key-name, key: PrefixedKey-9c9c}]
licenseKeys: {prod: LicenseKey-1d1d}
auth:
  secretKeys: {adminPasswordKey: admin-password-entry, apiKeys: api-keys-entry}
tolerations:
  - key: node-role-name
`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := fileSecrets([]string{values})
	for _, want := range []string{"StripeKey-1a1a", "SendgridKey-2b2b", "SigningKey-3c3c", "ListedKey-4d4d", "ScalarKey-5e5e",
		"ListedKey-6f6f", "ListedKey-7a7a", "PrefixedKey-8b8b", "PrefixedKey-9c9c", "LicenseKey-1d1d"} {
		if !slices.Contains(got, want) {
			t.Errorf("fileSecrets is missing %q: %q", want, got)
		}
	}
	for _, not := range []string{"api-keys-secret-name", "ci-key-name", "listed-secret-name", "listed-key-name",
		"listed-ref-name", "listed-ref-key", "listed-user-name", "/listed-path", "listed-display-name", "prefixed-key-name",
		"admin-password-entry", "api-keys-entry", "node-role-name"} {
		if slices.Contains(got, not) {
			t.Errorf("fileSecrets hides %q, which is no credential: %q", not, got)
		}
	}
}

// adminPassword: {value: …} holds the credential one level down, beside the other ways to give it.
// Its other keys are settings, and a value under a key that is no credential stays readable.
func TestFileSecretsValueUnderACredentialKey(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte(`
adminPassword:
  value: AdminPw-1a1a
  existingSecret: admin-secret-name
  length: 32-characters
auth:
  apiKey: {plainText: ApiKey-2b2b}
  token:
    plain: PlainToken-3c3c
    valueFrom: {secretKeyRef: {name: token-secret-name, key: token-key-name}}
anchored: &pw {value: AliasPw-4d4d}
rootPassword: *pw
existingSecret: {value: existing-secret-name}
passwordSecretRef: {value: ref-secret-name}
replicas: {value: replica-count}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := fileSecrets([]string{values})
	for _, want := range []string{"AdminPw-1a1a", "ApiKey-2b2b", "PlainToken-3c3c", "AliasPw-4d4d"} {
		if !slices.Contains(got, want) {
			t.Errorf("fileSecrets is missing %q: %q", want, got)
		}
	}
	for _, not := range []string{"admin-secret-name", "32-characters", "token-secret-name", "token-key-name",
		"existing-secret-name", "ref-secret-name", "replica-count"} {
		if slices.Contains(got, not) {
			t.Errorf("fileSecrets hides %q, which is no credential: %q", not, got)
		}
	}
}

// Helm 3 reads the first document of a values file and ignores the rest, even when it is not YAML.
// yaml.v3 fails on the first document then, which left its password readable in the report.
func TestFileSecretsBeforeABrokenDocument(t *testing.T) {
	for name, body := range map[string]string{
		"unclosed quote": "password: FirstDoc-1a1a\n---\n\"oops: 1\n",
		"text":           "---\npassword: FirstDoc-1a1a\n--- \nnot: a: map\n",
		"CRLF":           "password: FirstDoc-1a1a\r\n---\r\n\toops: 1\r\n",
		"after the end":  "password: FirstDoc-1a1a\n...\n%oops\n",
		"in the middle":  "a: 1\n---\n\"oops: 1\n---\npassword: FirstDoc-1a1a\n",
		"inside a line":  "note: 'a --- b'\npassword: FirstDoc-1a1a\n---\n\"oops: 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			values := filepath.Join(t.TempDir(), "values.yaml")
			if err := os.WriteFile(values, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := fileSecrets([]string{values}); !slices.Contains(got, "FirstDoc-1a1a") {
				t.Errorf("fileSecrets = %q, want the password", got)
			}
		})
	}
}

// #170: env as a map, name to value, is the env list in another form. A value whose name marks
// a secret is hidden; the rest, and maps with other names, stay readable.
func TestFileSecretsEnvMap(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte(`
env:
  STRIPE_KEY: StripeKey-1a1a
  LOG_LEVEL: debug
extraEnv:
  DB_PASSWORD: DbPw-2b2b
  MAILGUN_KEY: MailgunKey-5e5e
  DB_HOST: postgres.db
app:
  envVars:
    API_TOKEN: Token-3c3c
  environment:
    AWS_SECRET_ACCESS_KEY: AwsKey-4d4d
master:
  extraEnvironmentVars:
    WEED_S3_SECRET_KEY: WeedKey-6f6f
labels:
  STRIPE_KEY: not-an-env
envRenderSecret:
  SMTP_RELAY: RenderSecret-7g7g
`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := fileSecrets([]string{values})
	for _, want := range []string{"StripeKey-1a1a", "DbPw-2b2b", "Token-3c3c", "AwsKey-4d4d", "MailgunKey-5e5e", "WeedKey-6f6f", "RenderSecret-7g7g"} {
		if !slices.Contains(got, want) {
			t.Errorf("fileSecrets is missing %q: %q", want, got)
		}
	}
	for _, not := range []string{"debug", "postgres.db", "not-an-env"} {
		if slices.Contains(got, not) {
			t.Errorf("fileSecrets hides %q, which is no secret: %q", not, got)
		}
	}
}

// An alias that names a node holding it is a cycle in yaml.v3's tree; fileSecrets must return
// instead of recursing until the stack overflows (review of #122).
func TestFileSecretsSurvivesASelfReferencingAlias(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte("a: &a [*a]\npassword: AfterTheCycle-5c5c\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := fileSecrets([]string{values}); !slices.Contains(got, "AfterTheCycle-5c5c") {
		t.Errorf("fileSecrets = %q, want the password after the cycle", got)
	}
}

// #164: a CI job limit kills helmbulance without a signal it can act on, so no cleanup runs and
// the final report is not written.
// --run-timeout ends the run from inside: the scenario running is cut short, the rest are "not
// run" and say why, and the caller still cleans up and writes the report.
func TestRunTimeoutEndsTheRunAndSaysSo(t *testing.T) {
	ctx, cancel := withRunTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	names := []string{"a", "b"}
	got := runEach(ctx, execx.NewSandboxRunner(), names, func(i int) scenario.Result {
		<-ctx.Done() // a scenario that would outlast the limit
		return scenario.Result{Scenario: names[i], Verdict: scenario.Inconclusive, Summary: "cut short"}
	}, nil)
	if len(got) != 2 || got[0].Summary != "cut short" {
		t.Fatalf("results %+v, want a's own result first", got)
	}
	if got[1].Verdict != scenario.Inconclusive || !strings.Contains(got[1].Summary, "not run: the run reached --run-timeout") {
		t.Errorf("b: %+v, want INCONCLUSIVE naming --run-timeout", got[1])
	}

	// 0, the default, sets no limit.
	ctx, cancel = withRunTimeout(t.Context(), 0)
	defer cancel()
	if _, ok := ctx.Deadline(); ok {
		t.Error("--run-timeout 0 set a deadline")
	}
}

// #164: the report is written before the first step and after each step but the last, so a run
// killed from outside leaves the results it had; the end of the run writes the final one.
func TestRunEachReportsProgress(t *testing.T) {
	var seen []int
	names := []string{"a", "b", "c"}
	runEach(t.Context(), execx.NewSandboxRunner(), names, func(i int) scenario.Result {
		return scenario.Result{Scenario: names[i], Verdict: scenario.Pass}
	}, func(done []scenario.Result) { seen = append(seen, len(done)) })
	if !reflect.DeepEqual(seen, []int{0, 1, 2}) {
		t.Errorf("progress after %v results, want [0 1 2]", seen)
	}
}

// A summary names objects, and a chart can name one after a password. The report hides it, and so
// does the line on the terminal, which a CI log keeps.
func TestSummariesOnTheTerminalHideSecrets(t *testing.T) {
	runner := execx.NewSandboxRunner()
	runner.Secrets = []string{"guard-0701"}
	names := []string{"a"}
	out := stdoutOf(t, func() {
		runEach(t.Context(), runner, names, func(int) scenario.Result {
			return scenario.Result{Scenario: "a", Verdict: scenario.Fail, Summary: "Secret/s-guard-0701 changed"}
		}, nil)
	})
	if want := "  FAIL: Secret/s-*** changed\n"; out != want {
		t.Errorf("runEach printed %q, want %q", out, want)
	}
}

// The lines scenarios log while they run go to a CI log too.
func TestHidingWriter(t *testing.T) {
	runner := execx.NewSandboxRunner()
	runner.Secrets = []string{"guard-0701"}
	var out strings.Builder
	line := "deleting clusterrole/r-guard-0701, not installing https://bob:pw-guard@charts.invalid/c.tgz\n"
	n, err := fmt.Fprint(hidingWriter{&out, runner}, line)
	if n != len(line) || err != nil {
		t.Errorf("wrote %d, %v; want %d, as io.Writer asks", n, err, len(line))
	}
	if got, want := out.String(), "deleting clusterrole/r-***, not installing https://***@charts.invalid/c.tgz\n"; got != want {
		t.Errorf("logged %q, want %q", got, want)
	}
}

// The same for scan, which names a Secret that uses lookup. This helm renders a new value every time.
func TestScanOnTheTerminalHidesSecrets(t *testing.T) {
	dir := t.TempDir()
	chart := filepath.Join(dir, "c")
	if err := os.MkdirAll(filepath.Join(chart, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		filepath.Join(chart, "Chart.yaml"):          "apiVersion: v2\nname: c\nversion: 0.1.0\n",
		filepath.Join(chart, "templates", "s.yaml"): `{{ lookup "v1" "Secret" "ns" "s" }}`,
		filepath.Join(dir, "helm"): `#!/bin/sh
[ "$1" = template ] || exit 0
echo x >> "$0.runs"
printf -- '---\n# Source: c/templates/s.yaml\napiVersion: v1\nkind: Secret\nmetadata: {name: s-guard-0701}\nstringData: {key: value-%s}\n' "$(wc -l < "$0.runs" | tr -d ' ')"
`,
	} {
		if err := os.WriteFile(name, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out := stdoutOf(t, func() {
		scanCmd([]string{chart, "--set", "auth.password=guard-0701", "--report-dir", filepath.Join(dir, "out")})
	})
	if !strings.Contains(out, "s-***") || strings.Contains(out, "guard-0701") {
		t.Errorf("want the Secret's name with the password hidden, scan printed:\n%s", out)
	}
}

// The partial report keeps the results so far, marks the rest "not run yet" and is not complete.
func TestWritePartial(t *testing.T) {
	dir := t.TempDir()
	rep := report.Report{SchemaVersion: report.SchemaVersion, Chart: "./chart"}
	writePartial(rep, execx.NewSandboxRunner(), time.Now(), []string{"a", "b"},
		[]scenario.Result{{Scenario: "a", Verdict: scenario.Fail, Summary: "found"}}, nil, dir)
	data, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got report.Report
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Complete || got.Verdict != scenario.Fail || len(got.Results) != 2 {
		t.Fatalf("partial report: complete=%v verdict=%s results=%+v", got.Complete, got.Verdict, got.Results)
	}
	if got.Results[1].Verdict != scenario.Inconclusive || !strings.HasPrefix(got.Results[1].Summary, "not run yet") {
		t.Errorf("b: %+v, want INCONCLUSIVE not run yet", got.Results[1])
	}
}

// A partial report that cannot be written is said, and one that can is not complained about.
func TestWritePartialSaysWhenItCannotWrite(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	write := func(dir string) string {
		return stderrOf(t, func() { writePartial(report.Report{}, execx.NewSandboxRunner(), time.Now(), nil, nil, nil, dir) })
	}
	if out := write(file); !strings.Contains(out, "could not write the partial report") {
		t.Errorf("into a file: %q", out)
	}
	if out := write(filepath.Join(dir, "ok")); out != "" {
		t.Errorf("into a directory: %q", out)
	}
}

// A matrix's partial report goes through matrix.Attribute like the final one: an install that
// failed on the only version run so far is not yet blamed on that Kubernetes version (review of
// #177). Without it the partial report.json and SARIF said FAIL HB-K8S-001.
func TestWritePartialMatrixIsAttributed(t *testing.T) {
	dir := t.TempDir()
	rep := report.Report{SchemaVersion: report.SchemaVersion, Chart: "./chart"}
	failed := scenario.Result{Scenario: "k8s-1.36", Verdict: scenario.Fail, Summary: "the chart did not install",
		Findings: []scenario.Finding{{ID: "HB-K8S-001", Evidence: []string{"Error: template: chart/templates/x.yaml: nil pointer"}}}}
	writePartial(rep, execx.NewSandboxRunner(), time.Now(), []string{"k8s-1.36", "k8s-1.37"},
		[]scenario.Result{failed}, matrix.Attribute, dir)
	data, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got report.Report
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Verdict != scenario.Inconclusive || len(got.Results[0].Findings) != 0 {
		t.Errorf("partial matrix report: verdict %s, first result %+v; want INCONCLUSIVE with no HB-K8S-001", got.Verdict, got.Results[0])
	}
}

// The shapes from #203: short lines of an htpasswd file and of a config under a credential key,
// as a chart's {{ fail (toYaml .Values) }} prints them, are hidden through the runner.
func TestSetSecretsHidesShortSecretLines(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	body := "auth:\n  htpasswd: |\n    alice:Pw1a2b3c\n    bob:Pw4d5e6f\n  password: |\n    token=Tk-91xq7\n    url=https://example.com\n"
	if err := os.WriteFile(values, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := execx.NewSandboxRunner()
	setSecrets(runner, []string{"cert=Set-1a1a\nSet-2b2b"}, []string{values})
	_, stderr, _ := runner.RunCapture(t.Context(), "/bin/sh", "-c", `cat "$0" >&2; printf 'cert: |\n  Set-1a1a\n  Set-2b2b\n' >&2; exit 1`, values)
	for _, leak := range []string{"Pw1a2b3c", "Pw4d5e6f", "Tk-91xq7", "example.com", "Set-1a1a", "Set-2b2b"} {
		if strings.Contains(string(stderr), leak) {
			t.Errorf("stderr shows %q:\n%s", leak, stderr)
		}
	}
	if !strings.Contains(string(stderr), "  htpasswd: |\n") {
		t.Errorf("stderr lost the keys:\n%s", stderr)
	}
}
