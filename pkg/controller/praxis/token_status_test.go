package praxis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func TestTokenReferenceStatus(t *testing.T) {
	tokenFile := func(alias, name string) praxisv1alpha1.FileReference {
		return praxisv1alpha1.FileReference{Name: alias, ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: name}}
	}
	policy := &praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "guard"}, Spec: praxisv1alpha1.PolicySpec{Files: []praxisv1alpha1.FileReference{tokenFile("one", "a"), tokenFile("two", "a")}}}
	ref := &praxisv1alpha1.FilterReference{Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Namespace: "other", Name: "guard"}
	proxy := &praxisv1alpha1.Proxy{ObjectMeta: metav1.ObjectMeta{Namespace: "proxy", Name: "p", Generation: 7}, Spec: praxisv1alpha1.ProxySpec{
		ServiceAccountTokens: []praxisv1alpha1.ServiceAccountToken{{Name: "z"}, {Name: "a"}},
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{Name: "chain", Filters: []praxisv1alpha1.FilterEntry{
			{Name: "inline", InlineFilter: &praxisv1alpha1.InlineFilter{Files: []praxisv1alpha1.FileReference{tokenFile("unused", "a")}}},
			{Name: "first", Ref: ref}, {Name: "second", Ref: ref},
		}}},
	}}
	reader := &changingPolicyReader{Reader: newRenderReader(t), snapshots: map[types.NamespacedName][]*praxisv1alpha1.Policy{client.ObjectKeyFromObject(policy): {policy}}, gets: map[types.NamespacedName]int{}}
	snapshots := newPolicySnapshotReader(reader)
	var records []string
	logger := funcr.New(func(_, line string) { records = append(records, line) }, funcr.Options{Verbosity: 1})
	got := discoverTokenReferences(log.IntoContext(t.Context(), logger), snapshots, proxy)
	if len(got) != 2 || got[0].Name != "a" || got[0].ReferenceStatus != praxisv1alpha1.TokenReferenced || got[0].ReferenceCount == nil || *got[0].ReferenceCount != 5 || got[0].ObservedGeneration != 7 || got[1].Name != "z" || got[1].ReferenceStatus != praxisv1alpha1.TokenUnreferenced || got[1].ReferenceCount == nil || *got[1].ReferenceCount != 0 {
		t.Fatalf("unexpected complete status: %+v", got)
	}
	if reader.gets[client.ObjectKeyFromObject(policy)] != 1 {
		t.Fatalf("expected one Policy read, got %v", reader.gets)
	}
	joined := strings.Join(records, "\n")
	if !strings.Contains(joined, `"policyNamespace"="other"`) || !strings.Contains(joined, `"policyName"="guard"`) {
		t.Fatalf("Policy identifiers missing from records: %s", joined)
	}
	proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, praxisv1alpha1.FilterEntry{Name: "missing", Ref: &praxisv1alpha1.FilterReference{Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "missing"}})
	got = discoverTokenReferences(t.Context(), newPolicySnapshotReader(reader), proxy)
	if got[0].ReferenceStatus != praxisv1alpha1.TokenReferenced || got[0].ReferenceCount != nil || got[1].ReferenceStatus != praxisv1alpha1.TokenReferenceUnknown || got[1].ReferenceCount != nil {
		t.Fatalf("unexpected incomplete status: %+v", got)
	}
	proxy.Spec.ServiceAccountTokens = nil
	if got = discoverTokenReferences(t.Context(), newPolicySnapshotReader(reader), proxy); len(got) != 0 {
		t.Fatalf("unexpected empty inventory: %+v", got)
	}
}

