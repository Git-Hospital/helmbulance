// Package kube reads cluster state through kubectl, always with the sandbox's own kubeconfig.
package kube

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Git-Hospital/helmbulance/internal/execx"
)

// readTimeout bounds each request of a kubectl read (get, logs). Without it kubectl's transport
// gives up after about a minute on its own, so the timing was not predictable, and a cluster that
// stopped answering read as a health problem later than it needed to (#54). Watches (rollout
// status, wait, delete --wait) keep their own --timeout and get none: it would cut them short.
const readTimeout = "60s"

// Client reads one sandbox cluster.
type Client struct {
	Runner     *execx.Runner
	Kubeconfig string
}

// Secret is the data of one Secret. Values stay in memory and are never written anywhere.
type Secret struct {
	Name string
	Data map[string][]byte
	// Keep is true when the Secret carries helm.sh/resource-policy: keep, so `helm uninstall`
	// leaves it on purpose.
	Keep bool
}

// skippedSecretTypes are Secrets that change for reasons unrelated to the chart.
var skippedSecretTypes = map[string]bool{
	"helm.sh/release.v1":                  true, // Helm's own release record, rewritten on every upgrade
	"kubernetes.io/service-account-token": true,
}

// Secrets returns the Secrets in ns, sorted by name, without Helm's release records and service
// account tokens. It does not know which ones the chart renders; see helm.Client.OwnedSecrets.
func (c *Client) Secrets(ctx context.Context, ns string) ([]Secret, error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--request-timeout", readTimeout, "--namespace", ns, "get", "secrets", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Type string            `json:"type"`
			Data map[string]string `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parse secrets: %w", err)
	}
	var secrets []Secret
	for _, item := range list.Items {
		if skippedSecretTypes[item.Type] {
			continue
		}
		// Helm trims and lower-cases the policy before comparing it, so "Keep " keeps too.
		keep := strings.ToLower(strings.TrimSpace(item.Metadata.Annotations["helm.sh/resource-policy"])) == "keep"
		s := Secret{Name: item.Metadata.Name, Data: map[string][]byte{}, Keep: keep}
		for k, v := range item.Data {
			b, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return nil, fmt.Errorf("secret %s key %s: %w", s.Name, k, err)
			}
			s.Data[k] = b
		}
		secrets = append(secrets, s)
	}
	sort.Slice(secrets, func(i, j int) bool { return secrets[i].Name < secrets[j].Name })
	return secrets, nil
}

// SecretConsumers maps "secret/key" to the workloads (kind/name) whose pod template reads it
// through env, envFrom, a secret volume or a projected volume. Jobs and CronJobs count too: a
// migration Job or a backup CronJob that reads a moved key is a reader like any other (#46); a Job
// a CronJob started is that CronJob, so it is not listed again. A finished Job (Complete or Failed)
// is left out: it reads nothing again, and a post-install hook Job stays behind with the old
// template after an upgrade, which would make a moved key look removed (#73). A volume with items mounts only
// those keys, and one without maps "secret/*", as it mounts the whole Secret. Used to explain the
// impact of a changed key. SecretReads says how each workload reads it.
func (c *Client) SecretConsumers(ctx context.Context, ns string) (map[string][]string, error) {
	reads, err := c.SecretReads(ctx, ns)
	if err != nil {
		return nil, err
	}
	consumers := map[string][]string{}
	for ref, rs := range reads {
		for _, r := range rs {
			if !slices.Contains(consumers[ref], r.Workload) {
				consumers[ref] = append(consumers[ref], r.Workload)
			}
		}
	}
	return consumers, nil
}

// The ways a pod template reads a Secret key, as SecretReads reports them. The kubelet rewrites a
// key in a running container only in a volume mounted whole; env and envFrom are read when the
// container starts, and a subPath mount keeps the file it started with. Only a restart delivers a
// new value to those three.
const (
	ViaEnv     = "env"
	ViaEnvFrom = "envFrom"
	ViaVolume  = "volume"
	ViaSubPath = "subPath"
)

// SecretRead is one workload (kind/name) reading a Secret key in one way (Via...).
type SecretRead struct {
	Workload string
	Via      string
}

// SecretReads maps "secret/key" to the workloads that read it and how, with the readers
// SecretConsumers lists. A workload that reads a key in two ways (one container through a whole
// volume, another through a subPath) is listed with both. Keys are "secret/*" where SecretConsumers
// has them, and for a subPath that names a key of a volume without items, which mounts only that
// key. A subPathExpr is resolved per pod, so it counts as a subPath for every key of the volume. A
// volume no container mounts counts as mounted whole, as it does for SecretConsumers.
func (c *Client) SecretReads(ctx context.Context, ns string) (map[string][]SecretRead, error) {
	workloads, err := c.podWorkloads(ctx, ns)
	if err != nil {
		return nil, err
	}
	reads := map[string][]SecretRead{}
	add := func(ref, workload, via string) {
		r := SecretRead{Workload: workload, Via: via}
		if !slices.Contains(reads[ref], r) {
			reads[ref] = append(reads[ref], r)
		}
	}
	for _, w := range workloads {
		spec := podSpecOf(w)
		containers := append(slices.Clone(spec.InitContainers), spec.Containers...)
		for _, ctr := range containers {
			for _, e := range ctr.Env {
				if ref := e.ValueFrom.SecretKeyRef; ref.Name != "" {
					add(ref.Name+"/"+ref.Key, w.ref(), ViaEnv)
				}
			}
			for _, e := range ctr.EnvFrom {
				if e.SecretRef.Name != "" {
					add(e.SecretRef.Name+"/*", w.ref(), ViaEnvFrom)
				}
			}
		}
		for _, v := range spec.Volumes {
			var sources []secretSource
			if v.Secret.SecretName != "" {
				sources = append(sources, secretSource{v.Secret.SecretName, v.Secret.Items})
			}
			for _, src := range v.Projected.Sources {
				if src.Secret.Name != "" {
					sources = append(sources, secretSource{src.Secret.Name, src.Secret.Items})
				}
			}
			if len(sources) == 0 {
				continue
			}
			whole, mounted := false, false
			for _, ctr := range containers {
				for _, m := range ctr.VolumeMounts {
					if m.Name != v.Name {
						continue
					}
					mounted = true
					sub := path.Clean(m.SubPath)
					switch {
					case m.SubPathExpr != "":
						for _, s := range sources {
							for _, k := range s.keys() {
								add(s.name+"/"+k, w.ref(), ViaSubPath)
							}
						}
					case m.SubPath == "" || sub == ".":
						whole = true
					default:
						for _, s := range sources {
							for _, k := range s.under(sub) {
								add(s.name+"/"+k, w.ref(), ViaSubPath)
							}
						}
					}
				}
			}
			if whole || !mounted {
				for _, s := range sources {
					for _, k := range s.keys() {
						add(s.name+"/"+k, w.ref(), ViaVolume)
					}
				}
			}
		}
	}
	return reads, nil
}

// secretSource is one Secret in a volume: a secret volume, or one source of a projected volume.
type secretSource struct {
	name  string
	items []keyToPath
}

// keys returns the keys the source mounts: the listed items, or "*" for the whole Secret.
func (s secretSource) keys() []string {
	if len(s.items) == 0 {
		return []string{"*"}
	}
	keys := make([]string, 0, len(s.items))
	for _, it := range s.items {
		keys = append(keys, it.Key)
	}
	return keys
}

// under returns the keys a subPath mount of the volume reaches: the items at sub or below it, or,
// with no items, the key named by sub's first element, as the whole Secret sits at the volume's
// root with one file per key.
func (s secretSource) under(sub string) []string {
	if len(s.items) == 0 {
		return []string{strings.SplitN(sub, "/", 2)[0]}
	}
	var keys []string
	for _, it := range s.items {
		if p := path.Clean(it.Path); p == sub || strings.HasPrefix(p, sub+"/") {
			keys = append(keys, it.Key)
		}
	}
	return keys
}

// StatefulWorkloads returns the workloads (kind/name) in ns that keep data across restarts: a
// StatefulSet with volume claim templates, or any workload whose pods mount a PersistentVolumeClaim.
// A credential such a workload reads was probably written into its data at first start. Jobs and
// CronJobs count, left out as in SecretConsumers (#80).
func (c *Client) StatefulWorkloads(ctx context.Context, ns string) (map[string]bool, error) {
	workloads, err := c.podWorkloads(ctx, ns)
	if err != nil {
		return nil, err
	}
	stateful := map[string]bool{}
	for _, w := range workloads {
		keeps := len(w.Spec.VolumeClaimTemplates) > 0
		for _, v := range podSpecOf(w).Volumes {
			keeps = keeps || v.PersistentVolumeClaim.ClaimName != ""
		}
		if keeps {
			stateful[w.ref()] = true
		}
	}
	return stateful, nil
}

type podTemplate struct {
	Spec podSpec `json:"spec"`
}

type podSpec struct {
	InitContainers []container `json:"initContainers"`
	Containers     []container `json:"containers"`
	Volumes        []struct {
		Name   string `json:"name"`
		Secret struct {
			SecretName string      `json:"secretName"`
			Items      []keyToPath `json:"items"`
		} `json:"secret"`
		Projected struct {
			Sources []struct {
				Secret struct {
					Name  string      `json:"name"`
					Items []keyToPath `json:"items"`
				} `json:"secret"`
			} `json:"sources"`
		} `json:"projected"`
		PersistentVolumeClaim struct {
			ClaimName string `json:"claimName"`
		} `json:"persistentVolumeClaim"`
	} `json:"volumes"`
}

// workloadObject is a Deployment, StatefulSet, DaemonSet, Job or CronJob as kubectl prints it, with
// what SecretConsumers, StatefulWorkloads and ClaimUsers read from it.
type workloadObject struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name            string     `json:"name"`
		OwnerReferences []ownerRef `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		VolumeClaimTemplates []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"volumeClaimTemplates"`
		Template    podTemplate `json:"template"`
		JobTemplate struct {
			Spec struct {
				Template podTemplate `json:"template"`
			} `json:"spec"`
		} `json:"jobTemplate"`
	} `json:"spec"`
	Status struct {
		Conditions []condition `json:"conditions"`
	} `json:"status"`
}

// ref is the workload as reports name it: kind/name.
func (w workloadObject) ref() string { return w.Kind + "/" + w.Metadata.Name }

// podSpecOf returns the pod spec a workload's pods run: a CronJob's is one level further down,
// under spec.jobTemplate.
func podSpecOf(w workloadObject) podSpec {
	if w.Kind == "CronJob" {
		return w.Spec.JobTemplate.Spec.Template.Spec
	}
	return w.Spec.Template.Spec
}

// podWorkloads lists the workloads in ns whose pods read Secrets and mount claims, in one kubectl
// call, leaving out the Jobs leftOut names. The three readers share it, so a kind or a volume
// source is added in one place (#81).
func (c *Client) podWorkloads(ctx context.Context, ns string) ([]workloadObject, error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--request-timeout", readTimeout, "--namespace", ns,
		"get", "deployments,statefulsets,daemonsets,jobs,cronjobs", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []workloadObject `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parse workloads: %w", err)
	}
	var workloads []workloadObject
	for _, w := range list.Items {
		if !leftOut(w.Kind, w.Metadata.OwnerReferences, w.Status.Conditions) {
			workloads = append(workloads, w)
		}
	}
	return workloads, nil
}

