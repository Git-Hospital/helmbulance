// Command helmbulance runs day-two scenarios against a Helm chart in a disposable kind cluster.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/Git-Hospital/helmbulance/internal/execx"
	"github.com/Git-Hospital/helmbulance/internal/helm"
	"github.com/Git-Hospital/helmbulance/internal/kube"
	"github.com/Git-Hospital/helmbulance/internal/matrix"
	"github.com/Git-Hospital/helmbulance/internal/oracle"
	"github.com/Git-Hospital/helmbulance/internal/report"
	"github.com/Git-Hospital/helmbulance/internal/sandbox"
	"github.com/Git-Hospital/helmbulance/internal/scan"
	"github.com/Git-Hospital/helmbulance/internal/scenario"

	"gopkg.in/yaml.v3"
)

// Exit codes.
const (
	exitClean      = 0
	exitFindings   = 1
	exitError      = 2
	exitIncomplete = 3 // a scenario could not finish, e.g. the chart did not install
)

var scenarios = []scenario.Scenario{
	scenario.UpgradeValues{},
	scenario.ChartUpgrade{},
	scenario.Rollback{},
	scenario.ZeroDowntime{},
	scenario.Reinstall{},
	scenario.GitopsRender{},
	scenario.NetworkIsolation{},
}

// optIn are the scenarios that run only when --scenario names them: new ones whose verdicts have
// not been tried on enough charts to be part of every run (#182).
var optIn = map[string]bool{scenario.NetworkIsolation{}.Name(): true}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// oneLine makes a summary safe to print as one terminal line. A summary can carry a chart's own
// error text: after a newline in it, a line that starts with "::" is a workflow command in the
// Action's log (#58), the runner's older "##[command]" form works anywhere in a line, and escape
// sequences would act on the terminal. Line breaks and tabs become spaces; other control
// characters, and the bidirectional overrides that reorder what is shown, are dropped; "##[" gets
// a space. The Action also stops workflow commands while Helmbulance runs. report.md is escaped on
// its own and goes to the job summary, not the log.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == '\v' || r == '\f' || r == 0x85 ||
			r == '\u2028' || r == '\u2029':
			return ' '
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			return -1
		case (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069):
			return -1
		}
		return r
	}, s)
	return strings.ReplaceAll(s, "##[", "## [")
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(exitError)
	}
	switch os.Args[1] {
	case "test":
		os.Exit(test(os.Args[2:]))
	case "matrix":
		os.Exit(matrixCmd(os.Args[2:]))
	case "scan":
		os.Exit(scanCmd(os.Args[2:]))
	case "list-scenarios":
		listScenarios(os.Stdout)
	default:
		usage()
		os.Exit(exitError)
	}
}

func listScenarios(w io.Writer) {
	for _, s := range scenarios {
		note := ""
		if optIn[s.Name()] {
			note = " Runs only with --scenario " + s.Name() + "."
		}
		fmt.Fprintf(w, "%-24s %s%s\n", s.Name(), s.Description(), note)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `Usage:
  helmbulance test <chart> [-f values.yaml]... [--set key=value]... [flags]
  helmbulance matrix <chart> [-f values.yaml]... [--set key=value]... [--k8s 1.34,1.37]
  helmbulance scan <chart-dir> [-f values.yaml]... [--from-version 1.2.3 [--from repo/chart]] [--strict]
  helmbulance list-scenarios
`)
}

func test(args []string) int {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	var files, sets, only, rotations multiFlag
	fs.Var(&files, "f", "values file (repeatable)")
	fs.Var(&rotations, "expected-rotation", "Secret key the chart changes on purpose, as secret/key with * globs, e.g. '*-webhook-tls/*' (repeatable); it is named in the summary, not reported")
	fs.Var(&sets, "set", "install-time value, key=value (repeatable). Values of four or more characters are hidden in reports. Upgrades test what happens when it is left out.")
	fs.Var(&only, "scenario", "run only this scenario (repeatable)")
	cluster := fs.String("cluster", "", "reuse a sandbox cluster created earlier by helmbulance")
	keep := fs.Bool("keep-cluster", false, "keep the sandbox cluster after the run")
	nodeImage := fs.String("node-image", "", "kind node image")
	timeout := fs.Duration("timeout", 10*time.Minute, "timeout for each install or upgrade")
	runTimeout := fs.Duration("run-timeout", 0, runTimeoutUsage)
	out := fs.String("report-dir", "helmbulance-report", "where to write report.md, report.json and report.sarif")
	from := fs.String("from", "", "chart to upgrade from in chart-upgrade (repo/chart, oci://… or a path); defaults to the chart under test")
	fromVersion := fs.String("from-version", "", "chart version to upgrade from; enables the chart-upgrade scenario. A local chart also needs --from")
	trafficTarget := fs.String("traffic-target", "", "Service and port that zero-downtime sends requests to, as service:port with a numeric port (no scheme or brackets); default: the most HTTP-like Service port")
	trafficPath := fs.String("traffic-path", "/", "path that zero-downtime requests; it must answer 2xx")
	allowRemote := fs.Bool("allow-remote", false, "run a chart from a repository, OCI registry or URL; it runs without the third-party protections, which arrive in v0.3")

	chart, ok := parseArgs(fs, args)
	if !ok {
		return exitError
	}
	if chart == "" {
		usage()
		return exitError
	}
	// Tools first: refuseFromVersion already runs helm.
	if refuseRunTimeout(*runTimeout) || refuseMissingTools(clusterTools...) || refuseRemote(*allowRemote, chart, *from) || refuseMissingValues(files) ||
		refuseFromVersion(chart, *from, *fromVersion, localVersion) || refuseChartUpgradeWithoutFromVersion(only, *fromVersion) || refuseTraffic(*trafficTarget, *trafficPath) {
		return exitError
	}
	if err := checkRotations(rotations); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitError
	}

	ctx, stop := interruptContext()
	defer stop()
	ctx, stopTimeout := withRunTimeout(ctx, *runTimeout)
	defer stopTimeout()

	selected, err := pick(only)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitError
	}
	if *fromVersion == "" && len(only) == 0 {
		selected = without(without(selected, "chart-upgrade"), "rollback")
	}

	runner := execx.NewSandboxRunner()
	setSecrets(runner, sets, files)
	runner.Paths = localPaths()
	started := time.Now()
	warnUnrecorded(ctx, runner)

	var c *sandbox.Cluster
	if *cluster != "" {
		c, err = sandbox.Open(*cluster)
	} else if c, err = sandbox.NewCluster(); err == nil {
		// Print the name before kind runs, so an interrupt during creation still leaves it on screen.
		fmt.Printf("Creating sandbox cluster %s…\n", c.Name)
		err = c.Create(ctx, runner, *nodeImage)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitError
	}
	if !*keep && *cluster == "" {
		defer func() {
			fmt.Println("Deleting sandbox cluster…")
			if err := c.Delete(context.Background(), runner); err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
		}()
	} else {
		fmt.Printf("Sandbox cluster: %s (reuse with --cluster %s)\n", c.Name, c.Name)
	}

	hasher, err := oracle.NewHasher()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitError
	}
	h := &helm.Client{Runner: runner, Kubeconfig: c.Kubeconfig, Timeout: *timeout}
	env := &scenario.Env{
		Runner: runner,
		Helm:   h,
		Kube:   &kube.Client{Runner: runner, Kubeconfig: c.Kubeconfig},
		Hasher: hasher,
		Chart:  chart,
		Values: helm.Values{Files: files, Sets: sets},
		Log:    hidingWriter{os.Stderr, runner},

		From:          *from,
		FromVersion:   *fromVersion,
		TrafficTarget: *trafficTarget,
		TrafficPath:   *trafficPath,

		ExpectedRotation: rotations,
	}

	rep := &report.Report{
		SchemaVersion:    report.SchemaVersion,
		Hide:             runner.Hide,
		Chart:            runner.HidePaths(chart),
		ValuesFiles:      hidePaths(runner, files),
		SetKeys:          execx.SetKeys(sets),
		ExpectedRotation: rotations,
		HelmVersion:      h.Version(ctx),
		Cluster:          c.Name,
		Started:          started,
	}
	var names []string
	for _, s := range selected {
		names = append(names, s.Name())
	}
	rep.Results = runEach(ctx, runner, names, func(i int) scenario.Result {
		fmt.Printf("▶ %s\n", names[i])
		return selected[i].Run(ctx, env)
	}, func(done []scenario.Result) { writePartial(*rep, runner, started, names, done, nil, *out) })
	rep.Duration = time.Since(started).Round(time.Second).String()
	rep.Commands = runner.Transcript()
	rep.Complete = true

	if err := rep.Write(*out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitError
	}
	fmt.Printf("Report: %s/report.md\n", *out)

	return exitCode(rep.Worst(), ctx.Err() != nil)
}

