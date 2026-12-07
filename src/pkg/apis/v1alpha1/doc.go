// Package v1alpha1 holds ExternalNodeClass, the provider-specific half of a
// Karpenter NodePool: where a machine is rented and what it boots with.
// Karpenter core never reads its fields; it only requires a Ready condition.
// ProviderAccount is one account a NodeClass can rent from.
//
// +kubebuilder:object:generate=true
// +groupName=byon.haptikos.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
)

// Group is also what makes a NodePool "ours": Karpenter only reconciles
// NodePools whose nodeClassRef names this group and kind, so this binary can
// run next to another Karpenter without either touching the other's pools.
const Group = "byon.haptikos.io"

var GroupVersion = schema.GroupVersion{Group: Group, Version: "v1alpha1"}

func init() {
	metav1.AddToGroupVersion(scheme.Scheme, GroupVersion)
	scheme.Scheme.AddKnownTypes(GroupVersion,
		&ExternalNodeClass{},
		&ExternalNodeClassList{},
		&ProviderAccount{},
		&ProviderAccountList{},
	)
}
