package praxis

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func TestRenderProxyConfig_InlineAndPolicyProjectionMerge(t *testing.T) {
	t.Parallel()
	keyA, keyB := "key-a", "key-b"
	for _, tc := range []struct {
		name           string
		inline, policy praxisv1alpha1.FileReference
		wantSources    []string
		wantKeys       []string
		wantError      string
	}{
		{
			name:        "distinct sources survive",
			inline:      praxisv1alpha1.FileReference{Name: "inline", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "alpha"}},
			policy:      praxisv1alpha1.FileReference{Name: "policy", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "beta"}},
			wantSources: []string{"alpha", "beta"},
		},
		{
			name:        "selected keys are merged",
			inline:      praxisv1alpha1.FileReference{Name: "inline", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "shared", Key: &keyA}},
			policy:      praxisv1alpha1.FileReference{Name: "policy", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "shared", Key: &keyB}},
			wantSources: []string{"shared"}, wantKeys: []string{keyA, keyB},
		},
		{
			name:      "same path across kinds is rejected",
			inline:    praxisv1alpha1.FileReference{Name: "inline", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "shared"}},
			policy:    praxisv1alpha1.FileReference{Name: "policy", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "shared"}},
			wantError: "shared",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := &praxisv1alpha1.Policy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
				Spec:       praxisv1alpha1.PolicySpec{Document: "file: praxis://files/policy\n", Files: []praxisv1alpha1.FileReference{tc.policy}},
			}
			spec := &praxisv1alpha1.ProxySpec{
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{Name: "main", Filters: []praxisv1alpha1.FilterEntry{
					{Name: "inline", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "auth", Files: []praxisv1alpha1.FileReference{tc.inline}}},
					{Name: "policy", Ref: &praxisv1alpha1.FilterReference{Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: policy.Name}},
				}}},
				Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080}},
			}
			got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), spec, "default", "")
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || !strings.Contains(err.Error(), "Secret") || !strings.Contains(err.Error(), "ConfigMap") {
					t.Fatalf("want source-kind collision for %q, got %v", tc.wantError, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var sources []string
			for _, projection := range got.Projections {
				sources = append(sources, projection.Source)
				if projection.Chain != "main" || !slices.Equal(projection.Keys, tc.wantKeys) || !slices.Equal(projection.RequiredKeys, tc.wantKeys) {
					t.Errorf("unexpected merged projection: %+v", projection)
				}
			}
			slices.Sort(sources)
			if !slices.Equal(sources, tc.wantSources) {
				t.Errorf("sources = %v, want %v", sources, tc.wantSources)
			}
		})
	}
}