// ownerRef is the part of a metadata.ownerReferences entry that says what made an object.
type ownerRef struct {
	Kind string `json:"kind"`
}

func ownedBy(refs []ownerRef, kind string) bool {
	for _, r := range refs {
		if r.Kind == kind {
			return true
		}
	}
	return false
}

// condition is one entry of a Job's status.conditions.
type condition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

// leftOut reports whether a workload is not counted on its own: a Job a CronJob started is that
// CronJob, and a finished Job reads and mounts nothing any more. podWorkloads applies it for all
// three readers, so a reader is also a keeper when it mounts kept data (#80).
func leftOut(kind string, refs []ownerRef, conds []condition) bool {
	return kind == "Job" && (ownedBy(refs, "CronJob") || finished(conds))
}

// finished reports whether a Job has ended for good: its Complete or Failed condition is True.
func finished(conds []condition) bool {
	for _, c := range conds {
		if (c.Type == "Complete" || c.Type == "Failed") && c.Status == "True" {
			return true
		}
	}
	return false
}

// keyToPath is one key a Secret volume mounts.
type keyToPath struct {
	Key  string `json:"key"`
	Path string `json:"path"`
}

type container struct {
	Env []struct {
		ValueFrom struct {
			SecretKeyRef struct {
				Name string `json:"name"`
				Key  string `json:"key"`
			} `json:"secretKeyRef"`
		} `json:"valueFrom"`
	} `json:"env"`
	EnvFrom []struct {
		SecretRef struct {
			Name string `json:"name"`
		} `json:"secretRef"`
	} `json:"envFrom"`
	VolumeMounts []struct {
		Name        string `json:"name"`
		SubPath     string `json:"subPath"`
		SubPathExpr string `json:"subPathExpr"`
	} `json:"volumeMounts"`
}