// pick returns the scenarios names asks for, or without names every one that is not opt-in.
func pick(names []string) ([]scenario.Scenario, error) {
	if len(names) == 0 {
		return slices.DeleteFunc(slices.Clone(scenarios), func(s scenario.Scenario) bool { return optIn[s.Name()] }), nil
	}
	var out []scenario.Scenario
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		found := false
		for _, s := range scenarios {
			if s.Name() == n {
				out = append(out, s)
				found = true
			}
		}
		if !found {
			return nil, errors.New("unknown scenario: " + n)
		}
	}
	return out, nil
}

// parseArgs parses the flags on both sides of the chart and returns the chart. Go's flag parsing
// stops at the first argument that is not a flag, so without the second parse every flag after the
// chart was dropped without a word (#54). Any other argument is refused: a values file that a
// shell glob expanded after one -f would otherwise be ignored, and the flags after it with it.
func parseArgs(fs *flag.FlagSet, args []string) (string, bool) {
	var chart string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		chart, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return "", false
	}
	if chart == "" && fs.NArg() > 0 {
		chart = fs.Arg(0)
		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return "", false
		}
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q: give one chart, and -f once for each values file\n", fs.Arg(0))
		return "", false
	}
	return chart, true
}

// refuseRemote stops a run on a chart that is not on disk unless --allow-remote was given. A chart
// from a repository, OCI registry or URL is someone else's, and the protections for third-party
// charts (architecture §4) do not exist yet: a privileged pod in the sandbox is root on the Docker
// host. This guards against running one by accident; it is not a protection.
func refuseRemote(allow bool, refs ...string) bool {
	if refuseMissing(refs...) {
		return true
	}
	for _, ref := range refs {
		if ref == "" || helm.IsLocal(ref) {
			continue
		}
		if !allow {
			fmt.Fprintf(os.Stderr, "%s is not a chart on disk. Charts from a repository, OCI registry or URL run without the third-party protections, which arrive in v0.3.\nRead the chart first; if you trust it, pass --allow-remote.\n", execx.RedactURLs(ref))
			return true
		}
		fmt.Fprintf(os.Stderr, "warning: running %s without the third-party protections (--allow-remote)\n", execx.RedactURLs(ref))
	}
	return false
}

// refuseMissing stops a run on a ref that helm reads only as a path and that is not on disk. That
// is a typo, and a run on it would only report that it could not render the chart (#50). A ref
// that starts with '-' is stopped too, on disk or not: helm would read it as a flag in the chart's
// place.
func refuseMissing(refs ...string) bool {
	for _, ref := range refs {
		if strings.HasPrefix(ref, "-") {
			r := execx.RedactURLs(ref)
			fmt.Fprintf(os.Stderr, "chart or --from %s starts with '-', which helm reads as a flag; give a directory of that name as ./%s\n", r, r)
			return true
		}
		if ref != "" && !helm.IsLocal(ref) && helm.IsPath(ref) {
			fmt.Fprintf(os.Stderr, "path not found: %s\n", ref)
			return true
		}
	}
	return false
}

// clusterTools are what test and matrix call: kind for the sandbox, helm and kubectl inside it.
var clusterTools = []string{"kind", "helm", "kubectl"}

// refuseMissingTools refuses a run when a tool it calls is not on PATH. Without the check, test and
// matrix create a cluster first and only then fail on the missing tool, as INCONCLUSIVE with a
// message about cleanup (#58). scan renders with helm only.
func refuseMissingTools(tools ...string) bool {
	var missing []string
	for _, t := range tools {
		if _, err := exec.LookPath(t); err != nil {
			missing = append(missing, t)
		}
	}
	if len(missing) == 0 {
		return false
	}
	fmt.Fprintf(os.Stderr, "not found in PATH: %s. This command needs %s.\n", strings.Join(missing, ", "), strings.Join(tools, ", "))
	return true
}

