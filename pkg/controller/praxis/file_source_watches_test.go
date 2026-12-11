package praxis

import (
	"reflect"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func sourceFiles() []praxisv1alpha1.FileReference {
	return []praxisv1alpha1.FileReference{
		{Name: "secret", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "shared"}},
		{Name: "config", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "shared"}},
		{Name: "duplicate", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "shared"}},
		{Name: "token", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "shared"}},
	}
}

func TestExtractFileSourceRefs(t *testing.T) {
	proxy := guardTestProxy()
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Files = sourceFiles()
	// Invalid rendering cannot prevent the spec index from finding dependencies.
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte("invalid JSON")}
	proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters,
		praxisv1alpha1.FilterEntry{Name: "policy", Ref: &praxisv1alpha1.FilterReference{Name: "unrelated"}})
	policy := &praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec: praxisv1alpha1.PolicySpec{Document: ": invalid [", Files: sourceFiles()}}
	for _, obj := range []client.Object{proxy, policy} {
		got := extractFileSourceRefs(obj)
		slices.Sort(got)
		want := []string{"ConfigMap/default/shared", "Secret/default/shared"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%T source keys = %v, want %v", obj, got, want)
		}
		obj.SetNamespace("other")
		for _, key := range extractFileSourceRefs(obj) {
			if key != "Secret/other/shared" && key != "ConfigMap/other/shared" {
				t.Fatalf("source key escaped the consumer namespace: %q", key)
			}
		}
	}
	if got := extractFileSourceRefs(&corev1.Secret{}); len(got) != 0 {
		t.Fatalf("non-consumer indexed sources: %v", got)
	}
}

func TestMapFileSourcesToProxies(t *testing.T) {
	for _, kind := range []sourceKind{sourceKindSecret, sourceKindConfigMap} {
		t.Run(string(kind), func(t *testing.T) {
			inline := guardTestProxy()
			inline.Name = "inline"
			inline.Spec.FilterChains[0].Filters[0].InlineFilter.Files = sourceFiles()
			policy := &praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
				Spec: praxisv1alpha1.PolicySpec{Files: sourceFiles(), Document: "[invalid"}}
			consumer := policyRefProxy()
			consumer.Name = "policy"
			// One Proxy can be an inline, Policy and TLS consumer simultaneously.
			inline.Spec.FilterChains[0].Filters = append(inline.Spec.FilterChains[0].Filters, consumer.Spec.FilterChains[0].Filters...)
			inline.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{CertificateRef: praxisv1alpha1.LocalReference{Name: "shared"}}
			other := inline.DeepCopy()
			other.Namespace = "other"
			other.Spec.FilterChains[0].Filters = other.Spec.FilterChains[0].Filters[:1]
			unrelated := guardTestProxy()
			unrelated.Name = "unrelated"
			secretOnly := guardTestProxy()
			secretOnly.Name = "secret-only"
			secretOnly.Spec.FilterChains[0].Filters[0].InlineFilter.Files = sourceFiles()[:1]
			configOnly := guardTestProxy()
			configOnly.Name = "config-only"
			configOnly.Spec.FilterChains[0].Filters[0].InlineFilter.Files = sourceFiles()[1:2]
			base := proxyTestClientBuilder(proxyTestScheme(t)).
				WithIndex(&praxisv1alpha1.Proxy{}, IndexPolicyRef, extractPolicyRefs).
				WithIndex(&praxisv1alpha1.Proxy{}, IndexTLSSecretRef, extractTLSSecretRefs).
				WithIndex(&praxisv1alpha1.Proxy{}, indexFileSource, extractFileSourceRefs).
				WithIndex(&praxisv1alpha1.Policy{}, indexFileSource, extractFileSourceRefs).
				WithObjects(inline, consumer, policy, other, unrelated, secretOnly, configOnly).Build()
			r := &ProxyReconciler{Client: base, APIReader: base, Scheme: base.Scheme()}
			kindOnly := "default/secret-only"
			if kind == sourceKindConfigMap {
				kindOnly = "default/config-only"
			}
			for _, tc := range []struct {
				namespace, name string
				want            []string
			}{
				{"default", "shared", []string{kindOnly, "default/inline", "default/policy"}},
				{"other", "shared", []string{"other/inline"}},
				{"default", "absent", nil},
			} {
				metadata := &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: string(kind)},
					ObjectMeta: metav1.ObjectMeta{Namespace: tc.namespace, Name: tc.name}}
				var got []string
				for _, req := range r.mapFileSourceToProxies(t.Context(), metadata, kind) {
					got = append(got, req.String())
				}
				slices.Sort(got)
				slices.Sort(tc.want)
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("%s/%s maps to %v, want %v", tc.namespace, tc.name, got, tc.want)
				}
			}
		})
	}
}
