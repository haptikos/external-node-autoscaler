package liqo

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	machine = "cpu-dryrun-abc12"
	tenant  = "liqo-tenant-cpu-dryrun-abc12"
	// What Liqo's crdreplicator puts on the objects it mirrors. It clears
	// them only by talking to the machine.
	stuck = "crdreplicator.liqo.io/resource"
)

func liqoObject(gvk schema.GroupVersionKind, namespace, name string, finalizers ...string) *unstructured.Unstructured {
	u := object(gvk, namespace, name)
	u.SetFinalizers(finalizers)
	return u
}

func peeringLeftovers() []client.Object {
	return []client.Object{
		liqoObject(foreignCluster, "", machine),
		liqoObject(resourceSlice, tenant, machine, stuck),
		liqoObject(virtualNode, tenant, machine),
		liqoObject(namespaceMap, tenant, "map-1", stuck),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenant}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: tenant, Name: "kubeconfig-controlplane", Finalizers: []string{stuck}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: tenant, Name: "plain"}},
		// Liqo's virtual kubelet re-creates this after Karpenter deletes it.
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: machine, Labels: map[string]string{VirtualNodeLabel: VirtualNodeValue}}},
		// Another machine's peering, which must come through untouched.
		liqoObject(foreignCluster, "", "other"),
		liqoObject(namespaceMap, "liqo-tenant-other", "map-1", stuck),
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "other", Labels: map[string]string{VirtualNodeLabel: VirtualNodeValue}}},
	}
}

func hub(objects ...client.Object) (*Hub, client.Client) {
	kube := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objects...).Build()
	return &Hub{Reader: kube, Writer: kube}, kube
}

func exists(t *testing.T, kube client.Client, obj client.Object) bool {
	t.Helper()
	err := kube.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestSweepRemovesEverythingAPeeringLeftIncludingWhatIsStuck(t *testing.T) {
	h, kube := hub(peeringLeftovers()...)
	if err := h.Sweep(context.Background(), machine); err != nil {
		t.Fatal(err)
	}
	for what, obj := range map[string]client.Object{
		"foreign cluster": object(foreignCluster, "", machine),
		// These two carry a finalizer nothing will ever clear once the
		// machine is gone. Left behind, the NamespaceMap is still counted
		// and offloading stops for EVERY cluster.
		"resource slice": object(resourceSlice, tenant, machine),
		"namespace map":  object(namespaceMap, tenant, "map-1"),
		"virtual node":   object(virtualNode, tenant, machine),
		"node":           &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: machine}},
	} {
		if exists(t, kube, obj) {
			t.Errorf("the %s is still there", what)
		}
	}
	// One held Secret keeps the namespace Terminating, and its name taken.
	held := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: tenant, Name: "kubeconfig-controlplane"}}
	if exists(t, kube, held) && len(held.Finalizers) != 0 {
		t.Errorf("a tenant secret still carries %v", held.Finalizers)
	}
}

func TestSweepLeavesOtherMachinesAlone(t *testing.T) {
	h, kube := hub(peeringLeftovers()...)
	if err := h.Sweep(context.Background(), machine); err != nil {
		t.Fatal(err)
	}
	other := object(namespaceMap, "liqo-tenant-other", "map-1")
	if !exists(t, kube, other) || len(other.GetFinalizers()) != 1 || !other.GetDeletionTimestamp().IsZero() {
		t.Error("another machine's namespace map was touched")
	}
	for what, obj := range map[string]client.Object{
		"foreign cluster": object(foreignCluster, "", "other"),
		"node":            &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "other"}},
	} {
		if !exists(t, kube, obj) {
			t.Errorf("another machine's %s was deleted", what)
		}
	}
}

// It runs after every teardown and for machines that never peered.
func TestSweepWithNothingLeftIsNotAnError(t *testing.T) {
	h, _ := hub()
	for i := 0; i < 2; i++ {
		if err := h.Sweep(context.Background(), machine); err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
	}
}

// A real node that happens to share the machine's name is not ours.
func TestSweepNeverDeletesANodeThatIsNotALiqoVirtualNode(t *testing.T) {
	real := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: machine, Labels: map[string]string{"kubernetes.io/hostname": machine}}}
	h, kube := hub(real)
	if err := h.Sweep(context.Background(), machine); err != nil {
		t.Fatal(err)
	}
	if !exists(t, kube, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: machine}}) {
		t.Error("a real node was deleted")
	}
}

// The leftovers of a machine deleted at the provider, as found on the hub.
func TestSweepReleasesAStuckIdentityRenewal(t *testing.T) {
	stuck := liqoObject(renew, TenantNamespacePrefix+machine, "controlplane-"+machine, "crdreplicator.liqo.io/resource")
	h, kube := hub(stuck)
	if err := h.Sweep(context.Background(), machine); err != nil {
		t.Fatal(err)
	}
	got := liqoObject(renew, TenantNamespacePrefix+machine, "controlplane-"+machine)
	if err := kube.Get(context.Background(), client.ObjectKeyFromObject(got), got); err != nil {
		t.Fatal(err)
	}
	if len(got.GetFinalizers()) != 0 {
		t.Errorf("finalizers = %v, want none", got.GetFinalizers())
	}
}

func TestCleanMeansNoForeignClusterAndNoTenantNamespace(t *testing.T) {
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: TenantNamespacePrefix + machine}}
	for name, tc := range map[string]struct {
		objects []client.Object
		want    bool
	}{
		"nothing left":         {nil, true},
		"foreign cluster left": {[]client.Object{liqoObject(foreignCluster, "", machine)}, false},
		"namespace left":       {[]client.Object{namespace}, false},
	} {
		h, _ := hub(tc.objects...)
		if got, err := h.Clean(context.Background(), machine); err != nil || got != tc.want {
			t.Errorf("%s: clean = %v, err = %v", name, got, err)
		}
	}
}

func TestPeered(t *testing.T) {
	h, _ := hub(liqoObject(foreignCluster, "", machine))
	if peered, err := h.Peered(context.Background(), machine); err != nil || !peered {
		t.Errorf("peered = %v, err = %v", peered, err)
	}
	if peered, err := h.Peered(context.Background(), "never-joined"); err != nil || peered {
		t.Errorf("peered = %v, err = %v", peered, err)
	}
}
