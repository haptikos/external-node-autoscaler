// Package account keeps ProviderAccount.status honest and keeps an account
// from being deleted while machines are still rented from it.
//
// A bad key shows here, on the account, before any NodeClass uses it; a
// NodeClass naming an account that is not usable reports that in turn.
package account

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/accounts"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
)

// An account that failed is looked at again soon: the usual fix is to a
// Secret, which changes nothing on this object. One that passed is
// re-checked now and then, since a key can be revoked.
const (
	retryInvalid = time.Minute
	recheckValid = 10 * time.Minute
	retryDelete  = 30 * time.Second
)

// Source is the accounts, plus a way to make the next read a fresh one.
type Source interface {
	accounts.Source
	Refresh()
}

type Controller struct {
	kubeClient client.Client
	accounts   Source
}

func NewController(kubeClient client.Client, source Source) *Controller {
	return &Controller{kubeClient: kubeClient, accounts: source}
}

// check is whether the account can be used, proven by the one authenticated
// call every provider has: listing this cluster's machines. It returns how
// many there are.
func (c *Controller) check(ctx context.Context, name string) (int, error) {
	provider, err := c.accounts.Get(ctx, name)
	if err != nil {
		return 0, err
	}
	machines, err := provider.List(ctx)
	return len(machines), err
}

func (c *Controller) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	account := &v1alpha1.ProviderAccount{}
	if err := c.kubeClient.Get(ctx, req.NamespacedName, account); err != nil {
		c.accounts.Refresh()
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	// This runs because the object changed, or to look again.
	c.accounts.Refresh()

	if !account.DeletionTimestamp.IsZero() {
		return c.finalize(ctx, account)
	}
	if controllerutil.AddFinalizer(account, v1alpha1.AccountFinalizer) {
		if err := c.kubeClient.Update(ctx, account); err != nil {
			return reconcile.Result{}, client.IgnoreNotFound(err)
		}
	}

	stored := account.DeepCopy()
	requeue := recheckValid
	if _, err := c.check(ctx, account.Name); err != nil {
		// The error text is the only thing telling anyone what to fix.
		account.StatusConditions().SetFalse(v1alpha1.ConditionCredentialsValid, "Unusable", err.Error())
		requeue = retryInvalid
	} else {
		account.StatusConditions().SetTrue(v1alpha1.ConditionCredentialsValid)
	}
	return reconcile.Result{RequeueAfter: requeue}, c.patchStatus(ctx, stored, account)
}

// finalize lets the account go once nothing is rented from it. If that
// cannot be established (the key no longer works), it stays, and says why:
// removing the finalizer by hand is then a decision to stop tracking
// whatever is still running there.
func (c *Controller) finalize(ctx context.Context, account *v1alpha1.ProviderAccount) (reconcile.Result, error) {
	if !controllerutil.ContainsFinalizer(account, v1alpha1.AccountFinalizer) {
		return reconcile.Result{}, nil
	}
	stored := account.DeepCopy()
	machines, err := c.check(ctx, account.Name)
	switch {
	case err != nil:
		account.StatusConditions().SetFalse(v1alpha1.ConditionCredentialsValid, "DeletionBlocked",
			fmt.Sprintf("cannot tell whether machines are still rented from this account: %v", err))
	case machines > 0:
		account.StatusConditions().SetFalse(v1alpha1.ConditionCredentialsValid, "DeletionBlocked",
			fmt.Sprintf("%d machine(s) of this cluster are still rented from this account; delete their NodeClaims or NodePools first", machines))
	default:
		controllerutil.RemoveFinalizer(account, v1alpha1.AccountFinalizer)
		return reconcile.Result{}, client.IgnoreNotFound(c.kubeClient.Update(ctx, account))
	}
	return reconcile.Result{RequeueAfter: retryDelete}, c.patchStatus(ctx, stored, account)
}

func (c *Controller) patchStatus(ctx context.Context, stored, account *v1alpha1.ProviderAccount) error {
	if equality.Semantic.DeepEqual(stored, account) {
		return nil
	}
	return client.IgnoreNotFound(c.kubeClient.Status().Patch(ctx, account, client.MergeFrom(stored)))
}

func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named("provideraccount.status").
		For(&v1alpha1.ProviderAccount{}).
		Complete(c)
}
