package account

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/awslabs/operatorpkg/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers"
)

var ctx = context.Background()

// source is one account: usable or not, with some machines rented.
type source struct {
	getErr, listErr error
	machines        int
}

// rented is that account's provider, of which only List is ever called.
type rented struct {
	providers.Provider
	s *source
}

func (r rented) List(context.Context) ([]*providers.Machine, error) {
	return make([]*providers.Machine, r.s.machines), r.s.listErr
}

func (s *source) Get(context.Context, string) (providers.Provider, error) {
	return rented{s: s}, s.getErr
}
func (s *source) Names(context.Context) ([]string, error) { return []string{"main"}, nil }
func (s *source) Refresh()                                {}

func run(t *testing.T, s *source) (client.Client, *v1alpha1.ProviderAccount, reconcile.Result) {
	t.Helper()
	account := &v1alpha1.ProviderAccount{ObjectMeta: metav1.ObjectMeta{Name: "main"},
		Spec: v1alpha1.ProviderAccountSpec{Type: v1alpha1.TypeVultr, CredentialsSecret: "main-key"}}
	kube := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(account).WithStatusSubresource(account).Build()
	return again(t, kube, s)
}

func again(t *testing.T, kube client.Client, s *source) (client.Client, *v1alpha1.ProviderAccount, reconcile.Result) {
	t.Helper()
	result, err := NewController(kube, s).Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "main"}})
	if err != nil {
		t.Fatal(err)
	}
	got := &v1alpha1.ProviderAccount{}
	if err := kube.Get(ctx, types.NamespacedName{Name: "main"}, got); err != nil {
		if apierrors.IsNotFound(err) {
			return kube, nil, result
		}
		t.Fatal(err)
	}
	return kube, got, result
}

func TestAnAccountWhoseKeyWorksIsReady(t *testing.T) {
	_, got, result := run(t, &source{})
	if !got.StatusConditions().Get(status.ConditionReady).IsTrue() {
		t.Errorf("conditions = %+v", got.Status.Conditions)
	}
	if result.RequeueAfter != recheckValid {
		t.Errorf("requeue = %v; a revoked key would never be noticed", result.RequeueAfter)
	}
}

func TestAnAccountThatCannotBeUsedSaysWhy(t *testing.T) {
	for name, s := range map[string]*source{
		"no secret":    {getErr: errors.New("there is no Secret main-key in namespace karpenter-external")},
		"key rejected": {listErr: errors.New("HTTP 401: Invalid API token")},
	} {
		_, got, result := run(t, s)
		ready := got.StatusConditions().Get(status.ConditionReady)
		want := "main-key"
		if s.listErr != nil {
			want = "401"
		}
		if ready.IsTrue() || !strings.Contains(got.StatusConditions().Get(v1alpha1.ConditionCredentialsValid).Message, want) {
			t.Errorf("%s: conditions = %+v", name, got.Status.Conditions)
		}
		if result.RequeueAfter != retryInvalid {
			t.Errorf("%s: requeue = %v; fixing the Secret changes nothing on this object", name, result.RequeueAfter)
		}
	}
}

// Without the account there is no way left to release its machines.
func TestAnAccountIsKeptUntilNothingIsRentedFromIt(t *testing.T) {
	s := &source{machines: 2}
	kube, got, _ := run(t, s)
	if len(got.Finalizers) != 1 {
		t.Fatalf("finalizers = %v", got.Finalizers)
	}
	if err := kube.Delete(ctx, got); err != nil {
		t.Fatal(err)
	}
	_, got, result := again(t, kube, s)
	if got == nil {
		t.Fatal("deleted with 2 machines still rented")
	}
	if message := got.StatusConditions().Get(v1alpha1.ConditionCredentialsValid).Message; !strings.Contains(message, "2 machine(s)") {
		t.Errorf("message = %q", message)
	}
	if result.RequeueAfter != retryDelete {
		t.Errorf("requeue = %v", result.RequeueAfter)
	}

	// Not knowing is not the same as none.
	s.machines, s.listErr = 0, errors.New("HTTP 401")
	if _, got, _ = again(t, kube, s); got == nil {
		t.Fatal("deleted while the provider could not be asked")
	}

	s.listErr = nil
	if _, got, _ = again(t, kube, s); got != nil {
		t.Errorf("still there with nothing rented: %+v", got.Status.Conditions)
	}
}
