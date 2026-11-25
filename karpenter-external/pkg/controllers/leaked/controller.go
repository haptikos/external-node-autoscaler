// Package leaked releases machines the provider is still billing for that
// nothing in the cluster tracks. The decision is the provider's
// (cloudprovider.ReapLeaked); this only runs it on a timer.
package leaked

import (
	"context"
	"time"

	"github.com/awslabs/operatorpkg/reconciler"
	"github.com/awslabs/operatorpkg/singleton"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// Often enough that a leaked machine costs minutes, not hours; rare enough
// that listing the account is not a load on the provider's API.
const interval = 5 * time.Minute

type Reaper interface {
	ReapLeaked(context.Context) error
}

type Controller struct {
	reaper Reaper
}

func NewController(reaper Reaper) *Controller {
	return &Controller{reaper: reaper}
}

func (c *Controller) Reconcile(ctx context.Context) (reconciler.Result, error) {
	if err := c.reaper.ReapLeaked(ctx); err != nil {
		return reconciler.Result{}, err
	}
	return reconciler.Result{RequeueAfter: interval}, nil
}

func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named("machine.leaked").
		WatchesRawSource(singleton.Source()).
		Complete(singleton.AsReconciler(c))
}
