package integration

import (
	"context"
	"reflect"
	"testing"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
	"github.com/praxis-proxy/gateway-controller/test/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The API server does not implement the controller-runtime Policy field index.
// This isolated reconcile has no Policies, so its indexed lookup is empty.
type conflictClient struct {
	client.Client
	inject bool
}

func (c *conflictClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*praxisv1alpha1.PolicyList); ok {
		return nil
	}
	return c.Client.List(ctx, list, opts...)
}

func (c *conflictClient) Patch(
	ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption,
) error {
	if _, ok := obj.(*appsv1.Deployment); ok && c.inject {
		c.inject = false
		var current appsv1.Deployment
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &current); err != nil {
			return err
		}
		if current.Spec.Template.Annotations == nil {
			current.Spec.Template.Annotations = map[string]string{}
		}
		current.Spec.Template.Annotations["test.example/concurrent"] = "preserved"
		if err := c.Update(ctx, &current); err != nil {
			return err
		}
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func TestTokenWithdrawalRealAPIConflictRecovery(t *testing.T) {
	ctx := t.Context()
	base, _ := utils.StartEnvtest(t)
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "default"}}
	if err := base.Create(ctx, account); err != nil {
		t.Fatal(err)
	}
	proxy := proxyWithSA("token-conflict", account.Name)
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	if err := base.Create(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	wrapped := &conflictClient{Client: base}
	reconciler := &praxis.ProxyReconciler{Client: wrapped, APIReader: base, Scheme: utils.NewScheme(t)}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := base.Get(ctx, request.NamespacedName, proxy); err != nil {
		t.Fatal(err)
	}
	published := proxy.Status.PublishedRevision
	if published == "" {
		t.Fatal("initial publication missing")
	}
	var configMaps corev1.ConfigMapList
	if err := base.List(ctx, &configMaps, client.InNamespace(proxy.Namespace)); err != nil {
		t.Fatal(err)
	}
	proxy.Spec.ServiceAccountTokens = nil
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte(`{"name":"invalid"}`)}
	if err := base.Update(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	wrapped.inject = true
	if _, err := reconciler.Reconcile(ctx, request); !apierrors.IsConflict(err) {
		t.Fatalf("expected API conflict, got %v", err)
	}
	if err := base.Get(ctx, request.NamespacedName, proxy); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
	if condition == nil || condition.Reason != "ApplyFailed" || condition.ObservedGeneration != proxy.Generation {
		t.Fatalf("condition after conflict: %+v", condition)
	}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	// A new reconciler models a restart while the rejected spec remains current.
	restarted := &praxis.ProxyReconciler{Client: wrapped, APIReader: base, Scheme: utils.NewScheme(t)}
	if _, err := restarted.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := base.Get(ctx, request.NamespacedName, proxy); err != nil {
		t.Fatal(err)
	}
	condition = meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
	if condition == nil || condition.Reason != "Applied" || condition.Status != metav1.ConditionTrue ||
		condition.ObservedGeneration != proxy.Generation {
		t.Fatalf("condition after retry: %+v", condition)
	}
	if proxy.Status.PublishedRevision != published {
		t.Fatal("rejected update changed published revision")
	}
	for _, previous := range configMaps.Items {
		var current corev1.ConfigMap
		if err := base.Get(ctx, client.ObjectKeyFromObject(&previous), &current); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(current.Data, previous.Data) {
			t.Fatalf("previous ConfigMap %q changed", previous.Name)
		}
	}
	var deployment appsv1.Deployment
	if err := base.Get(ctx, request.NamespacedName, &deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Template.Annotations["test.example/concurrent"] != "preserved" {
		t.Fatal("concurrent change lost")
	}
	for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
		if mount.MountPath == "/var/run/praxis/service-account-tokens/api" {
			t.Fatal("token projection restored")
		}
	}

	assertForeignTokenDeployment(t, base, restarted, account)
}

func assertForeignTokenDeployment(
	t *testing.T, base client.Client, restarted *praxis.ProxyReconciler, account *corev1.ServiceAccount,
) {
	t.Helper()
	ctx := t.Context()
	foreignProxy := proxyWithSA("token-foreign", account.Name)
	foreignProxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	if err := base.Create(ctx, foreignProxy); err != nil {
		t.Fatal(err)
	}
	foreign := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: foreignProxy.Name, Namespace: foreignProxy.Namespace},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "foreign"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "foreign"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "foreign", Image: "example.invalid/foreign"}}},
			},
		},
	}
	if err := base.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	beforeForeign := foreign.DeepCopy()
	foreignKey := client.ObjectKeyFromObject(foreignProxy)
	if _, err := restarted.Reconcile(ctx, ctrl.Request{NamespacedName: foreignKey}); !apierrors.IsConflict(err) {
		t.Fatalf("expected foreign Deployment conflict, got %v", err)
	}
	if err := base.Get(ctx, foreignKey, foreign); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(foreign.Spec, beforeForeign.Spec) || len(foreign.OwnerReferences) != 0 {
		t.Fatal("foreign Deployment was modified or adopted")
	}
	if err := base.Get(ctx, foreignKey, foreignProxy); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(
		foreignProxy.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "ApplyFailed" {
		t.Fatalf("foreign Deployment condition: %+v", condition)
	}
}
