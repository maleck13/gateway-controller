package praxis

import (
	"context"
	"reflect"
	"testing"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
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
)

func withdrawalFixture(t *testing.T) (*praxisv1alpha1.Proxy, *appsv1.Deployment) {
	t.Helper()
	proxy := guardTestProxy()
	plans, err := planServiceAccountTokens([]praxisv1alpha1.ServiceAccountToken{{Name: "remove"}, {Name: "keep"}})
	if err != nil {
		t.Fatal(err)
	}
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: proxy.Name, Namespace: proxy.Namespace, OwnerReferences: []metav1.OwnerReference{{APIVersion: praxisv1alpha1.GroupVersion.String(), Kind: "Proxy", Name: proxy.Name, UID: proxy.UID, Controller: new(true)}}}}
	pod := &deployment.Spec.Template.Spec
	deployment.Spec.Replicas = new(int32(3))
	deployment.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
	deployment.Spec.Template.Annotations = map[string]string{startupRevisionAnnotation: "startup", "config": "existing-config"}
	pod.ServiceAccountName = "identity"
	pod.DeprecatedServiceAccount = "identity"
	pod.AutomountServiceAccountToken = new(true)
	pod.Volumes = []corev1.Volume{plans[0].Volume, plans[1].Volume, {Name: "default-token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
		{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: new(int64(3607))}},
		{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"}, Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}}},
		{DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{{Path: "namespace", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}}}},
	}}}}}
	pod.Containers = []corev1.Container{{Name: "proxy", VolumeMounts: []corev1.VolumeMount{plans[0].Mount, plans[1].Mount, {Name: "default-token", MountPath: "/default"}}}}
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "keep"}}
	return proxy, deployment
}

func TestWithdrawTokens(t *testing.T) {
	ctx := context.Background()
	proxy, deployment := withdrawalFixture(t)
	original := deployment.DeepCopy()
	scheme := proxyTestScheme(t)
	writes := 0
	cl := proxyTestClientBuilder(scheme).WithObjects(proxy, deployment).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		writes++
		return c.Patch(ctx, obj, patch, opts...)
	}}).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl}
	if err := r.withdrawServiceAccountTokens(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	got := &appsv1.Deployment{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(deployment), got); err != nil {
		t.Fatal(err)
	}
	want := original.DeepCopy()
	want.Spec.Template.Spec.Volumes = append(want.Spec.Template.Spec.Volumes[:1], want.Spec.Template.Spec.Volumes[2:]...)
	want.Spec.Template.Spec.Containers[0].VolumeMounts = append(want.Spec.Template.Spec.Containers[0].VolumeMounts[:1], want.Spec.Template.Spec.Containers[0].VolumeMounts[2:]...)
	if !reflect.DeepEqual(got.Spec, want.Spec) {
		t.Fatalf("unexpected deployment spec: got %#v want %#v", got.Spec, want.Spec)
	}
	if err := r.withdrawServiceAccountTokens(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	if writes != 1 {
		t.Fatalf("writes = %d, want 1", writes)
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(proxy), proxy); err != nil {
		t.Fatal(err)
	}
	proxy.Spec.ServiceAccountTokens = nil
	proxy.Generation++
	if err := cl.Update(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	if err := r.withdrawServiceAccountTokens(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(deployment), got); err != nil {
		t.Fatal(err)
	}
	if len(got.Spec.Template.Spec.Volumes) != 1 || len(got.Spec.Template.Spec.Containers[0].VolumeMounts) != 1 {
		t.Fatal("last token was not removed")
	}
}

func TestWithdrawTokensOwnerAndMissing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edit    func(*appsv1.Deployment)
		missing bool
	}{
		{name: "missing", missing: true},
		{name: "unowned", edit: func(deployment *appsv1.Deployment) { deployment.OwnerReferences = nil }},
		{name: "other uid", edit: func(deployment *appsv1.Deployment) { deployment.OwnerReferences[0].UID = "other" }},
		{name: "other name", edit: func(deployment *appsv1.Deployment) { deployment.OwnerReferences[0].Name = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, deployment := withdrawalFixture(t)
			if tc.edit != nil {
				tc.edit(deployment)
			}
			builder := proxyTestClientBuilder(proxyTestScheme(t))
			if !tc.missing {
				builder = builder.WithObjects(deployment)
			}
			cl := builder.Build()
			before := &appsv1.Deployment{}
			key := client.ObjectKeyFromObject(deployment)
			if !tc.missing {
				if err := cl.Get(context.Background(), key, before); err != nil {
					t.Fatal(err)
				}
			}
			r := &ProxyReconciler{Client: cl, APIReader: cl}
			if err := r.withdrawServiceAccountTokens(context.Background(), proxy); err != nil {
				t.Fatal(err)
			}
			got := &appsv1.Deployment{}
			err := cl.Get(context.Background(), key, got)
			if tc.missing {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("expected no deployment, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before.Spec, got.Spec) || !reflect.DeepEqual(before.OwnerReferences, got.OwnerReferences) || before.ResourceVersion != got.ResourceVersion {
				t.Fatal("foreign deployment modified")
			}
		})
	}
}

func TestWithdrawTokensConflictRetry(t *testing.T) {
	ctx := context.Background()
	proxy, deployment := withdrawalFixture(t)
	scheme := proxyTestScheme(t)
	attempts := 0
	cl := proxyTestClientBuilder(scheme).WithObjects(proxy, deployment).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		attempts++
		if attempts == 1 {
			current := &appsv1.Deployment{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(deployment), current); err != nil {
				return err
			}
			current.OwnerReferences[0].UID = types.UID("new-owner")
			if err := c.Update(ctx, current); err != nil {
				return err
			}
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl}
	if err := r.withdrawServiceAccountTokens(ctx, proxy); !apierrors.IsConflict(err) {
		t.Fatalf("expected conflict, got %v", err)
	}
	if err := r.withdrawServiceAccountTokens(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	got := &appsv1.Deployment{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(deployment), got); err != nil {
		t.Fatal(err)
	}
	if got.OwnerReferences[0].UID != "new-owner" || !reflect.DeepEqual(got.Spec, deployment.Spec) || attempts != 1 {
		t.Fatal("retry changed foreign deployment")
	}
}

func TestWithdrawTokensBeforeValidation(t *testing.T) {
	ctx := context.Background()
	proxy, deployment := withdrawalFixture(t)
	proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, proxy.Spec.FilterChains[0].Filters[0])
	proxy.Status.PublishedRevision = "previous"
	cl := proxyTestClientBuilder(proxyTestScheme(t)).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, deployment).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl}
	if _, _, err := r.reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}); err != nil {
		t.Fatal(err)
	}
	got := &appsv1.Deployment{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(deployment), got); err != nil {
		t.Fatal(err)
	}
	if len(got.Spec.Template.Spec.Volumes) != 2 {
		t.Fatal("token not withdrawn before validation")
	}
	updated := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(proxy), updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.PublishedRevision != "previous" {
		t.Fatal("published revision changed")
	}
}

