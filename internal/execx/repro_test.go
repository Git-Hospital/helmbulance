package execx

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepro(t *testing.T) {
	r := &Runner{Paths: map[string]string{"/home/ege": "~", "/state": "$HELMBULANCE_STATE_DIR"}}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"upgrade", "r", "./chart", "--kubeconfig", "/state/clusters/x/kubeconfig", "--namespace", "ns"},
			"helm upgrade r ./chart --kubeconfig $KUBECONFIG --namespace ns"},
		{[]string{"install", "r", "./chart", "--set", "auth.password=pw,image.tag=1", "--namespace", "ns"},
			`helm install r ./chart --set auth.password="${HB_SET_AUTH_PASSWORD:?set HB_SET_AUTH_PASSWORD to the value given with --set}",image.tag="${HB_SET_IMAGE_TAG:?set HB_SET_IMAGE_TAG to the value given with --set}" --namespace ns`},
		{[]string{"install", "r", "./chart", `--set-json={"a":1}`},
			`helm install r ./chart --set-json="${HB_SET_1:?set HB_SET_1 to the value given with --set}"`},
		// a.b and a_b make the same name; the second gets its own, so each can hold its value.
		{[]string{"install", "r", "./chart", "--set", "a.b=1", "--set", "a_b=2"},
			`helm install r ./chart --set a.b="${HB_SET_A_B:?set HB_SET_A_B to the value given with --set}" --set a_b="${HB_SET_A_B_2:?set HB_SET_A_B_2 to the value given with --set}"`},
		{[]string{"install", "r", "https://bob:pw@charts.invalid/c.tgz", "-f", "/home/ege/my values.yaml", "-f", "/state/v.yaml"},
			`helm install r 'https://***@charts.invalid/c.tgz' -f ~/'my values.yaml' -f $HELMBULANCE_STATE_DIR/v.yaml`},
	} {
		if got := r.Repro("helm", c.args...); got != c.want {
			t.Errorf("Repro(%q) =\n %s\nwant\n %s", c.args, got, c.want)
		}
	}
}

// What is hidden is hidden before the quotes go in, so a secret that is a piece of shell quoting
// cannot open them, and one with an apostrophe is still found.
func TestQuoteHidesSecretsFirst(t *testing.T) {
	r := &Runner{Secrets: []string{`"'"'`, "pa'ss12"}, SecretLines: []string{"hb"}}
	for arg, want := range map[string]string{
		"a';touch pwned;'=1":              `'a'"'"';touch pwned;'"'"'=1'`,
		"https://h.invalid/pa'ss12/c.tgz": "'https://h.invalid/***/c.tgz'",
		"hb":                              "hb",
	} {
		if got := r.Quote(arg); got != want {
			t.Errorf("Quote(%q) = %s, want %s", arg, got, want)
		}
	}
	if got, want := r.Repro("helm", "--set", "pa'ss12=1"), `helm --set '***'="${HB_SET____:?set HB_SET____ to the value given with --set}"`; got != want {
		t.Errorf("Repro = %s, want %s", got, want)
	}
}

// A values file that comes with a chart can name a piece of the mask as its password. Each value
// stays a variable, so the shell still stops when one is not set.
func TestReproKeepsPlaceholders(t *testing.T) {
	args := []string{"install", "r", "./c", "--set", "auth.password=pw,image.tag=1"}
	want := (&Runner{}).Repro("helm", args...)
	for _, secret := range []string{"***,", "=***", "****", "***,image"} {
		if got := (&Runner{Secrets: []string{secret}}).Repro("helm", args...); got != want {
			t.Errorf("with the secret %q:\n got %s\nwant %s", secret, got, want)
		}
	}
}

// shells are the ones a reproduce line gets pasted into.
func shells(t *testing.T, run func(t *testing.T, shell string)) {
	for _, shell := range []string{"sh", "bash", "zsh"} {
		if _, err := exec.LookPath(shell); err != nil {
			t.Logf("%s unavailable", shell)
			continue
		}
		t.Run(shell, func(t *testing.T) { run(t, shell) })
	}
}

// The line made for a --set runs in a shell and passes the value back when the variable is set, and
// stops with its message when it is not (#58).
func TestReproRunsInAShell(t *testing.T) {
	line := (&Runner{}).Repro("echo", "--set", "auth.password=s3cr3t,image.tag=1.2")
	out, err := exec.Command("sh", "-c", line).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "set HB_SET_AUTH_PASSWORD to the value given with --set") {
		t.Errorf("unset variable: err %v, output %q; want the shell to stop with the message", err, out)
	}
	cmd := exec.Command("sh", "-c", line)
	cmd.Env = append(cmd.Environ(), "HB_SET_AUTH_PASSWORD=s3cr3t", "HB_SET_IMAGE_TAG=1.2")
	out, err = cmd.CombinedOutput()
	if err != nil || string(out) != "--set auth.password=s3cr3t,image.tag=1.2\n" {
		t.Errorf("with the variables set: %q, %v; want the original --set value back", out, err)
	}
}

func TestReproPreservesSetKeysInShells(t *testing.T) {
	shells(t, func(t *testing.T, shell string) {
		for _, key := range []string{`nodeSelector.kubernetes\.io/os`, `ingress.hosts[0].host`, `a'b`, `a b`, `x$(touch pwned)`, `a b\,c`, `a\=b`} {
			cmd := exec.Command(shell, "-c", (&Runner{}).Repro("printf", "%s|", "--set", key+"=value"))
			cmd.Dir = t.TempDir()
			// The variable of a key with a comma in it is named after the part behind the comma.
			cmd.Env = append(cmd.Environ(), "HB_SET_"+envName(key[strings.LastIndex(key, ",")+1:])+"=value")
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != "--set|"+key+"=value|" {
				t.Errorf("output %q, error %v; want original key %q", out, err, key)
			}
		}
	})
}

// The shell expands the placeholder of a path that needs quotes.
func TestReproPathsExpandInShells(t *testing.T) {
	r := &Runner{Paths: map[string]string{"/home/ege": "~", "/state": "$HELMBULANCE_STATE_DIR"}}
	shells(t, func(t *testing.T, shell string) {
		cmd := exec.Command(shell, "-c", r.Repro("printf", "%s|", "/home/ege", "/home/ege/my charts/c", "/state/my values.yaml"))
		cmd.Env = append(cmd.Environ(), "HOME=/h", "HELMBULANCE_STATE_DIR=/s")
		out, err := cmd.CombinedOutput()
		if want := "/h|/h/my charts/c|/s/my values.yaml|"; err != nil || string(out) != want {
			t.Errorf("got %q, %v, want %q", out, err, want)
		}
	})
}

// A values key is the chart's text and a path can hold a space: the shell passes each on as one
// argument and runs nothing in it.
func TestReproArgumentsAreInert(t *testing.T) {
	args := []string{"my chart", "x$(touch pwned)=1", "x`touch pwned`", "a;touch pwned", "a'; touch pwned; '", `a"b\c`, "a&b|c>pwned", "*", "~root", "=ls", "{a,b}", "#a", "!!", "", "a\nb"}
	shells(t, func(t *testing.T, shell string) {
		dir := t.TempDir()
		cmd := exec.Command(shell, "-c", (&Runner{}).Repro("printf", append([]string{"%s|"}, args...)...))
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if want := strings.Join(args, "|") + "|"; err != nil || string(out) != want {
			t.Errorf("got %q, %v\nwant %q", out, err, want)
		}
		if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
			t.Error("the shell ran a command that was in an argument")
		}
	})
}
