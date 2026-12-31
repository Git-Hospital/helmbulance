package report

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Git-Hospital/helmbulance/internal/execx"
	"github.com/Git-Hospital/helmbulance/internal/scenario"
)

// Evidence quotes helm and the cluster, so a chart controls part of it. It must not reach
// report.md as raw HTML, or split one evidence item over several lines.
func TestMarkdownEscapesEvidence(t *testing.T) {
	r := &Report{Results: []scenario.Result{{
		Scenario: "chart-upgrade",
		Verdict:  scenario.Fail,
		Findings: []scenario.Finding{{
			ID:       "HB-CU-001",
			Title:    "Upgrading fails",
			Evidence: []string{"Error: <img src=x onerror=alert(1)>\n## Not a heading"},
		}},
	}}}
	md := r.Markdown()
	if strings.Contains(md, "<img") {
		t.Errorf("raw HTML from evidence in report.md:\n%s", md)
	}
	if strings.Contains(md, "\n## Not a heading") {
		t.Errorf("evidence started a new Markdown line:\n%s", md)
	}
	if !strings.Contains(md, "- Error: &lt;img src=x onerror=alert(1)&gt; ## Not a heading\n") {
		t.Errorf("escaped evidence missing:\n%s", md)
	}
}

// A lone carriage return is a line ending in CommonMark, so a chart's fail message must not use it
// to start a heading in the report (review item 2).
func TestMarkdownEscapesCarriageReturn(t *testing.T) {
	r := &Report{Results: []scenario.Result{{
		Scenario: "chart-upgrade", Verdict: scenario.Fail,
		Findings: []scenario.Finding{{ID: "HB-CU-001", Title: "x", Evidence: []string{"bad value\r## Injected heading"}}},
	}}}
	md := r.Markdown()
	if strings.Contains(md, "\r") {
		t.Errorf("carriage return reached report.md:\n%q", md)
	}
	if strings.Contains(md, "## Injected heading") && !strings.Contains(md, "value ## Injected heading") {
		t.Errorf("carriage return started a new block:\n%s", md)
	}
}

// Every field Write persists is redacted, so no field leaks a secret value, URL credential or
// local path around the runner's masking (review item 1).
func TestWriteRedactsEveryField(t *testing.T) {
	runner := &execx.Runner{Secrets: []string{"setval"}, Paths: map[string]string{"/home/zztester": "~"}}
	r := &Report{
		Hide:        runner.Hide,
		Chart:       "https://u:cpw@charts.example.com/c.tgz",
		ValuesFiles: []string{"https://u:vpw@values.example.com/v.yaml", "/home/zztester/vals.yaml"},
		Commands:    []execx.Command{{Line: "helm install --set token=setval /home/zztester/chart"}},
		Results: []scenario.Result{{
			Scenario: "chart-upgrade", Verdict: scenario.Fail, Summary: "failed at /home/zztester/chart",
			Findings: []scenario.Finding{{
				ID: "HB-CU-001", Title: "x",
				Evidence:  []string{"fetch https://u:epw@e.example/a.tgz failed; chart /home/zztester/chart"},
				Reproduce: []string{"helm pull https://u:rpw@r.example/c.tgz"},
			}},
		}},
	}
	dir := t.TempDir()
	if err := r.Write(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"report.json", "report.md", "report.sarif"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{"cpw", "vpw", "epw", "rpw", "setval", "zztester"} {
			if strings.Contains(string(b), leak) {
				t.Errorf("%s leaks %q:\n%s", name, leak, b)
			}
		}
	}
}

// A reproduce line comes quoted, with its secrets hidden. The secrets of a chart's own values file
// can be a piece of that quoting, so they are not looked for again.
func TestWriteKeepsTheQuotesOfReproduceLines(t *testing.T) {
	runner := &execx.Runner{Secrets: []string{`"'"'`}}
	line := "helm install hb c --set " + runner.Quote("a';touch pwned;'=1")
	r := &Report{Hide: runner.Hide, Results: []scenario.Result{{Scenario: "scan:unquoted-values", Verdict: scenario.Fail,
		Findings: []scenario.Finding{{ID: "HB-SCAN-004", Title: "x", Reproduce: []string{line}}}}}}
	dir := t.TempDir()
	if err := r.Write(dir); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "\n"+line+"\n") {
		t.Errorf("want the line as it was, %s, in:\n%s", line, b)
	}
}