// setSecrets gives the runner the values to hide from reports: the --set values, and the secret
// values of local -f files, and the short lines of the multi-line ones.
func setSecrets(runner *execx.Runner, sets, files []string) {
	values := fileSecrets(files)
	runner.Secrets = append(execx.SetValues(sets), execx.SecretValues(values)...)
	runner.SecretLines = execx.SecretLines(append(execx.SetValues(sets), values...))
}

// fileSecrets returns the values in local -f files that a key names as a credential or TLS
// material, so they are redacted like --set values: helm quotes values back in schema errors, a
// chart's fail message and Kubernetes "Invalid value" errors. The leaf's own key counts
// (db.password, users[].token, tls.key, apiKey), and so do an env item {name: DB_PASSWORD,
// value: …}, an env map {DB_PASSWORD: …}, a plural credential map {passwords: {alice: …}} or
// {apiKeys: {stripe: …}}, adminPassword: {value: …} and envRenderSecret. Other keys under a singular
// parent such as auth or passwordUpdateJob do not, and keys that name a Secret or a key in one
// (existingSecret, secretName, secretKeys.*, userPasswordKey) are not secrets. Other values stay
// readable in error text (image names, hosts, user names). The file is read as YAML nodes, so a
// repeated key or a non-string key does not hide the rest of it, as it would with yaml.Unmarshal
// into a map; a file that cannot be read or parsed is skipped, and helm reports it. -f takes a
// comma list too.
func fileSecrets(files []string) []string {
	var out []string
	for _, arg := range files {
		for _, f := range strings.Split(arg, ",") {
			if f == "" || f == "-" || strings.Contains(f, "://") {
				continue
			}
			b, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			out = append(out, documentSecrets(b)...)
		}
	}
	return out
}

// documentSecrets returns the secrets of every document in a values file: Helm 4 reads them all, so
// a later one can hold a password too (review of #122). Helm 3 reads the first and ignores the rest,
// even one that is not YAML, while yaml.v3 fails on the first document when the next one is broken.
// After an error each document is therefore read on its own.
func documentSecrets(b []byte) []string {
	var out []string
	dec := yaml.NewDecoder(bytes.NewReader(b))
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			break
		}
		out = secretScalars(&doc, "", out, 0, map[walked]bool{})
	}
	for _, part := range documentStart.Split(string(b), -1) {
		var doc yaml.Node
		if yaml.Unmarshal([]byte(part), &doc) == nil {
			out = secretScalars(&doc, "", out, 0, map[walked]bool{})
		}
	}
	return out
}

// documentStart matches the --- or ... line between two documents.
var documentStart = regexp.MustCompile(`(?m)^(?:---|\.\.\.)(?:[ \t\r]|$)`)

// walked is a node secretScalars went through, under the key it was under.
type walked struct {
	n      *yaml.Node
	parent string
}

// secretScalars walks a YAML node and appends the scalars that fileSecrets keeps. parent is the
// key the node is under, so tls.key and ca.key count while a toleration's key does not.
func secretScalars(n *yaml.Node, parent string, out []string, depth int, seen map[walked]bool) []string {
	// An alias can name a node that holds it (a: &a [*a]), which yaml.v3 returns as a cycle; helm
	// rejects such a file, so the walk stops instead of overflowing the stack (review of #122).
	if depth > maxValuesDepth {
		return out
	}
	// Each use of an alias leads to the same node, so a list of ten aliases to a list of ten
	// aliases is walked ten times per level unless a node already walked under the same parent is
	// skipped: its scalars are in out already (#170).
	if n.Kind != yaml.ScalarNode && n.Kind != yaml.AliasNode {
		if seen[walked{n, parent}] {
			return out
		}
		seen[walked{n, parent}] = true
	}
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		// An item of tokens: [{name: …, token: …}] is a settings block, not a map of credentials by
		// name, so it is walked under a parent that credentialCollection does not match.
		p := parent
		if n.Kind == yaml.SequenceNode && credentialCollection(parent) {
			p = parent + "[]"
		}
		for _, c := range n.Content {
			out = secretScalars(c, p, out, depth+1, seen)
		}
	case yaml.AliasNode:
		if n.Alias != nil {
			out = secretScalars(n.Alias, parent, out, depth+1, seen)
		}
	case yaml.MappingNode:
		// env: {STRIPE_KEY: …} is the map form of an env list, so its keys are env names (#170).
		envMap := envMapParents[strings.ToLower(parent)]
		// passwords: {alice: …} holds credentials by user name, like the list form (#170). Checked
		// here, by parent, so a merge key or an alias inside the map counts too (review of #170).
		credMap := credentialCollection(parent)
		// An item of tokens: [{name: …, host: …, value: …}] is read like an env item: value, password
		// and token are hidden, name and host stay readable (#199).
		// In apiKeys: [{name: ci, key: …}] key is the API key itself, unless the item names a Secret.
		credItem, keyItem := false, false
		if p, ok := strings.CutSuffix(parent, "[]"); ok {
			credItem, keyItem = credentialCollection(p), keyCollection(p)
		}
		// adminPassword: {value: …} gives the credential beside other ways to set it (existingSecret,
		// valueFrom). Only the keys that say "this is the value" count; the rest are settings.
		inCredential := secretKey(parent)
		// grafana's envRenderSecret: {NAME: value} is rendered into a Secret, so every value is one.
		allSecret := strings.EqualFold(parent, "envRenderSecret")
		entries := mappingEntries(n)
		envSecret := false
		for _, e := range entries {
			// Any name counts: helm applies merge keys and repeated keys in the order of the file, so a
			// later one can replace the item's own.
			if e.key.Value == "name" && e.value.Kind == yaml.ScalarNode && envSecretName(e.value.Value) {
				envSecret = true
			}
			if namesSecret(e.key.Value) && (e.value.Kind != yaml.ScalarNode || e.value.Value != "") {
				keyItem = false
			}
		}
		for _, e := range entries {
			k, v := e.key, e.value
			secret := secretKey(k.Value) || tlsKey(parent, k.Value)
			switch {
			case v.Kind == yaml.ScalarNode && (secret || allSecret || (envSecret && k.Value == "value") ||
				(inCredential && literalKeys[strings.ToLower(k.Value)]) ||
				(envMap && envSecretName(k.Value)) || (credMap && !credentialReference(k.Value)) ||
				(credItem && strings.EqualFold(k.Value, "value")) || (keyItem && strings.EqualFold(k.Value, "key"))):
				out = append(out, scalarForms(v)...)
				continue
			case v.Kind == yaml.SequenceNode && (secret || (credMap && !credentialReference(k.Value))):
				// A list under a credential key holds credentials too, as bitnami/mongodb's
				// auth.passwords does (review of #122), and so does one inside a credential map (#199).
				for _, item := range v.Content {
					if item = resolveAlias(item); item.Kind == yaml.ScalarNode {
						out = append(out, scalarForms(item)...)
					}
				}
			}
			if strings.EqualFold(k.Value, "secretKeys") {
				continue
			}
			// passwords: {team: {alice: …}} still holds credentials by name, at any depth, so a map
			// inside a credential map is walked under the same parent. Secret references in it
			// (existingSecret, secretKeyRef: {name: …, key: …}) stay readable by credentialReference (#199).
			// A key that gives its own map a meaning (tls, envRenderSecret) keeps its name, so that
			// tokens: {tls: {key: …}} is still TLS material.
			child := k.Value
			if credMap && !tlsParents[strings.ToLower(k.Value)] && !strings.EqualFold(k.Value, "envRenderSecret") {
				child = parent
			}
			out = secretScalars(v, child, out, depth+1, seen)
		}
	}
	return out
}

