package praxis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"slices"
	"strings"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type withdrawalError struct {
	err          error
	read         bool
	unsafeStatus bool
}

func (e *withdrawalError) Error() string { return e.err.Error() }
func (e *withdrawalError) Unwrap() error { return e.err }

// withdrawServiceAccountTokens removes obsolete dedicated projections even when
// later validation or publication fails. It never creates or adds to a workload.
func (r *ProxyReconciler) withdrawServiceAccountTokens(ctx context.Context, proxy *praxisv1alpha1.Proxy) error {
	deployment := &appsv1.Deployment{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(proxy), deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return &withdrawalError{err: fmt.Errorf("read deployment for token withdrawal: %w", err), read: true}
	}
	if !ownedByProxy(deployment, proxy) {
		return nil
	}
	desired := make(map[string]struct{}, len(proxy.Spec.ServiceAccountTokens))
	for _, token := range proxy.Spec.ServiceAccountTokens {
		desired[token.Name] = struct{}{}
	}
	pod := &deployment.Spec.Template.Spec
	// Index only mounts with the canonical path and hash; a volume must also
	// have the dedicated token-only source shape before it can be removed.
	identities := make(map[string]string)
	for _, container := range pod.Containers {
		indexTokenMounts(container.VolumeMounts, identities)
	}
	for _, container := range pod.InitContainers {
		indexTokenMounts(container.VolumeMounts, identities)
	}
	for _, container := range pod.EphemeralContainers {
		indexTokenMounts(container.VolumeMounts, identities)
	}
	remove := make(map[string]struct{})
	for _, volume := range pod.Volumes {
		name, found := identities[volume.Name]
		if !found || !dedicatedTokenVolume(volume) {
			continue
		}
		if _, found := desired[name]; !found {
			remove[volume.Name] = struct{}{}
		}
	}
	if len(remove) == 0 {
		return nil
	}
	before := deployment.DeepCopy()
	pod.Volumes = slices.DeleteFunc(pod.Volumes, func(v corev1.Volume) bool { _, found := remove[v.Name]; return found })
	removeMount := func(m corev1.VolumeMount) bool { _, found := remove[m.Name]; return found }
	for i := range pod.Containers {
		pod.Containers[i].VolumeMounts = slices.DeleteFunc(pod.Containers[i].VolumeMounts, removeMount)
	}
	for i := range pod.InitContainers {
		pod.InitContainers[i].VolumeMounts = slices.DeleteFunc(pod.InitContainers[i].VolumeMounts, removeMount)
	}
	for i := range pod.EphemeralContainers {
		pod.EphemeralContainers[i].VolumeMounts = slices.DeleteFunc(pod.EphemeralContainers[i].VolumeMounts, removeMount)
	}
	// Check the decision against the API server immediately before patching.
	// A later Proxy edit can still race this cross-object operation.
	var current praxisv1alpha1.Proxy
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(proxy), &current); err != nil {
		return &withdrawalError{err: fmt.Errorf("read proxy for token withdrawal: %w", err), read: true, unsafeStatus: true}
	}
	if current.UID != proxy.UID || current.Generation != proxy.Generation {
		return &withdrawalError{err: fmt.Errorf("proxy %s/%s changed during token withdrawal", proxy.Namespace, proxy.Name), unsafeStatus: true}
	}
	if err := r.Patch(ctx, deployment, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil && !apierrors.IsNotFound(err) {
		return &withdrawalError{err: fmt.Errorf("withdraw token projections: %w", err)}
	}
	return nil
}

func dedicatedTokenVolume(volume corev1.Volume) bool {
	if !strings.HasPrefix(volume.Name, "sat-") || len(volume.Name) != len("sat-")+32 || volume.Projected == nil || len(volume.Projected.Sources) != 1 {
		return false
	}
	for _, c := range volume.Name[len("sat-"):] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	source := volume.VolumeSource.DeepCopy()
	source.Projected = nil
	if !reflect.DeepEqual(*source, corev1.VolumeSource{}) {
		return false
	}
	projection := volume.Projected.Sources[0].DeepCopy()
	token := projection.ServiceAccountToken
	projection.ServiceAccountToken = nil
	return token != nil && token.Path == serviceAccountTokenFile && reflect.DeepEqual(*projection, corev1.VolumeProjection{})
}

func indexTokenMounts(mounts []corev1.VolumeMount, identities map[string]string) {
	for _, mount := range mounts {
		name, ok := strings.CutPrefix(mount.MountPath, serviceAccountProjectionRoot+"/")
		if !ok || validatePathComponent(name) != nil {
			continue
		}
		sum := sha256.Sum256([]byte(name))
		if mount.Name == "sat-"+hex.EncodeToString(sum[:16]) {
			identities[mount.Name] = name
		}
	}
}
