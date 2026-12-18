package praxis

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// A manager client with metadata-only ConfigMap watches must never be asked
// for typed contents, including the GET hidden inside CreateOrUpdate.
func TestConfigMapPublicationBypassesCache(t *testing.T) {
	for _, kind := range []string{"native", "policy"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			proxy := guardTestProxy()
			base := proxyTestClientBuilder(proxyTestScheme(t)).Build()
			updates := 0
			cached := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, typed := obj.(*corev1.ConfigMap); typed {
						return fmt.Errorf("typed ConfigMap read through cache")
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					updates++
					return c.Update(ctx, obj, opts...)
				},
			})
			r := &ProxyReconciler{Client: cached, APIReader: base, Scheme: base.Scheme()}
			publish := func(content string) error {
				if kind == "native" {
					return r.reconcileConfigMap(ctx, proxy, content, "published")
				}
				return r.reconcilePolicyDocuments(ctx, proxy, "published", map[string]string{"/etc/praxis/policy.yaml": content})
			}
			for _, content := range []string{"first", "second", "second"} {
				if err := publish(content); err != nil {
					t.Fatalf("publish %q: %v", content, err)
				}
			}
			got := &corev1.ConfigMap{}
			if err := base.Get(ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: "published"}, got); err != nil {
				t.Fatal(err)
			}
			key := configFileName
			if kind == "policy" {
				key = "policy.yaml"
			}
			if got.Data[key] != "second" || !metav1.IsControlledBy(got, proxy) || got.Labels[managedByLabel] != managedByValue {
				t.Fatalf("published contents, ownership or labels lost: %+v", got)
			}
			if updates != 1 {
				t.Fatalf("updates = %d, want one content change and no unchanged write", updates)
			}
		})
	}
}

func TestConfigMapPruningUsesMetadataList(t *testing.T) {
	base := proxyTestClientBuilder(proxyTestScheme(t)).Build()
	cached := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, typed := list.(*corev1.ConfigMapList); typed {
				return fmt.Errorf("typed ConfigMap list would start a full-object informer")
			}
			return c.List(ctx, list, opts...)
		},
	})
	r := &ProxyReconciler{Client: cached, APIReader: base, Scheme: base.Scheme()}
	if _, err := r.pruneOrphanConfigMaps(t.Context(), guardTestProxy()); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileBypassesCacheForServiceAndDeploymentReads(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()
	k8sSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "kubernetes", Namespace: "default"},
		Spec:       corev1.ServiceSpec{IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol}},
	}
	orphanCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            proxy.Name + "-config-old",
			Namespace:       proxy.Namespace,
			Labels:          map[string]string{managedByLabel: managedByValue},
			OwnerReferences: []metav1.OwnerReference{controllerRefFor(proxy)},
		},
	}

	base := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&praxisv1alpha1.Proxy{}).
		WithObjects(proxy, k8sSvc, orphanCM).
		Build()

	var cachedReads atomic.Int32
	cached := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			switch obj.(type) {
			case *corev1.Service, *appsv1.Deployment, *corev1.ConfigMap:
				cachedReads.Add(1)
				return fmt.Errorf("cached %T read must use APIReader", obj)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	r := &ProxyReconciler{Client: cached, APIReader: base, Scheme: base.Scheme()}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("reconcile %d: %v", attempt, err)
		}
	}
	if cachedReads.Load() != 0 {
		t.Errorf("cached Service/Deployment/ConfigMap reads = %d, want 0", cachedReads.Load())
	}

	got := &praxisv1alpha1.Proxy{}
	if err := base.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("Programmed condition = %+v, want True", cond)
	}
}
