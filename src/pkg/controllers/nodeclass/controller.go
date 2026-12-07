// Package nodeclass sets ExternalNodeClass Ready, which Karpenter requires
// before launching, so a bad class shows before anything is rented.
package nodeclass

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/haptikos/external-node-autoscaler/src/pkg/apis/v1alpha1"
)

// Validator checks credentials, region and image with the provider.
type Validator interface {
	Validate(context.Context, *v1alpha1.ExternalNodeClass) error
}

// Failed classes are rechecked soon (fixes happen elsewhere); healthy ones
// now and then.
const (
	retryInvalid = time.Minute
	recheckValid = 30 * time.Minute
)

type Controller struct {
	kubeClient client.Client
	validator  Validator
}

func NewController(kubeClient client.Client, validator Validator) *Controller {
	return &Controller{kubeClient: kubeClient, validator: validator}
}

func (c *Controller) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	nodeClass := &v1alpha1.ExternalNodeClass{}
	if err := c.kubeClient.Get(ctx, req.NamespacedName, nodeClass); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	stored := nodeClass.DeepCopy()

	requeue := recheckValid
	if err := c.validator.Validate(ctx, nodeClass); err != nil {
		nodeClass.StatusConditions().SetFalse(v1alpha1.ConditionValidated, "Invalid", err.Error())
		requeue = retryInvalid
	} else {
		nodeClass.StatusConditions().SetTrue(v1alpha1.ConditionValidated)
	}

	if !equality.Semantic.DeepEqual(stored, nodeClass) {
		if err := c.kubeClient.Status().Patch(ctx, nodeClass, client.MergeFrom(stored)); err != nil {
			return reconcile.Result{}, client.IgnoreNotFound(err)
		}
	}
	return reconcile.Result{RequeueAfter: requeue}, nil
}

func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named("nodeclass.status").
		For(&v1alpha1.ExternalNodeClass{}).
		Complete(c)
}
