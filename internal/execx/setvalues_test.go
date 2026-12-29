package execx

import (
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSetKeys(t *testing.T) {
	got := SetKeys([]string{`pw=hunter\,2secret`, "list={a,b},x=1", `dotted\.key=v`})
	want := []string{"pw", "list", "x", `dotted\.key`}
	if !slices.Equal(got, want) {
		t.Errorf("SetKeys = %q, want %q", got, want)
	}
}

func TestSetValuesAndRedact(t *testing.T) {
	values := SetValues([]string{`pw=hunter\,2secret`, "tags={alpha,bravo},n=1"})
	text := `values don't meet the specifications: pw: "hunter,2secret" is too long; tags: [alpha bravo]; n: 1`
	want := `values don't meet the specifications: pw: "***" is too long; tags: [*** ***]; n: 1`
	if got := Redact(text, values); got != want {
		t.Errorf("Redact = %q, want %q", got, want)
	}
}

func TestRunnerRedactsErrors(t *testing.T) {
	r := &Runner{Env: []string{"V=hunter2"}, Secrets: []string{"hunter2"}}
	_, err := r.Run(t.Context(), "/bin/sh", "-c", `echo "bad value $V" >&2; exit 1`)
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error = %v, want the value redacted", err)
	}
}

func TestBraceInsideValueIsNotAList(t *testing.T) {
	for set, first := range map[string]string{
		"pw=Ab{cdef9,user=hunter2secret":   "Ab{cdef9",
		"pw=secretval{,user=hunter2secret": "secretval{",
	} {
		if got := SetKeys([]string{set}); !slices.Equal(got, []string{"pw", "user"}) {
			t.Errorf("SetKeys(%q) = %q, want [pw user]", set, got)
		}
		text := "pw: '" + first + "' user: hunter2secret"
		if got := Redact(text, SetValues([]string{set})); got != "pw: '***' user: ***" {
			t.Errorf("Redact with %q = %q, want both values hidden", set, got)
		}
	}
}

func TestRedactQuotedForms(t *testing.T) {
	values := SetValues([]string{`a=pa'ss1234`, `b=pa"ss5678`, "c=P&ss<w>rd!", "d=line1\nline2"})
	for _, text := range []string{
		`at '/a': 'pa\'ss1234' does not match pattern`,
		`Invalid value: "pa\"ss5678"`,
		`{"c":"P&ss<w>rd!"}`,
		`fail: "line1\nline2"`,
	} {
		if got := Redact(text, values); !strings.Contains(got, "***") {
			t.Errorf("Redact(%q) = %q, want the value hidden", text, got)
		}
	}
}

// A chart's b64enc of a value is as good as the value. true and a short value stay readable.
func TestRedactHidesTheBase64OfAValue(t *testing.T) {
	text := "data: {pw: aHVudGVyMnNlY3JldA==, on: dHJ1ZQ==, n: YWJj}"
	want := "data: {pw: ***, on: dHJ1ZQ==, n: YWJj}"
	for name, values := range map[string][]string{
		"SetValues":    SetValues([]string{"pw=hunter2secret,on=true,n=abc"}),
		"SecretValues": SecretValues([]string{"hunter2secret", "true", "abc"}),
	} {
		if got := Redact(text, values); got != want {
			t.Errorf("%s: Redact = %q, want %q", name, got, want)
		}
	}
}

// password: | in a values file ends in a line break, which charts trim before they use the value.
func TestRedactHidesATrimmedValue(t *testing.T) {
	for _, v := range []string{"Short-pw33\n", "line-1-aa\nline-2-bb\n"} {
		trimmed := strings.TrimSpace(v)
		text := "bad password " + trimmed + "! data: " + base64.StdEncoding.EncodeToString([]byte(trimmed))
		for name, values := range map[string][]string{"SetValues": SetValues([]string{"pw=" + v}), "SecretValues": SecretValues([]string{v})} {
			if got, want := Redact(text, values), "bad password ***! data: ***"; got != want {
				t.Errorf("%s(%q): Redact = %q, want %q", name, v, got, want)
			}
		}
	}
}

func TestSetValuesSkipsBooleansAndShortValues(t *testing.T) {
	if got := SetValues([]string{"a=true,b=NULL,c=False,d=abc"}); len(got) != 0 {
		t.Errorf("SetValues = %q, want none", got)
	}
	if got := SetValues([]string{"a=şşşş"}); len(got) == 0 {
		t.Error("a four-character value should be redacted")
	}
}

