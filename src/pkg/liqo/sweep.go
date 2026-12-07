package liqo

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// TenantNamespacePrefix + machine name is the peering's namespace on the hub.
const TenantNamespacePrefix = "liqo-tenant-"

var (
	foreignCluster = schema.GroupVersionKind{Group: "core.liqo.io", Version: "v1beta1", Kind: "ForeignCluster"}
	resourceSlice  = schema.GroupVersionKind{Group: "authentication.liqo.io", Version: "v1beta1", Kind: "ResourceSlice"}
	virtualNode    = schema.GroupVersionKind{Group: "offloading.liqo.io", Version: "v1beta1", Kind: "VirtualNode"}
	namespaceMap   = schema.GroupVersionKind{Group: "offloading.liqo.io", Version: "v1beta1", Kind: "NamespaceMap"}
	renew          = schema.GroupVersionKind{Group: "authentication.liqo.io", Version: "v1beta1", Kind: "Renew"}
)

// Hub inspects and removes the hub's side of a peering.
type Hub struct {
	// Reader is uncached; a cached Secret read would watch all of them.
	Reader client.Reader
	Writer client.Client
}

func object(gvk schema.GroupVersionKind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

// gone covers not found and Liqo's CRDs not being installed.
func gone(err error) bool {
	return err == nil || apierrors.IsNotFound(err) || meta.IsNoMatchError(err)
}

// Peered reports whether the hub holds a peering for the machine.
func (h *Hub) Peered(ctx context.Context, machine string) (bool, error) {
	err := h.Reader.Get(ctx, types.NamespacedName{Name: machine}, object(foreignCluster, "", machine))
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return false, nil
	}
	return err == nil, err
}

// Sweep removes a peering's leftovers on the hub without the machine, and is
// idempotent. It runs after every unpeer, which leaves the tenant namespace.
//
// It must be complete: Liqo stops configuring offloading for every cluster
// when VirtualNode and NamespaceMap counts disagree, so one leftover breaks
// other machines (PodOffloadingBackOff). Objects whose crdreplicator
// finalizer needs the dead machine are unstuck explicitly.
func (h *Hub) Sweep(ctx context.Context, machine string) error {
	namespace := TenantNamespacePrefix + machine
	var errs []error
	note := func(what string, err error) {
		if !gone(err) {
			errs = append(errs, fmt.Errorf("%s, %w", what, err))
		}
	}

	// ResourceSlice first: it retracts the advertised capacity.
	note("deleting the resource slice", h.deleteAndUnstick(ctx, object(resourceSlice, namespace, machine)))

	// Then the VirtualNode, which owns the Node object and the NamespaceMap.
	note("deleting virtual nodes", h.each(ctx, virtualNode, namespace, func(u *unstructured.Unstructured) error {
		return h.Writer.Delete(ctx, u)
	}))

	// Explicitly: a stuck cascade would leave it counted.
	note("deleting namespace maps", h.each(ctx, namespaceMap, namespace, func(u *unstructured.Unstructured) error {
		return h.deleteAndUnstick(ctx, u)
	}))

	// The Node can outlive the namespace, and the virtual kubelet re-creates
	// it while peered. Only ever a Liqo virtual node.
	node := &corev1.Node{}
	if err := h.Reader.Get(ctx, types.NamespacedName{Name: machine}, node); err == nil {
		if node.Labels[VirtualNodeLabel] == VirtualNodeValue {
			note("deleting the virtual node's Node", h.Writer.Delete(ctx, node))
		}
	} else {
		note("reading the Node", err)
	}

	note("deleting the foreign cluster", h.Writer.Delete(ctx, object(foreignCluster, "", machine)))
	note("deleting the tenant namespace", h.Writer.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}))

	// Whatever still holds the namespace, Secrets included.
	secrets := &corev1.SecretList{}
	if err := h.Reader.List(ctx, secrets, client.InNamespace(namespace)); err != nil {
		note("listing tenant secrets", err)
	}
	for i := range secrets.Items {
		if len(secrets.Items[i].Finalizers) > 0 {
			note("releasing a tenant secret", h.unstick(ctx, &secrets.Items[i]))
		}
	}

	// Renews wait on a finalizer only the dead machine could lift.
	note("releasing identity renewals", h.each(ctx, renew, namespace, func(u *unstructured.Unstructured) error {
		if len(u.GetFinalizers()) == 0 {
			return nil
		}
		return h.unstick(ctx, u)
	}))

	if len(errs) > 0 {
		return fmt.Errorf("sweeping the hub after %s, %w", machine, errors.Join(errs...))
	}
	log.FromContext(ctx).V(1).Info("hub swept", "machine", machine)
	return nil
}

// Clean reports whether the ForeignCluster and tenant namespace are gone.
// Liqo can re-create things after a Sweep, so callers sweep until it is true.
func (h *Hub) Clean(ctx context.Context, machine string) (bool, error) {
	peered, err := h.Peered(ctx, machine)
	if err != nil || peered {
		return false, err
	}
	err = h.Reader.Get(ctx, types.NamespacedName{Name: TenantNamespacePrefix + machine}, &corev1.Namespace{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

func (h *Hub) each(ctx context.Context, gvk schema.GroupVersionKind, namespace string, do func(*unstructured.Unstructured) error) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := h.Reader.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return err
	}
	var errs []error
	for i := range list.Items {
		if err := do(&list.Items[i]); !gone(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// deleteAndUnstick deletes, then strips finalizers (in that order, so a failed
// delete never leaves an unprotected live object). Only Liqo's, which need the
// departing machine.
func (h *Hub) deleteAndUnstick(ctx context.Context, obj client.Object) error {
	if err := h.Writer.Delete(ctx, obj); !gone(err) {
		return err
	}
	return h.unstick(ctx, obj)
}

func (h *Hub) unstick(ctx context.Context, obj client.Object) error {
	err := h.Writer.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))
	if gone(err) {
		return nil
	}
	return err
}
