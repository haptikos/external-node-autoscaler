package liqo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPeerArgsAdvertiseEveryDimension(t *testing.T) {
	got := strings.Join(PeerArgs(corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("15300m"),
		corev1.ResourceMemory: resource.MustParse("182784Mi"),
		corev1.ResourcePods:   resource.MustParse("50"),
		"nvidia.com/gpu":      resource.MustParse("1"),
	}, 10*time.Minute), " ")
	for _, want := range []string{
		"peer",
		"--gw-server-service-type NodePort",
		"--timeout 10m0s",
		"--cpu 15300m",
		"--memory 182784Mi",
		"--pods 50",
		// Without this the virtual node has no GPU on it and every GPU pod
		// stays Pending on a machine rented for it.
		"--resource nvidia.com/gpu=1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("args lack %q: %s", want, got)
		}
	}
	// The slice must be Liqo's own: it is what creates the virtual node.
	if strings.Contains(got, "create-resource-slice") {
		t.Errorf("resource slice creation was overridden: %s", got)
	}
}

func TestPeerArgsOmitAGPUTheMachineDoesNotHave(t *testing.T) {
	got := strings.Join(PeerArgs(corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("1300m"),
		"nvidia.com/gpu":   resource.MustParse("0"),
	}, time.Minute), " ")
	if strings.Contains(got, "--resource") {
		t.Errorf("a zero resource is advertised: %s", got)
	}
}

// liqoctl animates progress; one logical line arrives as dozens of frames.
func TestCleanOutputKeepsTheMessageAndDropsTheSpinner(t *testing.T) {
	raw := "\x1b[?25l\r INFO  waiting\r INFO  waiting\r INFO  waiting\n\x1b[31m ERRO \x1b[0m timed out waiting for the gateway\n\n"
	got := CleanOutput(raw)
	if len(got) != 2 || got[0] != " INFO  waiting" || got[1] != " ERRO  timed out waiting for the gateway" {
		t.Errorf("got %q", got)
	}
}

// Stands in for the liqoctl binary: records its arguments and whether the
// remote kubeconfig was readable, then exits as told.
func fakeLiqoctl(t *testing.T, exit int) (bin, record string) {
	t.Helper()
	dir := t.TempDir()
	record = filepath.Join(dir, "record")
	bin = filepath.Join(dir, "liqoctl")
	script := `#!/bin/sh
echo "$@" > "` + record + `"
while [ $# -gt 0 ]; do
  if [ "$1" = "--remote-kubeconfig" ]; then cat "$2" >> "` + record + `"; fi
  shift
done
echo " ERRO  the gateway never came up" >&2
exit ` + string(rune('0'+exit)) + `
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, record
}

func TestPeerRunsLiqoctlAgainstBothClusters(t *testing.T) {
	bin, record := fakeLiqoctl(t, 0)
	l := &Liqoctl{Bin: bin, HubKubeconfig: "/tmp/hub.kubeconfig", Namespace: "liqo", Timeout: time.Minute}
	if err := l.Peer(context.Background(), []byte("REMOTE-KUBECONFIG-CONTENT"), corev1.ResourceList{corev1.ResourcePods: resource.MustParse("50")}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(record)
	got := string(raw)
	for _, want := range []string{"peer ", "--kubeconfig /tmp/hub.kubeconfig", "--namespace liqo", "--remote-namespace liqo", "--pods 50", "REMOTE-KUBECONFIG-CONTENT"} {
		if !strings.Contains(got, want) {
			t.Errorf("liqoctl was not given %q:\n%s", want, got)
		}
	}
	// The file is cluster-admin on the machine and must not outlive the call.
	path := strings.Fields(got[strings.Index(got, "--remote-kubeconfig ")+len("--remote-kubeconfig "):])[0]
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the remote kubeconfig %s was left on disk", path)
	}
}

func TestAFailedPeerCarriesLiqoctlsLastWords(t *testing.T) {
	bin, _ := fakeLiqoctl(t, 1)
	l := &Liqoctl{Bin: bin, Namespace: "liqo", Timeout: time.Minute}
	err := l.Peer(context.Background(), []byte("x"), nil)
	if err == nil || !strings.Contains(err.Error(), "the gateway never came up") {
		t.Errorf("err = %v, want liqoctl's own message", err)
	}
}

func TestNodesReady(t *testing.T) {
	node := func(ready corev1.ConditionStatus, label string) corev1.Node {
		n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{}}}
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}
		if label != "" {
			n.Labels[BootstrapLabel] = label
		}
		return n
	}
	for name, tc := range map[string]struct {
		nodes []corev1.Node
		want  bool
	}{
		"no node yet":       {nil, false},
		"ready and stamped": {[]corev1.Node{node(corev1.ConditionTrue, "complete")}, true},
		// k3s is up long before the GPU driver and Liqo are.
		"ready but still installing": {[]corev1.Node{node(corev1.ConditionTrue, "")}, false},
		"stamped but not ready":      {[]corev1.Node{node(corev1.ConditionFalse, "complete")}, false},
		"wrong label value":          {[]corev1.Node{node(corev1.ConditionTrue, "failed")}, false},
	} {
		got, reason := NodesReady(tc.nodes)
		if got != tc.want {
			t.Errorf("%s: ready = %v (%s)", name, got, reason)
		}
		if !got && reason == "" {
			t.Errorf("%s: not ready, and no reason given", name)
		}
	}
}

func TestProbeOfAnUnreachableMachineIsNotReadyRatherThanAnError(t *testing.T) {
	kubeconfig := []byte(`{"apiVersion":"v1","kind":"Config","current-context":"m",
		"clusters":[{"name":"m","cluster":{"server":"https://127.0.0.1:1","insecure-skip-tls-verify":true}}],
		"users":[{"name":"m","user":{"token":"x"}}],
		"contexts":[{"name":"m","context":{"cluster":"m","user":"m"}}]}`)
	ready, reason := Probe{}.Ready(context.Background(), kubeconfig)
	if ready || !strings.Contains(reason, "not reachable") {
		t.Errorf("ready = %v, reason = %q", ready, reason)
	}
}