// #170: a chart that prints a PEM key from a values file with toYaml or indent writes each line
// with spaces in front, so only the lines can be matched. The armor lines are not secret.
func TestSecretValuesHidesEachLineOfAMultiLineValue(t *testing.T) {
	pem := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\nBKcwggSjAgEAAoIBAQC7Vjc0secret\n-----END PRIVATE KEY-----\n"
	text := "values:\n  tls:\n    key: |\n      -----BEGIN PRIVATE KEY-----\n      MIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n      BKcwggSjAgEAAoIBAQC7Vjc0secret\n      -----END PRIVATE KEY-----\n"
	got := Redact(text, SecretValues([]string{pem}))
	for _, leak := range []string{"MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", "BKcwggSjAgEAAoIBAQC7Vjc0secret"} {
		if strings.Contains(got, leak) {
			t.Errorf("Redact left %q:\n%s", leak, got)
		}
	}
	if !strings.Contains(got, "-----BEGIN PRIVATE KEY-----") {
		t.Errorf("Redact hid the PEM armor:\n%s", got)
	}
}

// --set tls.key="$(cat key.pem)" carries the newlines too, and a line of spaces inside a value must
// not hide every run of spaces in the output (review of #170).
func TestSetValuesHidesEachLineAndSkipsBlankOnes(t *testing.T) {
	set := "tls.key=-----BEGIN PRIVATE KEY-----\nSetLineOne-1a1a1a1a\n        \nSetLineTwo-2b2b2b2b\nfailed\n-----END PRIVATE KEY-----"
	text := "key: |\n    -----BEGIN PRIVATE KEY-----\n    SetLineOne-1a1a1a1a\n    SetLineTwo-2b2b2b2b\n    -----END PRIVATE KEY-----\nError:        resource failed"
	got := Redact(text, SetValues([]string{set}))
	for _, leak := range []string{"SetLineOne-1a1a1a1a", "SetLineTwo-2b2b2b2b"} {
		if strings.Contains(got, leak) {
			t.Errorf("Redact left %q:\n%s", leak, got)
		}
	}
	for _, keep := range []string{"-----BEGIN PRIVATE KEY-----", "Error:        resource failed"} {
		if !strings.Contains(got, keep) {
			t.Errorf("Redact hid %q:\n%s", keep, got)
		}
	}
}

// A line of a multi-line value is hidden wherever it appears, so a short one would hide the same
// word in unrelated text: a config under a secret key gave "helm *** hb ./***" (review of #170).
// Lines from minLine on are hidden, and the whole value still is.
func TestSecretValuesSkipsShortLines(t *testing.T) {
	value := "helm\n./hb\nLongEnoughLine-1a1a1a\n"
	got := Redact("run: helm install hb ./hb\nline: LongEnoughLine-1a1a1a\nall: "+value, SecretValues([]string{value}))
	if !strings.Contains(got, "run: helm install hb ./hb") {
		t.Errorf("Redact hid a short line elsewhere:\n%s", got)
	}
	if strings.Contains(got, "LongEnoughLine-1a1a1a") {
		t.Errorf("Redact left a long line:\n%s", got)
	}
}

// Each value is kept once; a file with many secret lines must not cost a scan of the list per
// line (review of #170: 20k lines took 27 s). A scan of the list per line takes seconds here.
func TestSecretValuesManyLinesOnce(t *testing.T) {
	var b strings.Builder
	for i := range 100000 {
		fmt.Fprintf(&b, "SecretLineNumber-%08d\n", i%80000)
	}
	start := time.Now()
	got := SecretValues([]string{b.String()})
	if n := len(slices.Compact(slices.Sorted(slices.Values(got)))); n != len(got) || n < 10000 {
		t.Errorf("SecretValues kept %d values, %d of them different; want each line once", len(got), n)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("SecretValues took %s for 100000 lines", d)
	}
}

// #199: toYaml folds a long one-line value at a space onto an indented line, and a double-quoted
// one may end the line with a backslash, so the exact match missed the value. The same words in
// another order, or one of them alone, stay readable.
func TestRedactHidesAFoldedValue(t *testing.T) {
	value := "Server=db;User Id=sa;Password=FoldedPw-1a1a TrailingWord-2b2b"
	text := "plain: Server=db;User Id=sa;Password=FoldedPw-1a1a\n    TrailingWord-2b2b\n" +
		"quoted: \"Server=db;User Id=sa;Password=FoldedPw-1a1a\\\n    \\ TrailingWord-2b2b\"\n" +
		"other: User Id=sa is the default\n"
	got := Redact(text, SecretValues([]string{value}))
	for _, leak := range []string{"FoldedPw-1a1a", "TrailingWord-2b2b"} {
		if strings.Contains(got, leak) {
			t.Errorf("Redact left %q:\n%s", leak, got)
		}
	}
	if !strings.Contains(got, "other: User Id=sa is the default") {
		t.Errorf("Redact hid text that is not the value:\n%s", got)
	}
}

