package praxis

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestInlineTokenAliases(t *testing.T) {
	token := praxisv1alpha1.FileReference{Name: "credential", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"}}
	missing := praxisv1alpha1.FileReference{Name: "unused", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "missing"}}
	spec := inlineFilesSpec(praxisv1alpha1.FilterEntry{Name: "auth", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "auth", Config: &runtime.RawExtension{Raw: []byte(`{"token":"praxis://files/credential"}`)}, Files: []praxisv1alpha1.FileReference{token, missing}}})
	spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "unreferenced"}, {Name: "api"}}
	got, err := renderProxyConfig(t.Context(), newRenderReader(t), spec, "default", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Config, "/var/run/praxis/service-account-tokens/api/token") {
		t.Fatalf("missing token path: %s", got.Config)
	}
	if len(got.Projections) != 0 || len(got.TokenProjections) != 2 {
		t.Fatalf("unexpected inventory: %+v %+v", got.Projections, got.TokenProjections)
	}
	if got.TokenProjections[0].Name != "api" || got.TokenProjections[1].Name != "unreferenced" {
		t.Fatalf("unexpected token names: %+v", got.TokenProjections)
	}
	if got.MissingTokenProjections.Total != 1 || got.MissingTokenProjections.Samples[0].Alias != "unused" {
		t.Fatalf("missing unused alias diagnostic: %+v", got.MissingTokenProjections)
	}
	other := inlineFilesSpec(
		praxisv1alpha1.FilterEntry{Name: "owner", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "auth", Files: []praxisv1alpha1.FileReference{token}}},
		praxisv1alpha1.FilterEntry{Name: "other", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "auth", Config: &runtime.RawExtension{Raw: []byte(`{"token":"praxis://files/credential"}`)}}},
	)
	if _, err := renderProxyConfig(t.Context(), newRenderReader(t), other, "default", ""); err == nil {
		t.Fatal("aliases must be local to their filter")
	}
	for _, tc := range []struct {
		name  string
		files []praxisv1alpha1.FileReference
		uri   string
		valid bool
	}{
		{"token root", []praxisv1alpha1.FileReference{token}, "praxis://files", false},
		{"mixed root", []praxisv1alpha1.FileReference{token, {Name: "ca", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "ca"}}}, "praxis://files", true},
		{"unknown alias", []praxisv1alpha1.FileReference{token}, "praxis://files/other", false},
		{"malformed", []praxisv1alpha1.FileReference{token}, "praxis://files/credential/extra", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := inlineFileResolver("main", "default", tc.files)
			name, root, _, err := parseFileURI(tc.uri)
			if err == nil {
				var resolved string
				resolved, err = f(name, root)
				if tc.name == "mixed root" && resolved != "/var/run/praxis/filter-chains/main/files" {
					t.Fatalf("mixed root = %q", resolved)
				}
			}
			if (err == nil) != tc.valid {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestMissingTokenAliasPublishesAndRecovers(t *testing.T) {
	ctx := t.Context()
	proxy := guardTestProxy()
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Files = []praxisv1alpha1.FileReference{{Name: "alias", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"}}}
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte(`{"token":"praxis://files/alias"}`)}
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy).Build()
	rec := newTestMetrics()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme, metrics: rec}
	key := client.ObjectKeyFromObject(proxy)
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	got := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	if cond == nil || cond.Status != metav1.ConditionFalse || !strings.Contains(cond.Message, `alias "alias"`) || !strings.Contains(cond.Message, `"api"`) {
		t.Fatalf("condition: %+v", cond)
	}
	if got.Status.PublishedRevision == "" || metricsUnresolvedGauge(t, rec) != 1 {
		t.Fatalf("publication or metric missing: %+v", got.Status)
	}
	var cm corev1.ConfigMapList
	if err := cl.List(ctx, &cm); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cm.Items {
		for _, v := range c.Data {
			found = found || strings.Contains(v, "/var/run/praxis/service-account-tokens/api/token")
		}
	}
	if !found {
		t.Fatal("expected path absent from published config")
	}
	deployment := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deployment); err != nil {
		t.Fatal(err)
	}
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		if volume.Projected != nil {
			for _, source := range volume.Projected.Sources {
				if source.ServiceAccountToken != nil {
					t.Fatal("missing declaration created a token volume")
				}
			}
		}
	}
	for _, container := range deployment.Spec.Template.Spec.Containers {
		for _, mount := range container.VolumeMounts {
			if strings.HasPrefix(mount.MountPath, "/var/run/praxis/service-account-tokens/") {
				t.Fatal("missing declaration created a token mount")
			}
		}
	}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: proxy.Namespace}}
	if err := cl.Create(ctx, account); err != nil {
		t.Fatal(err)
	}
	got.Spec.ServiceAccountName = "worker"
	got.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	if err := cl.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := cl.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	cond = apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	if cond == nil || cond.Status != metav1.ConditionTrue || metricsUnresolvedGauge(t, rec) != 0 {
		t.Fatalf("recovery condition: %+v", cond)
	}
}

