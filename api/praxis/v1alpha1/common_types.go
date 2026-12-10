/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// FailureMode controls runtime behavior on filter errors.
// +kubebuilder:validation:Enum=closed;open
type FailureMode string

const (
	FailureModeClosed FailureMode = "closed"
	FailureModeOpen   FailureMode = "open"
)

// ServiceType for the proxy's Service.
// +kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
type ServiceType string

const (
	ServiceTypeClusterIP    ServiceType = "ClusterIP"
	ServiceTypeNodePort     ServiceType = "NodePort"
	ServiceTypeLoadBalancer ServiceType = "LoadBalancer"
)

// BodyAccessMode for policy filters.
// +kubebuilder:validation:Enum=read_only;read_write
type BodyAccessMode string

const (
	BodyAccessReadOnly  BodyAccessMode = "read_only"
	BodyAccessReadWrite BodyAccessMode = "read_write"
)

const (
	// Group is the API group for all Praxis CRDs.
	Group = "praxis.io"
	// PolicyKind is the Kind string for Policy resources.
	PolicyKind = "Policy"
)

// FilterReference identifies a resource by GVK and namespace/name.
type FilterReference struct {
	// group is the API group of the referenced resource (e.g. "praxis.io").
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Group string `json:"group"`

	// version is the API version of the referenced resource (e.g. "v1alpha1").
	// +optional
	Version string `json:"version,omitempty"`

	// kind is the kind of the referenced resource (e.g. "Policy").
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Kind string `json:"kind"`

	// namespace is the namespace of the referenced resource.
	// Defaults to the namespace of the containing Proxy.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// name is the name of the referenced resource.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// LocalReference references a same-namespace resource of a kind implied by the containing field.
type LocalReference struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// FileReference declares a named file dependency the controller resolves
// from a Secret, ConfigMap or Proxy token projection, addressable in config as
// praxis://files/<name>. Exactly one source must be set.
// +kubebuilder:validation:XValidation:rule="(has(self.secretRef) ? 1 : 0) + (has(self.configMapRef) ? 1 : 0) + (has(self.serviceAccountTokenRef) ? 1 : 0) == 1",message="exactly one of secretRef, configMapRef or serviceAccountTokenRef must be set"
type FileReference struct {
	// name is the local reference name, used in praxis://files/<name> URIs.
	// Must be a DNS-1123 label; unique within its files list.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// secretRef selects a same-namespace Secret as the file source.
	// +optional
	SecretRef *FileSourceRef `json:"secretRef,omitempty"`

	// configMapRef selects a same-namespace ConfigMap as the file source.
	// +optional
	ConfigMapRef *FileSourceRef `json:"configMapRef,omitempty"`

	// serviceAccountTokenRef selects a token projection declared by the consuming Proxy.
	// +optional
	ServiceAccountTokenRef *ServiceAccountTokenReference `json:"serviceAccountTokenRef,omitempty"`
}

// ServiceAccountTokenReference selects a Proxy-declared token projection.
type ServiceAccountTokenReference struct {
	// name is the projection declaration name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
}

// FileSourceRef selects a same-namespace Secret or ConfigMap, optionally one key.
type FileSourceRef struct {
	// name is the source object name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// key selects a single data entry; omit to project the whole source as a directory.
	// +optional
	Key *string `json:"key,omitempty"`
}

// DefinitionStatus is the shared status for Policy. Its fields have two
// writers: the policy controller owns observedGeneration,
// effectiveRevision, usedBy, and the Accepted condition; the proxy
// controller claims renders in programmedBy and the Programmed
// condition, and the policy controller prunes programmedBy entries
// whose proxy no longer references the policy.
type DefinitionStatus struct {
	// observedGeneration is the latest generation inspected by this resource's controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// effectiveRevision is a digest of the spec, computed by the policy controller.
	// It identifies spec content — two policies with identical specs share a
	// revision, and reverting an edit restores it — independently of the
	// metadata generation counter.
	// +optional
	EffectiveRevision string `json:"effectiveRevision,omitempty"`

	// usedBy lists the proxies that reference this definition, computed by the
	// policy controller from proxy specs whether or not those proxies have published.
	// Each entry is "namespace/name" of a Proxy.
	// +optional
	// +listType=set
	UsedBy []string `json:"usedBy,omitempty"`

	// programmedBy lists the proxies whose published configuration renders this
	// definition. The proxy controller adds an entry when it publishes a render;
	// the policy controller prunes entries whose proxy no longer references the
	// policy. Each entry is "namespace/name" of a Proxy.
	// +optional
	// +listType=set
	ProgrammedBy []string `json:"programmedBy,omitempty"`

	// conditions report Accepted, set by the policy controller when the document
	// parses as YAML, and Programmed, set True by the proxy controller when a
	// published proxy configuration renders this definition and set False by
	// either controller when no referencing proxy renders it.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

const (
	ConditionTypeAccepted     = "Accepted"
	ConditionTypeResolvedRefs = "ResolvedRefs"
	ConditionTypeProgrammed   = "Programmed"
	ConditionTypeReady        = "Ready"
)
