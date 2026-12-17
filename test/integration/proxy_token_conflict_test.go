package integration

import (
	"context"
	"encoding/json"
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
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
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
	base, cfg := utils.StartEnvtest(t)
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
	var originalDeployment appsv1.Deployment
	if err := base.Get(ctx, request.NamespacedName, &originalDeployment); err != nil {
		t.Fatal(err)
	}
	var tokenVolumeName string
	for _, volume := range originalDeployment.Spec.Template.Spec.Volumes {
		if volume.Projected != nil && len(volume.Projected.Sources) == 1 &&
			volume.Projected.Sources[0].ServiceAccountToken != nil {
			tokenVolumeName = volume.Name
		}
	}
	if tokenVolumeName == "" {
		t.Fatal("initial token volume missing")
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
	assertTokenConflictCondition(t, proxy, metav1.ConditionFalse, "ApplyFailed")
	assertTokenConflictDeployment(t, base, request.NamespacedName, tokenVolumeName, true)
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := base.Get(ctx, request.NamespacedName, proxy); err != nil {
		t.Fatal(err)
	}
	assertTokenConflictCondition(t, proxy, metav1.ConditionTrue, "Applied")
	recoveredDeployment := assertTokenConflictDeployment(t, base, request.NamespacedName, tokenVolumeName, false)
	var recoveredConfigMaps corev1.ConfigMapList
	if err := base.List(ctx, &recoveredConfigMaps, client.InNamespace(proxy.Namespace)); err != nil {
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
	assertTokenConflictCondition(t, proxy, metav1.ConditionTrue, "Applied")
	if proxy.Status.PublishedRevision != published {
		t.Fatal("rejected update changed published revision")
	}
	var afterRestart corev1.ConfigMapList
	if err := base.List(ctx, &afterRestart, client.InNamespace(proxy.Namespace)); err != nil {
		t.Fatal(err)
	}
	afterRestartNames := tokenConflictConfigMapNames(afterRestart)
	if !reflect.DeepEqual(afterRestartNames, tokenConflictConfigMapNames(recoveredConfigMaps)) ||
		!reflect.DeepEqual(afterRestartNames, tokenConflictConfigMapNames(configMaps)) {
		t.Fatal("rejected update or restart changed the ConfigMap set")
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
	deployment := assertTokenConflictDeployment(t, base, request.NamespacedName, tokenVolumeName, false)
	if deployment.ResourceVersion != recoveredDeployment.ResourceVersion {
		t.Fatal("restart rewrote the recovered Deployment")
	}

	assertForeignTokenDeployment(t, base, restarted, account)
	watchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: utils.NewScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	assertTokenInventoryStatusConflict(t, watchClient, account)
}

func assertTokenConflictCondition(
	t *testing.T, proxy *praxisv1alpha1.Proxy, status metav1.ConditionStatus, reason string,
) {
	t.Helper()
	condition := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
	if condition == nil || condition.Status != status || condition.Reason != reason ||
		condition.ObservedGeneration != proxy.Generation {
		t.Fatalf("token projection condition: %+v; want %s/%s for generation %d",
			condition, status, reason, proxy.Generation)
	}
}

func assertTokenConflictDeployment(
	t *testing.T, base client.Client, key client.ObjectKey, tokenVolumeName string, tokensPresent bool,
) *appsv1.Deployment {
	t.Helper()
	var deployment appsv1.Deployment
	if err := base.Get(t.Context(), key, &deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Template.Annotations["test.example/concurrent"] != "preserved" {
		t.Fatal("concurrent change lost")
	}
	var volumePresent, mountPresent bool
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		volumePresent = volumePresent || volume.Name == tokenVolumeName
	}
	for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
		mountPresent = mountPresent || mount.Name == tokenVolumeName
	}
	if volumePresent != tokensPresent || mountPresent != tokensPresent {
		t.Fatalf("token volume present = %v, mount present = %v, want %v", volumePresent, mountPresent, tokensPresent)
	}
	return &deployment
}

func tokenConflictConfigMapNames(list corev1.ConfigMapList) map[string]struct{} {
	names := make(map[string]struct{}, len(list.Items))
	for _, cm := range list.Items {
		names[cm.Name] = struct{}{}
	}
	return names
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
	if !reflect.DeepEqual(foreign.Spec, beforeForeign.Spec) || len(foreign.OwnerReferences) != 0 ||
		foreign.ResourceVersion != beforeForeign.ResourceVersion {
		t.Fatal("foreign Deployment was modified or adopted")
	}
	if err := base.Get(ctx, foreignKey, foreignProxy); err != nil {
		t.Fatal(err)
	}
	assertTokenConflictCondition(t, foreignProxy, metav1.ConditionFalse, "ApplyFailed")
}

func assertTokenInventoryStatusConflict(t *testing.T, base client.WithWatch, account *corev1.ServiceAccount) {
	t.Helper()
	ctx := t.Context()
	proxy := proxyWithSA("token-inventory-conflict", account.Name)
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	if err := base.Create(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKeyFromObject(proxy)
	rejectInventory := true
	wrapped := interceptor.NewClient(base, interceptor.Funcs{
		SubResourcePatch: func(
			ctx context.Context, c client.Client, subresource string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			data, err := patch.Data(obj)
			if err != nil {
				return err
			}
			var body struct {
				Status map[string]json.RawMessage `json:"status"`
			}
			if err := json.Unmarshal(data, &body); err != nil {
				return err
			}
			if _, inventory := body.Status["serviceAccountTokens"]; subresource == "status" && inventory && rejectInventory {
				var current praxisv1alpha1.Proxy
				if err := base.Get(ctx, key, &current); err != nil {
					return err
				}
				meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{
					Type: "External", Status: metav1.ConditionTrue, Reason: "Observed", Message: current.ResourceVersion,
					ObservedGeneration: current.Generation,
				})
				if err := base.Status().Update(ctx, &current); err != nil {
					return err
				}
			}
			return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		},
	})
	reconciler := &praxis.ProxyReconciler{
		Client: &conflictClient{Client: wrapped}, APIReader: base, Scheme: utils.NewScheme(t),
	}
	request := ctrl.Request{NamespacedName: key}
	for attempt := range 2 {
		if _, err := reconciler.Reconcile(ctx, request); !apierrors.IsConflict(err) {
			t.Fatalf("attempt %d: expected inventory status conflict, got %v", attempt, err)
		}
		var deployment appsv1.Deployment
		if err := base.Get(ctx, key, &deployment); err != nil {
			t.Fatalf("attempt %d: status conflict blocked Deployment publication: %v", attempt, err)
		}
		var service corev1.Service
		if err := base.Get(ctx, key, &service); err != nil {
			t.Fatalf("attempt %d: status conflict blocked Service publication: %v", attempt, err)
		}
		configPublished := false
		for _, volume := range deployment.Spec.Template.Spec.Volumes {
			if volume.ConfigMap == nil {
				continue
			}
			var config corev1.ConfigMap
			key := client.ObjectKey{Namespace: proxy.Namespace, Name: volume.ConfigMap.Name}
			if err := base.Get(ctx, key, &config); err != nil {
				t.Fatal(err)
			}
			configPublished = configPublished || config.Data["config.yaml"] != ""
		}
		if !configPublished {
			t.Fatal("status conflict blocked ConfigMap publication")
		}
		if err := base.Get(ctx, key, proxy); err != nil {
			t.Fatal(err)
		}
		if len(proxy.Status.ServiceAccountTokens) != 0 ||
			meta.FindStatusCondition(proxy.Status.Conditions, "External") == nil {
			t.Fatalf("conflicting status patch overwrote current observations: %+v", proxy.Status)
		}
	}
	rejectInventory = false
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := base.Get(ctx, key, proxy); err != nil {
		t.Fatal(err)
	}
	if len(proxy.Status.ServiceAccountTokens) != 1 ||
		proxy.Status.ServiceAccountTokens[0].ReferenceStatus != praxisv1alpha1.TokenUnreferenced ||
		proxy.Status.ServiceAccountTokens[0].ObservedGeneration != proxy.Generation ||
		meta.FindStatusCondition(proxy.Status.Conditions, "External") == nil {
		t.Fatalf("retry did not persist inventory and preserve concurrent status: %+v", proxy.Status)
	}
}
