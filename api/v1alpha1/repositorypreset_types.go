package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// RepositoryPresetSpec defines a reusable bundle of preset references that can be attached to multiple
// Repositories. It groups the preset references (and nothing else) so that Repositories with the same desired
// configuration only need a single reference instead of listing every preset individually.
//
// A RepositoryPreset is a plain reference bundle: it never nests other RepositoryPresets, never defines inline
// rules, webhooks, rulesets or autolinks, and never overrides or merges the fields of the presets it references.
// The operator reconciles the union of the presets referenced by the RepositoryPreset and the presets referenced
// directly (or defined inline) by each Repository that uses it. Identical duplicate definitions are applied once
// (a warning is logged), while differing definitions are treated as a conflict — the same semantics as for the
// preset lists and inline definitions of a Repository itself.
type RepositoryPresetSpec struct {
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// RulesetPresetList references RulesetPreset CRDs to apply to the repositories using this RepositoryPreset.
	// See: https://docs.github.com/en/rest/repos/rules
	// +optional
	RulesetPresetList []corev1.LocalObjectReference `json:"rulesetPresets,omitempty"`

	// WebhookPresetList references WebhookPreset CRDs to create webhooks for the repositories using this
	// RepositoryPreset.
	// See: https://docs.github.com/en/rest/webhooks/repos
	// +optional
	WebhookPresetList []corev1.LocalObjectReference `json:"webhookPresets,omitempty"`

	// WebhookIgnorePresetsList references WebhookIgnorePreset CRDs that define webhooks to ignore for the
	// repositories using this RepositoryPreset.
	// Webhooks matching these patterns will not be created even if they are referenced by a WebhookPreset.
	// +optional
	WebhookIgnorePresetsList []corev1.LocalObjectReference `json:"webhookIgnorePresets,omitempty"`

	// AutolinksPresetList references AutolinksPreset CRDs to create autolinks for the repositories using this
	// RepositoryPreset.
	// See: https://docs.github.com/en/rest/repos/autolinks
	// +optional
	AutolinksPresetList []corev1.LocalObjectReference `json:"autolinksPresets,omitempty"`
}

// RepositoryPresetStatus defines the observed state of RepositoryPreset.
type RepositoryPresetStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// For Kubernetes API conventions, see:
	// https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties

	// conditions represent the current state of the RepositoryPreset resource.
	// Each condition has a unique type and reflects the status of a specific aspect of the resource.
	//
	// Standard condition types include:
	// - "Available": the resource is fully functional
	// - "Progressing": the resource is being created or updated
	// - "Degraded": the resource failed to reach or maintain its desired state
	//
	// The status of each condition is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource

// RepositoryPreset is the Schema for the repositorypresets API
type RepositoryPreset struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of RepositoryPreset
	// +required
	Spec RepositoryPresetSpec `json:"spec"`

	// status defines the observed state of RepositoryPreset
	// +optional
	Status RepositoryPresetStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// RepositoryPresetList contains a list of RepositoryPreset
type RepositoryPresetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []RepositoryPreset `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &RepositoryPreset{}, &RepositoryPresetList{})
		return nil
	})
}
