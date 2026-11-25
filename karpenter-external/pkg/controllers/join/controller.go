// Package join turns a rented machine into the Node behind its NodeClaim.
//
// Karpenter expects a machine to boot, run a kubelet and register itself.
// Ours does none of that: a Node only exists once the hub has peered with
// the machine through Liqo. This controller does that peering, and then the
// one thing Karpenter needs to recognise the result — it writes the
// NodeClaim's providerID onto the virtual node. From there Karpenter takes
// over: it copies the pool's labels and taints onto the Node and marks the
// NodeClaim registered.
//
// Everything here is safe to repeat. A NodeClaim is reconciled until it is
// registered, each pass starting from what actually exists.
package join

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
	byon "github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/cloudprovider"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/liqo"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/pki"
)

const (
	// How soon to look again at a machine that is still booting. Karpenter
	// gives a NodeClaim 15 minutes to register, so this is the resolution
	// that deadline is spent at.
	waitForMachine = 15 * time.Second
	// How soon to look again once Liqo has been asked for a virtual node.
	waitForNode = 5 * time.Second

	// How long to wait for Liqo to produce the virtual node after a peering
	// that succeeded, before peering again. liqoctl returns once Liqo has
	// accepted the request, and the Node follows seconds later; running it
	// again in that gap would be noise at best.
	nodeGrace = 2 * time.Minute

	// Each peering blocks a worker for as long as liqoctl runs, so this is
	// how many machines can be joining at once.
	concurrency = 10
)

// Machines says where a rented machine can be reached.
type Machines interface {
	// Address is empty, with no error, while the provider has not assigned
	// one.
	Address(ctx context.Context, providerID string) (string, error)
}

// Prober says whether a machine finished booting.
type Prober interface {
	Ready(ctx context.Context, kubeconfig []byte) (ready bool, reason string)
}

// Peerer connects a machine to the hub.
type Peerer interface {
	Peer(ctx context.Context, kubeconfig []byte, resources corev1.ResourceList) error
}

type Controller struct {
	kubeClient client.Client
	// secrets reads straight from the API server. The cached client would
	// answer one Get by starting a watch on every Secret in the cluster.
	secrets   client.Reader
	namespace string
	machines  Machines
	prober    Prober
	peerer    Peerer

	// peered is when each NodeClaim's last successful peering finished. In
	// memory only: after a restart a machine still waiting for its node is
	// peered once more, which Liqo treats as already done.
	mu     sync.Mutex
	peered map[string]time.Time
	now    func() time.Time
}

func NewController(kubeClient client.Client, secrets client.Reader, namespace string, machines Machines, prober Prober, peerer Peerer) *Controller {
	return &Controller{kubeClient: kubeClient, secrets: secrets, namespace: namespace, machines: machines, prober: prober, peerer: peerer,
		peered: map[string]time.Time{}, now: time.Now}
}

func (c *Controller) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	nodeClaim := &v1.NodeClaim{}
	if err := c.kubeClient.Get(ctx, req.NamespacedName, nodeClaim); err != nil {
		c.forget(req.Name)
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	// Ours, rented, not yet a node, and not on its way out. Anything else is
	// Karpenter's business or already done.
	if nodeClaim.Spec.NodeClassRef == nil || nodeClaim.Spec.NodeClassRef.Group != v1alpha1.Group ||
		!nodeClaim.DeletionTimestamp.IsZero() ||
		nodeClaim.Status.ProviderID == "" ||
		nodeClaim.StatusConditions().Get(v1.ConditionTypeRegistered).IsTrue() {
		return reconcile.Result{}, nil
	}

	// The virtual node is named after the machine, and the machine after the
	// NodeClaim. Its existence is the record that peering happened.
	node := &corev1.Node{}
	err := c.kubeClient.Get(ctx, types.NamespacedName{Name: nodeClaim.Name}, node)
	switch {
	case err == nil:
		c.forget(nodeClaim.Name)
		return c.adopt(ctx, nodeClaim, node)
	case !apierrors.IsNotFound(err):
		return reconcile.Result{}, err
	}
	if c.recentlyPeered(nodeClaim.Name) {
		return reconcile.Result{RequeueAfter: waitForNode}, nil
	}
	return c.peer(ctx, nodeClaim)
}

func (c *Controller) recentlyPeered(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, ok := c.peered[name]
	return ok && c.now().Sub(at) < nodeGrace
}

func (c *Controller) forget(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.peered, name)
}

