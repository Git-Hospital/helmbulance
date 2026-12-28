package kube

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// NetworkView is what network-isolation reads about a namespace in one call (#182, step 4): the
// pods it can probe, the pod address and port each Service sends traffic to, and the
// NetworkPolicies there.
type NetworkView struct {
	Pods []NetPod
	// HostNetwork are the pods that use the node's network: their sockets are the node's and
	// NetworkPolicy does not apply to them, so there is nothing to probe, only to name.
	HostNetwork []NetPod
	Services    []ServiceTarget
	Policies    []Policy
}

// NetPod is a running pod with an IP. Pods that have finished are left out: their IP is given back,
// and they never start an ephemeral container.
type NetPod struct {
	Name string
	// Workload is the kind/name of what runs the pod: a Deployment for a pod of one of its
	// ReplicaSets, the controlling object otherwise, "" for a bare pod.
	Workload string
	// Images are those of the containers that can listen: the main containers and native
	// sidecars (init containers with restartPolicy Always). A classic init container has exited,
	// and a wait-for-db init container on a postgres image would make an app look like a database
	// (review of #195).
	Images []string
	IPs    []netip.Addr
	Labels map[string]string
}

// ServiceTarget is one address and TCP port an EndpointSlice of Service lists: where kube-proxy
// sends that Service's traffic. Endpoints count whether ready or not: a Service whose targetPort
// resolves to a port exposes it even while the pod fails its readiness probe. UDP and SCTP ports
// are left out, since network-isolation discovers and probes TCP listeners only.
type ServiceTarget struct {
	Service string
	Addr    netip.AddrPort
}

// Policy is a NetworkPolicy, as far as deciding which pods it isolates for ingress.
type Policy struct {
	Name     string
	Selector LabelSelector
	// Ingress is whether the policy restricts ingress: policyTypes lists Ingress. The API server
	// fills policyTypes in on write, so an unset one is only read defensively, as Kubernetes
	// defaults it: Ingress (plus Egress only when the policy has egress rules).
	Ingress bool
}

// LabelSelector is a metav1.LabelSelector.
type LabelSelector struct {
	MatchLabels      map[string]string          `json:"matchLabels"`
	MatchExpressions []LabelSelectorRequirement `json:"matchExpressions"`
}

// LabelSelectorRequirement is one of a LabelSelector's matchExpressions.
type LabelSelectorRequirement struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values"`
}

