package praxis

import (
	"errors"
	"io"
	"net/url"
	"strings"
	"testing"

	yamlv3 "go.yaml.in/yaml/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func policyDocumentFixture(document string) *praxisv1alpha1.Policy {
	return &praxisv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
		Spec: praxisv1alpha1.PolicySpec{
			Document: document,
			Files: []praxisv1alpha1.FileReference{{
				Name: "keys", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys"},
			}},
		},
	}
}

func TestPolicyDocumentRejectsAmbiguousYAML(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, document string }{
		{"empty document", ""},
		{"comment only", "# no document\n"},
		{"second document", "file: praxis://files/keys\n---\nother: retained\n"},
		{"empty second document", "file: praxis://files/keys\n---\n"},
		{"malformed second document", "file: praxis://files/keys\n---\nother: [\n"},
		{"malformed trailing content", "file: praxis://files/keys\n...\nother: [\n"},
		{"duplicate keys", "file: praxis://files/keys\nmode: first\nmode: second\n"},
		{"nested duplicate keys", "file: praxis://files/keys\nnested:\n  mode: first\n  mode: second\n"},
		{"alias duplicate keys", "file: praxis://files/keys\n&key mode: first\n*key: second\n"},
		{"collection mapping key", "? &key [praxis://files/keys]\n: unchanged\ncopy: *key\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Validate through the renderer too: a rejected document must not be
			// collected for publication, even when a Policy declares no files.
			for _, withFiles := range []bool{false, true} {
				policy := policyDocumentFixture(tc.document)
				if !withFiles {
					policy.Spec.Files = nil
					policy.Spec.Document = strings.ReplaceAll(policy.Spec.Document, "praxis://files/keys", "ordinary")
				}
				_, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), policyFileRefSpec(""), "default", "")
				if err == nil {
					t.Errorf("withFiles=%v: expected ambiguous or trailing YAML to be rejected", withFiles)
				} else if !strings.Contains(err.Error(), "default/guard") {
					t.Errorf("error must identify the Policy: %v", err)
				}
			}
		})
	}
}

func TestPolicyDocumentPreservesYAMLSemantics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, document string }{
		{"explicit document boundaries", "---\nfile: praxis://files/keys\n...\n# trailing comment\n"},
		{"implicit null document", "---\n"},
		{"non-specific tagged null document", "!"},
		{"explicit null document", "null\n"},
		{"implicit null in flow mapping", "file: praxis://files/keys\nvalues: {unset}\n"},
		{"implicit null mapping key", "file: praxis://files/keys\nvalues: {? : unchanged}\n"},
		{"literal block stripped", "file: praxis://files/keys\ntext: |-\n  first\n  second\n"},
		{"literal block clipped", "file: praxis://files/keys\ntext: |\n  first\n  second\n"},
		{"literal block kept", "file: praxis://files/keys\ntext: |+\n  first\n  second\n\n\n"},
		{"folded block", "file: praxis://files/keys\ntext: >-\n  first\n  second\n\n  third\n"},
		{"multiline URI text", "file: praxis://files/keys\ntext: |\n  prefix praxis://files/keys\n  suffix\n"},
		{"literal block exact URI", "file: |-\n  praxis://files/keys\n"},
		{"folded block exact URI", "file: >-\n  praxis://files/keys\n"},
		{"quoted URIs", "single: 'praxis://files/keys'\ndouble: \"praxis://files/keys\"\nroot: \"praxis://files\"\n"},
		{"escaped URI", "file: \"praxis:\\x2f\\u002ffiles/keys\"\n"},
		{"percent encoded URI name", "file: praxis://files/%6beys\n"},
		{"escaped unrelated text", "file: praxis://files/keys\ntext: \"line\\nnext\\t\\\"quoted\\\"\\\\end\"\n"},
		{"container aliases", "defaults: &defaults\n  file: praxis://files/keys\n  mode: unchanged\ncopy: *defaults\nlist: &list [praxis://files/keys, ordinary]\nlistCopy: *list\n"},
		{"merge keys", "defaults: &defaults\n  file: praxis://files/keys\n  mode: unchanged\ncopy:\n  <<: *defaults\n  mode: override\n"},
		{"merge sequence", "first: &first {file: praxis://files/keys}\nsecond: &second {mode: unchanged}\ncopy: {<<: [*first, *second]}\n"},
		{"custom tags", "file: praxis://files/keys\nscalar: !opaque 00123\nmap: !record {name: unchanged}\nlist: !items [one, two]\n"},
		{"URI scalar key aliases", "&key praxis://files/keys: untouched\nnested: [*key]\nroot: &root praxis://files\n? *root\n: unchanged\ncopy: *root\n"},
		{"numeric and scalar tags", "file: praxis://files/keys\nbig: 9007199254740993\nfloat: 0.1234567890123456789\nquoted: '01'\nstring: !!str true\nboolean: true\nnull: null\ntime: 2026-12-07T09:10:11Z\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			policy := policyDocumentFixture(tc.document)
			published, err := rewritePolicyDocument(policy, "main")
			if err != nil {
				t.Fatalf("rewrite supported YAML: %v", err)
			}
			assertPolicyDocumentSemantics(t, tc.document, published)
			if policy.Spec.Document != tc.document {
				t.Fatalf("stored document changed: %q", policy.Spec.Document)
			}
		})
	}
}