// secretKey reports whether a values key holds a secret: ValuesKeyClass calls it a credential or TLS,
// and it is not a reference to one (existingSecret, secretName, userPasswordKey, a …Ref, Path or
// File). A key ending in Key whose other words already name a credential (userPasswordKey,
// adminPasswordKey) names a key inside a Secret; apiKey, secretKey and privateKey are keys
// themselves.
func secretKey(key string) bool {
	if keyNames[strings.ToLower(key)] {
		return true
	}
	if oracle.ValuesKeyClass(key) == oracle.ClassOther {
		return false
	}
	k := strings.ToLower(key)
	if referenceKey(key) {
		return false
	}
	// Compared without _ and -, so secret_key and secret-access-key are read like secretKey and
	// secretAccessKey, the S3 names (review of #122). A storage prefix is dropped first, so that
	// awsSecretAccessKey, minioSecretKey and s3SecretKey are the key itself, while
	// passwordSecretKey still names a key in a Secret (#170).
	n := strings.NewReplacer("_", "", "-", "").Replace(k)
	for _, p := range []string{"aws", "minio", "s3", "gcs"} {
		if t, ok := strings.CutPrefix(n, p); ok {
			n = t
			break
		}
	}
	switch n {
	case "apikey", "secretkey", "secretaccesskey", "privatekey", "accesskey", "encryptionkey", "signingkey", "masterkey":
		return true
	}
	// userPasswordKey and adminTokenKey name a key in a Secret; jwtKey is the key itself.
	if trimmed, ok := strings.CutSuffix(k, "key"); ok {
		for _, w := range []string{"password", "passwd", "token", "secret", "credential"} {
			if strings.Contains(trimmed, w) {
				return false
			}
		}
	}
	return true
}

// referenceKey reports whether a key names a Secret, a key in one or a file rather than holding a
// secret: existingSecret, secretName, a …Ref, Path or File, secretKeys, which maps keys to the
// names of keys in a Secret, and key, as in {secretName: …, key: …}.
func referenceKey(key string) bool {
	k := strings.ToLower(key)
	if strings.HasPrefix(k, "existing") || k == "secretkeys" || k == "key" {
		return true
	}
	for _, suffix := range []string{"name", "ref", "path", "file", "filename"} {
		if strings.HasSuffix(k, suffix) {
			return true
		}
	}
	return false
}

// namesSecret reports whether a key names a Secret, so that a key beside it is the name of an entry
// in that Secret: secretName, existingSecret, secretRef. Narrower than referenceKey, which also takes
// username, displayName and path, the settings of a key that is given in place.
func namesSecret(key string) bool {
	k := strings.ToLower(key)
	return strings.HasPrefix(k, "existing") || strings.HasSuffix(k, "ref") || (strings.Contains(k, "secret") && strings.HasSuffix(k, "name"))
}

// literalKeys are the keys under a credential key that hold the credential itself, as in
// adminPassword: {value: …, existingSecret: …}.
var literalKeys = map[string]bool{"value": true, "plain": true, "plaintext": true}

// maxValuesDepth bounds how deep secretScalars follows a values file; real ones stay far below it.
const maxValuesDepth = 1000

// keyNames are values keys that hold a key or a connection string although ValuesKeyClass does
// not class them (review of #122): fernetKey is Airflow's, accountKey Azure Storage's,
// replicaSetKey bitnami/mongodb's and bindpw (the LDAP bind password) bitnami/postgresql's (#170).
var keyNames = map[string]bool{
	"fernetkey": true, "accountkey": true, "storagekey": true, "storageaccountkey": true, "sharedkey": true,
	"hmackey": true, "sessionkey": true, "cookiekey": true, "licensekey": true, "connectionstring": true,
	"replicasetkey": true, "bindpw": true,
}

// tlsParents are the parents under which a key named key or crt is TLS material: tls.key and
// ca.key as before, and ssl.key or https.key. A list, so that a toleration's key stays readable.
var tlsParents = map[string]bool{
	"tls": true, "ssl": true, "ca": true, "https": true, "mtls": true, "cert": true, "certs": true,
	"certificate": true, "certificates": true, "x509": true,
}

func tlsKey(parent, key string) bool {
	return oracle.KeyClass(parent+"."+key) == oracle.ClassTLS ||
		(strings.EqualFold(key, "key") && tlsParents[strings.ToLower(parent)])
}

