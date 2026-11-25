package v1alpha1

import (
	"github.com/awslabs/operatorpkg/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	TypeVultr = "vultr"
	TypeOVH   = "ovh"

	// ConditionCredentialsValid is the one thing an account's Ready depends
	// on: the provider accepted the credentials.
	ConditionCredentialsValid = "CredentialsValid"

	// AccountFinalizer keeps an account until none of this cluster's
	// machines is rented from it: without the account there is no way left
	// to release them.
	AccountFinalizer = Group + "/machines"
)

// ProviderAccountSpec is one account at one provider: everything about it
// that is not a secret, and where the secret part is.
//
// Two ProviderAccounts must not point at the same real account (the same
// Vultr API key, the same OVH project). The second one is refused.
//
// +kubebuilder:validation:XValidation:rule="(self.type == 'ovh') == has(self.ovh)",message="spec.ovh is required for type ovh, and only allowed there"
// +kubebuilder:validation:XValidation:rule="self.type == oldSelf.type",message="type cannot be changed; create another account"
type ProviderAccountSpec struct {
	// +kubebuilder:validation:Enum=vultr;ovh
	Type string `json:"type"`

	// CredentialsSecret names a Secret in the controller's namespace.
	// vultr: the key VULTR_API_KEY.
	// ovh: OVH_APPLICATION_KEY, OVH_APPLICATION_SECRET, OVH_CONSUMER_KEY.
	// It is read when used, so replacing a key needs no restart.
	// +kubebuilder:validation:MinLength=1
	CredentialsSecret string `json:"credentialsSecret"`

	// +optional
	OVH *OVHAccount `json:"ovh,omitempty"`
}

// OVHAccount is which OVH Public Cloud project the credentials are used on.
type OVHAccount struct {
	// Endpoint is an OVH API name ("ovh-eu", "ovh-ca", "ovh-us") or a full
	// API URL. It is which OVH API to talk to, not a region.
	// +kubebuilder:default=ovh-eu
	// +kubebuilder:validation:MinLength=1
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// Project is the 32 character id of the Public Cloud project.
	// +kubebuilder:validation:MinLength=1
	Project string `json:"project"`

	// Subsidiary selects the price list ("FR", "DE", "CA", ...). Defaults to
	// the endpoint's own.
	// +optional
	Subsidiary string `json:"subsidiary,omitempty"`
}

type ProviderAccountStatus struct {
	// +optional
	Conditions []status.Condition `json:"conditions,omitempty"`
}

// ProviderAccount is one account machines can be rented from. NodeClasses
// name it in spec.rentFrom.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=provideraccounts,scope=Cluster,categories=karpenter,shortName=pa
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Type",type="string",JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Message",type="string",JSONPath=".status.conditions[?(@.type=='CredentialsValid')].message",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type ProviderAccount struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec ProviderAccountSpec `json:"spec"`
	// +optional
	Status ProviderAccountStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ProviderAccountList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ProviderAccount `json:"items"`
}

func (in *ProviderAccount) StatusConditions(opts ...status.ForOption) status.ConditionSet {
	return status.NewReadyConditions(ConditionCredentialsValid).For(in, opts...)
}

func (in *ProviderAccount) GetConditions() []status.Condition {
	return in.Status.Conditions
}

func (in *ProviderAccount) SetConditions(conditions []status.Condition) {
	in.Status.Conditions = conditions
}