func TestTokenTemplateMatchesIgnoresNoncanonicalVolumes(t *testing.T) {
	for _, name := range []string{
		"sat-observer", "sat-", "sat-0123456789abcdef0123456789abcde",
		"sat-0123456789abcdef0123456789abcdef0", "sat-0123456789ABCDEF0123456789abcdef",
		"sat-0123456789abcdef0123456789abcdeg", "other-0123456789abcdef0123456789abcdef",
		"sat-0123456789abcdef0123456789abcdef",
	} {
		t.Run(name, func(t *testing.T) {
			volume := corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: serviceAccountTokenFile}}},
			}}}
			deployment := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{volume}}}}}
			want := name != "sat-0123456789abcdef0123456789abcdef"
			if got := tokenTemplateMatches(deployment, &praxisv1alpha1.ProxySpec{}); got != want {
				t.Fatalf("template matches = %v, want %v", got, want)
			}
		})
	}
}

func TestTokenInventoryStatusFailureDoesNotBlockPublication(t *testing.T) {
	proxy := guardTestProxy()
	proxy.Generation = 3
	proxy.Spec.ServiceAccountName = "worker"
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: proxy.Namespace}}
	statusErr := errors.New("status rejected")
	reject := true
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, account).
		WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if subresource == "status" {
				if reject {
					return statusErr
				}
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				var body struct {
					Metadata struct{ ResourceVersion string } `json:"metadata"`
				}
				if err := json.Unmarshal(data, &body); err != nil {
					return err
				}
				if body.Metadata.ResourceVersion == "" {
					t.Fatal("status patch has no optimistic lock")
				}
			}
			return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		}}).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	request := ctrl.Request{NamespacedName: key}
	if _, err := r.Reconcile(t.Context(), request); !errors.Is(err, statusErr) {
		t.Fatalf("expected rejected status, got %v", err)
	}
	var deployment appsv1.Deployment
	if err := cl.Get(t.Context(), key, &deployment); err != nil {
		t.Fatalf("Deployment publication blocked by status: %v", err)
	}
	assertTokenInventory(t, &deployment, proxy.Spec.ServiceAccountTokens)
	var service corev1.Service
	if err := cl.Get(t.Context(), key, &service); err != nil {
		t.Fatalf("Service publication blocked by status: %v", err)
	}
	var configMaps corev1.ConfigMapList
	if err := cl.List(t.Context(), &configMaps, client.InNamespace(proxy.Namespace)); err != nil {
		t.Fatal(err)
	}
	if len(configMaps.Items) != 1 || configMaps.Items[0].Data["config.yaml"] == "" {
		t.Fatalf("ConfigMap publication blocked by status: %+v", configMaps.Items)
	}
	reject = false
	if _, err := r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	var current praxisv1alpha1.Proxy
	if err := cl.Get(t.Context(), key, &current); err != nil {
		t.Fatal(err)
	}
	if len(current.Status.ServiceAccountTokens) != 1 || current.Status.ServiceAccountTokens[0].ReferenceStatus != praxisv1alpha1.TokenUnreferenced || current.Status.ServiceAccountTokens[0].ObservedGeneration != proxy.Generation {
		t.Fatalf("inventory missing from status diff: %+v", current.Status.ServiceAccountTokens)
	}
}