// DeleteNamespace removes ns and waits until it is gone.
func (c *Client) DeleteNamespace(ctx context.Context, ns string) error {
	_, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "delete", "namespace", ns,
		"--ignore-not-found", "--wait=true", "--timeout=5m")
	return err
}

// HelmClusterObjects returns the cluster-scoped objects Helm made for a release whose namespace
// mine accepts, as TYPE/NAME for kubectl delete. Helm labels what it installs
// app.kubernetes.io/managed-by=Helm and annotates it with the release's name and namespace, and
// `helm uninstall` leaves an object that carries helm.sh/resource-policy: keep. Deleting the
// namespace takes the namespaced ones; a cluster-scoped one stays, and the next install under
// another release name refuses it as "invalid ownership metadata" (#52).
func (c *Client) HelmClusterObjects(ctx context.Context, mine func(ns string) bool) ([]string, error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "api-resources",
		"--namespaced=false", "--verbs=list,delete", "-o", "name")
	if err != nil {
		return nil, err
	}
	types := strings.Fields(string(out))
	if len(types) == 0 {
		return nil, nil
	}
	out, err = c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "get",
		"-l", "app.kubernetes.io/managed-by=Helm", "-o", "json", "--", strings.Join(types, ","))
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Metadata   struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parse cluster-scoped objects: %w", err)
	}
	var refs []string
	for _, item := range list.Items {
		if !mine(item.Metadata.Annotations["meta.helm.sh/release-namespace"]) {
			continue
		}
		// kind.group/name, which kubectl resolves without knowing the plural; core kinds have no group.
		// An aggregated API the chart serves can return any kind and apiVersion, so a ref that is not
		// a plain kind and group is skipped rather than handed to kubectl.
		typ := strings.ToLower(item.Kind)
		group, _, hasGroup := strings.Cut(item.APIVersion, "/")
		name := item.Metadata.Name
		if !kindName.MatchString(item.Kind) || hasGroup && !groupName.MatchString(group) || !hasGroup && item.APIVersion != "v1" ||
			name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/%") {
			continue
		}
		if hasGroup {
			typ += "." + group
		}
		refs = append(refs, typ+"/"+item.Metadata.Name)
	}
	sort.Strings(refs)
	return refs, nil
}