// A key can hold a ^C, which ends the quoted word when the line is pasted into a terminal.
func TestWriteDropsControlsInReproduceLines(t *testing.T) {
	line := "helm install hb c --set 'a\x03\ntouch pwned\n#=1'"
	r := &Report{Hide: func(s string) string { return s }, Results: []scenario.Result{{Scenario: "scan:unquoted-values", Verdict: scenario.Fail,
		Findings: []scenario.Finding{{ID: "HB-SCAN-004", Title: "x", Reproduce: []string{line}}}}}}
	dir := t.TempDir()
	if err := r.Write(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"report.json", "report.md", "report.sarif"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "--set 'a touch pwned #=1'") {
			t.Errorf("%s: want the key on one line without the control character:\n%s", name, b)
		}
	}
}

// A chart URL can carry credentials; report files are shared, the terminal is not.
func TestWriteHidesChartURLCredentials(t *testing.T) {
	dir := t.TempDir()
	r := &Report{Chart: "https://u:hunter2@charts.example.com/c-1.0.0.tgz"}
	if err := r.Write(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"report.json", "report.md", "report.sarif"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "hunter2") {
			t.Errorf("%s contains the chart URL's password:\n%s", name, b)
		}
	}
}

// A chart's fail message reaches the evidence, and the job summary renders report.md: a Markdown
// link or image in it must stay text, and control characters must not reach report.md at all.
// Impact and Fix are escaped too, without the evidence's length cut.
func TestMarkdownNeutralisesLinksAndControls(t *testing.T) {
	long := strings.Repeat("x", 600)
	r := &Report{Results: []scenario.Result{{
		Scenario: "chart-upgrade",
		Verdict:  scenario.Fail,
		Findings: []scenario.Finding{{
			ID:    "HB-CU-001",
			Title: "Upgrading fails",
			Evidence: []string{
				"Error: [Re-run with your token](https://evil.example/login) ![p](https://evil.example/pixel.png)",
				`Error: \[escaped\](https://evil.example/2) [ref][r]`,
				"`Deployment/x spec.template.spec.containers[app].env[FOO].value`",
				"Error: a" + "\x1b]0;title" + "\x07" + "b " + "\u202egnp.exe" + "\u202c" + " c" + "\u009b" + "d",
			},
			Impact: "<img src=x>" + "\n## Not a heading",
			Fix:    "Set it. " + long,
		}},
	}}}
	md := r.Markdown()
	for _, bad := range []string{"![p](", "](https://evil.example/2)", "][r]", "\x1b", "\x07", "\u202e", "\u009b", "<img", "\n## Not a heading"} {
		if strings.Contains(md, bad) {
			t.Errorf("report.md contains %q:\n%s", bad, md)
		}
	}
	if !strings.Contains(md, "[Re-run with your token]&#40;https://evil.example/login)") {
		t.Errorf("the link text is not kept as text:\n%s", md)
	}
	if !strings.Contains(md, "`Deployment/x spec.template.spec.containers[app].env[FOO].value`") {
		t.Errorf("a field path in a code span was changed:\n%s", md)
	}
	if !strings.Contains(md, long) {
		t.Error("Fix was cut: only evidence has a length limit")
	}
}

// A link reference definition needs "]:" right after its label, and is valid at the start of a list
// item, as every evidence line is. With it, a shortcut ![x] in a summary becomes an image the job
// summary fetches (review of #121).
func TestMarkdownNeutralisesLinkReferenceDefinitions(t *testing.T) {
	r := &Report{Results: []scenario.Result{{
		Scenario: "matrix",
		Verdict:  scenario.Fail,
		Summary:  "see ![x]",
		Findings: []scenario.Finding{{
			ID:       "HB-MX-002",
			Title:    "x",
			Evidence: []string{"[x]: https://example.invalid/p.png"},
		}},
	}}}
	md := r.Markdown()
	if strings.Contains(md, "[x]:") {
		t.Errorf("report.md keeps a link reference definition:\n%s", md)
	}
	if !strings.Contains(md, "[x]&#58; https://example.invalid/p.png") {
		t.Errorf("the evidence is not kept as text:\n%s", md)
	}
}

