package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestMain lets the test binary stand in for helmbulance: with VERDICTS_FAKE set it acts as the
// fake below and never runs the tests.
func TestMain(m *testing.M) {
	if dir := os.Getenv("VERDICTS_FAKE"); dir != "" {
		os.Exit(fakeHelmbulance(dir, os.Args[1:]))
	}
	os.Exit(m.Run())
}

type fakeFinding struct {
	ID       string   `json:"id"`
	Evidence []string `json:"evidence"`
}

type fakeResult struct {
	Scenario string        `json:"scenario"`
	Verdict  string        `json:"verdict"`
	Findings []fakeFinding `json:"findings"`
}

// fakeHelmbulance answers by the name of the chart. It appends its arguments to dir/calls, and
// counts the calls per chart so that "flaky" can answer differently the second time.
func fakeHelmbulance(dir string, args []string) int {
	calls, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return 2
	}
	calls.WriteString(strings.Join(args, " ") + "\n")
	calls.Close()

	chart := filepath.Base(args[1])
	counter := filepath.Join(dir, chart+".count")
	data, _ := os.ReadFile(counter)
	n, _ := strconv.Atoi(string(data))
	n++
	os.WriteFile(counter, []byte(strconv.Itoa(n)), 0o644)

	defect := fakeResult{Scenario: "s", Verdict: "FAIL", Findings: []fakeFinding{{ID: "HB-T-001", Evidence: []string{"Secret/a changed"}}}}
	clean := fakeResult{Scenario: "s", Verdict: "PASS"}
	var result fakeResult
	exit := 0
	switch chart {
	case "defect":
		result, exit = defect, 1
	case "fixed":
		result = clean
	case "flaky":
		result = clean
		if n > 1 {
			result, exit = defect, 1
		}
	case "stuck":
		result, exit = fakeResult{Scenario: "s", Verdict: "INCONCLUSIVE"}, 3
	case "missing": // refused before any scenario, as a chart path that does not exist is
		fmt.Fprintln(os.Stderr, "Error: chart charts/missing not found")
		return 2
	default: // "silent": an error before any report
		return 2
	}

	reportDir := args[slices.Index(args, "--report-dir")+1]
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		return 2
	}
	report, _ := json.Marshal(map[string]any{"results": []fakeResult{result}})
	if err := os.WriteFile(filepath.Join(reportDir, "report.json"), report, 0o644); err != nil {
		return 2
	}
	return exit
}