// credentialCollection reports whether a values key holds credentials by name, as
// auth.passwords: {alice: …}, tokens: {ci: …} and apiKeys: {stripe: …} do. Only a plural key counts:
// a singular one is a settings block (passwordUpdateJob: {…}, secret: {existingSecret: …,
// userKey: password}), whose credentials are found by their own keys.
func credentialCollection(key string) bool {
	if keyCollection(key) {
		return true
	}
	k := strings.ToLower(key)
	return secretKey(key) && (strings.HasSuffix(k, "passwords") || strings.HasSuffix(k, "tokens"))
}

// keyCollections end the names of values keys that hold keys by name, compared without _ and -:
// apiKeys and openaiApiKeys, accessKeys and s3SecretAccessKeys. secretKeys ends in none of them: it
// maps keys to the names of keys in a Secret (referenceKey).
var keyCollections = []string{
	"apikeys", "accesskeys", "privatekeys", "signingkeys", "encryptionkeys", "masterkeys",
	"fernetkeys", "accountkeys", "sharedkeys", "hmackeys", "sessionkeys", "licensekeys",
}

// keyCollection reports whether a values key holds keys by name, as apiKeys: {stripe: …} does.
func keyCollection(key string) bool {
	k := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(key))
	return slices.ContainsFunc(keyCollections, func(suffix string) bool { return strings.HasSuffix(k, suffix) })
}

// credentialReference reports whether a key in a credential map names a Secret or a key in one
// (existingSecret, secretName, key, usernameKey, adminPasswordKey) rather than holding a
// credential. Another …Key, such as deployKey, is a credential (review of #170).
func credentialReference(key string) bool {
	if referenceKey(key) {
		return true
	}
	trimmed, ok := strings.CutSuffix(strings.ToLower(key), "key")
	if !ok {
		return false
	}
	for _, w := range []string{"user", "password", "passwd", "token", "secret", "credential"} {
		if strings.Contains(trimmed, w) {
			return true
		}
	}
	return false
}

// envMapParents are the keys charts put an env map under, name to value: env and extraEnv
// (grafana, gitlab), envVars, environment (minio) and extraEnvironmentVars (seaweedfs). A wider rule, any map, would hide hosts and image
// names too, so only these count (#170).
var envMapParents = map[string]bool{"env": true, "extraenv": true, "envvars": true, "environment": true,
	"extraenvironmentvars": true}

// envSecretName reports whether an env item's name marks its value as a secret: a credential name
// such as DB_PASSWORD, or a name that ends in KEY (STRIPE_KEY, AWS_SECRET_ACCESS_KEY). An env
// value names no key in a Secret; that is valueFrom.
func envSecretName(name string) bool {
	if oracle.ValuesKeyClass(name) != oracle.ClassOther {
		return true
	}
	n := strings.ToUpper(name)
	return strings.HasSuffix(n, "_KEY") || strings.HasSuffix(n, "APIKEY")
}

type entry struct{ key, value *yaml.Node }

// mappingEntries returns every key and value a mapping can get in helm: a key can be an alias too,
// and a merge key (<<) adds the entries of one mapping or of a list of them. A key can be there more
// than once. Which one helm keeps depends on their order in the file, so all of them count.
func mappingEntries(n *yaml.Node) []entry {
	var out []entry
	seen := map[*yaml.Node]bool{}
	var add func(n *yaml.Node)
	add = func(n *yaml.Node) {
		if n.Kind != yaml.MappingNode || seen[n] {
			return
		}
		seen[n] = true
		var merged []*yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := resolveAlias(n.Content[i]), resolveAlias(n.Content[i+1])
			switch {
			case k.Tag != "!!merge":
				out = append(out, entry{k, v})
			case v.Kind == yaml.SequenceNode:
				merged = append(merged, v.Content...)
			default:
				merged = append(merged, v)
			}
		}
		for _, m := range merged {
			add(resolveAlias(m))
		}
	}
	add(n)
	return out
}

// resolveAlias follows *anchor to the node it names, so password: *pw is read like the value.
func resolveAlias(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
}

// scalarForms is a scalar as written, and a number also as helm prints it once it has read the
// value into a float64 (12345678 becomes 1.2345678e+07 in a template). helm decodes a !!binary one.
func scalarForms(v *yaml.Node) []string {
	forms := []string{v.Value}
	if v.ShortTag() == "!!binary" {
		var s string
		if v.Decode(&s) == nil {
			forms = append(forms, s)
		}
	}
	if v.Tag == "!!int" || v.Tag == "!!float" {
		// An integer first, with its base: helm reads 012345670 as octal, so 2739128 is printed, and
		// ParseFloat would take it as decimal (review of #122).
		var f float64
		i, err := strconv.ParseInt(v.Value, 0, 64)
		if err == nil {
			f = float64(i)
		} else {
			f, err = strconv.ParseFloat(v.Value, 64)
		}
		if err == nil {
			forms = append(forms, fmt.Sprint(f), strconv.FormatFloat(f, 'f', -1, 64))
		}
	}
	return forms
}

// refuseMissingValues stops a run on a -f values file that is not on disk. helm reads -f as a file,
// a URL or "-" for standard input, never as a chart repository, so unlike a chart ref any other
// value must exist. Without this, test and matrix started a cluster first, and scan reported that it
// could not render the chart (#68).
func refuseMissingValues(files []string) bool {
	for _, f := range files {
		if f == "-" || strings.Contains(f, "://") || helm.IsLocal(f) {
			continue
		}
		fmt.Fprintf(os.Stderr, "values file not found: %s\n", f)
		return true
	}
	return false
}

// refuseChartUpgradeWithoutFromVersion stops a run that names chart-upgrade but gives no
// --from-version. chart-upgrade would have no earlier version to upgrade from and be SKIPPED, which
// counts for nothing, so the run could exit 0 with the upgrade never tested. Without --scenario the
// default set leaves chart-upgrade out instead.
// rollback is refused the same way: it rolls back to the earlier version.
func refuseChartUpgradeWithoutFromVersion(only []string, fromVersion string) bool {
	if fromVersion != "" {
		return false
	}
	for _, name := range []string{"chart-upgrade", "rollback"} {
		if slices.Contains(only, name) {
			fmt.Fprintf(os.Stderr, "--scenario %s needs --from-version: give the version users upgrade from, e.g. --from-version 1.2.3 (and --from with a local chart).\n", name)
			return true
		}
	}
	return false
}

