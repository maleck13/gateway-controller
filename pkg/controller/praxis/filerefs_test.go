package praxis

import (
	"slices"
	"testing"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func TestParseFileURI(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		value       string
		wantName    string
		wantRoot    bool
		wantHandled bool // value is addressed to the praxis:// scheme
		wantErr     bool // handled but malformed
	}{
		{
			name:        "named reference",
			value:       "praxis://files/metering-auth",
			wantName:    "metering-auth",
			wantRoot:    false,
			wantHandled: true,
		},
		{
			name:        "chain root",
			value:       "praxis://files",
			wantName:    "",
			wantRoot:    true,
			wantHandled: true,
		},
		{
			name:        "extra path segments is handled but invalid",
			value:       "praxis://files/a/b",
			wantHandled: true,
			wantErr:     true,
		},
		{
			name:        "trailing slash is handled but invalid",
			value:       "praxis://files/metering-auth/",
			wantHandled: true,
			wantErr:     true,
		},
		{
			name:        "query is handled but invalid",
			value:       "praxis://files/metering-auth?x=1",
			wantHandled: true,
			wantErr:     true,
		},
		{
			name:        "fragment is handled but invalid",
			value:       "praxis://files/metering-auth#f",
			wantHandled: true,
			wantErr:     true,
		},
		{
			name:        "non-files host is handled but invalid",
			value:       "praxis://other/metering-auth",
			wantHandled: true,
			wantErr:     true,
		},
		{
			name:        "user info is handled but invalid",
			value:       "praxis://user@files/metering-auth",
			wantHandled: true,
			wantErr:     true,
		},
		{
			name:        "trailing query delimiter is handled but invalid",
			value:       "praxis://files/metering-auth?",
			wantHandled: true,
			wantErr:     true,
		},
		{
			name:        "trailing fragment delimiter is handled but invalid",
			value:       "praxis://files/metering-auth#",
			wantHandled: true,
			wantErr:     true,
		},
		{
			name:        "trailing query on the bare root is handled but invalid",
			value:       "praxis://files?",
			wantHandled: true,
			wantErr:     true,
		},
		{
			name:        "empty name segment is handled but invalid",
			value:       "praxis://files/",
			wantHandled: true,
			wantErr:     true,
		},
		{
			name:        "non-praxis string is not handled",
			value:       "just a string",
			wantHandled: false,
		},
		{
			name:        "unrelated scheme is not handled",
			value:       "https://files/metering-auth",
			wantHandled: false,
		},
		{
			name:        "empty string is not handled",
			value:       "",
			wantHandled: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			name, isRoot, handled, err := parseFileURI(tt.value)
			if handled != tt.wantHandled {
				t.Fatalf("parseFileURI(%q) handled = %v, want %v", tt.value, handled, tt.wantHandled)
			}
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseFileURI(%q) expected error, got nil", tt.value)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseFileURI(%q) unexpected error: %v", tt.value, err)
			}
			if !handled {
				return
			}
			if name != tt.wantName {
				t.Errorf("parseFileURI(%q) name = %q, want %q", tt.value, name, tt.wantName)
			}
			if isRoot != tt.wantRoot {
				t.Errorf("parseFileURI(%q) isRoot = %v, want %v", tt.value, isRoot, tt.wantRoot)
			}
		})
	}
}

