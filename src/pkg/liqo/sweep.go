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

// TenantNamespacePrefix + the machine's name is where everything one peering
// runs ON THE HUB lives. Liqo derives it from the machine's cluster id.
const TenantNamespacePrefix = "liqo-tenant-"

var (
	foreignCluster = schema.GroupVersionKind{Group: "core.liqo.io", Version: "v1beta1", Kind: "ForeignCluster"}
	resourceSlice  = schema.GroupVersionKind{Group: "authentication.liqo.io", Version: "v1beta1", Kind: "ResourceSlice"}
	virtualNode    = schema.GroupVersionKind{Group: "offloading.liqo.io", Version: "v1beta1", Kind: "VirtualNode"}
	namespaceMap   = schema.GroupVersionKind{Group: "offloading.liqo.io", Version: "v1beta1", Kind: "NamespaceMap"}
	renew          = schema.GroupVersionKind{Group: "authentication.liqo.io", Version: "v1beta1", Kind: "Renew"}
)

// Hub is the hub's side of a peering: what is left there, and removing it
// without the machine's help.
type Hub struct {
	// Reader reads straight from the API server. Nothing here is worth a
	// cluster-wide watch, and a cached read of a Secret would start one.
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

// gone is every way a thing can already not be there, including Liqo's CRDs
// not being installed at all.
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

// Sweep removes everything a machine's peering left on the hub, without
// talking to the machine. Every step tolerates the thing already being gone,
// so it is safe to run when nothing is left and safe to run again.
//
// It runs after every unpeer, not only after a failed one. `liqoctl unpeer`
// deliberately leaves the tenant namespace, and what stays in it is held by
// finalizers that clear only by talking to the machine.
//
// Order matters, and completeness matters more than it looks. Liqo's
// NamespaceOffloading controller refuses to configure ANY mapping when the
// VirtualNode count and the NamespaceMap count disagree. One leftover from a
// half-built peering therefore stops offloading for EVERY cluster, and the
// symptom shows up on an unrelated healthy machine as pods stuck in
// PodOffloadingBackOff. So the namespaced objects are deleted explicitly
// rather than trusting the namespace deletion to cascade in time.
//
// The ResourceSlice and the NamespaceMap carry a crdreplicator.liqo.io
// finalizer that Liqo clears by talking to the machine. Once the machine is
// gone those deletes are accepted and then block forever: the namespace sits
// Terminating, its NamespaceMap stays alive and counted, and the NEXT machine
// to peer comes up healthy with offloading disabled. Everything that cannot
// otherwise go has to be unstuck explicitly.
func (h *Hub) Sweep(ctx context.Context, machine string) error {
	namespace := TenantNamespacePrefix + machine
	var errs []error
	note := func(what string, err error) {
		if !gone(err) {
			errs = append(errs, fmt.Errorf("%s, %w", what, err))
		}
	}

	// ResourceSlice first: deleting it is what retracts the advertised
	// capacity.
	note("deleting the resource slice", h.deleteAndUnstick(ctx, object(resourceSlice, namespace, machine)))

	// Then the VirtualNode, which owns the Node object and the NamespaceMap.
	note("deleting virtual nodes", h.each(ctx, virtualNode, namespace, func(u *unstructured.Unstructured) error {
		return h.Writer.Delete(ctx, u)
	}))

	// The NamespaceMap explicitly, rather than as a cascade from its owning
	// VirtualNode: ownership does not survive a finalizer that cannot run,
	// and this is the object whose survival breaks offloading cluster-wide.
	note("deleting namespace maps", h.each(ctx, namespaceMap, namespace, func(u *unstructured.Unstructured) error {
		return h.deleteAndUnstick(ctx, u)
	}))

	// The Node is cluster-scoped and outlives its tenant namespace if the
	// VirtualNode finalizer could not run. Liqo's virtual kubelet also
	// re-creates it after Karpenter deletes it, for as long as the peering
	// stands. Only ever a Liqo virtual node: a real node that happens to
	// share the name is not ours to delete.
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

	// Whatever the namespace is still waiting on. The peering credentials
	// are finalized by the crdreplicator too, and one held Secret keeps the
	// namespace Terminating just as effectively as a held NamespaceMap.
	secrets := &corev1.SecretList{}
	if err := h.Reader.List(ctx, secrets, client.InNamespace(namespace)); err != nil {
		note("listing tenant secrets", err)
	}
	for i := range secrets.Items {
		if len(secrets.Items[i].Finalizers) > 0 {
			note("releasing a tenant secret", h.unstick(ctx, &secrets.Items[i]))
		}
	}

	// Seen live after a machine was deleted at the provider: the identity's
	// Renew waits on a finalizer only the dead machine's replication could
	// lift, and holds the namespace in Terminating.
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

// Clean reports whether nothing of the machine's peering is left: neither
// its ForeignCluster nor its tenant namespace.
//
// One Sweep is not always enough. Liqo reacts to it: seen live, it re-created
// the ForeignCluster from what was still in the terminating namespace, and
// put finalizers on objects after the sweep had passed them. So the caller
// sweeps until this says true.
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

// deleteAndUnstick deletes, then strips finalizers so the delete can finish.
//
// In that order, never the other: the object then carries a
// deletionTimestamp, so dropping the finalizer completes the removal. The
// other way round leaves a live, unprotected object if the delete that was
// meant to follow fails.
//
// This removes a guard another controller placed, which is defensible only
// because of who placed it: Liqo's crdreplicator can clear these only by
// talking to the machine, and the machine is on its way out.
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
