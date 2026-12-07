package praxis

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func sizedPolicyDocument(size int) string {
	const prefix = "payload: "
	return prefix + strings.Repeat("x", size-len(prefix))
}

func TestValidateConfigMapSizes(t *testing.T) {
	t.Parallel()
	full := strings.Repeat("x", corev1.MaxSecretSize)
	half := strings.Repeat("x", corev1.MaxSecretSize/2)
	for _, tc := range []struct {
		name, config string
		documents    map[string]string
		output       string
		bytes        int
	}{
		{name: "empty"},
		{name: "native exact limit", config: full},
		{name: "native above limit", config: full + "x", output: "native configuration", bytes: corev1.MaxSecretSize + 1},
		{name: "policy exact limit excludes key bytes", documents: map[string]string{"default_guard.yaml": full}},
		{name: "policy above limit", documents: map[string]string{"default_guard.yaml": full + "x"}, output: "policy documents", bytes: corev1.MaxSecretSize + 1},
		{name: "two individually sublimit policies exceed aggregate", documents: map[string]string{"default_first.yaml": half + "x", "default_second.yaml": half + "x"}, output: "policy documents", bytes: corev1.MaxSecretSize + 2},
		{name: "chain copies each count", documents: map[string]string{"a_default_guard.yaml": half + "x", "b_default_guard.yaml": half + "x"}, output: "policy documents", bytes: corev1.MaxSecretSize + 2},
		{name: "shared entry counts once", documents: map[string]string{"default_guard.yaml": half + "x"}},
		{name: "native and policy limits are independent", config: full, documents: map[string]string{"default_guard.yaml": full}},
		{name: "UTF-8 bytes rather than runes", documents: map[string]string{"default_guard.yaml": strings.Repeat("é", corev1.MaxSecretSize/2+1)}, output: "policy documents", bytes: corev1.MaxSecretSize + 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateConfigMapSizes(tc.config, tc.documents)
			if tc.output == "" {
				if err != nil {
					t.Fatalf("output within independent ConfigMap limits must be accepted: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("oversized output must be rejected")
			}
			if !strings.Contains(err.Error(), tc.output) || !strings.Contains(err.Error(), strconv.Itoa(tc.bytes)+" bytes") || !strings.Contains(err.Error(), strconv.Itoa(corev1.MaxSecretSize)+" bytes") {
				t.Errorf("size error must report output, measured bytes and limit: %v", err)
			}
		})
	}
}

func assertConfigMapSizeFailure(t *testing.T, proxy *praxisv1alpha1.Proxy, output, published string) {
	t.Helper()
	condition := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "ConfigMapSizeLimitExceeded" {
		t.Errorf("Programmed = %+v, want False/ConfigMapSizeLimitExceeded", condition)
	} else {
		if condition.ObservedGeneration != proxy.Generation {
			t.Errorf("observed generation = %d, want %d", condition.ObservedGeneration, proxy.Generation)
		}
		if !strings.Contains(condition.Message, output) || !strings.Contains(condition.Message, strconv.Itoa(corev1.MaxSecretSize)) || strings.Contains(condition.Message, "xxxxxxxx") {
			t.Errorf("size message must identify output and limit without document contents: %q", condition.Message)
		}
	}
	for _, conditionType := range []string{praxisv1alpha1.ConditionTypeAccepted, praxisv1alpha1.ConditionTypeResolvedRefs} {
		condition := apimeta.FindStatusCondition(proxy.Status.Conditions, conditionType)
		if condition == nil || condition.Status != metav1.ConditionTrue {
			t.Errorf("%s = %+v, want True for otherwise valid resolved input", conditionType, condition)
		}
	}
	if proxy.Status.DesiredRevision == "" || proxy.Status.PublishedRevision != published {
		t.Errorf("revision intent/publication = %q/%q, want nonempty intent and published %q", proxy.Status.DesiredRevision, proxy.Status.PublishedRevision, published)
	}
}

func TestReconcileProxy_ConfigMapSizePreflight(t *testing.T) {
	t.Parallel()
	for _, output := range []string{"native configuration", "policy documents"} {
		t.Run(output, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			scheme := proxyTestScheme(t)
			proxy := guardTestProxy()
			proxy.Generation = 7
			objects := []client.Object{proxy}
			if output == "native configuration" {
				proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte(`{"payload":"` + strings.Repeat("x", corev1.MaxSecretSize) + `"}`)}
			} else {
				proxy.Spec.FilterChains = policyRefProxy().Spec.FilterChains
				first := guardPolicy(sizedPolicyDocument(corev1.MaxSecretSize/2 + 1))
				second := guardPolicy(first.Spec.Document)
				second.Name = "second"
				proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, praxisv1alpha1.FilterEntry{
					Name: "second", Ref: &praxisv1alpha1.FilterReference{Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: second.Name},
				})
				objects = append(objects, first, second)
			}
			cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(objects...).Build()
			reconciler := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
			key := client.ObjectKeyFromObject(proxy)
			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			if err != nil || result.RequeueAfter != 0 {
				t.Fatalf("size rejection must be terminal in status: result=%+v, error=%v", result, err)
			}
			if err := cl.Get(ctx, key, proxy); err != nil {
				t.Fatal(err)
			}
			assertConfigMapSizeFailure(t, proxy, output, "")
			for _, child := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}} {
				if err := cl.Get(ctx, key, child); !apierrors.IsNotFound(err) {
					t.Errorf("oversized output must not publish %T: %v", child, err)
				}
			}
			var configMaps corev1.ConfigMapList
			if err := cl.List(ctx, &configMaps); err != nil {
				t.Fatal(err)
			}
			if len(configMaps.Items) != 0 {
				t.Errorf("size preflight must run before the first ConfigMap write; got %d ConfigMaps", len(configMaps.Items))
			}
		})
	}
}