// peer connects the machine once it has finished booting.
func (c *Controller) peer(ctx context.Context, nodeClaim *v1.NodeClaim) (reconcile.Result, error) {
	logger := log.FromContext(ctx)

	address, err := c.machines.Address(ctx, nodeClaim.Status.ProviderID)
	var failed *byon.MachineFailedError
	if errors.As(err, &failed) {
		// Left alone it would sit until Karpenter's 15 minute registration
		// deadline with the pods pending. Deleting the NodeClaim releases
		// the instance through the usual teardown and lets Karpenter rent
		// another now.
		logger.Error(err, "provider failed to build the machine; deleting its nodeclaim so another is rented", "provider-id", nodeClaim.Status.ProviderID)
		return reconcile.Result{}, client.IgnoreNotFound(c.kubeClient.Delete(ctx, nodeClaim))
	}
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("looking up the machine, %w", err)
	}
	if address == "" {
		logger.V(1).Info("machine has no address yet")
		return reconcile.Result{RequeueAfter: waitForMachine}, nil
	}

	secret := &corev1.Secret{}
	if err := c.secrets.Get(ctx, types.NamespacedName{Namespace: c.namespace, Name: byon.SecretName(nodeClaim.Name)}, secret); err != nil {
		// Without these the machine can never be reached, and waiting will
		// not bring them back: say so and let Karpenter's registration
		// deadline return the machine.
		return reconcile.Result{}, fmt.Errorf("reading the machine's credentials, %w", err)
	}
	creds := &pki.Credentials{
		ClientCert: secret.Data[byon.SecretClientCert],
		ClientKey:  secret.Data[byon.SecretClientKey],
		ServerCA:   secret.Data[byon.SecretServerCA],
	}
	kubeconfig, err := creds.Kubeconfig(address)
	if err != nil {
		return reconcile.Result{}, err
	}

	if ready, reason := c.prober.Ready(ctx, kubeconfig); !ready {
		logger.Info("machine is not ready to join", "address", address, "reason", reason)
		return reconcile.Result{RequeueAfter: waitForMachine}, nil
	}

	// What Karpenter believes the machine can hold is what Liqo is told to
	// advertise, so the node Karpenter planned for is the node it gets.
	logger.Info("peering machine", "address", address)
	if err := c.peerer.Peer(ctx, kubeconfig, nodeClaim.Status.Allocatable); err != nil {
		return reconcile.Result{}, fmt.Errorf("peering, %w", err)
	}
	c.mu.Lock()
	c.peered[nodeClaim.Name] = c.now()
	c.mu.Unlock()
	logger.Info("peered; waiting for the virtual node")
	return reconcile.Result{RequeueAfter: waitForNode}, nil
}

// adopt ties the virtual node to its NodeClaim.
func (c *Controller) adopt(ctx context.Context, nodeClaim *v1.NodeClaim, node *corev1.Node) (reconcile.Result, error) {
	want := nodeClaim.Status.ProviderID
	if node.Labels[liqo.VirtualNodeLabel] != liqo.VirtualNodeValue {
		// A real node that happens to carry the NodeClaim's name. Stamping
		// it would hand Karpenter a node it would later drain and delete.
		return reconcile.Result{}, fmt.Errorf("node %s exists and is not a Liqo virtual node; refusing to adopt it", node.Name)
	}
	switch node.Spec.ProviderID {
	case want:
		// Done; Karpenter registers it from here.
		return reconcile.Result{}, nil
	case "":
	default:
		// A providerID can be set once and never changed.
		return reconcile.Result{}, fmt.Errorf("node %s already has provider id %q, not %q", node.Name, node.Spec.ProviderID, want)
	}

	// One patch, both fields. The providerID is the only thing Karpenter
	// matches a Node to a NodeClaim on. The unregistered taint keeps pods
	// off until Karpenter has copied the pool's labels and taints over, and
	// Karpenter removes it when that is done. Set together, there is no
	// moment where Karpenter can see the node without the taint.
	//
	// The taint list is sent WHOLE, under an optimistic lock. Node taints
	// have no merge key, so any patch naming the list replaces it: sending
	// only ours would delete Liqo's, and without the lock a taint Liqo added
	// between our read and our write would be lost the same way. A conflict
	// just means read again.
	stored := node.DeepCopy()
	node.Spec.ProviderID = want
	node.Spec.Taints = append(node.Spec.Taints, v1.UnregisteredNoExecuteTaint)
	if err := c.kubeClient.Patch(ctx, node, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})); err != nil {
		if apierrors.IsConflict(err) {
			return reconcile.Result{Requeue: true}, nil
		}
		return reconcile.Result{}, fmt.Errorf("stamping the virtual node, %w", err)
	}
	log.FromContext(ctx).Info("virtual node tied to its nodeclaim", "node", node.Name, "providerID", want)
	return reconcile.Result{}, nil
}

func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named("nodeclaim.join").
		For(&v1.NodeClaim{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: concurrency}).
		Complete(c)
}
