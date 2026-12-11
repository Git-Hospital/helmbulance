package scenario

import (
	"strings"
	"testing"

	"github.com/Git-Hospital/helmbulance/internal/oracle"
)

func TestChangeSeverity(t *testing.T) {
	consumers := map[string][]string{
		"db/password":   {"StatefulSet/db"},
		"app/*":         {"Deployment/web"},
		"webhook-tls/*": {"Deployment/webhook"},
	}
	stateful := map[string]bool{"StatefulSet/db": true}
	for ref, want := range map[string]string{
		"db/password":         "high",   // a credential the database keeps
		"app/jwtSecret":       "medium", // a credential, but no persistent data reads it
		"db/username":         "medium", // not a credential
		"webhook-tls/tls.crt": "low",    // TLS material
		"orphan/password":     "medium", // read by nothing we know of
	} {
		if got := changeSeverity(oracle.Change{Ref: ref, Kind: oracle.Changed}, consumers, stateful, true); got != want {
			t.Errorf("changeSeverity(%s) = %s, want %s", ref, got, want)
		}
	}
}

// When the stateful workloads could not be listed, a credential is not lowered from high, and a
// note says so (review item 4). TLS and non-credentials are unaffected.
func TestChangeSeverityStatefulUnknown(t *testing.T) {
	consumers := map[string][]string{"app/*": {"Deployment/web"}}
	for ref, want := range map[string]string{
		"app/password":  "high",   // kept high: a persistent reader cannot be ruled out
		"app/jwtSecret": "high",   // same, even with no known stateful reader
		"app/username":  "medium", // not a credential
		"app/tls.crt":   "low",    // TLS is always low
	} {
		if got := changeSeverity(oracle.Change{Ref: ref, Kind: oracle.Changed}, consumers, nil, false); got != want {
			t.Errorf("changeSeverity(%s, unknown) = %s, want %s", ref, got, want)
		}
	}
	cred := []oracle.Change{{Ref: "app/password", Kind: oracle.Changed}}
	if got := unknownStatefulNote(false, cred); got == "" {
		t.Error("unknownStatefulNote(false, credential) = empty, want a warning")
	}
	if got := unknownStatefulNote(true, cred); got != "" {
		t.Errorf("unknownStatefulNote(true, ...) = %q, want empty when the listing succeeded", got)
	}
	tls := []oracle.Change{{Ref: "app/tls.crt", Kind: oracle.Changed}}
	if got := unknownStatefulNote(false, tls); got != "" {
		t.Errorf("unknownStatefulNote(false, no credential) = %q, want empty", got)
	}
}

func TestWorstSeverityAndOnlyTLS(t *testing.T) {
	consumers := map[string][]string{"db/*": {"StatefulSet/db"}}
	stateful := map[string]bool{"StatefulSet/db": true}
	tls := []oracle.Change{{Ref: "ca/tls.crt", Kind: oracle.Changed}, {Ref: "ca/tls.key", Kind: oracle.Changed}}
	if got := worstSeverity(tls, consumers, stateful, true); got != "low" || !onlyTLS(tls) {
		t.Errorf("TLS only: worst = %s, onlyTLS = %v; want low, true", got, onlyTLS(tls))
	}
	mixed := append(tls, oracle.Change{Ref: "db/password", Kind: oracle.Removed})
	if got := worstSeverity(mixed, consumers, stateful, true); got != "high" || onlyTLS(mixed) {
		t.Errorf("mixed: worst = %s, onlyTLS = %v; want high, false", got, onlyTLS(mixed))
	}
}

