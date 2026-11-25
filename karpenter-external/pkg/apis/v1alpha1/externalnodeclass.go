package v1alpha1

import (
	"github.com/awslabs/operatorpkg/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ConditionValidated is the one thing Ready depends on today: the spec can be
// rented from. Checks that need a provider's API (does the region exist, does
// the image resolve) join it as their providers land.
const ConditionValidated = "Validated"

// ExternalNodeClassSpec says where a pool's machines are rented and what they
// boot with. A NodePool references exactly one NodeClass, so the rentFrom
// list is what lets a single pool choose between providers, accounts and
// regions on price and stock.
type ExternalNodeClassSpec struct {
	// RentFrom is every place this pool may rent a machine. Karpenter takes
	// the cheapest machine type that fits across all of them, and moves on
	// to the next when one has no stock.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=20
	// +listType=map
	// +listMapKey=account
	// +listMapKey=region
	RentFrom []RentFrom `json:"rentFrom"`

	// GPU installs the NVIDIA driver, container toolkit and device plugin on
	// the machine, and holds the node back until a GPU is allocatable. Leave
	// false for CPU pools: it is most of the boot time.
	// +optional
	GPU bool `json:"gpu,omitempty"`

	// Reserved is what every machine keeps for itself (k3s and Liqo's control
	// plane) and does not offer to pods. Defaults to 700m CPU and 1536Mi.
	// Changing it affects machines rented afterwards; running ones keep what
	// they were rented with.
	// +optional
	Reserved *Reserved `json:"reserved,omitempty"`

	// SSHPublicKeys are authorized for the default user on every machine.
	// For debugging a box that will not join; nothing depends on them.
	// Without any, the machine's firewall keeps SSH closed.
	// +kubebuilder:validation:MaxItems=20
	// +optional
	SSHPublicKeys []string `json:"sshPublicKeys,omitempty"`

	// SSHAllowedFrom is the addresses or CIDRs the machine's firewall admits
	// to SSH, when sshPublicKeys is set. Empty admits any source. Without
	// keys SSH is closed and this is ignored.
	// +kubebuilder:validation:MaxItems=20
	// +kubebuilder:validation:items:Pattern=`^([0-9]{1,3}\.){3}[0-9]{1,3}(/([0-9]|[12][0-9]|3[0-2]))?$`
	// +optional
	SSHAllowedFrom []string `json:"sshAllowedFrom,omitempty"`
}

// Reserved is the per-machine reserve. A field left out keeps its default.
type Reserved struct {
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// Same numbers as systemReserve in the Python operator's chart values.
// Advertising the whole machine starves k3s and the node goes NotReady under
// load, which reads as a dead machine rather than an over-committed one.
// Karpenter works out DaemonSet overhead on its own, so there is no
// daemonsetReserve.
var (
	DefaultReservedCPU    = resource.MustParse("700m")
	DefaultReservedMemory = resource.MustParse("1536Mi")
)

// ReservedResources is the reserve with the defaults filled in.
func (s *ExternalNodeClassSpec) ReservedResources() corev1.ResourceList {
	out := corev1.ResourceList{
		corev1.ResourceCPU:    DefaultReservedCPU.DeepCopy(),
		corev1.ResourceMemory: DefaultReservedMemory.DeepCopy(),
	}
	if s.Reserved != nil && s.Reserved.CPU != nil {
		out[corev1.ResourceCPU] = s.Reserved.CPU.DeepCopy()
	}
	if s.Reserved != nil && s.Reserved.Memory != nil {
		out[corev1.ResourceMemory] = s.Reserved.Memory.DeepCopy()
	}
	return out
}

// RentFrom is one account in one region. Machine types are not listed here:
// they are the NodePool's `node.kubernetes.io/instance-type` requirement.
type RentFrom struct {
	// Account names a ProviderAccount. An account may be listed once per
	// region.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Account string `json:"account"`

	// Region in the provider's own spelling: a Vultr region id such as
	// "ewr", an OVH region name such as "GRA11". Machine types, images and
	// stock all differ per region. On nodes it is the standard
	// topology.kubernetes.io/zone label.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9-]{2,16}$`
	Region string `json:"region"`

	// Image picks the operating system by substring match against the
	// provider's list for the region. Defaults to "Ubuntu 24.04".
	// +kubebuilder:validation:MinLength=1
	// +optional
	Image *string `json:"image,omitempty"`
}

// DefaultImage is what a rentFrom entry boots when it names no image.
const DefaultImage = "Ubuntu 24.04"

// ImageName is the entry's image with the default filled in.
func (r *RentFrom) ImageName() string {
	if r.Image != nil {
		return *r.Image
	}
	return DefaultImage
}

type ExternalNodeClassStatus struct {
	// +optional
	Conditions []status.Condition `json:"conditions,omitempty"`
}

// ExternalNodeClass is the provider-specific half of a Karpenter NodePool.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=externalnodeclasses,scope=Cluster,categories=karpenter,shortName=enc
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type ExternalNodeClass struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec ExternalNodeClassSpec `json:"spec"`
	// +optional
	Status ExternalNodeClassStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ExternalNodeClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ExternalNodeClass `json:"items"`
}

func (in *ExternalNodeClass) StatusConditions(opts ...status.ForOption) status.ConditionSet {
	return status.NewReadyConditions(ConditionValidated).For(in, opts...)
}

func (in *ExternalNodeClass) GetConditions() []status.Condition {
	return in.Status.Conditions
}

func (in *ExternalNodeClass) SetConditions(conditions []status.Condition) {
	in.Status.Conditions = conditions
}
