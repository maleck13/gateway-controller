package praxis

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func TestMountLayoutKey_PolicyMountIdentity(t *testing.T) {
	t.Parallel()
	names := []string{"/etc/praxis/policies/main_default_guard.yaml"}
	projection := sourceProjection{
		Chain: "main", Kind: sourceKindSecret, Namespace: "default", Source: "keys",
		WholeSource: true, Path: "/var/run/praxis/filter-chains/main/files/default/keys",
	}
	want, err := mountLayoutKey([]sourceProjection{projection}, names, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range [][]string{nil, {"a"}, {"b"}} {
		projection.RequiredKeys = required
		input := []sourceProjection{projection}
		original := []sourceProjection{projection}
		original[0].RequiredKeys = slices.Clone(required)
		got, err := mountLayoutKey(input, names, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("validation-only RequiredKeys %v changed the key: got %q, want %q", required, got, want)
		}
		if !reflect.DeepEqual(input, original) {
			t.Errorf("hashing modified the original projection: got %+v, want %+v", input, original)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*sourceProjection)
	}{
		{"chain", func(p *sourceProjection) { p.Chain = "other" }},
		{"kind", func(p *sourceProjection) { p.Kind = sourceKindConfigMap }},
		{"namespace", func(p *sourceProjection) { p.Namespace = "other" }},
		{"source", func(p *sourceProjection) { p.Source = "other" }},
		{"selected keys", func(p *sourceProjection) { p.Keys = []string{"b"} }},
		{"whole source", func(p *sourceProjection) { p.WholeSource = true }},
		{"path", func(p *sourceProjection) { p.Path = "/different/mount/path" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			before := projection
			before.WholeSource = false
			before.Keys = []string{"a"}
			after := before
			tc.change(&after)
			beforeKey, err := mountLayoutKey([]sourceProjection{before}, names, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			afterKey, err := mountLayoutKey([]sourceProjection{after}, names, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if beforeKey == afterKey {
				t.Fatalf("changed mount field %s must change the layout key", tc.name)
			}
		})
	}

	t.Run("policy-only keys treat nil and empty projections alike", func(t *testing.T) {
		t.Parallel()
		nilKey, err := mountLayoutKey(nil, names, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		emptyKey, err := mountLayoutKey([]sourceProjection{}, names, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if nilKey != emptyKey {
			t.Errorf("policy-only empty projection keys differ: %q and %q", nilKey, emptyKey)
		}
	})
}

func TestReconcileProxy_WholeSourcePolicyRequiredKeyDoesNotRoll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := policyRefProxy()
	policy := guardPolicy("file: praxis://files/all\n")
	required := "a"
	policy.Spec.Files = []praxisv1alpha1.FileReference{
		{Name: "all", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "keys"}},
		{Name: "required", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "keys", Key: &required}},
	}
	source := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "keys", Namespace: "default"},
		Data:       map[string]string{"a": "first", "b": "second"},
	}
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy, policy, source).Build()
	reconciler := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	reconcile := func() {
		t.Helper()
		if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}
	reconcile()
	before := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, before); err != nil {
		t.Fatal(err)
	}
	volume, found := findPolicyVolume(before)
	if !found || volume.ConfigMap == nil {
		t.Fatal("deployment must mount policy documents")
	}
	config := fetchConfigMap(t, cl, configVolumeCMName(t, before))
	documents := fetchConfigMap(t, cl, volume.ConfigMap.Name)
	if err := cl.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
		t.Fatal(err)
	}
	required = "b"
	policy.Spec.Files[1].ConfigMapRef.Key = &required
	if err := cl.Update(ctx, policy); err != nil {
		t.Fatal(err)
	}
	reconcile()
	after := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, after); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before.Spec.Template, after.Spec.Template) {
		t.Error("changing validation-only required keys must not change the ConfigMap pair or PodTemplate")
	}
	afterVolume, found := findPolicyVolume(after)
	if !found || afterVolume.ConfigMap == nil || afterVolume.ConfigMap.Name != documents.Name || configVolumeCMName(t, after) != config.Name {
		t.Error("changing validation-only required keys must keep both ConfigMap names")
	}
	for _, original := range []*corev1.ConfigMap{config, documents} {
		if got := fetchConfigMap(t, cl, original.Name); !maps.Equal(got.Data, original.Data) {
			t.Errorf("ConfigMap %q content unexpectedly changed", original.Name)
		}
	}

	// RequiredKeys still validates explicitly named keys even though the entire
	// source is mounted; removing b must gate publication, not silently succeed.
	if err := cl.Get(ctx, client.ObjectKeyFromObject(source), source); err != nil {
		t.Fatal(err)
	}
	delete(source.Data, "b")
	if err := cl.Update(ctx, source); err != nil {
		t.Fatal(err)
	}
	reconcile()
	current := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, current); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	if condition == nil || condition.Status != metav1.ConditionFalse || !strings.Contains(condition.Message, `lacks key "b"`) {
		t.Errorf("missing required key must be unresolved: %+v", condition)
	}
	for _, original := range []*corev1.ConfigMap{config, documents} {
		if got := fetchConfigMap(t, cl, original.Name); !maps.Equal(got.Data, original.Data) || got.ResourceVersion != original.ResourceVersion {
			t.Errorf("ConfigMap %q changed while references were unresolved", original.Name)
		}
	}
}

