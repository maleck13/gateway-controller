package praxis

import (
	"fmt"
	"reflect"
	"slices"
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
	if len(got.chainPolicyFiles) != 0 {
		t.Fatalf("completed chains retain temporary Policy files: %v", got.chainPolicyFiles)
	}
	if len(got.UnresolvedRefs) != 0 || got.MissingTokenProjections.Total != 3 {
		t.Fatalf("unresolved=%v missing=%+v", got.UnresolvedRefs, got.MissingTokenProjections)
	}
	wantEntries := map[string]bool{"main/first": false, "main/second": false, "second-chain/third": false}
	for _, use := range got.MissingTokenProjections.Samples {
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
	rendered := &renderedConfig{}
	files := []praxisv1alpha1.FileReference{{Name: "alias", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "missing"}}}
	for i := range 300 {
		recordMissingTokenUses(rendered, files, "main", fmt.Sprintf("entry-%03d", i), types.NamespacedName{Namespace: "other", Name: "guard"})
	}
	uses := rendered.MissingTokenProjections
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
	if total != uses.Total || omitted != total-strings.Count(message, "token projection") || !strings.Contains(message, "missing source") {
		t.Fatalf("incorrect counts or missing source: %s", message)
	}
}

func TestPolicyMissingTokenCollectionBounded(t *testing.T) {
	files := []praxisv1alpha1.FileReference{
		{Name: "alias", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "missing"}},
		{Name: "second", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "absent"}},
	}
	policy := types.NamespacedName{Namespace: "other", Name: "guard"}
	filters := make([]string, 10000)
	for i := range filters {
		filters[i] = fmt.Sprintf("filter-%05d", i)
	}
	collect := func(count int) *renderedConfig {
		rendered := &renderedConfig{}
		for _, filter := range filters[:count] {
			recordMissingTokenUses(rendered, files, "main", filter, policy)
		}
		return rendered
	}
	rendered := collect(len(filters))
	uses := rendered.MissingTokenProjections
	if uses.Total != len(filters)*len(files) || len(uses.Samples) != maxMissingTokenSamples {
		t.Fatalf("total=%d samples=%d", uses.Total, len(uses.Samples))
	}
	if len(rendered.policyMissingTokens) != 1 || rendered.policyMissingTokens[policy].Total != len(files) {
		t.Fatalf("missing aliases not grouped by Policy: %+v", rendered.policyMissingTokens)
	}
	message := formatMissingTokenProjections(uses, maxConditionMessageLen)
	for sample := range strings.SplitSeq(message, "; ") {
		if strings.Contains(sample, "token projection") && (!strings.Contains(sample, `chain "main" filter "filter-`) || !strings.Contains(sample, "policy other/guard") || !strings.Contains(sample, "alias ")) {
			t.Fatalf("sample lacks consumer attribution: %s", sample)
		}
	}
	slices.Reverse(filters)
	slices.Reverse(files)
	if reversed := collect(len(filters)).MissingTokenProjections; !reflect.DeepEqual(reversed, uses) {
		t.Fatal("bounded samples or totals depend on input order")
	}
	// Use ascending consumers so both runs fill the sample before reaching
	// their additional uses; omitted uses must not allocate diagnostic records.
	slices.Reverse(filters)
	small := testing.AllocsPerRun(3, func() { collect(1000) })
	large := testing.AllocsPerRun(3, func() { collect(10000) })
	if large > small+1 {
		t.Fatalf("allocations grow with Policy uses: 1000=%g, 10000=%g", small, large)
	}
}

func TestMissingTokenPolicyInventoryScope(t *testing.T) {
	rendered := &renderedConfig{TokenProjections: []serviceAccountTokenPlan{{Name: "declared"}}}
	missing := []praxisv1alpha1.FileReference{{Name: "alias", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "missing"}}}
	healthy := []praxisv1alpha1.FileReference{{Name: "alias", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "declared"}}}
	first := types.NamespacedName{Namespace: "first", Name: "guard"}
	second := types.NamespacedName{Namespace: "second", Name: "guard"}
	recordMissingTokenUses(rendered, missing, "main", "first", first)
	recordMissingTokenUses(rendered, healthy, "main", "second", second)
	recordMissingTokenUses(rendered, missing, "main", "inline", types.NamespacedName{})
	recordMissingTokenUses(rendered, healthy, "main", "healthy-inline", types.NamespacedName{})
	if len(rendered.policyMissingTokens) != 2 || rendered.policyMissingTokens[first].Total != 1 {
		t.Fatalf("Policy inventory: %+v", rendered.policyMissingTokens)
	}
	if inventory, cached := rendered.policyMissingTokens[second]; !cached || inventory.Total != 0 {
		t.Fatalf("healthy Policy not cached separately: %+v, %v", inventory, cached)
	}
	if rendered.MissingTokenProjections.Total != 2 || len(rendered.MissingTokenProjections.Samples) != 2 {
		t.Fatalf("missing uses: %+v", rendered.MissingTokenProjections)
	}
}