func TestWithdrawTokensPreservesLookalikesAndUsesAPIReader(t *testing.T) {
	ctx := context.Background()
	proxy, deployment := withdrawalFixture(t)
	proxy.Spec.ServiceAccountTokens = nil
	original := deployment.Spec.Template.Spec.Volumes[1].DeepCopy()
	mixed := original.DeepCopy()
	mixed.Projected.Sources = append(mixed.Projected.Sources, corev1.VolumeProjection{ConfigMap: &corev1.ConfigMapProjection{}})
	mismatched := original.DeepCopy()
	mismatched.Name = "sat-not-the-hash"
	lookalikeMount := deployment.Spec.Template.Spec.Containers[0].VolumeMounts[1]
	lookalikeMount.Name = mismatched.Name
	deployment.Spec.Template.Spec.Volumes[1] = *mixed
	deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, *mismatched)
	deployment.Spec.Template.Spec.Containers[0].VolumeMounts = append(deployment.Spec.Template.Spec.Containers[0].VolumeMounts, lookalikeMount)
	scheme := proxyTestScheme(t)
	authoritative := proxyTestClientBuilder(scheme).WithObjects(proxy, deployment).Build()
	cached := proxyTestClientBuilder(scheme).Build()
	// Writes reach the authoritative client, while a cached read would see no Deployment.
	r := &ProxyReconciler{Client: authoritative, APIReader: authoritative}
	r.Client = &withdrawalReadGuard{Client: authoritative, reader: cached}
	if err := r.withdrawServiceAccountTokens(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	got := &appsv1.Deployment{}
	if err := authoritative.Get(ctx, client.ObjectKeyFromObject(deployment), got); err != nil {
		t.Fatal(err)
	}
	want := deployment.Spec.DeepCopy()
	want.Template.Spec.Volumes = want.Template.Spec.Volumes[1:]
	want.Template.Spec.Containers[0].VolumeMounts = want.Template.Spec.Containers[0].VolumeMounts[1:]
	if !reflect.DeepEqual(&got.Spec, want) {
		t.Fatal("lookalike volumes or mounts changed, or uncached read was not used")
	}
}

