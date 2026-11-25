package join

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
	byon "github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/cloudprovider"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/pki"
)

const (
	name       = "cpu-dryrun-abc12"
	providerID = "byon://vultr/inst-1"
	namespace  = "karpenter-external"
)

var ctx = context.Background()

type rig struct {
	address    string
	addressErr error
	ready      bool
	peerErr    error

	probed     []string // kubeconfigs handed to the probe
	peers      []corev1.ResourceList
	kube       client.Client
	controller *Controller
	now        time.Time
}

func (r *rig) Address(context.Context, string) (string, error) { return r.address, r.addressErr }

func (r *rig) Ready(_ context.Context, kubeconfig []byte) (bool, string) {
	r.probed = append(r.probed, string(kubeconfig))
	return r.ready, "still booting"
}

func (r *rig) Peer(_ context.Context, _ []byte, resources corev1.ResourceList) error {
	r.peers = append(r.peers, resources)
	return r.peerErr
}

func nodeClaim() *v1.NodeClaim {
	nc := &v1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1.NodeClaimSpec{NodeClassRef: &v1.NodeClassReference{Group: v1alpha1.Group, Kind: "ExternalNodeClass", Name: "cpu"}},
		Status: v1.NodeClaimStatus{ProviderID: providerID, Allocatable: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("1300m"), corev1.ResourceMemory: resource.MustParse("2Gi"), corev1.ResourcePods: resource.MustParse("50"),
		}},
	}
	nc.StatusConditions().SetTrue(v1.ConditionTypeLaunched)
	return nc
}

func credentials(t *testing.T) *corev1.Secret {
	t.Helper()
	_, creds, err := pki.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: byon.SecretName(name)},
		Data:       map[string][]byte{byon.SecretClientCert: creds.ClientCert, byon.SecretClientKey: creds.ClientKey, byon.SecretServerCA: creds.ServerCA},
	}
}

func virtualNode(providerID string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"liqo.io/type": "virtual-node"}},
		Spec: corev1.NodeSpec{ProviderID: providerID, Taints: []corev1.Taint{
			{Key: "virtual-node.liqo.io/not-allowed", Value: "true", Effect: corev1.TaintEffectNoExecute},
		}},
	}
}

func setup(t *testing.T, objects ...client.Object) *rig {
	t.Helper()
	r := &rig{address: "203.0.113.7", ready: true, now: time.Now()}
	r.kube = fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objects...).Build()
	r.controller = NewController(r.kube, r.kube, namespace, r, r, r)
	r.controller.now = func() time.Time { return r.now }
	return r
}

func (r *rig) reconcile(t *testing.T) (reconcile.Result, error) {
	t.Helper()
	return r.controller.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
}

func (r *rig) node(t *testing.T) *corev1.Node {
	t.Helper()
	node := &corev1.Node{}
	if err := r.kube.Get(ctx, client.ObjectKey{Name: name}, node); err != nil {
		t.Fatal(err)
	}
	return node
}

// ------------------------------------------------------------------ peering --

func TestAMachineStillBootingIsNotPeered(t *testing.T) {
	r := setup(t, nodeClaim(), credentials(t))
	r.ready = false
	result, err := r.reconcile(t)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.peers) != 0 {
		t.Error("peered a machine that had not finished booting")
	}
	if result.RequeueAfter != waitForMachine {
		t.Errorf("requeue = %v; nothing else will bring this nodeclaim back", result.RequeueAfter)
	}
}

func TestAMachineTheProviderFailedToBuildLosesItsNodeClaim(t *testing.T) {
	r := setup(t, nodeClaim(), credentials(t))
	r.addressErr = &byon.MachineFailedError{Reason: "status ERROR"}
	if _, err := r.reconcile(t); err != nil {
		t.Fatal(err)
	}
	err := r.kube.Get(ctx, types.NamespacedName{Name: name}, &v1.NodeClaim{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("the nodeclaim is still there: err = %v", err)
	}
	if len(r.peers) != 0 {
		t.Error("a failed machine was peered")
	}
}

// A fresh instance has no address. That is not an error, and it must not
// reach the probe as an empty host.
func TestAMachineWithNoAddressYetIsWaitedFor(t *testing.T) {
	r := setup(t, nodeClaim(), credentials(t))
	r.address = ""
	result, err := r.reconcile(t)
	if err != nil || result.RequeueAfter != waitForMachine {
		t.Errorf("result = %+v, err = %v", result, err)
	}
	if len(r.probed) != 0 || len(r.peers) != 0 {
		t.Error("probed or peered a machine with no address")
	}
}

func TestAReadyMachineIsPeeredWithWhatKarpenterPlannedFor(t *testing.T) {
	r := setup(t, nodeClaim(), credentials(t))
	result, err := r.reconcile(t)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.peers) != 1 {
		t.Fatalf("peered %d times", len(r.peers))
	}
	// The node Liqo advertises must be the node Karpenter sized its
	// decision on, or pods are placed that do not fit.
	if cpu := r.peers[0][corev1.ResourceCPU]; cpu.MilliValue() != 1300 {
		t.Errorf("advertised cpu = %s", cpu.String())
	}
	// The kubeconfig dials the address the provider reported, on k3s's port.
	if !strings.Contains(r.probed[0], "https://203.0.113.7:6443") {
		t.Error("the kubeconfig does not point at the machine")
	}
	if result.RequeueAfter != waitForNode {
		t.Errorf("requeue = %v", result.RequeueAfter)
	}
}

