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

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/pki"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers"
)

// Peering is the hub's connection to a machine, as far as taking it apart
// needs to know.
type Peering interface {
	// Peered is whether the hub holds anything for the machine.
	Peered(ctx context.Context, machine string) (bool, error)
	// Reachable is whether the machine's k3s answers.
	Reachable(ctx context.Context, kubeconfig []byte) bool
	// Unpeer is the graceful teardown. It needs the machine and can take
	// minutes.
	Unpeer(ctx context.Context, kubeconfig []byte) error
	// Sweep removes what is left on the hub without the machine's help.
	Sweep(ctx context.Context, machine string) error
	// Clean reports whether nothing of the machine's peering is left.
	Clean(ctx context.Context, machine string) (bool, error)
}

// leakGrace is how old a machine with no NodeClaim must be before it is
// treated as leaked. Far longer than the moment between renting a machine and
// Karpenter recording it, which is the one innocent way to be in that state.
const leakGrace = 10 * time.Minute

// unpeering is one graceful unpeer in flight.
type unpeering struct {
	done chan struct{}
	err  error
}

// Delete takes a machine apart: unpeer, clean the hub, release the machine.
//
// Karpenter calls it only AFTER it has drained and removed the Node, and then
// every few seconds until it returns NodeClaimNotFound. So it never blocks:
// the unpeer, which can take minutes, runs in the background and each call
// just checks on it. It reports "gone" only once the provider itself says the
// machine no longer exists.
//
// The order is fixed by who needs whom. Unpeer needs the machine alive. The
// hub cleanup after it strips finalizers that would otherwise wait forever
// for a machine that is about to stop existing. Only then is the machine
// released.
func (c *CloudProvider) Delete(ctx context.Context, nodeClaim *v1.NodeClaim) error {
	name := nodeClaim.Name
	logger := log.FromContext(ctx)

	_, renter, inst, err := c.machine(ctx, nodeClaim.Status.ProviderID)
	if cloudprovider.IsNodeClaimNotFoundError(err) {
		// Gone, by this path or any other. The hub may still hold its
		// peering, and this is the last call Karpenter will make for it.
		if c.peering != nil {
			if sweepErr := c.peering.Sweep(ctx, name); sweepErr != nil {
				return sweepErr
			}
			// The machine is gone, so nothing bills while this repeats.
			// Reporting "gone" now would drop the NodeClaim, and with it
			// the last thing that would ever sweep again.
			clean, cleanErr := c.peering.Clean(ctx, name)
			if cleanErr != nil {
				return cleanErr
			}
			if !clean {
				return fmt.Errorf("machine %s is gone, but its peering is still being removed from the hub", name)
			}
		}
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
			// Not fatal: the sweep below does the hub's half without the
			// machine, which is all that can be done.
			logger.Info("graceful unpeer failed; cleaning the hub directly", "error", state.err.Error())
		}
		// ALWAYS, and now, while the machine may still answer: the next
		// statement releases it.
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

// gracefulUnpeerPossible returns the machine's kubeconfig when `liqoctl
// unpeer` has something to undo and a machine to talk to, and otherwise why
// not. Credentials exist for machines that never came up, and unpeering one
// of those burns the whole timeout discovering there was nothing to undo.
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

func (c *CloudProvider) forgetFailed(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.failed, id)
}

// startUnpeering runs the unpeer in the background. Its state is in memory
// only: after a restart the next Delete starts it again, and an unpeer of
// something already unpeered has nothing to do.
func (c *CloudProvider) startUnpeering(ctx context.Context, name string, kubeconfig []byte) {
	state := &unpeering{done: make(chan struct{})}
	c.mu.Lock()
	c.unpeerings[name] = state
	c.mu.Unlock()
	// The caller's context ends when this Delete call returns.
	background := context.WithoutCancel(ctx)
	go func() {
		defer close(state.done)
		state.err = c.peering.Unpeer(background, kubeconfig)
	}()
}

// ReapLeaked releases machines the provider still has that no NodeClaim
// accounts for. Karpenter has nothing for this: it removes NodeClaims whose
// machine vanished, never the reverse, and a machine nobody tracks bills
// until someone notices.
//
// Three things keep it from deleting a machine that is wanted. Only machines
// carrying this cluster's tag are ever listed. A machine is matched to a
// NodeClaim by provider id OR by name, because Karpenter records the id a
// moment after the machine is rented. And it must be older than leakGrace.
func (c *CloudProvider) ReapLeaked(ctx context.Context) error {
	names, err := c.accounts.Names(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, account := range names {
		r, err := c.accounts.Get(ctx, account)
		if err != nil {
			// Its own status says why, and there is nothing to do here
			// until it is fixed. Failing would only retry in a tight loop.
			log.FromContext(ctx).V(1).Info("account cannot be used; not checking it for leaked machines", "account", account, "reason", err.Error())
			continue
		}
		// One account failing must not stop the others being checked.
		if err := c.reapLeaked(ctx, account, r); err != nil {
			errs = append(errs, fmt.Errorf("account %s: %w", account, err))
		}
	}
	return errors.Join(errs...)
}

func (c *CloudProvider) reapLeaked(ctx context.Context, account string, r providers.Provider) error {
	// The provider first. If it cannot be listed there is nothing to do,
	// and nothing is concluded from what was not seen.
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