type withdrawalReadGuard struct {
	client.Client
	reader client.Reader
}

func (c *withdrawalReadGuard) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, opts...)
}

func TestWithdrawTokensConflictRetryPreservesConcurrentTemplate(t *testing.T) {
	ctx := context.Background()
	proxy, deployment := withdrawalFixture(t)
	attempts := 0
	cl := proxyTestClientBuilder(proxyTestScheme(t)).WithObjects(proxy, deployment).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		attempts++
		if attempts == 1 {
			current := &appsv1.Deployment{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(deployment), current); err != nil {
				return err
			}
			current.Spec.Replicas = new(int32(5))
			current.Spec.Template.Spec.Volumes = append(current.Spec.Template.Spec.Volumes, corev1.Volume{Name: "concurrent", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
			current.Spec.Template.Spec.Containers[0].VolumeMounts = append(current.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "concurrent", MountPath: "/concurrent"})
			if err := c.Update(ctx, current); err != nil {
				return err
			}
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}).Build()
	first := &ProxyReconciler{Client: cl, APIReader: cl}
	if err := first.withdrawServiceAccountTokens(ctx, proxy); !apierrors.IsConflict(err) {
		t.Fatalf("expected conflict, got %v", err)
	}
	afterConflict := &appsv1.Deployment{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(deployment), afterConflict); err != nil {
		t.Fatal(err)
	}
	if len(afterConflict.Spec.Template.Spec.Volumes) != 4 {
		t.Fatal("stale patch changed template")
	}
	retry := &ProxyReconciler{Client: cl, APIReader: cl}
	if err := retry.withdrawServiceAccountTokens(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	got := &appsv1.Deployment{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(deployment), got); err != nil {
		t.Fatal(err)
	}
	want := afterConflict.Spec.DeepCopy()
	want.Template.Spec.Volumes = append(want.Template.Spec.Volumes[:1], want.Template.Spec.Volumes[2:]...)
	want.Template.Spec.Containers[0].VolumeMounts = append(want.Template.Spec.Containers[0].VolumeMounts[:1], want.Template.Spec.Containers[0].VolumeMounts[2:]...)
	if !reflect.DeepEqual(&got.Spec, want) || attempts != 2 {
		t.Fatal("retry failed to preserve concurrent changes")
	}
}

func TestWithdrawalIgnoresDeploymentDeletionBeforePatch(t *testing.T) {
	proxy, deployment := withdrawalFixture(t)
	proxy.Generation = 8
	proxy.Spec.ServiceAccountName = "identity"
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte(`{"name":"invalid"}`)}
	proxy.Status.DesiredRevision = "previous-desired"
	proxy.Status.PublishedRevision = "previous-published"
	patches, missingPatches := 0, 0
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, deployment).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok {
				patches++
				if err := c.Delete(ctx, obj); err != nil {
					return err
				}
				err := c.Patch(ctx, obj, patch, opts...)
				if apierrors.IsNotFound(err) {
					missingPatches++
				}
				return err
			}
			return c.Patch(ctx, obj, patch, opts...)
		}}).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
	for attempt := range 2 {
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("attempt %d: reconcile failed after Deployment deletion: %v", attempt, err)
		}
		if patches != 1 || missingPatches != 1 {
			t.Fatalf("attempt %d: withdrawal patches = %d, missing-object results = %d; want one each", attempt, patches, missingPatches)
		}
		var stored appsv1.Deployment
		if err := cl.Get(t.Context(), req.NamespacedName, &stored); !apierrors.IsNotFound(err) {
			t.Fatalf("attempt %d: deleted Deployment was recreated: %v", attempt, err)
		}
		var current praxisv1alpha1.Proxy
		if err := cl.Get(t.Context(), req.NamespacedName, &current); err != nil {
			t.Fatal(err)
		}
		if current.Status.DesiredRevision != proxy.Status.DesiredRevision || current.Status.PublishedRevision != proxy.Status.PublishedRevision {
			t.Fatalf("attempt %d: rejected render changed revisions: %+v", attempt, current.Status)
		}
		for _, expected := range []struct{ kind, reason string }{
			{praxisv1alpha1.ConditionTypeAccepted, "ConfigRenderError"},
			{praxisv1alpha1.ConditionTypeTokenProjectionsApplied, praxisv1alpha1.TokenProjectionsReasonDeploymentNotFound},
		} {
			condition := apimeta.FindStatusCondition(current.Status.Conditions, expected.kind)
			if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != expected.reason || condition.ObservedGeneration != proxy.Generation {
				t.Fatalf("attempt %d: %s = %+v", attempt, expected.kind, condition)
			}
		}
	}
}