// refuseFromVersion stops a run whose --from-version cannot take effect. helm ignores --version for
// a chart on disk, so without --from a local chart would be upgraded to itself and the upgrade
// would pass without testing anything, and a local --from installs the version in its Chart.yaml
// whatever --from-version says. versionOf reads that version.
func refuseFromVersion(chart, from, fromVersion string, versionOf func(string) (string, error)) bool {
	if fromVersion == "" {
		return false
	}
	if from != "" {
		if !helm.IsLocal(from) {
			return false
		}
		v, err := versionOf(from)
		if err != nil {
			fmt.Fprintf(os.Stderr, "could not read the version of --from %s: %v\n", from, err)
			return true
		}
		// helm accepts a leading v on --version, so v1.0.0 and 1.0.0 name the same chart.
		if strings.TrimPrefix(v, "v") != strings.TrimPrefix(fromVersion, "v") {
			fmt.Fprintf(os.Stderr, "--from %s is version %s, not --from-version %s: helm ignores --version for a path.\n", from, v, fromVersion)
			return true
		}
		return false
	}
	if !helm.IsLocal(chart) {
		return false
	}
	fmt.Fprintf(os.Stderr, "--from-version %s needs --from with a local chart: helm ignores --version for a path, so %s would be upgraded to itself.\nGive the earlier chart, e.g. --from ./old-chart or --from repo/chart.\n", fromVersion, chart)
	return true
}

// refuseTraffic stops a run whose --traffic-path or --traffic-target cannot work. zero-downtime
// builds the URL itself from "http://" + target + path, so a missing slash or a target that is not
// service:port fails the control traffic after a cluster is created and the chart installed.
func refuseTraffic(target, path string) bool {
	// An empty path is allowed: zero-downtime treats it as "/".
	if path != "" && (!strings.HasPrefix(path, "/") || strings.IndexFunc(path, unicode.IsSpace) >= 0) {
		fmt.Fprintf(os.Stderr, "--traffic-path must start with \"/\" and contain no whitespace, got %q\n", redactTrafficValue(path))
		return true
	}
	if target == "" {
		return false
	}
	name, portText, ok := strings.Cut(target, ":")
	port, err := strconv.Atoi(portText)
	if !ok || name == "" || err != nil || port < 1 || port > 65535 {
		fmt.Fprintf(os.Stderr, "--traffic-target must be service:port with a port from 1 to 65535, got %q\n", redactTrafficValue(target))
		return true
	}
	return false
}

// redactTrafficValue hides a token in a traffic flag the way zero-downtime's reports do. The value
// is read as the path of a URL, since a bare path carries no scheme for execx.RedactURLs to find.
func redactTrafficValue(v string) string {
	const host = "http://helmbulance.invalid"
	return strings.TrimPrefix(execx.RedactURLs(host+v), host)
}

// localVersion reads the version of a chart on disk, outside the run's transcript.
func localVersion(ref string) (string, error) {
	h := &helm.Client{Runner: execx.NewSandboxRunner(), Timeout: time.Minute}
	return h.ChartVersion(context.Background(), ref)
}

func without(list []scenario.Scenario, name string) []scenario.Scenario {
	var out []scenario.Scenario
	for _, s := range list {
		if s.Name() != name {
			out = append(out, s)
		}
	}
	return out
}

// matrixCmd installs the chart on several Kubernetes versions, one fresh cluster each.
func matrixCmd(args []string) int {
	fs := flag.NewFlagSet("matrix", flag.ContinueOnError)
	var files, sets multiFlag
	fs.Var(&files, "f", "values file (repeatable)")
	fs.Var(&sets, "set", "value, key=value (repeatable). Values of four or more characters are hidden in reports.")
	versions := fs.String("k8s", strings.Join(matrix.Versions(), ","), "Kubernetes versions to test, comma-separated")
	timeout := fs.Duration("timeout", 10*time.Minute, "timeout for each install")
	runTimeout := fs.Duration("run-timeout", 0, runTimeoutUsage)
	out := fs.String("report-dir", "helmbulance-report", "where to write report.md, report.json and report.sarif")
	allowRemote := fs.Bool("allow-remote", false, "run a chart from a repository, OCI registry or URL; it runs without the third-party protections, which arrive in v0.3")
	chart, ok := parseArgs(fs, args)
	if !ok {
		return exitError
	}
	if chart == "" {
		usage()
		return exitError
	}
	if err := checkVersions(*versions); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitError
	}
	if refuseRunTimeout(*runTimeout) || refuseMissingTools(clusterTools...) || refuseRemote(*allowRemote, chart) || refuseMissingValues(files) {
		return exitError
	}
	ctx, stop := interruptContext()
	defer stop()
	ctx, stopTimeout := withRunTimeout(ctx, *runTimeout)
	defer stopTimeout()

	runner := execx.NewSandboxRunner()
	setSecrets(runner, sets, files)
	runner.Paths = localPaths()
	started := time.Now()
	warnUnrecorded(ctx, runner)
	rep := &report.Report{
		SchemaVersion: report.SchemaVersion,
		Hide:          runner.Hide,
		Chart:         runner.HidePaths(chart),
		ValuesFiles:   hidePaths(runner, files),
		SetKeys:       execx.SetKeys(sets),
		HelmVersion:   (&helm.Client{Runner: runner}).Version(ctx),
		Cluster:       "one per Kubernetes version",
		Started:       started,
	}
	opts := matrix.Options{Runner: runner, Chart: chart, Values: helm.Values{Files: files, Sets: sets}, Timeout: *timeout, Log: hidingWriter{os.Stdout, runner}}
	var vs, names []string
	for _, v := range strings.Split(*versions, ",") {
		if v = strings.TrimSpace(v); v != "" {
			vs, names = append(vs, v), append(names, "k8s-"+v)
		}
	}
	rep.Results = runEach(ctx, runner, names, func(i int) scenario.Result {
		fmt.Printf("▶ Kubernetes %s\n", vs[i])
		return matrix.Run(ctx, vs[i], opts)
	}, func(done []scenario.Result) { writePartial(*rep, runner, started, names, done, matrix.Attribute, *out) })
	attributed := matrix.Attribute(rep.Results)
	for i, res := range attributed {
		if res.Verdict != rep.Results[i].Verdict {
			fmt.Printf("%s is now %s: %s\n", res.Scenario, res.Verdict, screenLine(runner, res.Summary))
		}
	}
	rep.Results = attributed
	rep.Duration = time.Since(started).Round(time.Second).String()
	rep.Commands = runner.Transcript()
	rep.Complete = true
	if err := rep.Write(*out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitError
	}
	fmt.Printf("Report: %s/report.md\n", *out)
	return exitCode(rep.Worst(), ctx.Err() != nil)
}