// liqoctl returns before the Node exists. Peering again in that gap would run
// a second handshake against a machine that is already joining.
func TestItDoesNotPeerAgainWhileLiqoIsStillCreatingTheNode(t *testing.T) {
	r := setup(t, nodeClaim(), credentials(t))
	for i := 0; i < 3; i++ {
		if _, err := r.reconcile(t); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.peers) != 1 {
		t.Fatalf("peered %d times while waiting for the node", len(r.peers))
	}
	// But not forever: a peering that produced no node is tried again.
	r.now = r.now.Add(nodeGrace + time.Second)
	if _, err := r.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if len(r.peers) != 2 {
		t.Errorf("peered %d times after the grace period, want a second attempt", len(r.peers))
	}
}

func TestAFailedPeeringIsRetried(t *testing.T) {
	r := setup(t, nodeClaim(), credentials(t))
	r.peerErr = errors.New("exit 1: timed out waiting for the gateway")
	if _, err := r.reconcile(t); err == nil {
		t.Fatal("a failed peering was reported as success")
	}
	r.peerErr = nil
	if _, err := r.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if len(r.peers) != 2 {
		t.Errorf("peered %d times, want the failure retried at once", len(r.peers))
	}
}

func TestMissingCredentialsAreAnError(t *testing.T) {
	r := setup(t, nodeClaim())
	if _, err := r.reconcile(t); err == nil || !strings.Contains(err.Error(), "credentials") {
		t.Errorf("err = %v", err)
	}
	if len(r.peers) != 0 {
		t.Error("peered without credentials")
	}
}

// ----------------------------------------------------------------- adoption --

func TestTheVirtualNodeIsTiedToItsNodeClaimInOnePatch(t *testing.T) {
	r := setup(t, nodeClaim(), credentials(t), virtualNode(""))
	if _, err := r.reconcile(t); err != nil {
		t.Fatal(err)
	}
	node := r.node(t)
	// The only thing Karpenter matches a Node to a NodeClaim on.
	if node.Spec.ProviderID != providerID {
		t.Errorf("providerID = %q", node.Spec.ProviderID)
	}
	keys := map[string]bool{}
	for _, taint := range node.Spec.Taints {
		keys[taint.Key] = true
	}
	// Keeps pods off until Karpenter has copied the pool's taints over.
	if !keys["karpenter.sh/unregistered"] {
		t.Error("the unregistered taint was not set with the providerID")
	}
	// Liqo's own taint must survive the patch.
	if !keys["virtual-node.liqo.io/not-allowed"] {
		t.Error("the patch removed Liqo's taint")
	}
	if len(r.peers) != 0 {
		t.Error("peered a machine whose node already exists")
	}
}

func TestANodeAlreadyTiedIsLeftAlone(t *testing.T) {
	r := setup(t, nodeClaim(), credentials(t), virtualNode(providerID))
	if _, err := r.reconcile(t); err != nil {
		t.Fatal(err)
	}
	// Karpenter removes the unregistered taint once it has registered the
	// node. Re-adding it here would evict everything running on it.
	for _, taint := range r.node(t).Spec.Taints {
		if taint.Key == "karpenter.sh/unregistered" {
			t.Error("the unregistered taint was added to a node that was already tied")
		}
	}
}

// Stamping a real node would hand Karpenter something it later drains and
// deletes.
func TestANodeThatIsNotALiqoVirtualNodeIsNeverAdopted(t *testing.T) {
	real := virtualNode("")
	real.Labels = map[string]string{"kubernetes.io/hostname": name}
	r := setup(t, nodeClaim(), credentials(t), real)
	if _, err := r.reconcile(t); err == nil {
		t.Error("no error for a name clash with a real node")
	}
	if got := r.node(t).Spec.ProviderID; got != "" {
		t.Errorf("a real node was stamped with %q", got)
	}
}

func TestANodeBelongingToAnotherMachineIsNotRestamped(t *testing.T) {
	r := setup(t, nodeClaim(), credentials(t), virtualNode("byon://vultr/someone-else"))
	if _, err := r.reconcile(t); err == nil {
		t.Error("no error for a provider id mismatch")
	}
}

// ------------------------------------------------------------- not our job --

func TestNodeClaimsThatAreNotOursToJoinAreIgnored(t *testing.T) {
	for label, mutate := range map[string]func(*v1.NodeClaim){
		"another provider's": func(nc *v1.NodeClaim) { nc.Spec.NodeClassRef.Group = "karpenter.k8s.aws" },
		"not launched yet":   func(nc *v1.NodeClaim) { nc.Status.ProviderID = "" },
		"already registered": func(nc *v1.NodeClaim) { nc.StatusConditions().SetTrue(v1.ConditionTypeRegistered) },
		"being deleted": func(nc *v1.NodeClaim) {
			now := metav1.Now()
			nc.DeletionTimestamp, nc.Finalizers = &now, []string{"karpenter.sh/termination"}
		},
	} {
		nc := nodeClaim()
		mutate(nc)
		r := setup(t, nc, credentials(t), virtualNode(""))
		result, err := r.reconcile(t)
		if err != nil || result.RequeueAfter != 0 {
			t.Errorf("%s: result = %+v, err = %v", label, result, err)
		}
		if len(r.peers) != 0 || len(r.probed) != 0 || r.node(t).Spec.ProviderID != "" {
			t.Errorf("%s: the joiner acted on it", label)
		}
	}
}
