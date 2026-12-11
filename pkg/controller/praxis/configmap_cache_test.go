package praxis

import (
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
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
