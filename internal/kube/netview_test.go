package kube

import (
	"encoding/json"
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

const netViewJSON = `{"items":[
 {"kind":"Pod","metadata":{"name":"web-7b5b8666f-abcde","labels":{"app":"web","pod-template-hash":"7b5b8666f"},
   "ownerReferences":[{"kind":"ReplicaSet","name":"web-7b5b8666f","controller":true}]},
  "spec":{"initContainers":[{"image":"busybox:1.36"}],"containers":[{"image":"example/app:1"},{"image":"oliver006/redis_exporter"}]},
  "status":{"phase":"Running","podIPs":[{"ip":"10.244.0.7"},{"ip":"fd00::7"}]}},
 {"kind":"Pod","metadata":{"name":"db-0","labels":{"app":"db","tier":"data"},
   "ownerReferences":[{"kind":"StatefulSet","name":"db","controller":true}]},
  "spec":{"containers":[{"image":"postgres:17"}]},"status":{"phase":"Running","podIPs":[{"ip":"10.244.0.8"}]}},
 {"kind":"Pod","metadata":{"name":"bare","labels":{},"ownerReferences":[{"kind":"ConfigMap","name":"not-a-controller"}]},"spec":{"containers":[{"image":"example/tool"}]},
  "status":{"phase":"Running","podIPs":[{"ip":"10.244.0.9"}]}},
 {"kind":"Pod","metadata":{"name":"node-exporter-x","ownerReferences":[{"kind":"DaemonSet","name":"node-exporter","controller":true}]},
  "spec":{"hostNetwork":true,"containers":[{"image":"prom/node-exporter"}]},"status":{"phase":"Running","podIPs":[{"ip":"172.18.0.2"}]}},
 {"kind":"Pod","metadata":{"name":"migrate-1","ownerReferences":[{"kind":"Job","name":"migrate","controller":true}]},
  "spec":{"containers":[{"image":"example/app:1"}]},"status":{"phase":"Succeeded","podIPs":[{"ip":"10.244.0.10"}]}},
 {"kind":"Pod","metadata":{"name":"pending"},"spec":{"containers":[{"image":"example/app:1"}]},"status":{"phase":"Pending"}},
 {"kind":"EndpointSlice","metadata":{"name":"web-x","labels":{"kubernetes.io/service-name":"web"}},
  "endpoints":[{"addresses":["10.244.0.7"]}],"ports":[{"port":8080},{"port":null}]},
 {"kind":"EndpointSlice","metadata":{"name":"db-y","labels":{"kubernetes.io/service-name":"db"}},
  "endpoints":[{"addresses":["10.244.0.8"]}],"ports":[{"port":5432}]},
 {"kind":"EndpointSlice","metadata":{"name":"db-headless-z","labels":{"kubernetes.io/service-name":"db-headless"}},
  "endpoints":[{"addresses":["10.244.0.8"]}],"ports":[{"port":5432}]},
 {"kind":"EndpointSlice","metadata":{"name":"ext","labels":{"kubernetes.io/service-name":"ext"}},
  "endpoints":[{"addresses":["db.example.com"]}],"ports":[{"port":5432}]},
 {"kind":"NetworkPolicy","metadata":{"name":"db"},"spec":{"podSelector":{"matchLabels":{"app":"db"}}}},
 {"kind":"NetworkPolicy","metadata":{"name":"egress-only"},"spec":{"podSelector":{},"policyTypes":["Egress"]}},
 {"kind":"NetworkPolicy","metadata":{"name":"data-tier"},"spec":{"podSelector":{"matchExpressions":[{"key":"tier","operator":"In","values":["data","cache"]}]},"policyTypes":["Ingress","Egress"]}}
]}`

func TestReadNetworkView(t *testing.T) {
	c := fakeKubectl(t, netViewJSON)
	v, err := c.ReadNetworkView(t.Context(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range v.Pods {
		names = append(names, p.Name+"="+p.Workload)
	}
	// The hostNetwork, finished and unscheduled pods are left out.
	if want := []string{"web-7b5b8666f-abcde=Deployment/web", "db-0=StatefulSet/db", "bare="}; !reflect.DeepEqual(names, want) {
		t.Errorf("pods %q, want %q", names, want)
	}
	web := v.Pods[0]
	if want := []string{"busybox:1.36", "example/app:1", "oliver006/redis_exporter"}; !reflect.DeepEqual(web.Images, want) {
		t.Errorf("web images %q, want %q", web.Images, want)
	}
	if want := []netip.Addr{netip.MustParseAddr("10.244.0.7"), netip.MustParseAddr("fd00::7")}; !reflect.DeepEqual(web.IPs, want) {
		t.Errorf("web IPs %v, want %v", web.IPs, want)
	}
	if got := v.ServicesAt(netip.MustParseAddrPort("10.244.0.8:5432")); !reflect.DeepEqual(got, []string{"db", "db-headless"}) {
		t.Errorf("Services at db-0:5432 = %q, want db and db-headless", got)
	}
	if got := v.ServicesAt(netip.MustParseAddrPort("10.244.0.7:9121")); got != nil {
		t.Errorf("Services at web:9121 = %q, want none", got)
	}
	if got := v.Selecting(v.Pods[1].Labels); !reflect.DeepEqual(got, []string{"db", "data-tier"}) {
		t.Errorf("policies selecting db-0 = %q, want db and data-tier (egress-only isolates no ingress)", got)
	}
	if got := v.Selecting(web.Labels); got != nil {
		t.Errorf("policies selecting web = %q, want none", got)
	}
}

func TestLabelSelectorMatches(t *testing.T) {
	sel := func(js string) LabelSelector {
		var s LabelSelector
		if err := jsonUnmarshal(js, &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	labels := map[string]string{"app": "web", "tier": "front"}
	for js, want := range map[string]bool{
		`{}`:                              true,
		`{"matchLabels":{"app":"web"}}`:   true,
		`{"matchLabels":{"app":"db"}}`:    false,
		`{"matchLabels":{"missing":"x"}}`: false,
		`{"matchExpressions":[{"key":"tier","operator":"In","values":["front","back"]}]}`:                     true,
		`{"matchExpressions":[{"key":"tier","operator":"NotIn","values":["front"]}]}`:                         false,
		`{"matchExpressions":[{"key":"zone","operator":"NotIn","values":["a"]}]}`:                             true,
		`{"matchExpressions":[{"key":"app","operator":"Exists"}]}`:                                            true,
		`{"matchExpressions":[{"key":"app","operator":"DoesNotExist"}]}`:                                      false,
		`{"matchExpressions":[{"key":"zone","operator":"DoesNotExist"}]}`:                                     true,
		`{"matchExpressions":[{"key":"app","operator":"Gt","values":["1"]}]}`:                                 false,
		`{"matchLabels":{"app":"web"},"matchExpressions":[{"key":"tier","operator":"In","values":["back"]}]}`: false,
	} {
		if got := sel(js).Matches(labels); got != want {
			t.Errorf("%s matches %v = %v, want %v", js, labels, got, want)
		}
	}
}

func TestReadNetworkViewRefusesBadJSON(t *testing.T) {
	c := fakeKubectl(t, "error: the server doesn't have a resource type")
	if _, err := c.ReadNetworkView(t.Context(), "ns"); err == nil || !strings.Contains(err.Error(), "parse") {
		t.Errorf("err = %v, want a parse error", err)
	}
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }
