package execx

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// splitAssignments splits a --set value into its assignments the way Helm does: a comma ends an
// assignment unless it is escaped with a backslash or sits inside a {list}. Like Helm, only a '{'
// right after the first '=' opens a list, and lists do not nest.
func splitAssignments(s string) []string {
	var parts []string
	var cur strings.Builder
	inList, escaped, sawEq, valueStart := false, false, false, false
	for _, r := range s {
		start := valueStart
		valueStart = false
		switch {
		case escaped:
			escaped = false
		case r == '\\':
			escaped = true
		case r == '=' && !sawEq:
			sawEq, valueStart = true, true
		case r == '{' && start:
			inList = true
		case r == '}' && inList:
			inList = false
		case r == ',' && !inList:
			parts = append(parts, cur.String())
			cur.Reset()
			sawEq = false
			continue
		}
		cur.WriteRune(r)
	}
	return append(parts, cur.String())
}

// cutAssignment splits "key=value" at the first '=' that is not escaped.
func cutAssignment(a string) (key, value string, ok bool) {
	escaped := false
	for i, r := range a {
		switch {
		case escaped:
			escaped = false
		case r == '\\':
			escaped = true
		case r == '=':
			return a[:i], a[i+1:], true
		}
	}
	return a, "", false
}

// SetKeys returns the keys of --set values, never the values.
func SetKeys(sets []string) []string {
	var keys []string
	for _, s := range sets {
		for _, a := range splitAssignments(s) {
			if k, _, ok := cutAssignment(a); ok {
				keys = append(keys, k)
			}
		}
	}
	return keys
}

// minRedact is the shortest value, in characters, that Redact hides. Shorter values ("1", "app")
// are rarely secrets, and hiding them everywhere would make error text unreadable.
const minRedact = 4

// quoted lists the escaped forms a value takes in error text: Go %q (Kubernetes field errors,
// printf "%q" in a chart's fail), JSON (fail with toJson), and Helm's single-quoted schema errors.
func quoted(v string) []string {
	q := strconv.Quote(v)
	j, _ := json.Marshal(v)
	single := strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\t", `\t`).Replace(v)
	// toYaml writes a value with a ' in single quotes and doubles the quote (#199).
	yamlSingle := strings.ReplaceAll(v, "'", "''")
	return []string{q[1 : len(q)-1], string(j[1 : len(j)-1]), single, yamlSingle}
}

// SetValues returns the values of --set assignments as they may appear in a command's output:
// as written, unescaped, each item of a {list}, the quoted forms and the base64 of each and, for a
// multi-line value, each line (addLines). true, false and null are left out: Helm turns them into
// non-strings, and they are not secrets.
func SetValues(sets []string) []string {
	var s secretSet
	for _, set := range sets {
		for _, a := range splitAssignments(set) {
			_, v, ok := cutAssignment(a)
			if !ok {
				// A piece with no =, as part2 in --set db.password=part1,part2 or a bare --set TOKEN,
				// is a value the user meant, and helm prints it back: key "part2" has no value (#199).
				v = a
			}
			s.add(v, minRedact)
			s.addAll(unescape(v))
			if strings.HasPrefix(v, "{") && strings.HasSuffix(v, "}") {
				for _, item := range splitAssignments(v[1 : len(v)-1]) {
					s.addAll(unescape(item))
				}
			}
		}
	}
	return s.values
}

// SecretValues returns values taken from elsewhere (a values file) as they may appear in a
// command's output, like SetValues: as written, quoted and in base64, without values shorter
// than minRedact, true, false and null. A multi-line value, such as a PEM key, is also hidden line
// by line (addLines).
func SecretValues(values []string) []string {
	var s secretSet
	for _, v := range values {
		s.addAll(v)
	}
	return s.values
}

// minLine is the shortest line of a multi-line value that Redact hides on its own. Each line is
// hidden wherever it appears, so a short one ("helm", "./hb") would hide the same word in
// unrelated text; a PEM body line is 64 characters (review of #170). The whole value is still
// hidden from minRedact on.
const minLine = 16

// secretSet collects values to hide in order, each once. The map keeps a values file with
// thousands of secret lines from costing a scan of the list per line (review of #170).
type secretSet struct {
	values []string
	seen   map[string]bool
}

// add appends v unless it is shorter than minLen, a YAML constant, or there already.
func (s *secretSet) add(v string, minLen int) {
	if utf8.RuneCountInString(v) < minLen || s.seen[v] {
		return
	}
	switch strings.ToLower(v) {
	case "true", "false", "null":
		return
	}
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	s.seen[v] = true
	s.values = append(s.values, v)
}