func TestTokenProjectionCondition(t *testing.T) {
	for _, tc := range []struct {
		name, scenario, failure, reason string
		status                          metav1.ConditionStatus
	}{
		{"matching", "matching", "", "Applied", metav1.ConditionTrue},
		{"mismatch", "mismatch", "", "NotApplied", metav1.ConditionFalse},
		{"missing", "missing", "", "DeploymentNotFound", metav1.ConditionFalse},
		{"foreign", "foreign", "", "DeploymentNotFound", metav1.ConditionFalse},
		{"read failure", "read", "", "ReadFailed", metav1.ConditionUnknown},
		{"write failure", "matching", "ApplyFailed", "ApplyFailed", metav1.ConditionFalse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, deploy := withdrawalFixture(t)
			proxy.Generation = 12
			proxy.Spec.ServiceAccountName = "identity"
			plans, err := planServiceAccountTokens(proxy.Spec.ServiceAccountTokens)
			if err != nil {
				t.Fatal(err)
			}
			deploy.Spec.Template.Spec.Volumes = []corev1.Volume{plans[0].Volume}
			deploy.Spec.Template.Spec.Containers = []corev1.Container{{Name: containerName, VolumeMounts: []corev1.VolumeMount{plans[0].Mount}}}
			switch tc.scenario {
			case "mismatch":
				deploy.Spec.Template.Spec.ServiceAccountName = "wrong"
			case "foreign":
				deploy.OwnerReferences[0].UID = "foreign"
			}
			objects := []client.Object{proxy}
			if tc.scenario != "missing" {
				objects = append(objects, deploy)
			}
			cl := proxyTestClientBuilder(proxyTestScheme(t)).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(objects...).Build()
			reader := client.Reader(cl)
			if tc.scenario == "read" {
				reader = &failingDeploymentReader{Reader: cl}
			}
			r := &ProxyReconciler{Client: cl, APIReader: reader}
			err = r.refreshTokenProjectionStatus(t.Context(), proxy, false, tc.failure)
			if (err != nil) != (tc.scenario == "read") {
				t.Fatalf("refresh error = %v", err)
			}
			var got praxisv1alpha1.Proxy
			if err := cl.Get(t.Context(), client.ObjectKeyFromObject(proxy), &got); err != nil {
				t.Fatal(err)
			}
			cond := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
			if cond == nil || cond.Status != tc.status || cond.Reason != tc.reason || cond.ObservedGeneration != 12 {
				t.Fatalf("condition = %+v", cond)
			}
			if tc.failure != "" {
				if err := r.refreshTokenProjectionStatus(t.Context(), proxy, false, ""); err != nil {
					t.Fatal(err)
				}
				if err := cl.Get(t.Context(), client.ObjectKeyFromObject(proxy), &got); err != nil {
					t.Fatal(err)
				}
				cond = apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
				if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "Applied" {
					t.Fatalf("recovery = %+v", cond)
				}
			}
		})
	}
}

type failingDeploymentReader struct{ client.Reader }

func (r *failingDeploymentReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*appsv1.Deployment); ok {
		return errors.New("deployment read failed")
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestTokenReferenceLogsAreBounded(t *testing.T) {
	proxy := guardTestProxy()
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	inline := proxy.Spec.FilterChains[0].Filters[0].InlineFilter
	inline.Config = &runtime.RawExtension{Raw: []byte(`{"secret":"never-log-this"}`)}
	for i := range maxTokenReferenceLogs + 3 {
		inline.Files = append(inline.Files, praxisv1alpha1.FileReference{Name: fmt.Sprintf("alias-%d", i), ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"}})
	}
	proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, praxisv1alpha1.FilterEntry{Name: "missing", Ref: &praxisv1alpha1.FilterReference{Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "absent"}})
	var lines []string
	logger := funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{Verbosity: 1})
	ctx := log.IntoContext(t.Context(), logger)
	status := discoverTokenReferences(ctx, newPolicySnapshotReader(newRenderReader(t)), proxy)
	if len(lines) != maxTokenReferenceLogs+1 || status[0].ReferenceStatus != praxisv1alpha1.TokenReferenced || status[0].ReferenceCount != nil {
		t.Fatalf("unexpected log or partial status: %d, %+v", len(lines), status)
	}
	joined := strings.Join(lines, "\n")
	for _, expected := range []string{"proxyNamespace", "default", "proxyName", "gw", "projection", "api", "chain", "main", "filter", "rl", "alias", "alias-0", `"omitted"=3`, `"incomplete"=true`} {
		if !strings.Contains(joined, expected) {
			t.Errorf("log lacks %q: %s", expected, joined)
		}
	}
	if strings.Contains(joined, "never-log-this") {
		t.Fatal("config content leaked")
	}
	proxy.Spec.FilterChains[0].Filters = proxy.Spec.FilterChains[0].Filters[:1]
	status = discoverTokenReferences(t.Context(), newPolicySnapshotReader(newRenderReader(t)), proxy)
	if status[0].ReferenceCount == nil || *status[0].ReferenceCount != int32(maxTokenReferenceLogs+3) {
		t.Fatalf("truncated count: %+v", status)
	}
}

func TestTokenProjectionConditionRemovalRequiresPublication(t *testing.T) {
	proxy, deploy := withdrawalFixture(t)
	proxy.Spec.ServiceAccountTokens = nil
	proxy.Spec.ServiceAccountName = ""
	proxy.Status.Conditions = []metav1.Condition{{Type: praxisv1alpha1.ConditionTypeTokenProjectionsApplied, Status: metav1.ConditionTrue, Reason: "Applied", Message: "old", ObservedGeneration: 1, LastTransitionTime: metav1.Now()}}
	cl := proxyTestClientBuilder(proxyTestScheme(t)).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, deploy).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl}
	if err := r.refreshTokenProjectionStatus(t.Context(), proxy, false, ""); err != nil {
		t.Fatal(err)
	}
	var got praxisv1alpha1.Proxy
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(proxy), &got); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
	if cond == nil || cond.Reason != "NotApplied" || cond.Status != metav1.ConditionFalse {
		t.Fatalf("condition during withdrawal: %+v", cond)
	}
	if err := r.refreshTokenProjectionStatus(t.Context(), proxy, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(proxy), &got); err != nil {
		t.Fatal(err)
	}
	if cond = apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied); cond != nil {
		t.Fatalf("condition after publication: %+v", cond)
	}
}

