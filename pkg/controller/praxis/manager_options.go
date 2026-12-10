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

// Manager wiring (#112): child informers are label-scoped on
// managed-by, bounding each cache to this controller's children
// (three per Proxy), and Secrets and children are read through the
// direct client. The integration suite runs these same options.
//
// The direct path is load-bearing — a scoped cache reports
// unlabeled or foreign objects as absent — so ensureControlledBy
// can still refuse a foreign object occupying a child name, and
// clusterPrimaryIPFamily can still read the unlabeled
// default/kubernetes Service.
//
// Secret contents are never cached. The only Secret informer is the
// proxy controller's metadata-only watch, which holds no Data, and
// DisableFor keeps typed reads off the cache entirely. Metadata alone
// is not safe to cache unfiltered, so the Secret entry below strips
// annotations (see stripSecretMetadata). The ServiceAccount watch also
// retains only metadata; it strips managed fields but keeps annotations.
//
// Direct reads are apiserver load: a few GETs per reconcile, one
// per Secret, and a 30s poll per unresolved reference. Pre-label
// children are invisible to the scoped informers until
// setManagedByLabel converges them on the startup reconcile wave.
// The label is trusted, not authenticated, but a foreign labeled
// object without a controller owner reference enqueues nothing —
// cache memory, never fan-out.

// CacheOptions scopes the manager cache to the objects this
// controller consumes: the owned child types carry the managed-by
// label and are cached only for event delivery (Owns triggers); the
// custom resources stay unscoped because their count is the
// controller's own usage. The Secret entry carries no selector — it
// configures the metadata-only watch rather than scoping it.
func CacheOptions() cache.Options {
	managedBy := labels.SelectorFromSet(labels.Set{
		managedByLabel: managedByValue,
	})
	return cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&corev1.ConfigMap{}:      {Label: managedBy},
			&appsv1.Deployment{}:     {Label: managedBy},
			&corev1.Service{}:        {Label: managedBy},
			&corev1.Secret{}:         {Transform: stripSecretMetadata},
			&corev1.ServiceAccount{}: {Transform: stripManagedFields},
		},
	}
}

// stripManagedFields is controller-runtime's own managed-fields strip,
// kept rather than reimplemented because it carries a nil guard for
// kubernetes#124337.
var stripManagedFields = cache.TransformStripManagedFields()

// stripSecretMetadata drops a cached Secret's annotations and
// managedFields. An annotation can hold the Secret's own contents:
// kubectl apply records the whole object, base64 data included, in
// kubectl.kubernetes.io/last-applied-configuration, so a metadata
// informer that kept annotations would cache private keys. Objects
// the accessor cannot read (cache tombstones) pass through unchanged.
func stripSecretMetadata(obj any) (any, error) {
	if accessor, err := apimeta.Accessor(obj); err == nil && accessor.GetAnnotations() != nil {
		accessor.SetAnnotations(nil)
	}
	return stripManagedFields(obj)
}

// ClientOptions disables cache-backed reads for the types the
// reconcilers must see live: referenced Secrets (whose only informer
// is metadata-only and holds no Data) and the owned children (whose
// scoped cache hides unlabeled and foreign objects). Writes always go
// to the API server; only reads are affected.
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
