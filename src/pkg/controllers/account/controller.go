// Package account reports ProviderAccount status and blocks deleting an
// account while machines are rented from it.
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

	"github.com/haptikos/external-node-autoscaler/src/pkg/accounts"
	"github.com/haptikos/external-node-autoscaler/src/pkg/apis/v1alpha1"
)

// Failed accounts are rechecked soon (the fix is usually to the Secret);
// healthy ones now and then, since keys get revoked.
const (
	retryInvalid = time.Minute
	recheckValid = 10 * time.Minute
	retryDelete  = 30 * time.Second
)

// Source is the accounts, plus forcing a fresh read.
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

// check lists the account's machines, proving it usable, and returns the
// count.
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
		account.StatusConditions().SetFalse(v1alpha1.ConditionCredentialsValid, "Unusable", err.Error())
		requeue = retryInvalid
	} else {
		account.StatusConditions().SetTrue(v1alpha1.ConditionCredentialsValid)
	}
	return reconcile.Result{RequeueAfter: requeue}, c.patchStatus(ctx, stored, account)
}

// finalize releases the account once nothing is rented from it. If that
// cannot be checked, it stays and says why.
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