// #199: helm reads a --set piece with no = as a key and prints it back (key "part2" has no value),
// so --set db.password=part1,part2 and a bare --set TOKEN are values to hide. SetKeys still lists
// only real keys, so the piece does not reach the report's key list.
func TestSetValuesHidesPiecesWithoutAnEqualsSign(t *testing.T) {
	sets := []string{"db.password=SetPartOne-5e5e,SetPartTwo-6f6f", "BareSetToken-7g7g"}
	got := SetValues(sets)
	for _, want := range []string{"SetPartOne-5e5e", "SetPartTwo-6f6f", "BareSetToken-7g7g"} {
		if !slices.Contains(got, want) {
			t.Errorf("SetValues is missing %q: %q", want, got)
		}
	}
	if keys := SetKeys(sets); !slices.Equal(keys, []string{"db.password"}) {
		t.Errorf("SetKeys = %q, want only db.password", keys)
	}
}

// A value of spaces only has no words to join; an empty pattern would put *** between every
// character of the output.
func TestRedactValueOfSpacesOnly(t *testing.T) {
	if got := Redact("Error: abc", []string{"     "}); got != "Error: abc" {
		t.Errorf("Redact = %q, want the text unchanged", got)
	}
}

// Only a fold joins the words: the same words with other text, a blank line or nothing between
// them stay readable, and a value with regexp characters is matched as written (review of #199).
func TestRedactFoldedValueMatchesOnlyAFold(t *testing.T) {
	value := "Pw(1)+Secret-1a1a Tail[2]-2b2b"
	text := "folded: Pw(1)+Secret-1a1a\n    Tail[2]-2b2b\n" +
		"apart: Pw(1)+Secret-1a1a is set; later Tail[2]-2b2b\n" +
		"blank: Pw(1)+Secret-1a1a\n\n    Tail[2]-2b2b\n" +
		"joined: Pw(1)+Secret-1a1aTail[2]-2b2b\n"
	got := Redact(text, []string{value})
	if strings.Contains(got, "folded: Pw") {
		t.Errorf("Redact left the folded value:\n%s", got)
	}
	for _, keep := range []string{"apart: Pw(1)+Secret-1a1a is set; later Tail[2]-2b2b", "blank: Pw(1)+Secret-1a1a\n\n    Tail[2]-2b2b", "joined: Pw(1)+Secret-1a1aTail[2]-2b2b"} {
		if !strings.Contains(got, keep) {
			t.Errorf("Redact hid more than a fold, %q:\n%s", keep, got)
		}
	}
}

// toYaml writes a value with a ' single-quoted, with the quote doubled, folded or not (#199).
func TestSecretValuesHidesAYAMLSingleQuotedValue(t *testing.T) {
	value := "it's a SingleQuoted-1a1a secret"
	text := "a: 'it''s a SingleQuoted-1a1a secret'\nb: 'it''s a SingleQuoted-1a1a\n    secret'\n"
	if got := Redact(text, SecretValues([]string{value})); strings.Contains(got, "SingleQuoted") {
		t.Errorf("Redact left the value:\n%s", got)
	}
}

// A 4-15 character line of a multi-line secret is too short to hide wherever it appears
// (TestSecretValuesSkipsShortLines), but where helm prints the value back, as a chart's
// {{ fail (toYaml .Values) }} does, each line stands alone after its indent: there it is hidden,
// and the same text inside another line is not (#203).
func TestRedactLinesHidesAShortLineThatStandsAlone(t *testing.T) {
	values := []string{"alice:Pw1a2b3c\nbob:Pw4d5e6f\n", "token=Tk-91xq7\nurl=https://example.com\ntrue\n"}
	text := "Error: execution error at (hb/templates/fail.yaml:1:4): auth:\n" +
		"  htpasswd: |\n    alice:Pw1a2b3c\n    bob:Pw4d5e6f  \r\n" +
		"  config: |\n    token=Tk-91xq7\n    url=https://example.com\n    true\n" +
		"user alice:Pw1a2b3c-admin"
	want := "Error: execution error at (hb/templates/fail.yaml:1:4): auth:\n" +
		"  htpasswd: |\n    ***\n    ***  \r\n" +
		"  config: |\n    ***\n    ***\n    true\n" +
		"user alice:Pw1a2b3c-admin"
	if got := RedactLines(Redact(text, SecretValues(values)), SecretLines(values)); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// SecretLines leaves the lines Redact already hides (from minLine), lines shorter than minRedact,
// YAML constants and PEM armor out, and keeps each line once.
func TestSecretLines(t *testing.T) {
	got := SecretLines([]string{
		"short-pw\nabc\nabcd\nfifteen-chars-x\nsixteen-chars-xx\nfalse\n-----END-----\nshort-pw\n",
		"one line, not split",
	})
	if want := []string{"short-pw", "abcd", "fifteen-chars-x"}; !slices.Equal(got, want) {
		t.Errorf("SecretLines = %q, want %q", got, want)
	}
}
