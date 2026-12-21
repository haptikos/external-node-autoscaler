package cloudprovider

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/haptikos/external-node-autoscaler/src/pkg/pki"
	"github.com/haptikos/external-node-autoscaler/src/pkg/providers"
)

// Peering is the hub side of a machine's Liqo peering, for teardown.
type Peering interface {
	// Peered is whether the hub holds anything for the machine.
	Peered(ctx context.Context, machine string) (bool, error)
	// Reachable is whether the machine's k3s answers.
	Reachable(ctx context.Context, kubeconfig []byte) bool
	// Unpeer is the graceful teardown; needs the machine, can take minutes.
	Unpeer(ctx context.Context, kubeconfig []byte) error
	// Sweep removes what is left on the hub without the machine's help.
	Sweep(ctx context.Context, machine string) error
	// Clean reports whether nothing of the machine's peering is left.
	Clean(ctx context.Context, machine string) (bool, error)
}

// leakGrace is how old a machine with no NodeClaim must be to count as
// leaked; well above the gap between renting and Karpenter recording it.
const leakGrace = 10 * time.Minute

// DefaultHubCleanupErrorAfter is Config.HubCleanupErrorAfter unless set. Seen
// live, a cleanup takes about 5 seconds.
const DefaultHubCleanupErrorAfter = 2 * time.Minute

// unpeering is one graceful unpeer in flight.
type unpeering struct {
	done chan struct{}
	err  error
}

// Delete unpeers, cleans the hub, then releases the machine, in that order:
// unpeer needs the machine alive, and the hub cleanup strips finalizers that
// would wait on it forever. Karpenter calls it repeatedly until it returns
// NodeClaimNotFound, so the slow unpeer runs in the background.
func (c *CloudProvider) Delete(ctx context.Context, nodeClaim *v1.NodeClaim) error {
	name := nodeClaim.Name
	logger := log.FromContext(ctx)

	_, renter, inst, err := c.machine(ctx, nodeClaim.Status.ProviderID)
	if cloudprovider.IsNodeClaimNotFoundError(err) {
		// Last call for this NodeClaim: make sure the hub is clean.
		if c.peering != nil {
			if sweepErr := c.peering.Sweep(ctx, name); sweepErr != nil {
				return sweepErr
			}
			// Keep the NodeClaim until the sweep is done; nothing bills now.
			clean, cleanErr := c.peering.Clean(ctx, name)
			if cleanErr != nil {
				return cleanErr
			}
			if !clean {
				// Usually seconds: Liqo's own finalizers. Waiting is not an
				// error (nil makes Karpenter look again in 5s, quietly) until
				// it has gone on long enough to need a person.
				waited := c.sweepingFor(name)
				if waited < c.cfg.HubCleanupErrorAfter {
					logger.V(1).Info("machine released; waiting for its peering to leave the hub", "waited", waited.Round(time.Second).String())
					return nil
				}
				return fmt.Errorf("machine %s is gone, but its peering has not left the hub after %s; kubectl get foreignclusters and the liqo-tenant-%s namespace show what holds it",
					name, waited.Round(time.Second), name)
			}
		}
		c.forgetSweeping(name)
		c.forgetUnpeering(name)
		c.forgetFailed(nodeClaim.Status.ProviderID)
		return err
	}
	if err != nil {
		return err
	}

	if c.peering != nil {
		switch state := c.unpeeringFor(name); {
		case state == nil:
			if kubeconfig, why := c.gracefulUnpeerPossible(ctx, name, inst); kubeconfig != nil {
				logger.Info("unpeering machine", "id", inst.ID)
				c.startUnpeering(ctx, name, kubeconfig)
				return nil
			} else {
				logger.Info("skipping graceful unpeer; cleaning the hub directly", "reason", why)
			}
		case !state.finished():
			return nil
		case state.err != nil:
			// The sweep below cleans the hub without the machine.
			logger.Info("graceful unpeer failed; cleaning the hub directly", "error", state.err.Error())
		}
		// Always, before the machine is released.
		if err := c.peering.Sweep(ctx, name); err != nil {
			return err
		}
	}

	if err := renter.Delete(ctx, inst.ID); err != nil {
		return fmt.Errorf("releasing %s, %w", nodeClaim.Status.ProviderID, err)
	}
	logger.Info("released machine", "id", inst.ID)
	return nil
}