// addAll appends the forms a value takes in output: as written, quoted, in base64, which a chart's
// b64enc makes and anyone can read back, and each line of a multi-line one. A value written with |
// ends in a line break that charts trim, so the trimmed value counts as one too.
func (s *secretSet) addAll(v string) {
	for _, v := range []string{v, strings.TrimSpace(v)} {
		s.add(v, minRedact)
		if s.seen[v] {
			s.add(base64.StdEncoding.EncodeToString([]byte(v)), minRedact)
		}
		for _, q := range quoted(v) {
			s.add(q, minRedact)
		}
	}
	s.addLines(v)
}

// addLines adds each line of a multi-line value, trimmed: toYaml and indent print each line with
// spaces in front, so the whole value never matches (#170). PEM armor lines (-----BEGIN …-----)
// are not secret and stay readable, and lines shorter than minLine are left out.
func (s *secretSet) addLines(v string) {
	if !strings.Contains(v, "\n") {
		return
	}
	for _, line := range strings.Split(v, "\n") {
		if line = strings.TrimSpace(line); !strings.HasPrefix(line, "-----") {
			s.add(line, minLine)
		}
	}
}

// SecretLines returns the lines of multi-line values that SecretValues leaves out for being shorter
// than minLine, from minRedact on, each once. RedactLines hides them only where one is a whole
// line of the output: helm prints a value it quotes back one line per line, as a chart's
// {{ fail (toYaml .Values) }} does, so htpasswd entries and short tokens stand alone there, while
// the same word inside a command line ("helm template hb ./hb") stays readable (#203).
func SecretLines(values []string) []string {
	var s secretSet
	for _, v := range values {
		if !strings.Contains(v, "\n") {
			continue
		}
		for _, line := range strings.Split(v, "\n") {
			line = strings.TrimSpace(line)
			if n := utf8.RuneCountInString(line); n < minLine && !strings.HasPrefix(line, "-----") {
				s.add(line, minRedact)
			}
		}
	}
	return s.values
}

// RedactLines replaces each line of text that is, without its indent and trailing space, one of
// lines with ***, keeping the indent and the trailing space.
func RedactLines(text string, lines []string) string {
	if len(lines) == 0 {
		return text
	}
	hide := make(map[string]bool, len(lines))
	for _, l := range lines {
		hide[l] = true
	}
	out := strings.Split(text, "\n")
	for i, line := range out {
		if v := strings.TrimSpace(line); hide[v] {
			start := strings.Index(line, v)
			out[i] = line[:start] + "***" + line[start+len(v):]
		}
	}
	return strings.Join(out, "\n")
}

func unescape(s string) string {
	var b strings.Builder
	escaped := false
	for _, r := range s {
		if !escaped && r == '\\' {
			escaped = true
			continue
		}
		escaped = false
		b.WriteRune(r)
	}
	return b.String()
}

// Redact replaces every occurrence of the given values in text with ***, longest first so a value
// that contains another is hidden whole. A one-line value with spaces is also hidden where it was
// folded (foldedPattern).
func Redact(text string, values []string) string {
	sorted := slices.Clone(values)
	slices.SortFunc(sorted, func(a, b string) int { return len(b) - len(a) })
	for _, v := range sorted {
		text = strings.ReplaceAll(text, v, "***")
		if re := foldedPattern(v); re != nil && strings.Contains(text, strings.Fields(v)[0]) {
			text = re.ReplaceAllLiteralString(text, "***")
		}
	}
	return text
}

// folded caches foldedPattern's expressions: Redact runs on every command's output.
var folded sync.Map

// foldedPattern matches a one-line value with spaces where toYaml folded it: a long value is broken
// at a space onto an indented line, and in a double-quoted one a backslash may end the line or
// start the next ("\ "), so the exact match misses it (#199). Between two words it takes spaces, or
// one line break with spaces and those backslashes around it; a blank line or other text does not
// match. A value with a newline is left to addLines, and one with no space cannot be folded.
func foldedPattern(v string) *regexp.Regexp {
	if strings.Contains(v, "\n") || !strings.Contains(v, " ") {
		return nil
	}
	if re, ok := folded.Load(v); ok {
		return re.(*regexp.Regexp)
	}
	words := strings.Fields(v)
	if len(words) < 2 {
		return nil
	}
	for i, w := range words {
		words[i] = regexp.QuoteMeta(w)
	}
	re := regexp.MustCompile(strings.Join(words, `(?:[ \t]+|[ \t]*\\?\n[ \t]*\\?[ \t]*)`))
	folded.Store(v, re)
	return re
}
