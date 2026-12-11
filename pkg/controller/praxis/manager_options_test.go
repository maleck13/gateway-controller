package praxis

import (
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestCacheOptions scopes exactly the owned child types on the
// managed-by label. Proxy and Policy stay unscoped (their count is the
// controller's own usage). The Secret and ServiceAccount entries must
// carry a transform and no selector: entries resolve by GVK, so a
// selector here would scope the metadata-only watches to a label the
// controller must not write onto a user's Secret or ServiceAccount.
func TestCacheOptions(t *testing.T) {
	scoped := make(map[reflect.Type]cache.ByObject, len(CacheOptions().ByObject))
	for obj, byObject := range CacheOptions().ByObject {
		scoped[reflect.TypeOf(obj)] = byObject
	}

	wantSelector := labels.SelectorFromSet(labels.Set{
		managedByLabel: managedByValue,
	}).String()
	for _, obj := range []client.Object{
		&appsv1.Deployment{}, &corev1.Service{},
	} {
		byObject, ok := scoped[reflect.TypeOf(obj)]
		if !ok {
			t.Errorf("child type %T missing from cache scoping", obj)
			continue
		}
		if byObject.Label == nil || byObject.Label.String() != wantSelector {
			t.Errorf("%T cached without the managed-by label selector (got %v)",
				obj, byObject.Label)
		}
	}
	configMap, ok := scoped[reflect.TypeFor[*corev1.ConfigMap]()]
	if !ok || configMap.Transform == nil {
		t.Error("ConfigMap metadata must have a content-stripping transform")
	}
	if configMap.Label != nil || configMap.Field != nil {
		t.Error("ConfigMap metadata watch must include unlabelled file sources")
	}

	secret, ok := scoped[reflect.TypeFor[*corev1.Secret]()]
	if !ok {
		t.Fatal("Secret missing from cache options, so cached metadata keeps its annotations")
	}
	if secret.Transform == nil {
		t.Error("Secret cached without a transform")
	}
	if secret.Label != nil || secret.Field != nil {
		t.Errorf("Secret cached with a selector (label %v, field %v), which would filter the watch",
			secret.Label, secret.Field)
	}

	sa, ok := scoped[reflect.TypeFor[*corev1.ServiceAccount]()]
	if !ok {
		t.Fatal("ServiceAccount missing from cache options, so SA metadata watch is not registered")
	}
	if sa.Transform == nil {
		t.Error("ServiceAccount cached without a transform")
	}
	if sa.Label != nil || sa.Field != nil {
		t.Errorf("ServiceAccount cached with a selector (label %v, field %v), which would filter the watch",
			sa.Label, sa.Field)
	}

	if len(scoped) != 5 {
		t.Errorf("cache options hold %d types, want the 3 child types, Secret, and ServiceAccount", len(scoped))
	}
}

// TestStripSourceMetadata keeps cached metadata free of annotations that can
// carry the source's complete contents.
func TestStripSourceMetadata(t *testing.T) {
	t.Parallel()

	const lastApplied = "kubectl.kubernetes.io/last-applied-configuration"

	tests := []struct {
		name            string
		obj             any
		wantAnnotations map[string]string
		wantLabels      map[string]string
		wantManaged     int
	}{
		{
			name: "the last-applied annotation is dropped",
			obj: &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
				Name:        "cert",
				Namespace:   "default",
				Annotations: map[string]string{lastApplied: `{"data":{"tls.key":"c2VjcmV0"}}`},
			}},
		},
		{
			name: "every other annotation is dropped too",
			obj: &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
				Name:        "cert",
				Annotations: map[string]string{"cert-manager.io/certificate-name": "gateway"},
			}},
		},
		{
			name: "managed fields are dropped",
			obj: &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
				Name:          "cert",
				ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl-client-side-apply"}},
			}},
		},
		{
			name: "labels survive, so a selector could still match",
			obj: &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
				Name:        "cert",
				Labels:      map[string]string{"app": "gateway"},
				Annotations: map[string]string{lastApplied: "{}"},
			}},
			wantLabels: map[string]string{"app": "gateway"},
		},
		{
			name: "a typed Secret is stripped the same way",
			obj: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name:        "cert",
				Annotations: map[string]string{lastApplied: "{}"},
			}},
		},
		{
			name: "a typed ConfigMap is stripped the same way",
			obj: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name:        "config",
				Annotations: map[string]string{lastApplied: `{"data":{"content":"private"}}`},
			}},
		},
		{
			name: "an object without metadata passes through",
			obj:  toolscache.DeletedFinalStateUnknown{Key: "default/cert"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := stripSourceMetadata(tt.obj)
			if err != nil {
				t.Fatalf("stripSourceMetadata() error = %v", err)
			}
			accessor, accessorErr := apimeta.Accessor(got)
			if accessorErr != nil {
				return
			}
			if len(accessor.GetAnnotations()) != len(tt.wantAnnotations) {
				t.Errorf("annotations = %v, want %v", accessor.GetAnnotations(), tt.wantAnnotations)
			}
			if len(accessor.GetManagedFields()) != tt.wantManaged {
				t.Errorf("managed fields = %v, want %d entries",
					accessor.GetManagedFields(), tt.wantManaged)
			}
			if !reflect.DeepEqual(accessor.GetLabels(), tt.wantLabels) {
				t.Errorf("labels = %v, want %v", accessor.GetLabels(), tt.wantLabels)
			}
		})
	}
}

