package execx

import (
	"regexp"
	"strconv"
	"strings"
)

// Repro is a command a user can run, made from the arguments of one that ran: the sandbox kubeconfig
// becomes $KUBECONFIG, and each --set value becomes an environment variable the shell fills in, such
// as auth.password="${HB_SET_AUTH_PASSWORD:?…}". The values are never in the report, so the line
// names where to put them, and the shell stops with that message when one is not set. Any other
// argument reaches the command as it was, whatever characters it has, but with secrets as *** and
// local paths as their placeholders.
func (r *Runner) Repro(name string, args ...string) string {
	out := []string{r.Quote(name)}
	n := &placeholders{byKey: map[string]string{}, taken: map[string]bool{}}
	set := func(flag, value string) string {
		return r.setPlaceholders(maskValue(flag, value), n)
	}
	flag := ""
	for _, a := range args {
		f, value, joined := strings.Cut(a, "=")
		switch {
		case flag == "--kubeconfig":
			out, flag = append(out, "$KUBECONFIG"), ""
		case flag != "":
			out, flag = append(out, set(flag, a)), ""
		case a == "--kubeconfig" || isSetFlag(a):
			out, flag = append(out, a), a
		case joined && isSetFlag(f):
			out = append(out, f+"="+set(f, value))
		default:
			out = append(out, r.Quote(a))
		}
	}
	return strings.Join(out, " ")
}

// Quote is one argument as a shell word, for a command in a report. Everything is hidden first: a
// values file that comes with a chart can name a piece of shell quoting as its password, and ***
// put over a quote would open it. A placeholder at the start stays outside the quotes with the
// slash after it, as sh and bash need to expand ~.
func (r *Runner) Quote(arg string) string {
	arg = r.hideArg(arg)
	for _, p := range r.Paths {
		if arg == p {
			return p
		}
		if rest, ok := strings.CutPrefix(arg, p+"/"); ok && rest != "" {
			return p + "/" + shellWord(rest)
		}
	}
	return shellWord(arg)
}

// hideArg is hide for one argument. SecretLines are left out: they are whole lines of a text, and
// an argument such as a release name can equal one.
func (r *Runner) hideArg(arg string) string {
	return r.HidePaths(RedactURLs(Redact(arg, r.Secrets)))
}

var plainWord = regexp.MustCompile(`^[\w@%+:,./-][\w@%+=:,./-]*$`)

// shellWord quotes s for sh, bash and zsh when it has a character they treat specially.
func shellWord(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// placeholders names the shell variables of one line: one per --set key, distinct even when two
// keys make the same name (a.b and a_b), and numbered ones for parts with no key.
type placeholders struct {
	byKey map[string]string
	taken map[string]bool
	n     int
}

func (p *placeholders) forKey(key string) string {
	if name, ok := p.byKey[key]; ok {
		return name // the same key again: helm keeps the last value, which this variable holds
	}
	name := "HB_SET_" + envName(key)
	for i := 2; p.taken[name]; i++ {
		name = "HB_SET_" + envName(key) + "_" + strconv.Itoa(i)
	}
	p.byKey[key], p.taken[name] = name, true
	return name
}

func (p *placeholders) unkeyed() string {
	for {
		p.n++
		if name := "HB_SET_" + strconv.Itoa(p.n); !p.taken[name] {
			p.taken[name] = true
			return name
		}
	}
}

// setPlaceholders replaces the masked parts of one --set value ("a=***,b.c=***", or "***" for a
// whole JSON object) with shell variables. Secrets are hidden in each key by itself: one such as
// "***," would match the mask, and the line would pass *** on as the value.
func (r *Runner) setPlaceholders(value string, p *placeholders) string {
	parts := strings.Split(value, ",")
	for i, part := range parts {
		key, ok := strings.CutSuffix(part, "=***")
		switch {
		case ok:
			key = r.hideArg(key)
			parts[i] = shellWord(key) + "=" + shellVar(p.forKey(key))
		case part == "***":
			parts[i] = shellVar(p.unkeyed())
		default: // the start of a key with a comma in it
			parts[i] = shellWord(r.hideArg(part))
		}
	}
	return strings.Join(parts, ",")
}

func shellVar(name string) string {
	return `"${` + name + `:?set ` + name + ` to the value given with --set}"`
}

// envName makes a --set key into the tail of an environment variable name: letters and digits in
// upper case, anything else as _.
func envName(key string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(key) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
