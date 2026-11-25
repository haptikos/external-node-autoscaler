// Package nodeclass keeps ExternalNodeClass.status honest. Karpenter will not
// launch from a NodePool until its NodeClass reports Ready, so this is where
// a bad NodeClass is caught: as a condition with a message on the object,
// before anything is rented, rather than as a failed launch afterwards.
package nodeclass

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
)

// Validator answers what only a provider can: are there credentials, does the
// region exist, does the image resolve.
type Validator interface {
	Validate(context.Context, *v1alpha1.ExternalNodeClass) error
}

// A NodeClass that failed is looked at again soon, because the usual causes
// (a missing API key, an unreachable API) get fixed without the object
// changing. One that passed is re-checked now and then, since a region or an
// image can stop existing.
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
		// The error text is the only thing telling anyone what to fix.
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