func TestMissingTokenDiagnosticsBounded(t *testing.T) {
	filters := make([]string, 10000)
	for i := range filters {
		filters[i] = fmt.Sprintf("filter-%05d", i)
	}
	files := []praxisv1alpha1.FileReference{{Name: "alias", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "missing"}}}
	collect := func() missingTokenProjections {
		rendered := &renderedConfig{}
		for _, filter := range filters {
			recordMissingTokenUses(rendered, files, "main", filter, client.ObjectKey{})
		}
		return rendered.MissingTokenProjections
	}
	uses := collect()
	message := formatMissingTokenProjections(uses, maxConditionMessageLen)
	if len(message) > maxConditionMessageLen {
		t.Fatalf("message too long: %d", len(message))
	}
	var total, omitted int
	at := strings.LastIndex(message, "; ")
	if at < 0 {
		t.Fatal("missing omitted count")
	}
	if _, err := fmt.Sscanf(message[at+2:], "%d token references total, %d omitted", &total, &omitted); err != nil {
		t.Fatal(err)
	}
	if total != len(filters) || omitted != total-strings.Count(message, "token projection") {
		t.Fatalf("incorrect counts: total %d omitted %d", total, omitted)
	}
	slices.Reverse(filters)
	if reversed := formatMissingTokenProjections(collect(), maxConditionMessageLen); reversed != message {
		t.Fatal("diagnostics depend on input order")
	}
}

func TestMissingTokenDiagnosticBudgets(t *testing.T) {
	rendered := &renderedConfig{}
	files := []praxisv1alpha1.FileReference{{Name: "alias", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "missing"}}}
	recordMissingTokenUses(rendered, files, "main", "auth", client.ObjectKey{})
	want := `chain "main" filter "auth" alias "alias": token projection "missing" not declared`
	for _, limit := range []int{-1, 0, 1, len(want) - 1, len(want), maxConditionMessageLen / 2} {
		message := formatMissingTokenProjections(rendered.MissingTokenProjections, limit)
		if len(message) > max(0, limit) || !utf8.ValidString(message) {
			t.Fatalf("limit %d: invalid message %q", limit, message)
		}
		if limit >= len(want) && message != want {
			t.Fatalf("limit %d: got %q, want %q", limit, message, want)
		}
	}
	if message := formatMissingTokenProjections(missingTokenProjections{}, maxConditionMessageLen); message != "" {
		t.Fatalf("resolved references have diagnostic %q", message)
	}
}

func TestMissingTokensWithBlockingSource(t *testing.T) {
	ctx := t.Context()
	proxy := guardTestProxy()
	files := make([]praxisv1alpha1.FileReference, 1000)
	for i := range files {
		files[i] = praxisv1alpha1.FileReference{Name: fmt.Sprintf("alias-%04d", i), ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "missing"}}
	}
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	before := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, before); err != nil {
		t.Fatal(err)
	}
	deployment := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deployment); err != nil {
		t.Fatal(err)
	}
	beforeDeployment := deployment.DeepCopy()
	before.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{CertificateRef: praxisv1alpha1.LocalReference{Name: "missing-secret"}}
	before.Spec.FilterChains[0].Filters[0].InlineFilter.Files = files
	if err := cl.Update(ctx, before); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	got := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	if cond == nil || cond.Status != metav1.ConditionFalse || !strings.Contains(cond.Message, "1000 token references total") || !strings.Contains(cond.Message, " omitted") || !strings.Contains(cond.Message, "missing-secret") || len(cond.Message) > maxConditionMessageLen {
		t.Fatalf("condition: %+v", cond)
	}
	if got.Status.PublishedRevision != before.Status.PublishedRevision {
		t.Fatal("blocking source must preserve published revision")
	}
	if err := cl.Get(ctx, key, deployment); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(deployment.Spec.Template, beforeDeployment.Spec.Template) {
		t.Fatal("blocking source must preserve Deployment")
	}
}
