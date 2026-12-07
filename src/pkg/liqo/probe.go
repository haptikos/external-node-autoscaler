package liqo

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	// Set on the machine's Node by provision.sh's last step.
	BootstrapLabel = "external-node-autoscaler/bootstrap"
	BootstrapDone  = "complete"

	// A booting machine drops packets, so probes time out.
	probeTimeout = 5 * time.Second
)

// Probe asks a machine's own k3s whether it finished booting.
type Probe struct{}

// Ready gates Peer: the machine's Node is Ready and has the bootstrap label
// (without it a GPU could be advertised before its device plugin). Failures
// return the reason, never an error.
func (Probe) Ready(ctx context.Context, kubeconfig []byte) (bool, string) {
	nodes, err := listNodes(ctx, kubeconfig)
	if err != nil {
		return false, fmt.Sprintf("not reachable yet: %v", err)
	}
	return NodesReady(nodes)
}

// Reachable is whether the machine's k3s answers, to pick a graceful unpeer
// over a hub-only cleanup.
func (Probe) Reachable(ctx context.Context, kubeconfig []byte) bool {
	_, err := listNodes(ctx, kubeconfig)
	return err == nil
}

func listNodes(ctx context.Context, kubeconfig []byte) ([]corev1.Node, error) {
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("unusable kubeconfig: %w", err)
	}
	cfg.Timeout = probeTimeout
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return nodes.Items, nil
}

// NodesReady is the verdict on what the machine reported.
func NodesReady(nodes []corev1.Node) (bool, string) {
	if len(nodes) == 0 {
		return false, "k3s answers but has no node yet"
	}
	node := nodes[0]
	ready := false
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
			ready = true
		}
	}
	stamped := node.Labels[BootstrapLabel] == BootstrapDone
	if ready && stamped {
		return true, ""
	}
	return false, fmt.Sprintf("still booting (node ready=%t, bootstrap complete=%t)", ready, stamped)
}