func TestWithdrawalFailureStatusAndRecovery(t *testing.T) {
	proxy, deployment := withdrawalFixture(t)
	proxy.Generation = 4
	proxy.Spec.ServiceAccountName = "identity"
	deployment.Spec.Template.Spec.Containers[0].Name = containerName
	proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, proxy.Spec.FilterChains[0].Filters[0])
	failed := true
	cl := proxyTestClientBuilder(proxyTestScheme(t)).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, deployment).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if _, ok := obj.(*appsv1.Deployment); ok && failed {
			failed = false
			return errors.New("injected patch failure")
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
	if _, _, err := r.reconcile(t.Context(), req); err == nil {
		t.Fatal("expected withdrawal failure")
	}
	var current praxisv1alpha1.Proxy
	if err := cl.Get(t.Context(), req.NamespacedName, &current); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "ApplyFailed" || cond.ObservedGeneration != 4 {
		t.Fatalf("failure condition: %+v", cond)
	}
	if len(current.Status.ServiceAccountTokens) != 1 || current.Status.ServiceAccountTokens[0].ReferenceStatus != praxisv1alpha1.TokenReferenceUnknown || current.Status.ServiceAccountTokens[0].ReferenceCount != nil {
		t.Fatalf("failure references: %+v", current.Status.ServiceAccountTokens)
	}
	if _, _, err := r.reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), req.NamespacedName, &current); err != nil {
		t.Fatal(err)
	}
	cond = apimeta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "Applied" || cond.ObservedGeneration != 4 {
		t.Fatalf("recovery condition: %+v", cond)
	}
}

func TestProxyStatusPatchPreservesConcurrentCondition(t *testing.T) {
	proxy := guardTestProxy()
	proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, proxy.Spec.FilterChains[0].Filters[0])
	injected := false
	cl := proxyTestClientBuilder(proxyTestScheme(t)).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy).
		WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if !injected && subresource == "status" {
				injected = true
				var current praxisv1alpha1.Proxy
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &current); err != nil {
					return err
				}
				apimeta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{Type: "External", Status: metav1.ConditionTrue, Reason: "Observed", Message: "preserve"})
				if err := c.Status().Update(ctx, &current); err != nil {
					return err
				}
			}
			return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		}}).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl}
	_, _, err := r.reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)})
	if !apierrors.IsConflict(err) {
		t.Fatalf("expected status conflict, got %v", err)
	}
	var current praxisv1alpha1.Proxy
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(proxy), &current); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(current.Status.Conditions, "External")
	if condition == nil || condition.Reason != "Observed" {
		t.Fatalf("concurrent condition lost: %+v", current.Status.Conditions)
	}
}
