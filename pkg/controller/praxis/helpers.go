package praxis

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const (
	reasonValidationError            = "ValidationError"
	reasonValid                      = "Valid"
	reasonInvalidDocument            = "InvalidDocument"
	reasonConfigRenderError          = "ConfigRenderError"
	reasonConfigMapSizeLimitExceeded = "ConfigMapSizeLimitExceeded"
	reasonServiceFamilyConflict      = "ServiceFamilyConflict"
	reasonConfigPublished            = "ConfigPublished"
	reasonUnresolvedRefs             = "UnresolvedRefs"
	reasonResolvedRefs               = "ResolvedRefs"
	reasonRendered                   = "Rendered"
	reasonNotRendered                = "NotRendered"
	reasonNoReadyReplicas            = "NoReadyReplicas"
	reasonDeploymentReady            = "DeploymentReady"
	reasonRollingOut                 = "RollingOut"
)

func computeRevision(data ...any) (string, error) {
	hash := sha256.New()
	for _, d := range data {
		encoded, err := json.Marshal(d)
		if err != nil {
			return "", fmt.Errorf("marshal revision input: %w", err)
		}
		hash.Write(encoded)
	}
	return hex.EncodeToString(hash.Sum(nil))[:12], nil
}

func setPolicyNotRenderedCondition(policy *praxisv1alpha1.Policy) {
	apimeta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               praxisv1alpha1.ConditionTypeProgrammed,
		Status:             metav1.ConditionFalse,
		Reason:             reasonNotRendered,
		Message:            "Policy is not rendered into any published proxy configuration",
		ObservedGeneration: policy.Generation,
	})
}

func isPolicyRef(ref *praxisv1alpha1.FilterReference) bool {
	return ref != nil && ref.Group == praxisv1alpha1.Group && ref.Kind == praxisv1alpha1.PolicyKind
}

func refNamespace(ref *praxisv1alpha1.FilterReference, defaultNS string) string {
	if ref.Namespace != "" {
		return ref.Namespace
	}
	return defaultNS
}

// referencedPolicyKeys returns the deduplicated identities of the
// policies the proxy spec references, in spec order. Namespace
// defaults to the proxy's own, matching how rendering resolves the
// same references.
func referencedPolicyKeys(proxy *praxisv1alpha1.Proxy) []types.NamespacedName {
	seen := make(map[types.NamespacedName]bool)
	var keys []types.NamespacedName
	for _, chain := range proxy.Spec.FilterChains {
		for _, entry := range chain.Filters {
			if !isPolicyRef(entry.Ref) {
				continue
			}
			nn := types.NamespacedName{
				Namespace: refNamespace(entry.Ref, proxy.Namespace),
				Name:      entry.Ref.Name,
			}
			if !seen[nn] {
				seen[nn] = true
				keys = append(keys, nn)
			}
		}
	}
	return keys
}