// kindName and groupName are what a kind and an API group can be: a CRD's kind, lowercased, is a
// DNS-1035 label, so it may hold an inner dash.
var (
	kindName  = regexp.MustCompile(`^[A-Za-z]([-A-Za-z0-9]*[A-Za-z0-9])?$`)
	groupName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
)

// DeleteObjects deletes refs (TYPE/NAME, as HelmClusterObjects returns them) and waits until they
// are gone. The refs come after "--", so none of them can be read as a flag such as --kubeconfig.
func (c *Client) DeleteObjects(ctx context.Context, refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	args := []string{"--kubeconfig", c.Kubeconfig, "delete", "--ignore-not-found", "--wait=true", "--timeout=5m", "--"}
	_, err := c.Runner.Run(ctx, "kubectl", append(args, refs...)...)
	return err
}

// Pod is the health of one pod.
type Pod struct {
	Name     string
	UID      string
	Owner    string // kind/name of the controlling object
	OwnerUID string // its UID, which changes when the object is deleted and created again
	Ready    bool
	Restarts int
	Phase    string // Pending, Running or Failed; Succeeded pods are left out
	// Revision is the pod template revision of a Deployment (pod-template-hash) or a StatefulSet
	// or DaemonSet (controller-revision-hash); "" for other pods.
	Revision string
}

// FromJob reports whether p is an attempt of a Job. Such a pod ends by design, and a failed
// attempt may be retried, so its readiness says nothing about the app; the Job's own status does.
func (p Pod) FromJob() bool { return strings.HasPrefix(p.Owner, "Job/") }

// FinishedJob reports whether p is a Job pod that has finished, so its outcome belongs to the Job's
// status, not to readiness. A Job pod still Pending (stuck in ErrImagePull) or Running (crash-looping
// in place) has not finished: its Job stays active with no failure recorded, so it is still judged
// by readiness and restarts. Succeeded pods are already dropped from the pod list.
func (p Pod) FinishedJob() bool {
	return p.FromJob() && (p.Phase == "Succeeded" || p.Phase == "Failed")
}

// Pods returns the pods in ns with their readiness and restart counts. Finished pods and pods that
// are terminating are left out.
func (c *Client) Pods(ctx context.Context, ns string) ([]Pod, error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--request-timeout", readTimeout, "--namespace", ns, "get", "pods", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string            `json:"name"`
				UID               string            `json:"uid"`
				DeletionTimestamp *string           `json:"deletionTimestamp"`
				Labels            map[string]string `json:"labels"`
				OwnerReferences   []struct {
					Kind string `json:"kind"`
					Name string `json:"name"`
					UID  string `json:"uid"`
				} `json:"ownerReferences"`
			} `json:"metadata"`
			Status struct {
				Phase      string `json:"phase"`
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
				ContainerStatuses []struct {
					RestartCount int `json:"restartCount"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parse pods: %w", err)
	}
	var pods []Pod
	for _, item := range list.Items {
		if item.Status.Phase == "Succeeded" { // finished Jobs
			continue
		}
		if item.Metadata.DeletionTimestamp != nil { // on its way out, already replaced
			continue
		}
		p := Pod{Name: item.Metadata.Name, UID: item.Metadata.UID, Phase: item.Status.Phase}
		p.Revision = item.Metadata.Labels["pod-template-hash"]
		if p.Revision == "" {
			p.Revision = item.Metadata.Labels["controller-revision-hash"]
		}
		if refs := item.Metadata.OwnerReferences; len(refs) > 0 {
			p.Owner = refs[0].Kind + "/" + refs[0].Name
			p.OwnerUID = refs[0].UID
		}
		for _, c := range item.Status.Conditions {
			if c.Type == "Ready" && c.Status == "True" {
				p.Ready = true
			}
		}
		for _, cs := range item.Status.ContainerStatuses {
			p.Restarts += cs.RestartCount
		}
		pods = append(pods, p)
	}
	return pods, nil
}

// job is the part of a Job that FailedJobs and JobStates read.
type job struct {
	Metadata struct {
		Name        string            `json:"name"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Status struct {
		Failed     int `json:"failed"`
		Conditions []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
	} `json:"status"`
}

func (c *Client) jobs(ctx context.Context, ns string) ([]job, error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--request-timeout", readTimeout, "--namespace", ns, "get", "jobs", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []job `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parse jobs: %w", err)
	}
	return list.Items, nil
}

