package nodeclass

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/awslabs/operatorpkg/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
)

type verdict struct{ err error }

func (v verdict) Validate(context.Context, *v1alpha1.ExternalNodeClass) error { return v.err }

func reconcileOnce(t *testing.T, validator Validator) *v1alpha1.ExternalNodeClass {
	t.Helper()
	ctx := context.Background()
	nodeClass := &v1alpha1.ExternalNodeClass{ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "ewr"}}}}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).
		WithObjects(nodeClass).WithStatusSubresource(nodeClass).Build()

	key := types.NamespacedName{Name: "default"}
	if _, err := NewController(kubeClient, validator).Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	got := &v1alpha1.ExternalNodeClass{}
	if err := kubeClient.Get(ctx, client.ObjectKey{Name: "default"}, got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestValidNodeClassBecomesReady(t *testing.T) {
	got := reconcileOnce(t, verdict{})
	// Ready, not just Validated: Ready is the condition Karpenter gates
	// launches on, and it is derived, so assert the derivation happened.
	if !got.StatusConditions().Get(status.ConditionReady).IsTrue() {
		t.Errorf("Ready = %+v, want True", got.StatusConditions().Get(status.ConditionReady))
	}
}

func TestInvalidNodeClassIsNotReadyAndSaysWhy(t *testing.T) {
	got := reconcileOnce(t, verdict{errors.New(`spec.vultr.region "mars": Vultr sells no plan there`)})
	ready := got.StatusConditions().Get(status.ConditionReady)
	if !ready.IsFalse() {
		t.Fatalf("Ready = %+v, want False", ready)
	}
	// The message is the only thing telling anyone what to fix.
	validated := got.StatusConditions().Get(v1alpha1.ConditionValidated)
	if !strings.Contains(validated.Message, "mars") {
		t.Errorf("message %q lost the provider's explanation", validated.Message)
	}
}

func TestMissingNodeClassIsNotAnError(t *testing.T) {
	kubeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "gone"}}
	if _, err := NewController(kubeClient, verdict{}).Reconcile(context.Background(), req); err != nil {
		t.Errorf("err = %v, want nil", err)
	}
}