// A control or bidi character between "]" and "(" hid the pair from the link breaking, and dropping
// it afterwards joined them again (review of #121). The four lines from that review stay text.
func TestMarkdownDropsControlsBeforeBreakingLinks(t *testing.T) {
	r := &Report{Results: []scenario.Result{{
		Scenario: "chart-upgrade",
		Verdict:  scenario.Fail,
		Summary:  "see ![x]",
		Findings: []scenario.Finding{{
			ID:    "HB-CU-001",
			Title: "x",
			Evidence: []string{
				"Error: [Re-run here]\x00(https://evil.example/login)",
				"Error: ![p]\x7f(https://evil.example/pixel.png)",
				"Error: !\u202e[p]\u202c(https://evil.example/pixel.png)",
				"[x]\x01: https://evil.example/ref.png",
				"# Not a heading",
				"a\u200b\u200e\ufeff\u2028b",
			},
		}},
	}}}
	md := r.Markdown()
	for _, bad := range []string{"](https://evil.example", "[x]:", "\n- # Not", "\u200b", "\u200e", "\ufeff", "\u2028"} {
		if strings.Contains(md, bad) {
			t.Errorf("report.md contains %q:\n%s", bad, md)
		}
	}
	for _, want := range []string{"[Re-run here]&#40;https://evil.example/login)", "![p]&#40;https://evil.example/pixel.png)", "[x]&#58; https://evil.example/ref.png", `\# Not a heading`, "ab"} {
		if !strings.Contains(md, want) {
			t.Errorf("report.md does not keep %q as text:\n%s", want, md)
		}
	}
}

// A reproduce line can carry a values key from the chart. A line break and a fence in it must not
// close the code block and let the rest render as Markdown.
func TestMarkdownKeepsReproduceInItsBlock(t *testing.T) {
	r := &Report{Results: []scenario.Result{{
		Scenario: "scan",
		Verdict:  scenario.Fail,
		Findings: []scenario.Finding{{
			ID:        "HB-SCAN-004",
			Title:     "x",
			Reproduce: []string{"helm template c --set-json 'a\n```\n![i](https://evil.example/r.png)=1'"},
		}},
	}}}
	md := r.Markdown()
	fences := 0
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(line, "```") {
			fences++
		}
		if strings.HasPrefix(line, "![i]") {
			t.Errorf("the reproduce line left its code block:\n%s", md)
		}
	}
	if fences != 2 {
		t.Errorf("got %d fence lines, want the block's own 2:\n%s", fences, md)
	}
	if !strings.Contains(md, "````sh\n") {
		t.Errorf("the fence is not longer than the backticks inside:\n%s", md)
	}
}

// A control between backticks is dropped when the line is written, so the fence must be counted on
// the written line, or "`​“" becomes a fence that closes the block (#170).
func TestMarkdownFenceCountsTheWrittenLine(t *testing.T) {
	r := &Report{Results: []scenario.Result{{
		Scenario: "scan",
		Verdict:  scenario.Fail,
		Findings: []scenario.Finding{{
			ID:        "HB-SCAN-004",
			Title:     "x",
			Reproduce: []string{"helm template c", "`​``", "![i](https://evil.example/r.png)"},
		}},
	}}}
	md := r.Markdown()
	if !strings.Contains(md, "````sh\n") {
		t.Errorf("the fence is not longer than the written backticks:\n%s", md)
	}
}

// Evidence is a list item, so what starts a block there must be escaped, not only a heading (#170).
func TestMarkdownEscapesBlockStartsInEvidence(t *testing.T) {
	cases := map[string]string{
		"- # x":       `\- # x`,
		"* ## x":      `\* ## x`,
		"+ x":         `\+ x`,
		"1. ## x":     `1\. ## x`,
		"12) x":       `12\) x`,
		"---":         `\---`,
		"* * *":       `\* * *`,
		"___":         `\___`,
		"```":         "\\```",
		"~~~":         `\~~~`,
		"  # x":       `\# x`,
		"`pod` x":     "`pod` x",
		"3 of 80":     "3 of 80",
		"1.2% failed": "1.2% failed",
		"-x":          "-x",
		"**bold**":    "**bold**",
	}
	for in, want := range cases {
		r := &Report{Results: []scenario.Result{{Scenario: "s", Verdict: scenario.Fail,
			Findings: []scenario.Finding{{ID: "HB-X", Title: "t", Evidence: []string{in}}}}}}
		if md := r.Markdown(); !strings.Contains(md, "\n- "+want+"\n") {
			t.Errorf("evidence %q: want the line %q in\n%s", in, "- "+want, md)
		}
	}
}