// scanCmd runs the static pre-screen. It reports candidates, not findings, so it exits 0 unless
// --strict is given or the scan was interrupted.
func scanCmd(args []string) int {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	var files, sets multiFlag
	fs.Var(&files, "f", "values file (repeatable)")
	fs.Var(&sets, "set", "value, key=value (repeatable). Values of four or more characters are hidden in reports.")
	from := fs.String("from", "", "chart to compare against for immutable fields (repo/chart, oci://… or a path); defaults to the chart")
	fromVersion := fs.String("from-version", "", "version users upgrade from; enables the immutable-field check. A local chart also needs --from")
	strict := fs.Bool("strict", false, "exit 1 when there are candidates, otherwise 3 when a check could not run")
	out := fs.String("report-dir", "helmbulance-report", "where to write report.md, report.json and report.sarif")
	chart, ok := parseArgs(fs, args)
	if !ok {
		return exitError
	}
	if chart == "" {
		usage()
		return exitError
	}
	if refuseMissingTools("helm") || refuseMissing(chart, *from) || refuseMissingValues(files) ||
		refuseFromVersion(chart, *from, *fromVersion, localVersion) {
		return exitError
	}
	ctx, stop := interruptContext()
	defer stop()
	runner := execx.NewSandboxRunner()
	setSecrets(runner, sets, files)
	runner.Paths = localPaths()
	started := time.Now()
	rep := &report.Report{
		SchemaVersion: report.SchemaVersion,
		Hide:          runner.Hide,
		Chart:         runner.HidePaths(chart),
		ValuesFiles:   hidePaths(runner, files),
		SetKeys:       execx.SetKeys(sets),
		HelmVersion:   (&helm.Client{Runner: runner}).Version(ctx),
		Cluster:       "none (static scan)",
		Started:       started,
	}
	rep.Results = scan.Run(ctx, scan.Options{Runner: runner, Chart: chart, Values: helm.Values{Files: files, Sets: sets}, From: *from, FromVersion: *fromVersion})
	for _, r := range rep.Results {
		fmt.Printf("%-30s %s: %s\n", r.Scenario, r.Verdict, screenLine(runner, r.Summary))
	}
	rep.Duration = time.Since(started).Round(time.Second).String()
	rep.Commands = runner.Transcript()
	rep.Complete = true
	if err := rep.Write(*out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitError
	}
	fmt.Printf("Report: %s/report.md\n", *out)
	return scanExit(*strict, rep.Worst(), ctx.Err() != nil)
}

// scanExit is 0 without --strict: scan reports candidates, not findings. With --strict it follows
// test, so a check that could not run is 3, not a clean pass (#50). An interrupted scan is 3 either
// way: like test, it never exits 0 when it did not check what it was asked to (#49).
func scanExit(strict bool, worst string, interrupted bool) int {
	switch {
	case strict:
		return exitCode(worst, interrupted)
	case interrupted:
		return exitIncomplete
	}
	return exitClean
}

// warnUnrecorded prints a warning for each helmbulance kind cluster that no run of this state
// directory owns, with the command that removes it. It deletes nothing: the user decides (#75).
// When kind cannot list clusters, it says nothing; creating the sandbox reports that error.
func warnUnrecorded(ctx context.Context, r *execx.Runner) {
	names, err := sandbox.Unrecorded(ctx, r)
	if err != nil || len(names) == 0 {
		return
	}
	dir, _ := sandbox.StateDir()
	for _, name := range names {
		fmt.Fprintf(os.Stderr, "warning: kind cluster %s has no record in %s/clusters, so no helmbulance run with this state directory owns it.\n", name, dir)
		fmt.Fprintf(os.Stderr, "  If no other run is using it, remove it with: kind delete cluster --name %s\n", name)
	}
}

// localPaths are the paths hidden in reports and transcripts: $HOME, which holds the user name,
// and the state dir when it is somewhere else.
func localPaths() map[string]string {
	paths := map[string]string{}
	// Cleaned, so a trailing slash ("HOME=/home/ege/") still matches the paths tools print.
	home, err := os.UserHomeDir()
	if err == nil {
		home = filepath.Clean(home)
		paths[home] = "~"
	}
	if dir, err := sandbox.StateDir(); err == nil {
		if dir = filepath.Clean(dir); home == "" || !strings.HasPrefix(dir+"/", home+"/") {
			paths[dir] = "$HELMBULANCE_STATE_DIR"
		}
	}
	// The sandbox names its files by the state dir's real path (#155), so a symlink in it, such as
	// /tmp or /var on macOS, would leave the real one in reports. It is hidden too.
	for p, as := range maps.Clone(paths) {
		if real, err := filepath.EvalSymlinks(p); err == nil && real != p {
			paths[real] = as
		}
	}
	return paths
}

func hidePaths(r *execx.Runner, paths []string) []string {
	out := slices.Clone(paths)
	for i, p := range out {
		out[i] = r.HidePaths(p)
	}
	return out
}