// TestClientOptions disables cache-backed reads for Secrets, ServiceAccounts,
// and the owned children. Secret and ServiceAccount reads go through APIReader;
// children must be read live so a scoped cache cannot hide a foreign or
// unlabeled object occupying a child name from ensureControlledBy.
func TestClientOptions(t *testing.T) {
	opts := ClientOptions()
	if opts.Cache == nil {
		t.Fatal("client options carry no cache configuration")
	}

	disabled := make(map[reflect.Type]bool, len(opts.Cache.DisableFor))
	for _, obj := range opts.Cache.DisableFor {
		disabled[reflect.TypeOf(obj)] = true
	}
	for _, obj := range []client.Object{
		&corev1.Secret{}, &corev1.ServiceAccount{}, &corev1.ConfigMap{}, &appsv1.Deployment{}, &corev1.Service{},
	} {
		if !disabled[reflect.TypeOf(obj)] {
			t.Errorf("type %T missing from DisableFor", obj)
		}
	}
	if len(disabled) != 5 {
		t.Errorf("DisableFor holds %d types, want 5", len(disabled))
	}
}

// TestManagerOptions composes the cache and client wiring with the
// operational settings, so the manager the binary ships with and the
// one the integration suite runs carry the same resource-access
// behavior.
func TestManagerOptions(t *testing.T) {
	scheme := proxyTestScheme(t)
	opts := ManagerOptions(scheme, "0", "", false)

	if opts.Scheme != scheme {
		t.Error("manager options do not carry the passed scheme")
	}
	if opts.LeaderElection {
		t.Error("manager options must not enable leader election when disabled")
	}
	if opts.Metrics.BindAddress != "0" {
		t.Errorf("metrics bind address = %q, want %q", opts.Metrics.BindAddress, "0")
	}
	if !sameCacheScoping(opts.Cache, CacheOptions()) {
		t.Error("manager options do not carry the scoped cache configuration")
	}
	if opts.Client.Cache == nil ||
		!sameDisableFor(opts.Client.Cache.DisableFor, ClientOptions().Cache.DisableFor) {
		t.Error("manager options do not carry the disabled-cache-read configuration")
	}
}

// sameDisableFor compares direct-read sets by type: DisableFor
// entries are pointer instances, so contents are compared by the type
// each carries, not by identity or length alone.
func sameDisableFor(got, want []client.Object) bool {
	types := func(objs []client.Object) map[reflect.Type]bool {
		out := make(map[reflect.Type]bool, len(objs))
		for _, obj := range objs {
			out[reflect.TypeOf(obj)] = true
		}
		return out
	}
	gotTypes, wantTypes := types(got), types(want)
	if len(gotTypes) != len(wantTypes) {
		return false
	}
	for typ := range gotTypes {
		if !wantTypes[typ] {
			return false
		}
	}
	return true
}

// sameCacheScoping compares two cache configurations by type and
// selector: ByObject maps are keyed by pointer instances, so a plain
// DeepEqual fails on key identity rather than content.
func sameCacheScoping(got, want cache.Options) bool {
	if len(got.ByObject) != len(want.ByObject) {
		return false
	}
	selectors := func(opts cache.Options) map[reflect.Type]string {
		out := make(map[reflect.Type]string, len(opts.ByObject))
		for obj, byObject := range opts.ByObject {
			if byObject.Label == nil {
				out[reflect.TypeOf(obj)] = ""
				continue
			}
			out[reflect.TypeOf(obj)] = byObject.Label.String()
		}
		return out
	}
	scoped, expected := selectors(got), selectors(want)
	if len(scoped) != len(expected) {
		return false
	}
	for typ, selector := range scoped {
		if expected[typ] != selector {
			return false
		}
	}
	return true
}