func TestMountLayoutKey_PolicyDocumentNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		before, after []string
	}{
		{"add", []string{"/etc/praxis/policies/default_a.yaml"}, []string{"/etc/praxis/policies/default_a.yaml", "/etc/praxis/policies/default_b.yaml"}},
		{"remove nonlast", []string{"/etc/praxis/policies/default_a.yaml", "/etc/praxis/policies/default_b.yaml"}, []string{"/etc/praxis/policies/default_b.yaml"}},
		{"rename Policy", []string{"/etc/praxis/policies/default_a.yaml"}, []string{"/etc/praxis/policies/default_b.yaml"}},
		{"rename chain", []string{"/etc/praxis/policies/a_default_guard.yaml"}, []string{"/etc/praxis/policies/b_default_guard.yaml"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			before, err := mountLayoutKey(nil, tc.before, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			after, err := mountLayoutKey(nil, tc.after, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if before == after {
				t.Fatalf("changed generated document names must change the layout key: %v -> %v", tc.before, tc.after)
			}
		})
	}

	t.Run("order independent without changing input", func(t *testing.T) {
		t.Parallel()
		names := []string{"/etc/praxis/policies/default_b.yaml", "/etc/praxis/policies/default_a.yaml"}
		original := slices.Clone(names)
		first, err := mountLayoutKey(nil, names, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(names, original) {
			t.Fatalf("hashing changed the caller's document names: got %v, want %v", names, original)
		}
		slices.Reverse(names)
		second, err := mountLayoutKey(nil, names, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if first != second {
			t.Fatalf("reordering document names changed the key: %q -> %q", first, second)
		}
	})
}

func TestReconcileProxy_PolicyReplacementKeepsPublishedPairUntilRollout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := policyRefProxy()
	first := guardPolicy("kind: first\n")
	second := guardPolicy("kind: second\n")
	second.Name = "replacement"
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}, &appsv1.Deployment{}).
		WithObjects(proxy, first, second).Build()
	reconciler := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	reconcile := func() {
		t.Helper()
		if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}
	readPair := func() (*appsv1.Deployment, *corev1.ConfigMap, *corev1.ConfigMap) {
		t.Helper()
		deploy := &appsv1.Deployment{}
		if err := cl.Get(ctx, key, deploy); err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		volume, found := findPolicyVolume(deploy)
		if !found || volume.ConfigMap == nil {
			t.Fatal("deployment must mount policy documents")
		}
		return deploy, fetchConfigMap(t, cl, configVolumeCMName(t, deploy)), fetchConfigMap(t, cl, volume.ConfigMap.Name)
	}

	reconcile()
	oldDeploy, oldConfig, oldDocuments := readPair()
	if oldDocuments.Data["default_guard.yaml"] != first.Spec.Document {
		t.Fatalf("initial documents = %v, want first Policy", oldDocuments.Data)
	}

	current := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, current); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	current.Spec.FilterChains[0].Filters[0].Ref.Name = second.Name
	if err := cl.Update(ctx, current); err != nil {
		t.Fatalf("replace Policy reference: %v", err)
	}
	reconcile()
	newDeploy, newConfig, newDocuments := readPair()
	if oldConfig.Name == newConfig.Name || oldDocuments.Name == newDocuments.Name {
		t.Errorf("Policy replacement must publish a new pair: config %q -> %q, documents %q -> %q",
			oldConfig.Name, newConfig.Name, oldDocuments.Name, newDocuments.Name)
	}
	if reflect.DeepEqual(oldDeploy.Spec.Template, newDeploy.Spec.Template) {
		t.Error("Policy filename change must update the PodTemplate")
	}
	if strings.TrimPrefix(newConfig.Name, "gw-config-") != strings.TrimPrefix(newDocuments.Name, "gw-policies-") {
		t.Error("config and documents must share the same layout key")
	}
	if len(newDocuments.Data) != 1 || newDocuments.Data["default_replacement.yaml"] != second.Spec.Document {
		t.Errorf("new documents = %v, want only the replacement Policy", newDocuments.Data)
	}
	config := newConfig.Data[configFileName]
	if !strings.Contains(config, "/etc/praxis/policies/default_replacement.yaml") ||
		strings.Contains(config, "/etc/praxis/policies/default_guard.yaml") {
		t.Errorf("new config must reference the replacement document: %s", config)
	}

	// Pods from the previous template may still read either old ConfigMap.
	// Publishing the new pair must leave both old resources and their data intact.
	for _, old := range []*corev1.ConfigMap{oldConfig, oldDocuments} {
		retained := fetchConfigMap(t, cl, old.Name)
		if !maps.Equal(retained.Data, old.Data) {
			t.Errorf("old ConfigMap %q changed before rollout: got %v, want %v", old.Name, retained.Data, old.Data)
		}
	}
	if t.Failed() {
		return
	}

	newDeploy.Status = appsv1.DeploymentStatus{
		ObservedGeneration: newDeploy.Generation,
		Replicas:           1,
		UpdatedReplicas:    1,
		AvailableReplicas:  1,
	}
	if err := cl.Status().Update(ctx, newDeploy); err != nil {
		t.Fatalf("complete rollout: %v", err)
	}
	reconcile()
	for _, old := range []*corev1.ConfigMap{oldConfig, oldDocuments} {
		if err := cl.Get(ctx, client.ObjectKeyFromObject(old), &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
			t.Errorf("old ConfigMap %q must be pruned after rollout: %v", old.Name, err)
		}
	}
	for _, kept := range []*corev1.ConfigMap{newConfig, newDocuments} {
		if got := fetchConfigMap(t, cl, kept.Name); !maps.Equal(got.Data, kept.Data) {
			t.Errorf("current ConfigMap %q changed during pruning: got %v, want %v", kept.Name, got.Data, kept.Data)
		}
	}
}