func TestDescribeNamesTheClass(t *testing.T) {
	got := describe([]oracle.Change{
		{Ref: "db/password", Kind: oracle.Changed},
		{Ref: "ca/tls.crt", Kind: oracle.Removed},
		{Ref: "db/username", Kind: oracle.Changed},
	}, map[string][]string{"db/*": {"StatefulSet/db"}})
	want := []string{
		"`db/password` changed, credential (read by StatefulSet/db)",
		"`ca/tls.crt` removed, tls",
		"`db/username` changed (read by StatefulSet/db)",
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("describe[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// An added credential key counts as a switch only when a workload with persistent data reads it
// after the upgrade and did not before (#54).
func TestSwitchedTo(t *testing.T) {
	added := []oracle.Change{
		{Ref: "app-db/password", Kind: oracle.Added},  // StatefulSet/db moves to it
		{Ref: "app-db/api-token", Kind: oracle.Added}, // read by db before too
		{Ref: "app-web/password", Kind: oracle.Added}, // read by a Deployment without data
		{Ref: "app-db/config", Kind: oracle.Added},    // not a credential
	}
	before := map[string][]string{"app-db/api-token": {"StatefulSet/db"}, "pre-made/password": {"StatefulSet/db"}}
	after := map[string][]string{"app-db/password": {"StatefulSet/db"}, "app-db/api-token": {"StatefulSet/db"},
		"app-web/password": {"Deployment/web"}, "app-db/config": {"StatefulSet/db"}}
	stateful := map[string]bool{"StatefulSet/db": true}
	switched, rest := switchedTo(added, before, after, stateful)
	if len(switched) != 1 || switched[0].Ref != "app-db/password" || len(rest) != 3 {
		t.Errorf("switched %v, rest %v; want only app-db/password switched", switched, rest)
	}
	if switched, rest := switchedTo(added, nil, after, stateful); len(switched) != 0 || len(rest) != 4 {
		t.Errorf("without the readers from before: switched %v, rest %v; want none switched", switched, rest)
	}
}

// A new key that a workload reads for the first time is a switch only when that workload existed
// before and stopped reading a key, or a whole Secret, it read then (review of #143).
func TestSwitchedToNeedsAKeyTheWorkloadStoppedReading(t *testing.T) {
	stateful := map[string]bool{"StatefulSet/db": true, "StatefulSet/cache": true}
	for name, c := range map[string]struct {
		before, after map[string][]string
		switched      bool
	}{
		// v2 adds a StatefulSet with its own volume: its data is created with the new value.
		"a new workload": {
			before: map[string][]string{"app/password": {"StatefulSet/db"}},
			after:  map[string][]string{"app/password": {"StatefulSet/db"}, "app/password-v2": {"StatefulSet/cache"}},
		},
		// db keeps the key it read and reads the new one as well: nothing moved.
		"reads both": {
			before: map[string][]string{"app/password": {"StatefulSet/db"}},
			after:  map[string][]string{"app/password": {"StatefulSet/db"}, "app/password-v2": {"StatefulSet/db"}},
		},
		"moved from one key to the other": {
			before:   map[string][]string{"app/password": {"StatefulSet/db"}},
			after:    map[string][]string{"app/password-v2": {"StatefulSet/db"}},
			switched: true,
		},
		// envFrom: secretRef {{ existingSecret | default generated }} with existingSecret dropped.
		"moved from a whole pre-made Secret": {
			before:   map[string][]string{"pre-made/*": {"StatefulSet/db"}},
			after:    map[string][]string{"app/password-v2": {"StatefulSet/db"}},
			switched: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			switched, _ := switchedTo([]oracle.Change{{Ref: "app/password-v2", Kind: oracle.Added}}, c.before, c.after, stateful)
			if got := len(switched) == 1; got != c.switched {
				t.Errorf("switched = %v, want %v", switched, c.switched)
			}
		})
	}
}

// HB-UV-001's fix for an htpasswd key says not to reuse the old hash blindly, since a template
// cannot verify it against a changed password; other keys keep the plain lookup advice, and TLS
// keeps its own (harbor-helm#2464 has both kinds).
func TestRegeneratedAdvice(t *testing.T) {
	htpasswd := oracle.Change{Ref: "harbor-registry-htpasswd/REGISTRY_HTPASSWD", Kind: oracle.Changed}
	tls := oracle.Change{Ref: "harbor-core/tls.crt", Kind: oracle.Changed}
	secret := oracle.Change{Ref: "app/secretKey", Kind: oracle.Changed}

	_, fix := regeneratedAdvice([]oracle.Change{tls, htpasswd})
	if !strings.Contains(fix, "`harbor-registry-htpasswd/REGISTRY_HTPASSWD` is an htpasswd line") ||
		!strings.Contains(fix, "silently ignore a password change") {
		t.Errorf("fix with an htpasswd key = %q, want the htpasswd advice naming the key", fix)
	}
	other := oracle.Change{Ref: "basic-auth/htpasswd", Kind: oracle.Changed}
	if _, fix := regeneratedAdvice([]oracle.Change{htpasswd, other}); !strings.Contains(fix, "`basic-auth/htpasswd` are htpasswd lines") {
		t.Errorf("fix with two htpasswd keys = %q, want both named with \"are\"", fix)
	}
	if _, fix := regeneratedAdvice([]oracle.Change{secret}); strings.Contains(fix, "htpasswd") || !strings.HasPrefix(fix, "Generate the value only") {
		t.Errorf("fix with no htpasswd key = %q, want only the lookup advice", fix)
	}
	if impact, fix := regeneratedAdvice([]oracle.Change{tls}); !strings.Contains(impact, "new certificates") || !strings.Contains(fix, "cert-manager") {
		t.Errorf("TLS only: impact %q, fix %q; want the certificate advice", impact, fix)
	}
}