// FailedJobs returns the Jobs in ns that gave up (condition Failed) or are retrying after a failed
// attempt, as "Job/<name>: <message>".
func (c *Client) FailedJobs(ctx context.Context, ns string) ([]string, error) {
	items, err := c.jobs(ctx, ns)
	if err != nil {
		return nil, err
	}
	var failed []string
	for _, item := range items {
		finished := false
		for _, cond := range item.Status.Conditions {
			if cond.Status != "True" {
				continue
			}
			switch cond.Type {
			case "Failed":
				failed = append(failed, "Job/"+item.Metadata.Name+": "+strings.TrimSpace(cond.Reason+" "+cond.Message))
				finished = true
			case "Complete":
				finished = true
			}
		}
		// The Failed condition comes only after the whole back-off, about ten minutes with the
		// default backoffLimit; a Job still retrying after a failed attempt counts too.
		if !finished && item.Status.Failed > 0 {
			failed = append(failed, fmt.Sprintf("Job/%s: %d failed attempt(s), still retrying", item.Metadata.Name, item.Status.Failed))
		}
	}
	sort.Strings(failed)
	return failed, nil
}

// JobState is what a scenario needs to know about one Job: whether it finished with condition
// Complete, and its helm.sh/hook annotation, empty for a Job that is not a hook.
type JobState struct {
	Complete bool
	Hook     string
}

// JobStates maps the Jobs in ns, as "Job/<name>", to their state. A Complete Job's failed pods
// were attempts that a later pod made good. The hook annotation is read from the Job itself, so a
// hook left over from another revision of the release is still known as one.
func (c *Client) JobStates(ctx context.Context, ns string) (map[string]JobState, error) {
	items, err := c.jobs(ctx, ns)
	if err != nil {
		return nil, err
	}
	states := map[string]JobState{}
	for _, item := range items {
		st := JobState{Hook: item.Metadata.Annotations["helm.sh/hook"]}
		for _, cond := range item.Status.Conditions {
			if cond.Type == "Complete" && cond.Status == "True" {
				st.Complete = true
			}
		}
		states["Job/"+item.Metadata.Name] = st
	}
	return states, nil
}

// Service is one Service of the release and the ports it exposes.
type Service struct {
	Name     string
	Selector map[string]string
	Ports    []ServicePort
	// Type is ClusterIP, NodePort, LoadBalancer or ExternalName. ClusterIP is "None" for a
	// headless Service.
	Type        string
	ClusterIP   string
	ExternalIPs []string
}

// ServicePort is one port of a Service.
type ServicePort struct {
	Name     string
	Port     int
	Protocol string
	// AppProtocol is spec.ports[].appProtocol, such as http, https, h2c or kubernetes.io/h2c.
	AppProtocol string
}

// Services returns the Services in ns that select pods (headless Services included).
func (c *Client) Services(ctx context.Context, ns string) ([]Service, error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--request-timeout", readTimeout, "--namespace", ns, "get", "services", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Type        string            `json:"type"`
				ClusterIP   string            `json:"clusterIP"`
				ExternalIPs []string          `json:"externalIPs"`
				Selector    map[string]string `json:"selector"`
				Ports       []struct {
					Name        string `json:"name"`
					Port        int    `json:"port"`
					Protocol    string `json:"protocol"`
					AppProtocol string `json:"appProtocol"`
				} `json:"ports"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parse services: %w", err)
	}
	var services []Service
	for _, item := range list.Items {
		if len(item.Spec.Selector) == 0 {
			continue
		}
		s := Service{
			Name:        item.Metadata.Name,
			Selector:    item.Spec.Selector,
			Type:        item.Spec.Type,
			ClusterIP:   item.Spec.ClusterIP,
			ExternalIPs: item.Spec.ExternalIPs,
		}
		for _, p := range item.Spec.Ports {
			s.Ports = append(s.Ports, ServicePort{Name: p.Name, Port: p.Port, Protocol: p.Protocol, AppProtocol: p.AppProtocol})
		}
		services = append(services, s)
	}
	return services, nil
}

// Workload is a Deployment or StatefulSet and the settings that decide whether replacing its pods
// interrupts traffic.
type Workload struct {
	Kind, Name     string
	Replicas       int
	Strategy       string // RollingUpdate or Recreate (Deployments), RollingUpdate or OnDelete (StatefulSets, DaemonSets)
	MaxUnavailable string
	MaxSurge       string // a Deployment's or DaemonSet's rollingUpdate.maxSurge, as written
	HasReadiness   bool
	HasPreStop     bool
	PodLabels      map[string]string
}

// Serves reports whether the Service selects this workload's pods.
func (w Workload) Serves(s Service) bool {
	if len(s.Selector) == 0 {
		return false
	}
	for k, v := range s.Selector {
		if w.PodLabels[k] != v {
			return false
		}
	}
	return true
}

// Workloads returns the Deployments, StatefulSets and DaemonSets in ns. A DaemonSet's replicas are
// the nodes it is scheduled on.
func (c *Client) Workloads(ctx context.Context, ns string) ([]Workload, error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--request-timeout", readTimeout, "--namespace", ns, "get", "deployments,statefulsets,daemonsets", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Replicas *int `json:"replicas"`
				Strategy struct {
					Type          string `json:"type"`
					RollingUpdate struct {
						MaxUnavailable any `json:"maxUnavailable"`
						MaxSurge       any `json:"maxSurge"`
					} `json:"rollingUpdate"`
				} `json:"strategy"`
				UpdateStrategy struct {
					Type          string `json:"type"`
					RollingUpdate struct {
						MaxSurge any `json:"maxSurge"`
					} `json:"rollingUpdate"`
				} `json:"updateStrategy"`
				Template struct {
					Metadata struct {
						Labels map[string]string `json:"labels"`
					} `json:"metadata"`
					Spec struct {
						Containers []struct {
							ReadinessProbe *json.RawMessage `json:"readinessProbe"`
							Lifecycle      struct {
								PreStop *json.RawMessage `json:"preStop"`
							} `json:"lifecycle"`
						} `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
			Status struct {
				DesiredNumberScheduled int `json:"desiredNumberScheduled"` // DaemonSets
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parse workloads: %w", err)
	}
	var workloads []Workload
	for _, item := range list.Items {
		w := Workload{Kind: item.Kind, Name: item.Metadata.Name, Replicas: 1, Strategy: item.Spec.Strategy.Type,
			PodLabels: item.Spec.Template.Metadata.Labels}
		if item.Spec.Replicas != nil {
			w.Replicas = *item.Spec.Replicas
		}
		if item.Kind == "StatefulSet" || item.Kind == "DaemonSet" {
			w.Strategy = item.Spec.UpdateStrategy.Type
		}
		if item.Kind == "DaemonSet" {
			w.Replicas = item.Status.DesiredNumberScheduled
		}
		if mu := item.Spec.Strategy.RollingUpdate.MaxUnavailable; mu != nil {
			w.MaxUnavailable = fmt.Sprint(mu)
		}
		if ms := item.Spec.Strategy.RollingUpdate.MaxSurge; ms != nil {
			w.MaxSurge = fmt.Sprint(ms)
		}
		if ms := item.Spec.UpdateStrategy.RollingUpdate.MaxSurge; item.Kind == "DaemonSet" && ms != nil {
			w.MaxSurge = fmt.Sprint(ms)
		}
		for _, c := range item.Spec.Template.Spec.Containers {
			if c.ReadinessProbe != nil {
				w.HasReadiness = true
			}
			if c.Lifecycle.PreStop != nil {
				w.HasPreStop = true
			}
		}
		workloads = append(workloads, w)
	}
	return workloads, nil
}

