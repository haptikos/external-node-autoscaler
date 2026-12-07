// Package liqo peers machines with the hub by running liqoctl as a
// subprocess; importing Liqo would pin older Kubernetes libraries than
// Karpenter needs.
package liqo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// How Liqo marks the nodes it projects. Not ours, not renameable.
	VirtualNodeLabel = "liqo.io/type"
	VirtualNodeValue = "virtual-node"

	serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
)

// Liqoctl runs the liqoctl binary against the hub.
type Liqoctl struct {
	// Bin is the liqoctl binary, same version as the hub's and machines' Liqo.
	Bin string
	// HubKubeconfig is passed as --kubeconfig; empty uses kubectl's lookup.
	HubKubeconfig string
	// Namespace is where Liqo is installed, on the hub and on every machine.
	Namespace string
	// Timeout is liqoctl's own --timeout for a peering.
	Timeout time.Duration
}

// WriteInClusterKubeconfig writes a kubeconfig for the pod's service account,
// which liqoctl does not pick up itself. It points at the token file, which
// is rotated hourly.
func WriteInClusterKubeconfig(path string) error {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" {
		return fmt.Errorf("not running in a cluster: KUBERNETES_SERVICE_HOST is not set")
	}
	if port == "" {
		port = "443"
	}
	cfg, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Config", "current-context": "hub",
		"clusters": []any{map[string]any{"name": "hub", "cluster": map[string]any{
			"server":                fmt.Sprintf("https://%s:%s", host, port),
			"certificate-authority": serviceAccountDir + "/ca.crt",
		}}},
		"users":    []any{map[string]any{"name": "hub", "user": map[string]any{"tokenFile": serviceAccountDir + "/token"}}},
		"contexts": []any{map[string]any{"name": "hub", "context": map[string]any{"cluster": "hub", "user": "hub"}}},
	})
	if err != nil {
		return err
	}
	return os.WriteFile(path, cfg, 0o600)
}

// Peer peers the machine behind remoteKubeconfig and asks for a virtual node
// advertising resources, named after the machine's cluster id (its name). It
// blocks up to Timeout; a retry resumes an interrupted handshake.
func (l *Liqoctl) Peer(ctx context.Context, remoteKubeconfig []byte, resources corev1.ResourceList) error {
	return l.withRemote(ctx, remoteKubeconfig, PeerArgs(resources, l.Timeout)...)
}

// Unpeer is the graceful teardown, while the machine answers; always follow
// it with Hub.Sweep. No --delete-namespaces: liqoctl would wait on finalizers
// only Sweep can strip.
func (l *Liqoctl) Unpeer(ctx context.Context, remoteKubeconfig []byte) error {
	return l.withRemote(ctx, remoteKubeconfig, "unpeer", "--timeout", l.Timeout.String())
}

func (l *Liqoctl) withRemote(ctx context.Context, remoteKubeconfig []byte, args ...string) error {
	file, err := os.CreateTemp("", "machine-*.kubeconfig")
	if err != nil {
		return err
	}
	// liqoctl wants a path. Always removed: it is cluster-admin on the machine.
	defer os.Remove(file.Name())
	if _, err := file.Write(remoteKubeconfig); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	_, err = l.run(ctx, file.Name(), args...)
	return err
}

// PeerArgs is the `liqoctl peer` invocation, minus the kubeconfig flags.
func PeerArgs(resources corev1.ResourceList, timeout time.Duration) []string {
	args := []string{
		"peer",
		// The machine has one public address and no load balancer.
		"--gw-server-service-type", "NodePort",
		"--timeout", timeout.String(),
	}
	// State every dimension, or the hub will oversubscribe it.
	if cpu, ok := resources[corev1.ResourceCPU]; ok {
		args = append(args, "--cpu", strconv.FormatInt(max(cpu.MilliValue(), 1), 10)+"m")
	}
	if memory, ok := resources[corev1.ResourceMemory]; ok {
		args = append(args, "--memory", strconv.FormatInt(max(memory.Value()/(1024*1024), 1), 10)+"Mi")
	}
	if pods, ok := resources[corev1.ResourcePods]; ok {
		args = append(args, "--pods", strconv.FormatInt(pods.Value(), 10))
	}
	// Extended resources (GPU), sorted for a stable command line.
	var extended []string
	for name, quantity := range resources {
		switch name {
		case corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourcePods, corev1.ResourceEphemeralStorage:
		default:
			if !quantity.IsZero() {
				extended = append(extended, string(name)+"="+quantity.String())
			}
		}
	}
	sort.Strings(extended)
	for _, r := range extended {
		args = append(args, "--resource", r)
	}
	return args
}

func (l *Liqoctl) run(ctx context.Context, remoteKubeconfig string, args ...string) (string, error) {
	cmd := append([]string{}, args...)
	if l.HubKubeconfig != "" {
		cmd = append(cmd, "--kubeconfig", l.HubKubeconfig)
	}
	cmd = append(cmd, "--namespace", l.Namespace)
	if remoteKubeconfig != "" {
		cmd = append(cmd, "--remote-kubeconfig", remoteKubeconfig, "--remote-namespace", l.Namespace)
	}

	// Backstop for liqoctl's own --timeout.
	ctx, cancel := context.WithTimeout(ctx, l.Timeout+2*time.Minute)
	defer cancel()
	proc := exec.CommandContext(ctx, l.Bin, cmd...)
	var stdout, stderr bytes.Buffer
	proc.Stdout, proc.Stderr = &stdout, &stderr
	if err := proc.Run(); err != nil {
		// Include the flags: a wrong one looks like a peering error.
		shown := strings.ReplaceAll(strings.Join(cmd, " "), remoteKubeconfig, "<remote-kubeconfig>")
		lines := CleanOutput(stderr.String() + "\n" + stdout.String())
		// Keep the tail; liqoctl prints the error last.
		tail := lines[max(len(lines)-40, 0):]
		log.FromContext(ctx).Error(err, "liqoctl failed", "command", "liqoctl "+shown, "output", tail)
		summary := "(no output)"
		if len(lines) > 0 {
			summary = strings.Join(lines[max(len(lines)-3, 0):], " / ")
		}
		return "", fmt.Errorf("liqoctl %s: %w: %s", args[0], err, summary)
	}
	return stdout.String(), nil
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)

// CleanOutput strips liqoctl's ANSI spinner redraws.
func CleanOutput(text string) []string {
	text = ansi.ReplaceAllString(text, "")
	text = strings.NewReplacer("\r", "\n", "\x08", "").Replace(text)
	var out []string
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimRight(raw, " \t")
		if strings.TrimSpace(line) == "" || (len(out) > 0 && out[len(out)-1] == line) {
			continue
		}
		out = append(out, line)
	}
	return out
}
