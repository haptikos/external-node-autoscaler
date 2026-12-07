// Package join peers a rented machine through Liqo and writes the NodeClaim's
// providerID onto the resulting virtual node, after which Karpenter registers
// it. Every step is idempotent.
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

	"github.com/haptikos/external-node-autoscaler/src/pkg/apis/v1alpha1"
	byon "github.com/haptikos/external-node-autoscaler/src/pkg/cloudprovider"
	"github.com/haptikos/external-node-autoscaler/src/pkg/liqo"
	"github.com/haptikos/external-node-autoscaler/src/pkg/pki"
)

const (
	// Recheck interval for a machine still booting.
	waitForMachine = 15 * time.Second
	// Recheck interval after asking Liqo for a virtual node.
	waitForNode = 5 * time.Second

	// How long a successful peering has to produce the virtual node before
	// peering again.
	nodeGrace = 2 * time.Minute

	// Machines joining at once; each peering blocks a worker.
	concurrency = 10
)

// Machines says where a rented machine can be reached.
type Machines interface {
	// Address is empty until the provider assigns one.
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
	// secrets reads uncached; a cached Get would watch every Secret.
	secrets   client.Reader
	namespace string
	machines  Machines
	prober    Prober
	peerer    Peerer

	// peered is when each NodeClaim last peered; in memory only, re-peering
	// after a restart is harmless.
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
	// Only ours, rented, unregistered and not deleting.
	if nodeClaim.Spec.NodeClassRef == nil || nodeClaim.Spec.NodeClassRef.Group != v1alpha1.Group ||
		!nodeClaim.DeletionTimestamp.IsZero() ||
		nodeClaim.Status.ProviderID == "" ||
		nodeClaim.StatusConditions().Get(v1.ConditionTypeRegistered).IsTrue() {
		return reconcile.Result{}, nil
	}

	// The virtual node shares the NodeClaim's name; it exists once peered.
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
		// Replace it now rather than at the registration deadline.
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
		// Unreachable for good; the registration deadline will return it.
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

	// Advertise exactly what Karpenter planned for.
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
		// A real node with the same name: never hand it to Karpenter.
		return reconcile.Result{}, fmt.Errorf("node %s exists and is not a Liqo virtual node; refusing to adopt it", node.Name)
	}
	switch node.Spec.ProviderID {
	case want:
		return reconcile.Result{}, nil
	case "":
	default:
		// providerID is immutable.
		return reconcile.Result{}, fmt.Errorf("node %s already has provider id %q, not %q", node.Name, node.Spec.ProviderID, want)
	}

	// providerID and the unregistered taint in one patch, so Karpenter never
	// sees the node untainted. Taints have no merge key, so the whole list is
	// sent under an optimistic lock to keep Liqo's.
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