func FuzzPolicyDocumentRendering(f *testing.F) {
	for _, document := range []string{
		"", "# no document\n", "!", "---\n",
		"file: praxis://files/keys\n", "root: praxis://files\n",
		"text: |+\n  first\n  second\n\n", "file: >-\n  praxis://files/keys\n",
		"file: \"praxis:\\x2f\\u002ffiles/keys\"\n",
		"file: praxis://files/%6beys\n",
		"defaults: &defaults {file: praxis://files/keys}\ncopy: {<<: *defaults}\n",
		"&key praxis://files/keys: unchanged\ncopy: *key\n",
		"file: praxis://files/keys\nvalue: !opaque 00123\n",
		"file: praxis://files/keys\nbig: 9007199254740993\nfloat: 0.1234567890123456789\n",
		"file: praxis://files/keys\n---\nother: retained\n",
		"file: praxis://files/keys\n---\nother: [\n",
		"file: praxis://files/keys\nmode: first\nmode: second\n",
	} {
		f.Add(document)
	}
	f.Fuzz(func(t *testing.T, document string) {
		// The structured lane must succeed for every fuzz input. The arbitrary
		// lane also exercises rejection and parser/alias edge cases.
		generated, err := yamlv3.Marshal(map[string]any{
			"text":   "literal " + document,
			"file":   "praxis://files/keys",
			"root":   "praxis://files",
			"nested": []string{"praxis://files/keys"},
		})
		if err != nil {
			t.Fatal(err)
		}
		structured := string(generated)
		for _, input := range []string{structured, document} {
			policy := policyDocumentFixture(input)
			published, err := rewritePolicyDocument(policy, "main")
			if policy.Spec.Document != input {
				t.Fatal("rendering mutated the original Policy document")
			}
			if err != nil {
				if input == structured {
					t.Fatalf("rejected generated valid YAML: %v", err)
				}
				continue
			}
			assertPolicyDocumentSemantics(t, input, published)
		}
	})
}

// assertPolicyDocumentSemantics compares parsed meaning, not emitter formatting.
// The expected substitutions are literal paths, independent of the production
// resolver. Aliases are compared through their targets so copying a scalar
// alias is allowed while changing an aliased mapping key is detected.
func assertPolicyDocumentSemantics(t testing.TB, original, published string) {
	t.Helper()
	parse := func(text string) *yamlv3.Node {
		t.Helper()
		decoder := yamlv3.NewDecoder(strings.NewReader(text))
		var doc yamlv3.Node
		if err := decoder.Decode(&doc); err != nil {
			t.Fatalf("accepted document cannot be parsed: %v; document=%q", err, text)
		}
		var trailing yamlv3.Node
		if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
			t.Fatalf("accepted document has trailing YAML: %v; document=%q", err, text)
		}
		return &doc
	}
	type pair struct {
		before, after *yamlv3.Node
		key           bool
	}
	seen := make(map[pair]bool)
	var compare func(*yamlv3.Node, *yamlv3.Node, bool)
	compare = func(before, after *yamlv3.Node, key bool) {
		t.Helper()
		if before.Kind == yamlv3.AliasNode {
			before = before.Alias
		}
		if after.Kind == yamlv3.AliasNode {
			after = after.Alias
		}
		p := pair{before, after, key}
		if seen[p] {
			return
		}
		seen[p] = true
		if before.Kind != after.Kind || before.Tag != after.Tag || len(before.Content) != len(after.Content) {
			t.Fatalf("node type or structure changed: before=%+v after=%+v", before, after)
		}
		if before.Kind == yamlv3.ScalarNode {
			want := before.Value
			if !key && before.Tag == "!!str" {
				switch want {
				case "praxis://files":
					want = "/var/run/praxis/filter-chains/main/files"
				default:
					if suffix, reference := strings.CutPrefix(want, "praxis://files/"); reference {
						if name, err := url.PathUnescape(suffix); err == nil && name == "keys" {
							want = "/var/run/praxis/filter-chains/main/files/default/api-keys"
						}
					}
				}
			}
			if after.Value != want {
				t.Fatalf("scalar changed incorrectly (mapping key=%v): got %q, want %q; original=%q; published=%q", key, after.Value, want, original, published)
			}
		}
		for i, child := range before.Content {
			compare(child, after.Content[i], key || before.Kind == yamlv3.MappingNode && i%2 == 0)
		}
	}
	compare(parse(original), parse(published), false)
}
