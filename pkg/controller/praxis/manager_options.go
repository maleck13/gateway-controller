package praxis

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// CacheOptions scopes Deployment and Service event caches to managed children.
// ConfigMap, Secret and ServiceAccount watches retain unscoped metadata because
// source references may name any same-namespace object. Annotations and managed
// fields are stripped from ConfigMap and Secret metadata because they can contain
// source contents. Direct reads remain necessary for content and ownership checks.
// Importers that omit these options must provide equivalent metadata transforms.
func CacheOptions() cache.Options {
	managedBy := labels.SelectorFromSet(labels.Set{
		managedByLabel: managedByValue,
	})
	return cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&corev1.ConfigMap{}:      {Transform: stripSourceMetadata},
			&appsv1.Deployment{}:     {Label: managedBy},
			&corev1.Service{}:        {Label: managedBy},
			&corev1.Secret{}:         {Transform: stripSourceMetadata},
			&corev1.ServiceAccount{}: {Transform: stripManagedFields},
		},
	}
}

// stripManagedFields is controller-runtime's own managed-fields strip,
// kept rather than reimplemented because it carries a nil guard for
// kubernetes#124337.
var stripManagedFields = cache.TransformStripManagedFields()

// stripSourceMetadata drops a cached Secret or ConfigMap's annotations and
// managedFields. An annotation can hold the Secret's own contents:
// kubectl apply records the whole object, base64 data included, in
// kubectl.kubernetes.io/last-applied-configuration, so a metadata
// informer that kept annotations would cache private keys. Objects
// the accessor cannot read (cache tombstones) pass through unchanged.
func stripSourceMetadata(obj any) (any, error) {
	if accessor, err := apimeta.Accessor(obj); err == nil && accessor.GetAnnotations() != nil {
		accessor.SetAnnotations(nil)
	}
	return stripManagedFields(obj)
}

// ClientOptions disables cache-backed reads for the types the
// reconcilers must see live: referenced Secrets, ConfigMaps and ServiceAccounts,
// and owned Deployments and Services whose scoped caches hide foreign objects.
// Writes always go to the API server; only reads are affected.
func ClientOptions() client.Options {
	return client.Options{
		Cache: &client.CacheOptions{
			DisableFor: []client.Object{
				&corev1.Secret{},
				&corev1.ServiceAccount{},
				&corev1.ConfigMap{},
				&appsv1.Deployment{},
				&corev1.Service{},
			},
		},
	}
}

// ManagerOptions assembles the manager options the controller ships
// with: cache and client wiring from CacheOptions and ClientOptions,
// plus the operational settings main passes through.
func ManagerOptions(scheme *runtime.Scheme, metricsAddr, probeAddr string, leaderElect bool) ctrl.Options {
	return ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "gateway-controller.praxis-proxy.io",
		Cache:                  CacheOptions(),
		Client:                 ClientOptions(),
	}
}