// interruptContext is cancelled by the first Ctrl-C or SIGTERM, so the run stops and cleans up.
// Cleanup can take minutes, so a second one quits at once, leaving the cluster as it is. SIGTERM
// (kill, timeout, docker stop) takes the same path: the tools run in their own process groups, so
// a SIGTERM sent to the run's group no longer reaches them, and only the cancel stops them.
func interruptContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		defer signal.Stop(sig)
		select {
		case <-sig:
			signal.Stop(sig)
			fmt.Fprintln(os.Stderr, "\nInterrupted: cleaning up. Press Ctrl-C again to quit now and leave the sandbox cluster (its name was printed above; remove it with kind delete cluster --name).")
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

const runTimeoutUsage = "limit for the whole run, such as 30m; 0 means none. When it is reached, the step running is cut short, the rest are not run, and cleanup and the report still happen. Below a CI job limit, leave about 12m for that"

// refuseRunTimeout refuses a negative --run-timeout, which would otherwise mean no limit: a typo
// such as -30m must not quietly drop the limit a CI job relies on (review of #175).
func refuseRunTimeout(d time.Duration) bool {
	if d < 0 {
		fmt.Fprintf(os.Stderr, "--run-timeout must be 0 (no limit) or more, got %s\n", d)
		return true
	}
	return false
}

// errRunTimeout is the cause of a run's context when --run-timeout ends it (#164).
var errRunTimeout = errors.New("the run reached --run-timeout")

// withRunTimeout bounds ctx by d, or does nothing when d is 0. A CI job limit kills helmbulance
// without a signal it can act on (the runner signals only the step's shell), so nothing is cleaned
// up and the final report is not written; a limit of its own ends the run the way the first
// Ctrl-C does (#164).
func withRunTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}
	ctx, cancel := context.WithTimeoutCause(ctx, d, errRunTimeout)
	go func() {
		<-ctx.Done()
		if errors.Is(context.Cause(ctx), errRunTimeout) {
			fmt.Fprintf(os.Stderr, "\nRun timeout of %s reached: cleaning up, then writing the report.\n", d)
		}
	}()
	return ctx, cancel
}

// screenLine is a summary as it goes to the terminal or a CI log: with the secrets hidden that the
// report hides, since a summary can name an object after one, and on one line.
func screenLine(runner *execx.Runner, summary string) string {
	return oneLine(runner.Hide(summary))
}

// hidingWriter hides in every write what the report hides: scenarios log the names of a chart's
// objects and its URL. A log line is one write, so no value is split between two.
type hidingWriter struct {
	w      io.Writer
	runner *execx.Runner
}

func (h hidingWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(h.w, h.runner.Hide(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// runEach runs step for each of names in order and prints its verdict. After an interrupt it starts
// no more steps: each one left is INCONCLUSIVE, "not run", so the sandbox cluster is deleted
// without waiting for the start and cleanup of scenarios that would only be cut short (#58).
// after, when set, gets the results so far before the first step and after each one (#164).
func runEach(ctx context.Context, runner *execx.Runner, names []string, step func(i int) scenario.Result, after func(done []scenario.Result)) []scenario.Result {
	results := make([]scenario.Result, 0, len(names))
	if after != nil {
		after(results)
	}
	for i, name := range names {
		if ctx.Err() != nil {
			why := "the run was interrupted"
			if errors.Is(context.Cause(ctx), errRunTimeout) {
				why = "the run reached --run-timeout"
			}
			results = append(results, scenario.Result{Scenario: name, Verdict: scenario.Inconclusive,
				Summary: "not run: " + why + " before it started"})
			continue
		}
		res := step(i)
		fmt.Printf("  %s: %s\n", res.Verdict, screenLine(runner, res.Summary))
		results = append(results, res)
		if after != nil && i < len(names)-1 {
			after(results)
		}
	}
	return results
}

// writePartial writes the report while the run goes on: the results so far, the steps left as
// INCONCLUSIVE "not run yet", and Complete false. A CI job limit kills helmbulance without a
// signal it can act on, and this is then the report that is left (#164). rep is a copy, and
// Write masks copies of its results, so the run's results and final report are untouched. A
// failed write is logged and the run goes on.
//
// finish, when set, is what the final report does to the results before it is written, such as
// matrix.Attribute: without it a partial matrix report shows a FAIL the final one would not
// (review of #177). With versions not run yet it can only lean to INCONCLUSIVE.
func writePartial(rep report.Report, runner *execx.Runner, started time.Time, names []string, done []scenario.Result, finish func([]scenario.Result) []scenario.Result, dir string) {
	rep.Results = append([]scenario.Result{}, done...)
	for _, name := range names[len(done):] {
		rep.Results = append(rep.Results, scenario.Result{Scenario: name, Verdict: scenario.Inconclusive,
			Summary: "not run yet: this report was written before the run reached it"})
	}
	if finish != nil {
		rep.Results = finish(rep.Results)
	}
	rep.Duration = time.Since(started).Round(time.Second).String()
	rep.Commands = runner.Transcript()
	rep.Complete = false
	if err := rep.Write(dir); err != nil {
		fmt.Fprintf(os.Stderr, "could not write the partial report: %v\n", err)
	}
}

// checkVersions refuses a --k8s list that names a version with no pinned node image, or none at
// all, before any cluster starts: a typo is a usage error (exit 2), not an INCONCLUSIVE found only
// after the versions before it ran (#56).
func checkVersions(list string) error {
	n := 0
	for _, v := range strings.Split(list, ",") {
		if v = strings.TrimSpace(v); v == "" {
			continue
		}
		n++
		if _, ok := matrix.NodeImages[v]; !ok {
			return fmt.Errorf("--k8s %s: no kind node image for that version; supported: %s", v, strings.Join(matrix.Versions(), ", "))
		}
	}
	if n == 0 {
		return fmt.Errorf("--k8s names no version; supported: %s", strings.Join(matrix.Versions(), ", "))
	}
	return nil
}

// checkRotations rejects --expected-rotation patterns that could never match a "secret/key"
// reference, so a typo does not silently report a rotation the user meant to allow.
func checkRotations(patterns []string) error {
	for _, p := range patterns {
		secret, key, ok := strings.Cut(p, "/")
		if !ok || secret == "" || key == "" || strings.Contains(key, "/") {
			return fmt.Errorf("--expected-rotation %q: want secret/key, e.g. '*-webhook-tls/tls.crt' or '*-webhook-tls/*'", p)
		}
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("--expected-rotation %q: %v", p, err)
		}
	}
	return nil
}

// exitCode maps the worst verdict to the exit code. A run cut short by Ctrl-C or SIGTERM never
// exits 0, even when every scenario that finished passed: the run did not check what it was asked
// to (#49). A finding proved before the interrupt still exits 1.
func exitCode(worst string, interrupted bool) int {
	switch {
	case worst == scenario.Fail:
		return exitFindings
	case worst == scenario.Inconclusive || interrupted:
		return exitIncomplete
	}
	return exitClean
}