// gracefulUnpeerPossible returns the machine's kubeconfig if it was peered and
// answers, otherwise why not (unpeering a machine that never came up only
// burns the timeout).
func (c *CloudProvider) gracefulUnpeerPossible(ctx context.Context, name string, inst *providers.Machine) ([]byte, string) {
	peered, err := c.peering.Peered(ctx, name)
	if err != nil {
		return nil, fmt.Sprintf("could not tell whether it was peered: %v", err)
	}
	if !peered {
		return nil, "never peered"
	}
	if inst.IP == "" {
		return nil, "the machine has no address"
	}
	secret := &corev1.Secret{}
	if err := c.secrets.Get(ctx, types.NamespacedName{Namespace: c.cfg.Namespace, Name: SecretName(name)}, secret); err != nil {
		return nil, fmt.Sprintf("no credentials for the machine: %v", err)
	}
	creds := &pki.Credentials{ClientCert: secret.Data[SecretClientCert], ClientKey: secret.Data[SecretClientKey], ServerCA: secret.Data[SecretServerCA]}
	kubeconfig, err := creds.Kubeconfig(inst.IP)
	if err != nil {
		return nil, err.Error()
	}
	if !c.peering.Reachable(ctx, kubeconfig) {
		return nil, "the machine does not answer"
	}
	return kubeconfig, ""
}

func (u *unpeering) finished() bool {
	select {
	case <-u.done:
		return true
	default:
		return false
	}
}

func (c *CloudProvider) unpeeringFor(name string) *unpeering {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.unpeerings[name]
}

func (c *CloudProvider) forgetUnpeering(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.unpeerings, name)
}

// sweepingFor is how long the machine's hub cleanup has been unfinished,
// starting the clock on the first call. In memory: a restart starts it over.
func (c *CloudProvider) sweepingFor(name string) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	since, ok := c.sweeping[name]
	if !ok {
		since = c.now()
		c.sweeping[name] = since
	}
	return c.now().Sub(since)
}

func (c *CloudProvider) forgetSweeping(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.sweeping, name)
}

func (c *CloudProvider) forgetFailed(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.failed, id)
}

// startUnpeering runs the unpeer in the background. State is in memory only;
// after a restart the next Delete simply starts it again.
func (c *CloudProvider) startUnpeering(ctx context.Context, name string, kubeconfig []byte) {
	state := &unpeering{done: make(chan struct{})}
	c.mu.Lock()
	c.unpeerings[name] = state
	c.mu.Unlock()
	background := context.WithoutCancel(ctx)
	go func() {
		defer close(state.done)
		state.err = c.peering.Unpeer(background, kubeconfig)
	}()
}

// ReapLeaked releases this cluster's machines that no NodeClaim accounts for
// (Karpenter only handles the reverse). A machine is matched by provider id
// or by name, since the id is recorded after renting, and must be older than
// leakGrace.
func (c *CloudProvider) ReapLeaked(ctx context.Context) error {
	names, err := c.accounts.Names(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, account := range names {
		r, err := c.accounts.Get(ctx, account)
		if err != nil {
			// Its status says why; failing here would only hot-loop.
			log.FromContext(ctx).V(1).Info("account cannot be used; not checking it for leaked machines", "account", account, "reason", err.Error())
			continue
		}
		if err := c.reapLeaked(ctx, account, r); err != nil {
			errs = append(errs, fmt.Errorf("account %s: %w", account, err))
		}
	}
	return errors.Join(errs...)
}

func (c *CloudProvider) reapLeaked(ctx context.Context, account string, r providers.Provider) error {
	// Conclude nothing if the provider cannot be listed.
	machines, err := r.List(ctx)
	if err != nil {
		return err
	}
	nodeClaims := &v1.NodeClaimList{}
	if err := c.kubeClient.List(ctx, nodeClaims); err != nil {
		return err
	}
	known := map[string]bool{}
	for i := range nodeClaims.Items {
		known[nodeClaims.Items[i].Name] = true
		known[nodeClaims.Items[i].Status.ProviderID] = true
	}

	for _, m := range machines {
		if known[m.Name] || known[providerID(account, m.ID)] {
			continue
		}
		if age := c.now().Sub(m.Created); age < leakGrace {
			continue
		}
		logger := log.FromContext(ctx).WithValues("account", account, "machine", m.Name, "id", m.ID)
		logger.Info("machine has no nodeclaim; releasing it", "age", c.now().Sub(m.Created).Round(time.Second).String())
		if c.peering != nil {
			if err := c.peering.Sweep(ctx, m.Name); err != nil {
				logger.Error(err, "cleaning the hub for a leaked machine")
			}
		}
		if err := r.Delete(ctx, m.ID); err != nil {
			logger.Error(err, "releasing a leaked machine")
		}
	}
	return nil
}