// RestartWorkload replaces the pods of one workload and waits until its rollout finishes, so a
// caller that restarts workloads one at a time knows which one was being replaced when (#10).
func (c *Client) RestartWorkload(ctx context.Context, ns string, w Workload, timeout string) error {
	ref := strings.ToLower(w.Kind) + "/" + w.Name
	if _, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--namespace", ns, "rollout", "restart", ref); err != nil {
		return err
	}
	_, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--namespace", ns, "rollout", "status", ref, "--timeout", timeout)
	return err
}

// StartPod runs a pod with a shell script and returns once it is created.
func (c *Client) StartPod(ctx context.Context, ns, name, image, script string, labels map[string]string) error {
	args := []string{"--kubeconfig", c.Kubeconfig, "--namespace", ns, "run", name, "--image", image, "--restart", "Never"}
	var l []string
	for k, v := range labels {
		l = append(l, k+"="+v)
	}
	sort.Strings(l)
	if len(l) > 0 {
		args = append(args, "--labels", strings.Join(l, ","))
	}
	overrides, err := json.Marshal(hardenedPod(name))
	if err != nil {
		return err
	}
	args = append(args, "--override-type", "strategic", "--overrides", string(overrides))
	args = append(args, "--command", "--", "sh", "-c", script)
	_, err = c.Runner.Run(ctx, "kubectl", args...)
	return err
}

// smallPod are the requests and limits of the pods helmbulance runs in the chart's namespace. A
// ResourceQuota there that counts requests or limits rejects a pod without them, and a LimitRange
// would give it the chart's defaults (#97). A busybox loop needs no more.
func smallPod() map[string]any {
	return map[string]any{
		"requests": map[string]string{"cpu": "10m", "memory": "16Mi"},
		"limits":   map[string]string{"cpu": "100m", "memory": "32Mi"},
	}
}

// hardenedPod is merged into the pod kubectl run makes. The pod lives in the chart's namespace,
// so it carries no ServiceAccount token, meets Pod Security "restricted" (no root, no privilege
// escalation, no capabilities, a read-only root filesystem) and sets its own resources. Its shell is
// PID 1 and ignores SIGTERM, so it gets 1 s to stop: the default 30 s held up every delete of its
// namespace for nothing.
func hardenedPod(container string) map[string]any {
	return map[string]any{
		"spec": map[string]any{
			"automountServiceAccountToken":  false,
			"terminationGracePeriodSeconds": 1,
			"securityContext": map[string]any{
				"runAsNonRoot":   true,
				"runAsUser":      65534,
				"runAsGroup":     65534,
				"seccompProfile": map[string]any{"type": "RuntimeDefault"},
			},
			"containers": []any{map[string]any{
				"name": container,
				"securityContext": map[string]any{
					"allowPrivilegeEscalation": false,
					"readOnlyRootFilesystem":   true,
					"capabilities":             map[string]any{"drop": []string{"ALL"}},
				},
				"resources": smallPod(),
			}},
		},
	}
}

