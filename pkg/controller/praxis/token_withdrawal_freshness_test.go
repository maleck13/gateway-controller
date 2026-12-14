package praxis

import (
	"context"
	"errors"
	"reflect"
	"testing"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// staleWithdrawalClient simulates a lagging Proxy informer while allowing all
// writes and other reads to reach the authoritative client.
type staleWithdrawalClient struct {
	client.Client
	proxy *praxisv1alpha1.Proxy
}

func (c *staleWithdrawalClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if proxy, ok := obj.(*praxisv1alpha1.Proxy); ok && key == client.ObjectKeyFromObject(c.proxy) {
		c.proxy.DeepCopyInto(proxy)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestWithdrawalRejectsStaleProxyBeforeAnyPublication(t *testing.T) {
	for _, tc := range []struct {
		name               string
		edit               func(*praxisv1alpha1.Proxy)
		deleted, readError bool
	}{
		{name: "restored token in newer generation", edit: func(p *praxisv1alpha1.Proxy) {
			p.Generation++
			p.Spec.ServiceAccountTokens = append(p.Spec.ServiceAccountTokens, praxisv1alpha1.ServiceAccountToken{Name: "remove"})
		}},
		{name: "recreated at same generation", edit: func(p *praxisv1alpha1.Proxy) { p.UID = "replacement" }},
		{name: "deleted", deleted: true},
		{name: "read failure", readError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			stale, deployment := withdrawalFixture(t)
			stale.Generation = 3
			live := stale.DeepCopy()
			if tc.edit != nil {
				tc.edit(live)
			}
			objects := []client.Object{deployment}
			if !tc.deleted {
				objects = append(objects, live)
			}
			injected := errors.New("live proxy read failed")
			writes, proxyReads := 0, 0
			scheme := proxyTestScheme(t)
			cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*praxisv1alpha1.Proxy); ok {
						proxyReads++
						if tc.readError {
							return injected
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					writes++
					return c.Create(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					writes++
					return c.Update(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					writes++
					return c.Patch(ctx, obj, patch, opts...)
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					writes++
					return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			r := &ProxyReconciler{Client: &staleWithdrawalClient{Client: cl, proxy: stale}, APIReader: cl, Scheme: scheme}
			_, _, err := r.reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(stale)})
			if err == nil || (tc.readError && !errors.Is(err, injected)) || (tc.deleted && !apierrors.IsNotFound(err)) {
				t.Fatalf("unexpected error: %v", err)
			}
			if proxyReads != 1 || writes != 0 {
				t.Fatalf("live Proxy reads = %d, writes = %d; want 1, 0", proxyReads, writes)
			}
			var after appsv1.Deployment
			if err := cl.Get(ctx, client.ObjectKeyFromObject(deployment), &after); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(after.Spec, deployment.Spec) {
				t.Fatal("stale reconcile modified Deployment")
			}
		})
	}
}

func TestWithdrawalFreshProxyAndStatusOnlyChanges(t *testing.T) {
	for _, statusOnly := range []bool{false, true} {
		t.Run(map[bool]string{false: "same snapshot", true: "status and resource version changed"}[statusOnly], func(t *testing.T) {
			proxy, deployment := withdrawalFixture(t)
			proxy.Generation = 3
			live := proxy.DeepCopy()
			if statusOnly {
				live.ResourceVersion = "42"
				live.Status.PublishedRevision = "new status"
			}
			cl := proxyTestClientBuilder(proxyTestScheme(t)).WithObjects(live, deployment).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl}
			if err := r.withdrawServiceAccountTokens(t.Context(), proxy); err != nil {
				t.Fatal(err)
			}
			var got appsv1.Deployment
			if err := cl.Get(t.Context(), client.ObjectKeyFromObject(deployment), &got); err != nil {
				t.Fatal(err)
			}
			if len(got.Spec.Template.Spec.Volumes) != 2 {
				t.Fatal("current token omission was not withdrawn")
			}
		})
	}
}

func TestWithdrawalRetriesWithFreshProxy(t *testing.T) {
	ctx := t.Context()
	stale, deployment := withdrawalFixture(t)
	stale.Generation = 1
	live := stale.DeepCopy()
	live.Generation++
	// Keep publication blocked so the Deployment only changes by withdrawal.
	live.Spec.FilterChains[0].Filters = append(live.Spec.FilterChains[0].Filters, live.Spec.FilterChains[0].Filters[0])
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(live, deployment).Build()
	r := &ProxyReconciler{Client: &staleWithdrawalClient{Client: cl, proxy: stale}, APIReader: cl, Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(stale)}
	if _, _, err := r.reconcile(ctx, req); err == nil {
		t.Fatal("stale reconcile did not request retry")
	}
	r.Client = cl
	if _, outcome, err := r.reconcile(ctx, req); err != nil || outcome != outcomeValidationError {
		t.Fatalf("retry outcome %q: %v", outcome, err)
	}
	var got appsv1.Deployment
	if err := cl.Get(ctx, req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Spec.Template.Spec.Volumes) != 2 {
		t.Fatal("fresh retry did not withdraw token")
	}
}

func TestWithdrawalSkipsProxyReadWhenNothingCanBeRemoved(t *testing.T) {
	for _, scenario := range []string{"no candidate", "missing deployment", "foreign deployment"} {
		t.Run(scenario, func(t *testing.T) {
			proxy, deployment := withdrawalFixture(t)
			if scenario == "no candidate" {
				proxy.Spec.ServiceAccountTokens = append(proxy.Spec.ServiceAccountTokens, praxisv1alpha1.ServiceAccountToken{Name: "remove"})
			}
			if scenario == "foreign deployment" {
				deployment.OwnerReferences = nil
			}
			objects := []client.Object{proxy}
			if scenario != "missing deployment" {
				objects = append(objects, deployment)
			}
			reads := 0
			cl := proxyTestClientBuilder(proxyTestScheme(t)).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*praxisv1alpha1.Proxy); ok {
					reads++
				}
				return c.Get(ctx, key, obj, opts...)
			}}).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl}
			if err := r.withdrawServiceAccountTokens(t.Context(), proxy); err != nil {
				t.Fatal(err)
			}
			if reads != 0 {
				t.Fatalf("unnecessary Proxy reads: %d", reads)
			}
		})
	}
}