func TestCompare(t *testing.T) {
	defect := Case{
		Name:     "defect",
		Exit:     1,
		Verdicts: map[string]string{"s": "FAIL"},
		Findings: map[string][]string{"HB-T-001": {"Secret/a"}},
	}
	fixed := Case{Name: "fixed", Exit: 0, Verdicts: map[string]string{"s": "PASS"}}
	report := func(exit int, verdict string, findings map[string][][]string) Observed {
		if findings == nil {
			findings = map[string][][]string{}
		}
		return Observed{Exit: exit, Report: true, Verdicts: map[string]string{"s": verdict}, Findings: findings}
	}
	found := map[string][][]string{"HB-T-001": {{"Secret/a changed"}}}

	tests := []struct {
		name string
		c    Case
		obs  Observed
		want []string
	}{
		{"defect found", defect, report(1, "FAIL", found), nil},
		{"fixed twin clean", fixed, report(0, "PASS", nil), nil},
		{"finding missed", defect, report(0, "PASS", nil), []string{"exit 0, want 1", "s is PASS, want FAIL", "missing HB-T-001"}},
		{
			// Another finding keeps the exit code at 1; only the ID set shows the miss.
			"finding missed behind another", defect,
			report(1, "FAIL", map[string][][]string{"HB-T-002": {{"x"}}}),
			[]string{"missing HB-T-001", "unexpected HB-T-002"},
		},
		{"false positive on the twin", fixed, report(1, "FAIL", found), []string{"exit 1, want 0", "s is FAIL, want PASS", "unexpected HB-T-001"}},
		{
			"finding about another object", defect,
			report(1, "FAIL", map[string][][]string{"HB-T-001": {{"Secret/b changed"}}}),
			[]string{`HB-T-001 is not about "Secret/a"`},
		},
		{
			// The second finding has the ID of the first and is about something else.
			"one of two findings about another object", defect,
			report(1, "FAIL", map[string][][]string{"HB-T-001": {{"Secret/a changed"}, {"Secret/b changed"}}}),
			[]string{`HB-T-001 is not about "Secret/a"`},
		},
		{"skipped is not a pass", fixed, report(0, "SKIPPED", nil), []string{"s is SKIPPED, want PASS"}},
		{"inconclusive is not a pass", fixed, report(3, "INCONCLUSIVE", nil), []string{"exit 3, want 0", "s is INCONCLUSIVE, want PASS"}},
		{
			"scenario did not run", fixed,
			Observed{Report: true, Verdicts: map[string]string{}, Findings: map[string][][]string{}},
			[]string{"s did not run"},
		},
		{
			"scenario not in the table", fixed,
			Observed{Report: true, Verdicts: map[string]string{"s": "PASS", "t": "PASS"}, Findings: map[string][][]string{}},
			[]string{"t ran (PASS) and is not in the table"},
		},
		{"no report", fixed, Observed{Exit: 0}, []string{"exit 0 and no report.json"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Compare(tt.c, tt.obs); !slices.Equal(got, tt.want) {
				t.Errorf("Compare:\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func pairTruth() Truth {
	return Truth{Cases: []Case{
		{
			Name: "defect", Pair: "p", Role: roleDefect, Command: "test", Args: []string{"charts/defect"},
			Exit: 1, Verdicts: map[string]string{"s": "FAIL"}, Findings: map[string][]string{"HB-T-001": {"Secret/a"}},
		},
		{
			Name: "fixed", Pair: "p", Role: roleFixed, Command: "test", Args: []string{"charts/fixed"},
			Exit: 0, Verdicts: map[string]string{"s": "PASS"},
		},
	}}
}

func TestValidate(t *testing.T) {
	if problems := pairTruth().Validate(); len(problems) > 0 {
		t.Fatalf("a valid table has problems: %q", problems)
	}
	tests := []struct {
		name   string
		change func(*Truth)
		want   string
	}{
		{"same name twice", func(tr *Truth) { tr.Cases[1].Name = "defect" }, "defect: listed twice"},
		{"unknown command", func(tr *Truth) { tr.Cases[0].Command = "lint" }, `command "lint" is not test, scan or matrix`},
		{"unknown role", func(tr *Truth) { tr.Cases[0].Role = "bad" }, `role "bad" is not defect, fixed, incomplete or setup-error`},
		{"setup error without a log text", func(tr *Truth) {
			tr.Cases = append(tr.Cases, Case{Name: "missing", Role: roleSetupError, Command: "scan", Args: []string{"charts/missing"}, Exit: 2})
		}, "missing: a setup-error case has no pair, no findings, no verdicts, exit 2 and a log text"},
		{"setup error with verdicts", func(tr *Truth) {
			tr.Cases = append(tr.Cases, Case{Name: "missing", Role: roleSetupError, Command: "scan", Args: []string{"charts/missing"},
				Exit: 2, Log: []string{"not found"}, Verdicts: map[string]string{"s": "PASS"}})
		}, "missing: a setup-error case has no pair"},
		{"log text outside a setup error", func(tr *Truth) { tr.Cases[1].Log = []string{"x"} }, "fixed: only a setup-error case checks its log"},
		{"k8s on a test case", func(tr *Truth) { tr.Cases[1].K8s = "1.36,1.37" }, "fixed: k8s is for matrix cases"},
		{"no verdicts", func(tr *Truth) { tr.Cases[1].Verdicts = nil }, "fixed: no verdicts"},
		{"defect without finding", func(tr *Truth) { tr.Cases[0].Findings = nil }, "a defect case expects at least one finding"},
		{"defect without twin", func(tr *Truth) { tr.Cases = tr.Cases[:1] }, "pair p: no fixed twin"},
		{"twin without defect", func(tr *Truth) { tr.Cases = tr.Cases[1:] }, "pair p: fixed has no defect case"},
		{"two defects in a pair", func(tr *Truth) {
			second := tr.Cases[0]
			second.Name = "defect-2"
			tr.Cases = append(tr.Cases, second)
		}, "pair p: 2 defect cases, want one"},
		{"incomplete case with a finding", func(tr *Truth) {
			tr.Cases = append(tr.Cases, Case{
				Name: "stuck", Role: roleIncomplete, Command: "test", Args: []string{"charts/stuck"},
				Exit: 3, Verdicts: map[string]string{"s": "INCONCLUSIVE"}, Findings: map[string][]string{"HB-T-001": nil},
			})
		}, "stuck: an incomplete case has no pair, no findings and exit 3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := pairTruth()
			tt.change(&tr)
			if problems := strings.Join(tr.Validate(), "; "); !strings.Contains(problems, tt.want) {
				t.Errorf("Validate: %q, want it to contain %q", problems, tt.want)
			}
		})
	}
}

func TestCoverage(t *testing.T) {
	tr := pairTruth()
	if problems := tr.Coverage([]string{"HB-T-001"}); len(problems) > 0 {
		t.Fatalf("a covered table has problems: %q", problems)
	}

	// A new finding ID in the source needs a pair or a reason.
	problems := tr.Coverage([]string{"HB-T-001", "HB-T-002"})
	if len(problems) != 1 || !strings.HasPrefix(problems[0], "HB-T-002 has no defect case with a fixed twin") {
		t.Errorf("new ID: %q", problems)
	}
	tr.Uncovered = map[string]string{"HB-T-002": "no fixture yet"}
	if problems := tr.Coverage([]string{"HB-T-001", "HB-T-002"}); len(problems) > 0 {
		t.Errorf("an ID listed under uncovered still has problems: %q", problems)
	}

	// The list can only shrink: an entry must go once a pair covers the ID, or once the ID is gone.
	tr.Uncovered = map[string]string{"HB-T-001": "stale", "HB-T-009": "gone"}
	want := []string{"HB-T-001 is covered now; remove it from uncovered", "HB-T-009 is listed under uncovered but is not in the source"}
	if problems := tr.Coverage([]string{"HB-T-001"}); !slices.Equal(problems, want) {
		t.Errorf("stale entries:\n got %q\nwant %q", problems, want)
	}

	// A twin that expects the same finding does not tell the defect apart.
	tr = pairTruth()
	tr.Cases[1].Findings = map[string][]string{"HB-T-001": nil}
	if tr.Covered()["HB-T-001"] {
		t.Error("HB-T-001 counts as covered although the fixed twin expects it too")
	}

	// An ID the source no longer has cannot be expected.
	tr = pairTruth()
	want = []string{"defect expects HB-T-001, which is not in the source"}
	if problems := tr.Coverage(nil); !slices.Equal(problems, want) {
		t.Errorf("renamed ID:\n got %q\nwant %q", problems, want)
	}
}

func TestScore(t *testing.T) {
	tr := pairTruth()
	tr.Cases = append(tr.Cases, Case{Name: "other", Pair: "q", Role: roleFixed, Verdicts: map[string]string{"s": "PASS"}})
	runs := []Run{
		{Case: "defect", Attempt: 1, Findings: []string{"HB-T-001"}, signature: "a"},
		{Case: "defect", Attempt: 2, signature: "b"},
		{Case: "fixed", Attempt: 1, signature: "a"},
		{Case: "fixed", Attempt: 2, Findings: []string{"HB-T-001"}, signature: "b"},
		{Case: "other", Attempt: 1, Findings: []string{"HB-T-001"}, signature: "a"},
		{Case: "other", Attempt: 2, Findings: []string{"HB-T-001"}, signature: "a"},
	}
	scores, unstable := Score(tr, runs, []string{"HB-T-001"})
	want := FindingScore{ID: "HB-T-001", Expected: 2, Found: 1, Twins: 2, Clean: 1, Stray: 2}
	if len(scores) != 1 || scores[0] != want {
		t.Errorf("scores:\n got %+v\nwant %+v", scores, want)
	}
	if !slices.Equal(unstable, []string{"defect", "fixed"}) {
		t.Errorf("unstable: %q, want defect and fixed", unstable)
	}
}

func TestSourceIDs(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a", "a.go"), "package a\n\n// HB-T-009 in a comment does not count.\nconst id = \"HB-T-001\"\n\nvar other = `HB-T-002`\n\nvar text = \"see HB-T-003\"\n")
	write(t, filepath.Join(dir, "a", "a_test.go"), "package a\n\nconst testOnly = \"HB-T-004\"\n")
	ids, err := SourceIDs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"HB-T-001", "HB-T-002"}; !slices.Equal(ids, want) {
		t.Errorf("SourceIDs: %q, want %q", ids, want)
	}
}

// The table in the repository must load, cover the source, and name charts that exist.
func TestRepositoryTable(t *testing.T) {
	root := filepath.Join("..", "..")
	truth, err := LoadTruth(filepath.Join(root, "testdata", "verdicts.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ids, err := SourceIDs(filepath.Join(root, "internal"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) == 0 {
		t.Fatal("no finding IDs found in internal/")
	}
	for _, problem := range truth.Coverage(ids) {
		t.Error(problem)
	}
	for _, c := range truth.Cases {
		// A setup-error case names a path that is missing on purpose.
		if c.Role == roleSetupError {
			continue
		}
		for i, arg := range c.Args {
			if !strings.HasPrefix(arg, "testdata/") {
				continue
			}
			// A values file (-f, --values) must exist; any other path must be a chart.
			if i > 0 && (c.Args[i-1] == "-f" || c.Args[i-1] == "--values") {
				if _, err := os.Stat(filepath.Join(root, arg)); err != nil {
					t.Errorf("%s: values file %s: %v", c.Name, arg, err)
				}
				continue
			}
			if _, err := os.Stat(filepath.Join(root, arg, "Chart.yaml")); err != nil {
				t.Errorf("%s: %s is not a chart: %v", c.Name, arg, err)
			}
		}
	}
}

const fakeTable = `
cases:
  - name: defect
    pair: p
    role: defect
    command: test
    args: [charts/defect, --set, "key={key}"]
    exit: 1
    verdicts: {s: FAIL}
    findings:
      HB-T-001: [Secret/a]
  - name: fixed
    pair: p
    role: fixed
    command: matrix
    args: [charts/fixed]
    exit: 0
    verdicts: {s: PASS}
  - name: stuck
    role: incomplete
    command: test
    args: [charts/stuck, --timeout, 45s]
    exit: 3
    verdicts: {s: INCONCLUSIVE}
`

// runFake runs the tool against the fake helmbulance and returns its exit code, its output and the
// directory with the scorecard and the fake's calls.
func runFake(t *testing.T, table, source string, args ...string) (int, string, string) {
	t.Helper()
	return runFakeIn(t, t.TempDir(), table, source, args...)
}

// runFakeIn is runFake in a directory the caller made, which may already hold results under out/.
func runFakeIn(t *testing.T, dir, table, source string, args ...string) (int, string, string) {
	t.Helper()
	write(t, filepath.Join(dir, "verdicts.yaml"), table)
	write(t, filepath.Join(dir, "src", "ids.go"), source)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VERDICTS_FAKE", dir)
	var stdout, stderr bytes.Buffer
	args = append([]string{
		"-truth", filepath.Join(dir, "verdicts.yaml"), "-source", filepath.Join(dir, "src"),
		"-bin", self, "-out", filepath.Join(dir, "out"),
	}, args...)
	code := run(args, &stdout, &stderr)
	return code, stdout.String() + stderr.String(), dir
}

const fakeSource = "package ids\n\nconst id = \"HB-T-001\"\n"

// The first line is what a reader of the job summary sees: it must not count a run that differs.
func TestMarkdownCountsRunsAsExpected(t *testing.T) {
	s := Scorecard{Repeat: 2, Runs: []Run{{Case: "a"}, {Case: "b"}, {Case: "b", Differs: []string{"exit 0, want 1"}}}}
	if md := s.Markdown(Truth{}); !strings.Contains(md, "\n2 of 3 runs as expected (every case 2 times).") {
		t.Errorf("a run that differs, every case twice:\n%s", md)
	}
	s.Repeat = 1
	md := s.Markdown(Truth{})
	if !strings.Contains(md, "\n2 of 3 runs as expected.") {
		t.Errorf("one run per case:\n%s", md)
	}
	if strings.Contains(md, "**Unstable:**") {
		t.Errorf("calls cases unstable when none is:\n%s", md)
	}
}

func TestRun(t *testing.T) {
	code, out, dir := runFake(t, fakeTable, fakeSource, "-cluster", "c1", "-k8s", "1.30")
	if code != 0 {
		t.Fatalf("exit %d, want 0:\n%s", code, out)
	}
	for _, want := range []string{"ok    defect (exit 1) HB-T-001", "ok    fixed (exit 0)", "ok    stuck (exit 3)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	// test cases get the cluster and a default timeout, matrix cases the Kubernetes version.
	calls := strings.Split(strings.TrimSpace(read(t, filepath.Join(dir, "calls"))), "\n")
	wantCalls := []string{
		"test charts/defect --set key=" + strings.Repeat("?", 64) + " --cluster c1 --timeout 3m --report-dir " + filepath.Join(dir, "out", "defect"),
		"matrix charts/fixed --k8s 1.30 --report-dir " + filepath.Join(dir, "out", "fixed"),
		"test charts/stuck --timeout 45s --cluster c1 --report-dir " + filepath.Join(dir, "out", "stuck"),
	}
	if len(calls) != len(wantCalls) {
		t.Fatalf("calls: %q", calls)
	}
	for i, call := range calls {
		if i == 0 {
			// The key is random: 64 hex digits.
			fields := strings.Fields(call)
			key := strings.TrimPrefix(fields[3], "key=")
			if raw, err := hex.DecodeString(key); err != nil || len(raw) != 32 {
				t.Errorf("key %q is not 64 hex digits", key)
			}
			call = strings.Replace(call, key, strings.Repeat("?", 64), 1)
		}
		if call != wantCalls[i] {
			t.Errorf("call %d:\n got %s\nwant %s", i, call, wantCalls[i])
		}
	}

	var card Scorecard
	if err := json.Unmarshal([]byte(read(t, filepath.Join(dir, "out", "scorecard.json"))), &card); err != nil {
		t.Fatal(err)
	}
	want := FindingScore{ID: "HB-T-001", Expected: 1, Found: 1, Twins: 1, Clean: 1}
	if len(card.Findings) != 1 || card.Findings[0] != want {
		t.Errorf("scorecard findings: %+v, want %+v", card.Findings, want)
	}
	md := read(t, filepath.Join(dir, "out", "scorecard.md"))
	for _, want := range []string{"3 of 3 runs as expected", "| HB-T-001 | 1 of 1 | 1 of 1 | 0 |", "| stuck | incomplete | 3 |  | as expected |"} {
		if !strings.Contains(md, want) {
			t.Errorf("scorecard.md lacks %q:\n%s", want, md)
		}
	}
}

// The shards of any count run every case once between them, in the table's order.
func TestShardOf(t *testing.T) {
	var cases []Case
	for i := range 7 {
		cases = append(cases, Case{Name: strconv.Itoa(i)})
	}
	for n := 1; n <= len(cases); n++ {
		seen := map[string]int{}
		for i := 1; i <= n; i++ {
			part, err := shardOf(cases, fmt.Sprintf("%d/%d", i, n))
			if err != nil {
				t.Fatal(err)
			}
			if max := (len(cases) + n - 1) / n; len(part) > max {
				t.Errorf("shard %d/%d has %d cases, want at most %d", i, n, len(part), max)
			}
			for _, c := range part {
				seen[c.Name]++
			}
		}
		for _, c := range cases {
			if seen[c.Name] != 1 {
				t.Errorf("%d shards run case %s %d times, want once", n, c.Name, seen[c.Name])
			}
		}
	}
	for _, bad := range []string{"0/3", "4/3", "1", "1/", "/3", "a/3", "-1/3", "1/0", "8/8"} {
		if part, err := shardOf(cases, bad); err == nil {
			t.Errorf("shard %q ran %d cases, want an error", bad, len(part))
		}
	}
}

func TestRunShard(t *testing.T) {
	code, out, dir := runFake(t, fakeTable, fakeSource, "-shard", "2/2")
	if code != 0 || !strings.Contains(out, "ok    fixed") || strings.Contains(out, "defect") || strings.Contains(out, "stuck") {
		t.Errorf("exit %d, want 0 with the second case alone:\n%s", code, out)
	}
	if md := read(t, filepath.Join(dir, "out", "scorecard.md")); !strings.Contains(md, "Shard 2/2 of the table") {
		t.Errorf("scorecard.md does not name the shard:\n%s", md)
	}
	if code, out, _ := runFake(t, fakeTable, fakeSource, "-shard", "4/4"); code != 2 || !strings.Contains(out, "only 3 cases") {
		t.Errorf("exit %d for a shard without cases, want 2:\n%s", code, out)
	}
}

type ciStep struct {
	If              string            `yaml:"if"`
	Run             string            `yaml:"run"`
	Env             map[string]string `yaml:"env"`
	ContinueOnError any               `yaml:"continue-on-error"`
}

type ciJob struct {
	If              string            `yaml:"if"`
	Needs           any               `yaml:"needs"`
	Env             map[string]string `yaml:"env"`
	ContinueOnError any               `yaml:"continue-on-error"`
	Strategy        struct {
		Matrix struct {
			Major   []int `yaml:"major"`
			Shard   []int `yaml:"shard"`
			Exclude any   `yaml:"exclude"`
		} `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []ciStep `yaml:"steps"`
}

func ciJobs(t *testing.T) map[string]ciJob {
	t.Helper()
	data, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]ciJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatal(err)
	}
	return wf.Jobs
}

// helmMajors are the Helm versions the ruleset on main requires a fixtures check for.
var helmMajors = []int{4, 3}

// CI must run every shard it splits the table into, under both Helm versions: one left out would
// skip its cases with every check green.
func TestWorkflowRunsEveryShard(t *testing.T) {
	job := ciJobs(t)["verdicts"]
	count, err := strconv.Atoi(job.Env["SHARDS"])
	if err != nil || count < 1 {
		t.Fatalf("SHARDS is %q in the verdicts job, want a count", job.Env["SHARDS"])
	}
	var want []int
	for i := range count {
		want = append(want, i+1)
	}
	matrix := job.Strategy.Matrix
	if !slices.Equal(matrix.Shard, want) {
		t.Errorf("the verdicts job runs shards %v of %d, want %v", matrix.Shard, count, want)
	}
	if !slices.Equal(matrix.Major, helmMajors) {
		t.Errorf("the verdicts job runs Helm %v, want %v", matrix.Major, helmMajors)
	}
	if matrix.Exclude != nil || job.If != "" || job.ContinueOnError != nil {
		t.Errorf("the verdicts job leaves shards out or forgives a failed one: exclude %v, if %q, continue-on-error %v",
			matrix.Exclude, job.If, job.ContinueOnError)
	}

	runs := 0
	for _, step := range job.Steps {
		if !strings.Contains(step.Run, "scripts/fixtures.sh") {
			continue
		}
		runs++
		if step.Env["SHARD"] != "${{ matrix.shard }}" || !strings.Contains(step.Run, `-shard "$SHARD/$SHARDS"`) {
			t.Errorf("the table step does not run the shard of its job: SHARD %q, run %q", step.Env["SHARD"], step.Run)
		}
		if step.If != "" || step.ContinueOnError != nil || strings.Contains(step.Run, "||") {
			t.Errorf("the table step can be skipped or forgiven: if %q, continue-on-error %v, run %q", step.If, step.ContinueOnError, step.Run)
		}
	}
	if runs != 1 {
		t.Errorf("%d steps of the verdicts job run the table, want 1", runs)
	}
}

// The required checks run no case themselves. They must turn red unless every shard passed, also
// when shards were skipped or cancelled: a required check that is skipped does not block a merge.
func TestWorkflowGateNeedsEveryShard(t *testing.T) {
	gate := ciJobs(t)["fixtures"]
	if gate.If != "always()" || gate.Needs != "verdicts" || gate.ContinueOnError != nil {
		t.Errorf("fixtures has if %q, needs %v, continue-on-error %v, want always() after verdicts",
			gate.If, gate.Needs, gate.ContinueOnError)
	}
	if m := gate.Strategy.Matrix; !slices.Equal(m.Major, helmMajors) || m.Exclude != nil {
		t.Errorf("fixtures reports Helm %v without %v, want %v", m.Major, m.Exclude, helmMajors)
	}
	if len(gate.Steps) != 1 {
		t.Fatalf("fixtures has %d steps, want the check alone", len(gate.Steps))
	}
	step := gate.Steps[0]
	if step.If != "" || step.ContinueOnError != nil || step.Env["RESULT"] != "${{ needs.verdicts.result }}" {
		t.Errorf("the check has if %q, continue-on-error %v, RESULT %q", step.If, step.ContinueOnError, step.Env["RESULT"])
	}
	// The step's script itself, with each result GitHub can give a job.
	for result, pass := range map[string]bool{"success": true, "failure": false, "cancelled": false, "skipped": false, "": false} {
		cmd := exec.Command("bash", "-e", "-c", step.Run)
		cmd.Env = append(os.Environ(), "RESULT="+result)
		if err := cmd.Run(); (err == nil) != pass {
			t.Errorf("result %q: %v, want pass %v", result, err, pass)
		}
	}
}

func TestRunFails(t *testing.T) {
	onlyPair := strings.Split(fakeTable, "  - name: stuck")[0]
	tests := []struct {
		name   string
		table  string
		source string
		args   []string
		code   int
		want   string
	}{
		{
			// The defect chart is swapped for one that reports nothing: a missed finding.
			"missed finding",
			strings.Replace(onlyPair, "charts/defect", "charts/fixed", 1), fakeSource, nil,
			1, "FAIL  defect: exit 0, want 1; s is PASS, want FAIL; missing HB-T-001",
		},
		{
			"false positive on the twin",
			strings.Replace(onlyPair, "charts/fixed", "charts/defect", 1), fakeSource, nil,
			1, "FAIL  fixed: exit 1, want 0; s is FAIL, want PASS; unexpected HB-T-001",
		},
		{
			"no report",
			strings.Replace(onlyPair, "charts/fixed", "charts/silent", 1), fakeSource, nil,
			1, "FAIL  fixed: exit 2 and no report.json",
		},
		{
			"runs disagree",
			strings.Replace(onlyPair, "charts/fixed", "charts/flaky", 1), fakeSource, []string{"-repeat", "2"},
			1, "FAIL  fixed: its runs did not agree with each other",
		},
		{
			"finding ID without a pair",
			onlyPair, fakeSource + "\nconst next = \"HB-T-002\"\n", nil,
			1, "FAIL  coverage: HB-T-002 has no defect case with a fixed twin",
		},
		{
			"finding ID without a pair, in one shard",
			onlyPair, fakeSource + "\nconst next = \"HB-T-002\"\n", []string{"-shard", "1/2"},
			1, "FAIL  coverage: HB-T-002 has no defect case with a fixed twin",
		},
		{"unknown case", onlyPair, fakeSource, []string{"-only", "nope"}, 2, "not every name is a case"},
		{"unknown field in the table", onlyPair + "    exti: 0\n", fakeSource, nil, 2, "field exti not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, out, _ := runFake(t, tt.table, tt.source, tt.args...)
			if code != tt.code {
				t.Errorf("exit %d, want %d", code, tt.code)
			}
			if !strings.Contains(out, tt.want) {
				t.Errorf("output lacks %q:\n%s", tt.want, out)
			}
		})
	}
}

// A setup error is checked by its exit code, the absence of a report and its output; a matrix case
// can name its own Kubernetes versions.
func TestRunSetupErrorAndCaseVersions(t *testing.T) {
	onlyPair := strings.Split(fakeTable, "  - name: stuck")[0]
	table := strings.Replace(onlyPair, "    args: [charts/fixed]\n", "    args: [charts/fixed]\n    k8s: 1.36,1.37\n", 1) + `
  - name: missing
    role: setup-error
    command: scan
    args: [charts/missing]
    exit: 2
    log: [not found]
`
	code, out, dir := runFake(t, table, fakeSource, "-k8s", "1.30")
	if code != 0 || !strings.Contains(out, "ok    missing (exit 2)") {
		t.Fatalf("exit %d, want 0 and missing as expected:\n%s", code, out)
	}
	if calls := read(t, filepath.Join(dir, "calls")); !strings.Contains(calls, "matrix charts/fixed --k8s 1.36,1.37 ") {
		t.Errorf("the matrix case did not get its own versions:\n%s", calls)
	}

	for _, tt := range []struct{ name, table, want string }{
		{"output lacks the text", strings.Replace(table, "log: [not found]", "log: [does not exist]", 1),
			`FAIL  missing: output lacks "does not exist"`},
		{"a report was written", strings.Replace(table, "args: [charts/missing]", "args: [charts/fixed]", 1),
			"FAIL  missing: exit 0, want 2; wrote a report.json, want none"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, out, _ := runFake(t, tt.table, fakeSource)
			if code != 1 || !strings.Contains(out, tt.want) {
				t.Errorf("exit %d, want 1 and %q:\n%s", code, tt.want, out)
			}
		})
	}
}

// A second run into the same directory must not read the report of the first.
func TestRunIgnoresStaleReport(t *testing.T) {
	onlyPair := strings.Split(fakeTable, "  - name: stuck")[0]
	dir := t.TempDir()
	if code, out, _ := runFakeIn(t, dir, onlyPair, fakeSource); code != 0 {
		t.Fatalf("first run: exit %d:\n%s", code, out)
	}
	// The twin now ends before it writes a report.
	code, out, _ := runFakeIn(t, dir, strings.Replace(onlyPair, "charts/fixed", "charts/silent", 1), fakeSource)
	if want := "FAIL  fixed: exit 2 and no report.json"; code != 1 || !strings.Contains(out, want) {
		t.Errorf("second run: exit %d, want 1 and %q:\n%s", code, want, out)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