func TestFilePath(t *testing.T) {
	t.Parallel()

	key := "token"

	tests := []struct {
		name      string
		chain     string
		namespace string
		source    string
		key       *string
		want      string
		wantErr   bool
	}{
		{
			name:      "metering example with key",
			chain:     "inference",
			namespace: "grid-demo",
			source:    "metering-provider",
			key:       &key,
			want:      "/var/run/praxis/filter-chains/inference/files/grid-demo/metering-provider/token",
		},
		{
			name:      "whole source, no key",
			chain:     "inference",
			namespace: "grid-demo",
			source:    "metering-provider",
			key:       nil,
			want:      "/var/run/praxis/filter-chains/inference/files/grid-demo/metering-provider",
		},
		{
			name:      "source containing .. rejected",
			chain:     "inference",
			namespace: "grid-demo",
			source:    "../../etc",
			key:       nil,
			wantErr:   true,
		},
		{
			name:      "key containing .. escapes root",
			chain:     "inference",
			namespace: "grid-demo",
			source:    "metering-provider",
			key:       new("../../../etc/passwd"),
			wantErr:   true,
		},
		{
			name:      "namespace containing slash rejected",
			chain:     "inference",
			namespace: "grid-demo/../other",
			source:    "metering-provider",
			key:       nil,
			wantErr:   true,
		},
		{
			name:      "source containing backslash rejected",
			chain:     "inference",
			namespace: "grid-demo",
			source:    "credentials\\path",
			wantErr:   true,
		},
		{
			name:      "key containing NUL rejected",
			chain:     "inference",
			namespace: "grid-demo",
			source:    "credentials",
			key:       new("token\x00path"),
			wantErr:   true,
		},
		{
			name:      "chain containing .. escapes root",
			chain:     "../escape",
			namespace: "grid-demo",
			source:    "creds",
			key:       &key,
			wantErr:   true,
		},
		{
			name:      "chain of dotdot segments escapes root",
			chain:     "../../..",
			namespace: "grid-demo",
			source:    "creds",
			key:       &key,
			wantErr:   true,
		},
		{
			name:      "chain normalizing into another chain rejected",
			chain:     "a/../inference",
			namespace: "grid-demo",
			source:    "creds",
			key:       &key,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := filePath(tt.chain, tt.namespace, tt.source, tt.key)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("filePath() expected error, got path %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("filePath() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("filePath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestValidatePathComponent(t *testing.T) {
	t.Parallel()

	for _, component := range []string{"", ".", "..", "a/b", "a\\b", "a\x00b"} {
		if err := validatePathComponent(component); err == nil {
			t.Errorf("validatePathComponent(%q) succeeded, want error", component)
		}
	}
	for _, component := range []string{"a", "a.b", "..data"} {
		if err := validatePathComponent(component); err != nil {
			t.Errorf("validatePathComponent(%q): %v", component, err)
		}
	}
}

func TestChainFilesRoot(t *testing.T) {
	t.Parallel()

	if got, want := chainFilesRoot("inference"), "/var/run/praxis/filter-chains/inference/files"; got != want {
		t.Errorf("chainFilesRoot() = %q, want %q", got, want)
	}
}

func TestPlanProjections(t *testing.T) {
	t.Parallel()

	keyA := "a"
	keyB := "b"

	t.Run("two refs to one secret union keys", func(t *testing.T) {
		t.Parallel()

		refs := []praxisv1alpha1.FileReference{
			{
				Name:      "ref-a",
				SecretRef: &praxisv1alpha1.FileSourceRef{Name: "creds", Key: &keyA},
			},
			{
				Name:      "ref-b",
				SecretRef: &praxisv1alpha1.FileSourceRef{Name: "creds", Key: &keyB},
			},
		}

		got, err := planProjections("inference", "grid-demo", refs)
		if err != nil {
			t.Fatalf("planProjections() unexpected error: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("planProjections() got %d projections, want 1: %+v", len(got), got)
		}
		proj := got[0]
		if proj.Chain != "inference" || proj.Kind != sourceKindSecret || proj.Namespace != "grid-demo" || proj.Source != "creds" {
			t.Errorf("unexpected projection: %+v", proj)
		}
		if proj.WholeSource {
			t.Errorf("expected WholeSource=false, got true")
		}
		if want := "/var/run/praxis/filter-chains/inference/files/grid-demo/creds"; proj.Path != want {
			t.Errorf("Path = %q, want %q", proj.Path, want)
		}
		if want := []string{"a", "b"}; !slices.Equal(proj.Keys, want) {
			t.Errorf("Keys = %v, want %v", proj.Keys, want)
		}
		// A keyed (non-whole-source) projection carries the same keys in
		// RequiredKeys, since every selected key is also required present.
		if want := []string{"a", "b"}; !slices.Equal(proj.RequiredKeys, want) {
			t.Errorf("RequiredKeys = %v, want %v", proj.RequiredKeys, want)
		}
	})

	t.Run("keyed plus whole-source ref yields whole source", func(t *testing.T) {
		t.Parallel()

		refs := []praxisv1alpha1.FileReference{
			{
				Name:      "ref-a",
				SecretRef: &praxisv1alpha1.FileSourceRef{Name: "creds", Key: &keyA},
			},
			{
				Name:      "ref-whole",
				SecretRef: &praxisv1alpha1.FileSourceRef{Name: "creds"},
			},
		}

		got, err := planProjections("inference", "grid-demo", refs)
		if err != nil {
			t.Fatalf("planProjections() unexpected error: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("planProjections() got %d projections, want 1: %+v", len(got), got)
		}
		proj := got[0]
		if !proj.WholeSource {
			t.Errorf("expected WholeSource=true, got false")
		}
		if proj.Keys != nil {
			t.Errorf("expected Keys=nil for whole source, got %v", proj.Keys)
		}
		// The keyed sibling's key survives in RequiredKeys even though the
		// whole source is mounted, so resolution still validates it.
		if want := []string{"a"}; !slices.Equal(proj.RequiredKeys, want) {
			t.Errorf("RequiredKeys = %v, want %v", proj.RequiredKeys, want)
		}
	})

	t.Run("same-name secret and configmap collide", func(t *testing.T) {
		t.Parallel()

		refs := []praxisv1alpha1.FileReference{
			{
				Name:      "ref-secret",
				SecretRef: &praxisv1alpha1.FileSourceRef{Name: "shared-name"},
			},
			{
				Name:         "ref-configmap",
				ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "shared-name"},
			},
		}

		_, err := planProjections("inference", "security", refs)
		if err == nil {
			t.Fatalf("planProjections() expected error for Secret/ConfigMap name collision")
		}
	})

	t.Run("distinct sources produce distinct projections", func(t *testing.T) {
		t.Parallel()

		refs := []praxisv1alpha1.FileReference{
			{
				Name:      "ref-a",
				SecretRef: &praxisv1alpha1.FileSourceRef{Name: "secret-a"},
			},
			{
				Name:         "ref-b",
				ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "configmap-b"},
			},
		}

		got, err := planProjections("ingress", "grid-demo", refs)
		if err != nil {
			t.Fatalf("planProjections() unexpected error: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("planProjections() got %d projections, want 2: %+v", len(got), got)
		}
		for _, proj := range got {
			if proj.Chain != "ingress" {
				t.Errorf("projection.Chain = %q, want %q", proj.Chain, "ingress")
			}
		}
	})
}

func TestMountLayoutKey(t *testing.T) {
	t.Parallel()

	t.Run("empty layouts have a stable key", func(t *testing.T) {
		t.Parallel()

		got, err := mountLayoutKey(nil, nil, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey() unexpected error: %v", err)
		}
		empty, err := mountLayoutKey([]sourceProjection{}, []string{}, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got == "" || got != empty {
			t.Errorf("empty layouts have inconsistent keys: %q and %q", got, empty)
		}
	})

	t.Run("order independent: reordering chains does not change the key", func(t *testing.T) {
		t.Parallel()

		projsA := []sourceProjection{
			{Chain: "ingress", Kind: sourceKindSecret, Namespace: "default", Source: "creds"},
			{Chain: "egress", Kind: sourceKindConfigMap, Namespace: "default", Source: "shared"},
		}
		projsB := []sourceProjection{
			{Chain: "egress", Kind: sourceKindConfigMap, Namespace: "default", Source: "shared"},
			{Chain: "ingress", Kind: sourceKindSecret, Namespace: "default", Source: "creds"},
		}

		keyA, err := mountLayoutKey(projsA, nil, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(a) unexpected error: %v", err)
		}
		keyB, err := mountLayoutKey(projsB, nil, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(b) unexpected error: %v", err)
		}
		if keyA == "" || keyA != keyB {
			t.Errorf("mountLayoutKey() = %q and %q, want equal non-empty keys", keyA, keyB)
		}
	})

	t.Run("a different source set yields a different key", func(t *testing.T) {
		t.Parallel()

		projsA := []sourceProjection{
			{Chain: "ingress", Kind: sourceKindSecret, Namespace: "default", Source: "creds"},
		}
		projsB := []sourceProjection{
			{Chain: "ingress", Kind: sourceKindSecret, Namespace: "default", Source: "other-creds"},
		}

		keyA, err := mountLayoutKey(projsA, nil, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(a) unexpected error: %v", err)
		}
		keyB, err := mountLayoutKey(projsB, nil, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(b) unexpected error: %v", err)
		}
		if keyA == keyB {
			t.Errorf("mountLayoutKey() = %q for both, want distinct keys for distinct sources", keyA)
		}
	})

	// The key must depend on the selected keys, not only the source: two
	// projections for the same source selecting different keys mount a
	// different set of files and so must key differently (PR #137 item A —
	// guards against the hash dropping Keys).
	t.Run("different selected keys for the same source yield a different key", func(t *testing.T) {
		t.Parallel()

		projsA := []sourceProjection{
			{Chain: "ingress", Kind: sourceKindSecret, Namespace: "default", Source: "creds", Keys: []string{"token"}},
		}
		projsB := []sourceProjection{
			{Chain: "ingress", Kind: sourceKindSecret, Namespace: "default", Source: "creds", Keys: []string{"secret"}},
		}

		keyA, err := mountLayoutKey(projsA, nil, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(a) unexpected error: %v", err)
		}
		keyB, err := mountLayoutKey(projsB, nil, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(b) unexpected error: %v", err)
		}
		if keyA == keyB {
			t.Errorf("mountLayoutKey() = %q for both, want distinct keys when Keys differ", keyA)
		}
	})

	// Whole-source and keyed projections of the same source mount different
	// file sets (every key vs a selected subset), so WholeSource must change
	// the key too.
	t.Run("whole-source and keyed projections of one source yield different keys", func(t *testing.T) {
		t.Parallel()

		keyed := []sourceProjection{
			{Chain: "ingress", Kind: sourceKindSecret, Namespace: "default", Source: "creds", Keys: []string{"token"}},
		}
		whole := []sourceProjection{
			{Chain: "ingress", Kind: sourceKindSecret, Namespace: "default", Source: "creds", WholeSource: true},
		}

		keyedKey, err := mountLayoutKey(keyed, nil, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(keyed, nil) unexpected error: %v", err)
		}
		wholeKey, err := mountLayoutKey(whole, nil, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(whole, nil) unexpected error: %v", err)
		}
		if keyedKey == wholeKey {
			t.Errorf("mountLayoutKey() = %q for both, want distinct keys for keyed vs whole-source", keyedKey)
		}
	})

	// A file-less Policy adds no projections but makes the pod mount the
	// policy-documents volume, so its presence must give a non-empty key
	// distinct from the no-mount case; otherwise the config ConfigMap is
	// overwritten in place while pods that predate the volume still run.
	t.Run("policy documents present yields a non-empty key with no projections", func(t *testing.T) {
		t.Parallel()

		got, err := mountLayoutKey(nil, []string{"default_guard.yaml"}, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(nil, documents) unexpected error: %v", err)
		}
		if got == "" {
			t.Errorf("mountLayoutKey(nil, documents) = %q, want non-empty", got)
		}
	})

	// Adding or removing the policy-documents mount must change the key for a
	// given projection set, so the transition rolls onto a fresh ConfigMap name.
	t.Run("policy-documents presence changes the key", func(t *testing.T) {
		t.Parallel()

		projs := []sourceProjection{
			{Chain: "ingress", Kind: sourceKindSecret, Namespace: "default", Source: "creds"},
		}
		without, err := mountLayoutKey(projs, nil, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(projs, nil) unexpected error: %v", err)
		}
		with, err := mountLayoutKey(projs, []string{"default_guard.yaml"}, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(projs, documents) unexpected error: %v", err)
		}
		if without == with {
			t.Errorf("mountLayoutKey() = %q with and without policy documents, want distinct keys", without)
		}
	})

	// Validation-only keys do not change the mounted files.
	t.Run("file-only validation keys do not change the layout", func(t *testing.T) {
		t.Parallel()

		projs := []sourceProjection{
			{Chain: "ingress", Kind: sourceKindSecret, Namespace: "default", Source: "creds", WholeSource: true, RequiredKeys: []string{"token"}},
		}
		got, err := mountLayoutKey(projs, nil, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(projs, nil) unexpected error: %v", err)
		}
		projs[0].RequiredKeys = []string{"other"}
		want, err := mountLayoutKey(projs, nil, "", nil)
		if err != nil {
			t.Fatalf("mountLayoutKey(projs, nil) unexpected error: %v", err)
		}
		if got != want {
			t.Errorf("validation-only keys changed layout: %q and %q", got, want)
		}
	})
}
