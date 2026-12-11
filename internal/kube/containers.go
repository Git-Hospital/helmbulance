package kube

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Container is the state of one container (or init container) of a pod: why it is waiting, how its
// last run ended, and how often it restarted.
type Container struct {
	Pod      string
	PodUID   string
	Owner    string // kind/name of the pod's controlling object
	PodPhase string // Pending, Running, Succeeded, Failed or Unknown
	Name     string
	Init     bool
	Restarts int
	// Waiting is the reason the container is not running, such as CrashLoopBackOff,
	// ImagePullBackOff or CreateContainerConfigError; empty when it runs.
	Waiting string
	// LastReason and LastExit are how the last finished run ended (Error and 1, OOMKilled and 137);
	// LastReason is empty when no run has finished.
	LastReason string
	LastExit   int
	// Running is whether the container runs now; Ready whether it passes its readiness probe. A
	// container that runs but is not ready keeps helm's --wait waiting without any waiting reason.
	Running bool
	Ready   bool
}

// Containers returns the containers and init containers of the pods in ns. Pods that are
// terminating are left out, like in Pods.
func (c *Client) Containers(ctx context.Context, ns string) ([]Container, error) {
	out, err := c.Runner.Run(ctx, "kubectl", "--kubeconfig", c.Kubeconfig, "--request-timeout", readTimeout, "--namespace", ns, "get", "pods", "-o", "json")
	if err != nil {
		return nil, err
	}
	return parseContainers(out)
}

type containerStatus struct {
	Name         string `json:"name"`
	RestartCount int    `json:"restartCount"`
	Ready        bool   `json:"ready"`
	State        struct {
		Running *struct{} `json:"running"`
		Waiting *struct {
			Reason string `json:"reason"`
		} `json:"waiting"`
		Terminated *struct {
			Reason   string `json:"reason"`
			ExitCode int    `json:"exitCode"`
		} `json:"terminated"`
	} `json:"state"`
	LastState struct {
		Terminated *struct {
			Reason   string `json:"reason"`
			ExitCode int    `json:"exitCode"`
		} `json:"terminated"`
	} `json:"lastState"`
}

func parseContainers(out []byte) ([]Container, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string  `json:"name"`
				UID               string  `json:"uid"`
				DeletionTimestamp *string `json:"deletionTimestamp"`
				OwnerReferences   []struct {
					Kind string `json:"kind"`
					Name string `json:"name"`
				} `json:"ownerReferences"`
			} `json:"metadata"`
			Status struct {
				Phase                 string            `json:"phase"`
				InitContainerStatuses []containerStatus `json:"initContainerStatuses"`
				ContainerStatuses     []containerStatus `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parse pods: %w", err)
	}
	var containers []Container
	for _, item := range list.Items {
		if item.Metadata.DeletionTimestamp != nil {
			continue
		}
		owner := ""
		if refs := item.Metadata.OwnerReferences; len(refs) > 0 {
			owner = refs[0].Kind + "/" + refs[0].Name
		}
		add := func(s containerStatus, init bool) {
			c := Container{Pod: item.Metadata.Name, PodUID: item.Metadata.UID, Owner: owner, PodPhase: item.Status.Phase, Name: s.Name, Init: init, Restarts: s.RestartCount, Running: s.State.Running != nil, Ready: s.Ready}
			if s.State.Waiting != nil {
				c.Waiting = s.State.Waiting.Reason
			}
			// A run that just ended is in State; an earlier one, once the container restarted, in LastState.
			if t := s.State.Terminated; t != nil {
				c.LastReason, c.LastExit = t.Reason, t.ExitCode
			} else if t := s.LastState.Terminated; t != nil {
				c.LastReason, c.LastExit = t.Reason, t.ExitCode
			}
			containers = append(containers, c)
		}
		for _, s := range item.Status.InitContainerStatuses {
			add(s, true)
		}
		for _, s := range item.Status.ContainerStatuses {
			add(s, false)
		}
	}
	return containers, nil
}

// waitingNote says why the containers of pod are waiting, as "; container sentinel waiting:
// ImagePullBackOff", for the end of an error message. It is empty when none waits or the pods
// cannot be read: it only adds detail to an error that is being returned anyway.
func (c *Client) waitingNote(ctx context.Context, ns, pod string) string {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	containers, err := c.Containers(ctx, ns)
	if err != nil {
		return ""
	}
	return WaitingNote(containers, pod)
}

// NotReadyNote is WaitingNote for every pod, and also names each container that runs but is not
// ready, as "; container writer running, not ready". After an install's --wait ran out, that is
// the container a readiness probe kept out, which no waiting reason shows. Running init containers
// are left out, native sidecars (restartPolicy Always) among them: Container does not say which is
// which, and a classic init container that runs is still starting the pod.
func NotReadyNote(containers []Container) string {
	var out []string
	for _, ct := range containers {
		switch {
		case ct.Waiting != "":
			out = append(out, fmt.Sprintf("container %s waiting: %s", ct.Name, ct.Waiting))
		case ct.Running && !ct.Ready && !ct.Init:
			out = append(out, fmt.Sprintf("container %s running, not ready", ct.Name))
		}
	}
	if len(out) == 0 {
		return ""
	}
	return "; " + strings.Join(out, "; ")
}

// WaitingNote is waitingNote for containers already read; an empty pod covers every pod.
func WaitingNote(containers []Container, pod string) string {
	var out []string
	for _, ct := range containers {
		if ct.Waiting != "" && (pod == "" || ct.Pod == pod) {
			out = append(out, fmt.Sprintf("container %s waiting: %s", ct.Name, ct.Waiting))
		}
	}
	if len(out) == 0 {
		return ""
	}
	return "; " + strings.Join(out, "; ")
}