// Matches reports whether labels satisfy s. An empty selector matches every pod, as a
// NetworkPolicy's podSelector does. An operator Kubernetes does not have matches nothing.
func (s LabelSelector) Matches(labels map[string]string) bool {
	for k, v := range s.MatchLabels {
		if got, ok := labels[k]; !ok || got != v {
			return false
		}
	}
	for _, e := range s.MatchExpressions {
		v, ok := labels[e.Key]
		switch e.Operator {
		case "In":
			if !ok || !slices.Contains(e.Values, v) {
				return false
			}
		case "NotIn":
			if ok && slices.Contains(e.Values, v) {
				return false
			}
		case "Exists":
			if !ok {
				return false
			}
		case "DoesNotExist":
			if ok {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Selecting names the policies that isolate a pod with labels for ingress, sorted.
func (v NetworkView) Selecting(labels map[string]string) []string {
	var names []string
	for _, p := range v.Policies {
		if p.Ingress && p.Selector.Matches(labels) {
			names = append(names, p.Name)
		}
	}
	slices.Sort(names)
	return names
}

// ServicesAt names the Services whose endpoints include addr, sorted.
func (v NetworkView) ServicesAt(addr netip.AddrPort) []string {
	var names []string
	for _, t := range v.Services {
		if t.Addr == addr && !slices.Contains(names, t.Service) {
			names = append(names, t.Service)
		}
	}
	slices.Sort(names)
	return names
}

// ReadNetworkView reads the pods, EndpointSlices and NetworkPolicies of ns. A pod that already has
// an IP is kept while its init containers run, so the caller reads this after the release settled.
func (c *Client) ReadNetworkView(ctx context.Context, ns string) (NetworkView, error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--request-timeout", readTimeout, "--namespace", ns,
		"get", "pods,endpointslices,networkpolicies", "-o", "json")
	if err != nil {
		return NetworkView{}, err
	}
	return parseNetworkView(out)
}

// DeleteNetworkPolicies deletes every NetworkPolicy of ns: the control of network-isolation, which
// shows that a closed port was closed by the policies and not by the pod itself.
func (c *Client) DeleteNetworkPolicies(ctx context.Context, ns string) error {
	_, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--namespace", ns,
		"delete", "networkpolicies", "--all", "--wait=true", "--timeout=1m")
	return err
}

type netItem struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name            string            `json:"name"`
		Labels          map[string]string `json:"labels"`
		OwnerReferences []struct {
			Kind       string `json:"kind"`
			Name       string `json:"name"`
			Controller bool   `json:"controller"`
		} `json:"ownerReferences"`
		DeletionTimestamp *string `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		HostNetwork bool `json:"hostNetwork"`
		Containers  []struct {
			Image string `json:"image"`
		} `json:"containers"`
		InitContainers []struct {
			Image         string `json:"image"`
			RestartPolicy string `json:"restartPolicy"`
		} `json:"initContainers"`
		// NetworkPolicy
		PodSelector LabelSelector `json:"podSelector"`
		PolicyTypes []string      `json:"policyTypes"`
	} `json:"spec"`
	Status struct {
		Phase  string `json:"phase"`
		PodIPs []struct {
			IP string `json:"ip"`
		} `json:"podIPs"`
	} `json:"status"`
	// EndpointSlice
	Endpoints []struct {
		Addresses []string `json:"addresses"`
	} `json:"endpoints"`
	Ports []struct {
		Port     *int32 `json:"port"`
		Protocol string `json:"protocol"`
	} `json:"ports"`
}

func parseNetworkView(out []byte) (NetworkView, error) {
	var list struct {
		Items []netItem `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return NetworkView{}, fmt.Errorf("parse pods, endpointslices and networkpolicies: %w", err)
	}
	var v NetworkView
	for _, item := range list.Items {
		switch item.Kind {
		case "Pod":
			switch p, ok := netPod(item); {
			case !ok:
			case item.Spec.HostNetwork:
				v.HostNetwork = append(v.HostNetwork, p)
			default:
				v.Pods = append(v.Pods, p)
			}
		case "EndpointSlice":
			service := item.Metadata.Labels["kubernetes.io/service-name"]
			if service == "" {
				continue
			}
			for _, e := range item.Endpoints {
				for _, a := range e.Addresses {
					ip, err := netip.ParseAddr(a)
					if err != nil {
						continue // an FQDN slice names no pod
					}
					for _, p := range item.Ports {
						tcp := p.Protocol == "" || p.Protocol == "TCP"
						if tcp && p.Port != nil && *p.Port > 0 && *p.Port < 65536 {
							v.Services = append(v.Services, ServiceTarget{Service: service, Addr: netip.AddrPortFrom(ip, uint16(*p.Port))})
						}
					}
				}
			}
		case "NetworkPolicy":
			ingress := len(item.Spec.PolicyTypes) == 0 || slices.Contains(item.Spec.PolicyTypes, "Ingress")
			v.Policies = append(v.Policies, Policy{Name: item.Metadata.Name, Selector: item.Spec.PodSelector, Ingress: ingress})
		}
	}
	return v, nil
}

// netPod turns a pod item into a NetPod, or reports false for one that has finished, is
// going away or has no IP yet.
func netPod(item netItem) (NetPod, bool) {
	if item.Metadata.DeletionTimestamp != nil ||
		item.Status.Phase == "Succeeded" || item.Status.Phase == "Failed" {
		return NetPod{}, false
	}
	p := NetPod{Name: item.Metadata.Name, Labels: item.Metadata.Labels}
	for _, ip := range item.Status.PodIPs {
		if a, err := netip.ParseAddr(ip.IP); err == nil {
			p.IPs = append(p.IPs, a)
		}
	}
	if len(p.IPs) == 0 {
		return NetPod{}, false // no IP yet: nothing to probe
	}
	for _, c := range item.Spec.InitContainers {
		if c.RestartPolicy == "Always" {
			p.Images = append(p.Images, c.Image)
		}
	}
	for _, c := range item.Spec.Containers {
		p.Images = append(p.Images, c.Image)
	}
	for _, o := range item.Metadata.OwnerReferences {
		if !o.Controller {
			continue
		}
		p.Workload = o.Kind + "/" + o.Name
		// A Deployment names its ReplicaSets <deployment>-<pod-template-hash>.
		if hash := item.Metadata.Labels["pod-template-hash"]; o.Kind == "ReplicaSet" && hash != "" {
			if name, ok := strings.CutSuffix(o.Name, "-"+hash); ok {
				p.Workload = "Deployment/" + name
			}
		}
	}
	return p, true
}
