package praxis

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// validateConfigMapSizes checks the value bytes of each generated ConfigMap
// independently, matching Kubernetes ConfigMap admission. Generated ConfigMaps
// contain only Data; keys do not count toward the inclusive one-MiB limit.
func validateConfigMapSizes(configData string, policyDocuments map[string]string) error {
	if size := len(configData); size > corev1.MaxSecretSize {
		return fmt.Errorf("generated native configuration ConfigMap requires %d bytes; limit is %d bytes", size, corev1.MaxSecretSize)
	}
	var size int
	for _, document := range policyDocuments {
		size += len(document)
	}
	if size > corev1.MaxSecretSize {
		return fmt.Errorf("generated policy documents ConfigMap requires %d bytes; limit is %d bytes", size, corev1.MaxSecretSize)
	}
	return nil
}

// reportConfigMapSizeFailure records rejected publication without changing any
// previously published children or PublishedRevision.
func (r *ProxyReconciler) reportConfigMapSizeFailure(
	ctx context.Context, proxy *praxisv1alpha1.Proxy, patch client.Patch, message string,
) (reconcileOutcome, error) {
	apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
		Type:               praxisv1alpha1.ConditionTypeProgrammed,
		Status:             metav1.ConditionFalse,
		Reason:             reasonConfigMapSizeLimitExceeded,
		Message:            message,
		ObservedGeneration: proxy.Generation,
	})
	if err := r.Status().Patch(ctx, proxy, patch); err != nil {
		return "", err
	}
	return outcomeRenderError, nil
}
