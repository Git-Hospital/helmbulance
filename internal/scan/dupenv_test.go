package scan

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Git-Hospital/helmbulance/internal/execx"
	"github.com/Git-Hospital/helmbulance/internal/helm"
)

// Containers are found in any pod spec, init containers included; a name counts once per container.
func TestDuplicateEnv(t *testing.T) {
	env := func(names ...string) []any {
		var list []any
		for _, n := range names {
			list = append(list, map[string]any{"name": n})
		}
		return list
	}
	cronJob := map[string]any{"spec": map[string]any{"jobTemplate": map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"initContainers": []any{map[string]any{"name": "init", "env": env("A", "A")}},
		"containers":     []any{map[string]any{"name": "c", "env": env("A", "B", "B", "B")}},
	}}}}}}
	got := containersIn(cronJob)
	if len(got) != 2 || str(got[0]["name"]) != "init" || str(got[1]["name"]) != "c" {
		t.Fatalf("containersIn = %v, want init and c", got)
	}
	if d := duplicateNames(got[1]["env"]); !reflect.DeepEqual(d, []string{"`B` 3 times"}) {
		t.Errorf("duplicateNames = %v, want B 3 times", d)
	}
	if d := duplicateNames(env("A", "B")); len(d) != 0 {
		t.Errorf("distinct names reported: %v", d)
	}
}

// The report hides --set values of four or more characters on its own, so a shorter one has to be
// left out of the line here.
func TestInstallLineHoldsNoSetValue(t *testing.T) {
	got := installLine(Options{Runner: &execx.Runner{}, Chart: "./c", Values: helm.Values{Files: []string{"v.yaml"}, Sets: []string{"auth.short=abc,n=1", "auth.long=long-0702"}}})
	for _, value := range []string{"abc", "=1", "long-0702"} {
		if strings.Contains(got, value) {
			t.Errorf("%q is in the line: %s", value, got)
		}
	}
	if want := `helm install hb ./c -f v.yaml --set auth.short="${HB_SET_AUTH_SHORT:?`; !strings.HasPrefix(got, want) {
		t.Errorf("line:\n got %s\nwant it to start with %s", got, want)
	}
}
