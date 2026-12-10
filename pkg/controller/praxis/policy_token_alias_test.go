package praxis

import (
	"fmt"
	"strings"
	"testing"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestPolicyTokenAliasesAcrossEntries(t *testing.T) {
	policy := &praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "guard", Generation: 7, UID: "snapshot"}, Spec: praxisv1alpha1.PolicySpec{
		Document: "token: praxis://files/credential\n", Files: []praxisv1alpha1.FileReference{
			{Name: "credential", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"}},
			{Name: "unused", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "absent"}},
		},
	}}
	spec := policyFileRefSpec("other")
	ref := spec.FilterChains[0].Filters[0].Ref
	spec.FilterChains[0].Filters = []praxisv1alpha1.FilterEntry{{Name: "first", Ref: ref}, {Name: "second", Ref: ref}}
	spec.FilterChains = append(spec.FilterChains, praxisv1alpha1.ProxyFilterChain{Name: "second-chain", Filters: []praxisv1alpha1.FilterEntry{{Name: "third", Ref: ref}}})
	spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	key := client.ObjectKeyFromObject(policy)
	reader := &changingPolicyReader{Reader: newRenderReader(t), snapshots: map[types.NamespacedName][]*praxisv1alpha1.Policy{key: {policy}}, gets: map[types.NamespacedName]int{}}
	got, err := renderProxyConfig(t.Context(), reader, spec, "default", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.UnresolvedRefs) != 0 || len(got.MissingTokenProjections) != 3 {
		t.Fatalf("unresolved=%v missing=%+v", got.UnresolvedRefs, got.MissingTokenProjections)
	}
	wantEntries := map[string]bool{"main/first": false, "main/second": false, "second-chain/third": false}
	for _, use := range got.MissingTokenProjections {
		if use.Alias != "unused" || use.Projection != "absent" || use.Policy.Namespace != "other" || use.Policy.Name != "guard" {
			t.Fatalf("use: %+v", use)
		}
		key := use.Chain + "/" + use.Filter
		if seen, ok := wantEntries[key]; !ok || seen {
			t.Fatalf("unexpected or repeated entry: %+v", use)
		}
		wantEntries[key] = true
	}
	if len(got.PolicyDocuments) != 2 || len(got.TokenProjections) != 1 || len(got.Projections) != 0 {
		t.Fatalf("documents=%v tokens=%v sources=%v", got.PolicyDocuments, got.TokenProjections, got.Projections)
	}
	if reader.gets[key] != 1 || len(got.policyDocs) != 2 || got.RenderedPolicies[key] != (renderedPolicy{Generation: 7, UID: "snapshot"}) {
		t.Fatalf("snapshot gets=%d cache=%v metadata=%+v", reader.gets[key], got.policyDocs, got.RenderedPolicies[key])
	}
	for _, doc := range got.PolicyDocuments {
		if !strings.Contains(doc, "/var/run/praxis/service-account-tokens/api/token") {
			t.Fatalf("document: %s", doc)
		}
	}
}

func TestCrossNamespacePolicyUnusedSourceBlocks(t *testing.T) {
	for _, source := range []praxisv1alpha1.FileReference{
		{Name: "unused", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "secret"}},
		{Name: "unused", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "config"}},
	} {
		policy := &praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "guard"}, Spec: praxisv1alpha1.PolicySpec{Document: "token: praxis://files/credential\n", Files: []praxisv1alpha1.FileReference{
			{Name: "credential", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"}},
			source,
		}}}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), policyFileRefSpec("other"), "default", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(got.UnresolvedRefs) != 1 || len(got.Projections) != 0 {
			t.Fatalf("unresolved=%v projections=%v", got.UnresolvedRefs, got.Projections)
		}
	}
}

func TestPolicyTokenAliasScopeAndRoot(t *testing.T) {
	policy := &praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "guard"},
		Spec: praxisv1alpha1.PolicySpec{Document: "file: praxis://files\n", Files: []praxisv1alpha1.FileReference{{
			Name: "credential", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"},
		}}}}
	if _, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), policyFileRefSpec(""), "default", ""); err == nil {
		t.Fatal("token-only Policy must reject the bare root")
	}
	policy.Spec.Files = append(policy.Spec.Files, praxisv1alpha1.FileReference{
		Name: "ca", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "ca"},
	})
	got, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), policyFileRefSpec(""), "default", "")
	if err != nil || !strings.Contains(got.PolicyDocuments["/etc/praxis/policies/main_default_guard.yaml"], "/var/run/praxis/filter-chains/main/files") {
		t.Fatalf("mixed root: %+v, %v", got, err)
	}
	policy.Spec.Document = "file: praxis://files/other\n"
	if _, err := renderProxyConfig(t.Context(), newRenderReader(t, policy), policyFileRefSpec(""), "default", ""); err == nil {
		t.Fatal("Policy must reject an alias not declared by that Policy")
	}
}

func TestPolicyTokenDiagnosticCountsWithBlockingSource(t *testing.T) {
	uses := make([]missingTokenProjectionUse, 300)
	for i := range uses {
		uses[i] = missingTokenProjectionUse{Chain: "main", Filter: fmt.Sprintf("entry-%03d", i), Alias: "alias", Projection: "missing", Policy: types.NamespacedName{Namespace: "other", Name: "guard"}}
	}
	proxy := &praxisv1alpha1.Proxy{}
	setProxyReferenceCondition(proxy, []string{"missing source"}, uses)
	message := proxy.Status.Conditions[0].Message
	var total, omitted int
	prefix, _, found := strings.Cut(message, " token references total")
	if !found {
		t.Fatalf("missing count: %s", message)
	}
	start := strings.LastIndex(prefix, "; ") + 2
	if start < 2 {
		t.Fatalf("missing count: %s", message)
	}
	if _, err := fmt.Sscanf(message[start:], "%d token references total, %d omitted", &total, &omitted); err != nil {
		t.Fatal(err)
	}
	if total != len(uses) || omitted != total-strings.Count(message, "token projection") || !strings.Contains(message, "missing source") {
		t.Fatalf("incorrect counts or missing source: %s", message)
	}
}