func TestReconcileProxy_OversizedPolicyEditPreservesPublicationAndRecovers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := policyRefProxy()
	proxy.Generation = 3
	policy := guardPolicy("payload: initial\n")
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, policy).Build()
	reconciler := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	reconcile := func() {
		t.Helper()
		result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		if err != nil || result.RequeueAfter != 0 {
			t.Fatalf("reconcile: result=%+v, error=%v", result, err)
		}
	}
	reconcile()
	if err := cl.Get(ctx, key, proxy); err != nil {
		t.Fatal(err)
	}
	published := proxy.Status.PublishedRevision
	if published == "" {
		t.Fatal("initial configuration must be published")
	}
	deploy := &appsv1.Deployment{}
	service := &corev1.Service{}
	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, key, service); err != nil {
		t.Fatal(err)
	}
	var configMaps corev1.ConfigMapList
	if err := cl.List(ctx, &configMaps); err != nil {
		t.Fatal(err)
	}
	if len(configMaps.Items) != 2 {
		t.Fatalf("initial publication has %d ConfigMaps, want matching pair", len(configMaps.Items))
	}
	// Change startup intent as well as document content so an accidental
	// publication would advance PublishedRevision and alter the Deployment.
	proxy.Spec.Image += "-updated"
	proxy.Generation++
	if err := cl.Update(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
		t.Fatal(err)
	}
	policy.Spec.Document = sizedPolicyDocument(corev1.MaxSecretSize + 1)
	if err := cl.Update(ctx, policy); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := cl.Get(ctx, key, proxy); err != nil {
		t.Fatal(err)
	}
	assertConfigMapSizeFailure(t, proxy, "policy documents", published)
	if proxy.Status.DesiredRevision == published {
		t.Error("oversized edit must record new revision intent without publishing it")
	}
	for _, before := range []client.Object{deploy, service, &configMaps.Items[0], &configMaps.Items[1]} {
		after := before.DeepCopyObject().(client.Object)
		if err := cl.Get(ctx, client.ObjectKeyFromObject(before), after); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before, after) {
			t.Errorf("oversized edit changed previously published %T %q", before, before.GetName())
		}
	}

	if err := cl.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
		t.Fatal(err)
	}
	policy.Spec.Document = "payload: recovered\n"
	if err := cl.Update(ctx, policy); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := cl.Get(ctx, key, proxy); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != "ConfigPublished" {
		t.Errorf("valid edit must recover publication: %+v", condition)
	}
	if proxy.Status.PublishedRevision == published || proxy.Status.PublishedRevision != proxy.Status.DesiredRevision {
		t.Error("recovery must publish the updated revision intent")
	}
	volume, found := findPolicyVolume(deploy)
	if !found || volume.ConfigMap == nil {
		t.Fatal("deployment must mount policy documents")
	}
	if got := fetchConfigMap(t, cl, volume.ConfigMap.Name).Data["default_guard.yaml"]; got != policy.Spec.Document {
		t.Errorf("recovered document = %q, want %q", got, policy.Spec.Document)
	}
}