// WaitPodRunning waits until the pod is running.
func (c *Client) WaitPodRunning(ctx context.Context, ns, name, timeout string) error {
	_, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--namespace", ns, "wait", "--for=jsonpath={.status.phase}=Running", "pod/"+name, "--timeout", timeout)
	return err
}

// Logs returns the logs of a pod.
func (c *Client) Logs(ctx context.Context, ns, name string) (string, error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--request-timeout", readTimeout, "--namespace", ns, "logs", name)
	return string(out), err
}

// LastLogLine returns the last line a pod has written so far.
func (c *Client) LastLogLine(ctx context.Context, ns, name string) (string, error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--request-timeout", readTimeout, "--namespace", ns, "logs", "--tail=1", name)
	return strings.TrimSpace(string(out)), err
}

// PVC is one PersistentVolumeClaim. The UID tells a claim that survived from one that was deleted
// and created again under the same name.
type PVC struct {
	Name, UID, Phase string
}

// PVCs returns the PersistentVolumeClaims in ns, sorted by name.
func (c *Client) PVCs(ctx context.Context, ns string) ([]PVC, error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--request-timeout", readTimeout, "--namespace", ns, "get", "pvc", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
				UID  string `json:"uid"`
			} `json:"metadata"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parse pvcs: %w", err)
	}
	var pvcs []PVC
	for _, item := range list.Items {
		pvcs = append(pvcs, PVC{Name: item.Metadata.Name, UID: item.Metadata.UID, Phase: item.Status.Phase})
	}
	sort.Slice(pvcs, func(i, j int) bool { return pvcs[i].Name < pvcs[j].Name })
	return pvcs, nil
}

// PVCPodOverrides is the pod RunWithPVC runs, as kubectl run --overrides: one container that mounts
// claim at /pvc and runs script, with smallPod's requests and limits. A reproduce line uses it too,
// so it runs the same pod.
func PVCPodOverrides(name, image, claim, script string) (string, error) {
	pod := map[string]any{"spec": map[string]any{
		"restartPolicy":                "Never",
		"automountServiceAccountToken": false,
		"securityContext":              map[string]any{"seccompProfile": map[string]any{"type": "RuntimeDefault"}},
		"containers": []any{map[string]any{
			"name": name, "image": image, "command": []string{"sh", "-c", script},
			"volumeMounts": []any{map[string]any{"name": "pvc", "mountPath": "/pvc"}},
			"securityContext": map[string]any{
				"runAsUser": 0, "allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
				"capabilities": map[string]any{"drop": []string{"ALL"}, "add": []string{"CHOWN", "DAC_OVERRIDE", "FOWNER"}},
			},
			"resources": smallPod(),
		}},
		"volumes": []any{map[string]any{"name": "pvc", "persistentVolumeClaim": map[string]any{"claimName": claim}}},
	}}
	// Without HTML escaping, a script's > stays > in a line a person reads and runs.
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(pod); err != nil {
		return "", err
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// RunWithPVC runs script once in a pod that mounts the PersistentVolumeClaim claim at /pvc, and
// returns what it printed. The pod runs as root with only the capabilities it needs to write into a
// volume whatever owner the app gave its files (CHOWN, DAC_OVERRIDE, FOWNER), no service account
// token, small resource limits, and is deleted afterwards, even when ctx is cancelled. It returns
// as soon as the pod fails, and gives up after timeout.
func (c *Client) RunWithPVC(ctx context.Context, ns, name, image, claim, script string, timeout time.Duration) (string, error) {
	overrides, err := PVCPodOverrides(name, image, claim, script)
	if err != nil {
		return "", err
	}
	base := []string{"--kubeconfig", c.Kubeconfig, "--namespace", ns}
	defer func() {
		_, _ = c.Runner.Run(context.WithoutCancel(ctx), "kubectl", append(base, "delete", "pod", name, "--ignore-not-found", "--wait=true")...)
	}()
	if _, err := c.Runner.Run(ctx, "kubectl", append(base, "run", name, "--image", image, "--restart", "Never",
		"--overrides", overrides)...); err != nil {
		return "", err
	}
	deadline := time.Now().Add(timeout)
	for {
		out, err := c.Runner.Run(ctx, "kubectl", append(base, "--request-timeout", readTimeout, "get", "pod", name, "-o", "jsonpath={.status.phase}")...)
		if err != nil {
			return "", err
		}
		phase := strings.TrimSpace(string(out))
		if phase == "Succeeded" {
			break
		}
		if phase == "Failed" || time.Now().After(deadline) {
			return "", fmt.Errorf("pod %s is %s after %s (mounting %s%s)", name, phase, timeout, claim, c.waitingNote(context.WithoutCancel(ctx), ns, name))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	out, err := c.Runner.Run(ctx, "kubectl", append(base, "--request-timeout", readTimeout, "logs", name)...)
	return string(out), err
}

// ClaimUsers maps each of the given claims to the workloads (kind/name) that mount it: through a
// persistentVolumeClaim volume, or as a StatefulSet's claim from a volume claim template
// (<template>-<statefulset>-<ordinal>). A CronJob that mounts a claim is its user, as it is a
// Secret reader in SecretConsumers (#80).
func (c *Client) ClaimUsers(ctx context.Context, ns string, claims []string) (map[string][]string, error) {
	workloads, err := c.podWorkloads(ctx, ns)
	if err != nil {
		return nil, err
	}
	users := map[string][]string{}
	for _, w := range workloads {
		volumes := podSpecOf(w).Volumes
		for _, claim := range claims {
			uses := false
			for _, v := range volumes {
				uses = uses || v.PersistentVolumeClaim.ClaimName == claim
			}
			for _, t := range w.Spec.VolumeClaimTemplates {
				uses = uses || strings.HasPrefix(claim, t.Metadata.Name+"-"+w.Metadata.Name+"-")
			}
			if uses {
				users[claim] = append(users[claim], w.ref())
			}
		}
	}
	return users, nil
}

// DeletePod removes a pod without waiting for it to go.
func (c *Client) DeletePod(ctx context.Context, ns, name string) error {
	_, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--namespace", ns, "delete", "pod", name, "--ignore-not-found", "--wait=false")
	return err
}

// PodSecurityLevel returns the Pod Security level the pods in ns reach: restricted, baseline or
// privileged, with the API server's own lines for the pods that keep them from the next stricter
// level. It asks with a server-side dry run of the enforce label, so the namespace is never
// labelled and no warning reaches helm's stderr, which matrix reads (#115). With no pod in ns the
// level is "": there is nothing to judge. A kubectl error is an error, never a level.
func (c *Client) PodSecurityLevel(ctx context.Context, ns string) (level string, violations []string, err error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--request-timeout", "60s",
		"--namespace", ns, "get", "pods", "-o", "name")
	if err != nil {
		return "", nil, err
	}
	if strings.TrimSpace(string(out)) == "" {
		return "", nil, nil
	}
	// The violations returned are those of the level just above the one reached: what keeps the
	// pods from restricted when they reach baseline, and from baseline when they are privileged.
	reached, violations := "privileged", []string(nil)
	for _, l := range []string{"restricted", "baseline"} {
		_, stderr, err := c.Runner.RunCapture(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "label", "--dry-run=server",
			"--overwrite", "namespace", ns, "pod-security.kubernetes.io/enforce="+l)
		if err != nil {
			return "", nil, err
		}
		lines := podSecurityViolations(string(stderr))
		if len(lines) == 0 {
			return l, violations, nil
		}
		violations = lines
	}
	return reached, violations, nil
}

// podSecurityViolations returns the "Warning: <pod>: <checks>" lines of a dry-run label, without
// the "existing pods in namespace … violate" header.
func podSecurityViolations(stderr string) []string {
	var lines []string
	for _, l := range strings.Split(stderr, "\n") {
		w, ok := strings.CutPrefix(strings.TrimSpace(l), "Warning: ")
		if !ok || strings.HasPrefix(w, "existing pods in namespace") {
			continue
		}
		lines = append(lines, w)
	}
	return lines
}

// Capabilities returns what helm would read from the cluster as .Capabilities: the server's
// Kubernetes version, and its API versions: every served group/version, and group/version/Kind for
// each resource, the two forms .Capabilities.APIVersions.Has accepts. A client-side render gets them through
// --kube-version and --api-versions, as Argo CD passes them (#59).
func (c *Client) Capabilities(ctx context.Context) (version string, apiVersions []string, err error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "version", "-o", "json")
	if err != nil {
		return "", nil, err
	}
	var v struct {
		ServerVersion struct {
			GitVersion string `json:"gitVersion"`
		} `json:"serverVersion"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return "", nil, fmt.Errorf("parse kubectl version: %w", err)
	}
	if v.ServerVersion.GitVersion == "" {
		return "", nil, fmt.Errorf("kubectl version printed no server version")
	}
	out, err = c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "api-resources", "--no-headers")
	if err != nil {
		return "", nil, err
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		// NAME [SHORTNAMES] APIVERSION NAMESPACED KIND: read from the right, since SHORTNAMES is
		// often empty.
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		gv, kind := f[len(f)-3], f[len(f)-1]
		seen[gv], seen[gv+"/"+kind] = true, true
	}
	// api-resources lists each group's preferred version only; api-versions lists every served one,
	// such as autoscaling/v1 next to autoscaling/v2, and helm's server-side Capabilities has them all.
	out, err = c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "api-versions")
	if err != nil {
		return "", nil, err
	}
	for _, gv := range strings.Fields(string(out)) {
		seen[gv] = true
	}
	return v.ServerVersion.GitVersion, slices.Sorted(maps.Keys(seen)), nil
}
