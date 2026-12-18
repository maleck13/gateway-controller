package praxis

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func saProxy(namespace, name, serviceAccountName string) *praxisv1alpha1.Proxy {
	proxy := &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: praxisv1alpha1.ProxySpec{
			Image:              "ghcr.io/praxis-proxy/praxis:latest",
			ServiceAccountName: serviceAccountName,
		},
	}
	return proxy
}

type saFailureCase struct {
	name          string
	err           error
	want          string
	wantErr       bool
	wantForbidden bool
}

func assertSAFailureOutcome(t *testing.T, tc saFailureCase, result ctrl.Result, err error, originalProxy, blocked *praxisv1alpha1.Proxy, nextGen int64) {
	t.Helper()
	condition := apimeta.FindStatusCondition(blocked.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	if tc.wantErr {
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("reconcile error = %v, want error containing %q", err, tc.want)
		}
		if tc.wantForbidden && !apierrors.IsForbidden(err) {
			t.Fatalf("reconcile error = %v, want Forbidden", err)
		}
		if result.RequeueAfter != 0 {
			t.Fatalf("RequeueAfter = %v, want 0 on error", result.RequeueAfter)
		}
		if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != reasonResolvedRefs || condition.ObservedGeneration != originalProxy.Generation {
			t.Fatalf("ResolvedRefs overwritten on read error: %+v", condition)
		}
		if blocked.Status.PublishedRevision != originalProxy.Status.PublishedRevision {
			t.Fatalf("PublishedRevision changed on read error: %+v", blocked.Status)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter != unresolvedRefRequeueInterval {
		t.Fatalf("retry = %v", result.RequeueAfter)
	}
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "UnresolvedRefs" || condition.ObservedGeneration != nextGen || !strings.Contains(condition.Message, tc.want) {
		t.Fatalf("unexpected condition: %+v", condition)
	}
	if blocked.Status.ObservedGeneration != nextGen || blocked.Status.PublishedRevision != originalProxy.Status.PublishedRevision {
		t.Fatalf("status changed incorrectly: %+v", blocked.Status)
	}
}

func TestReconcileProxy_ServiceAccountFailurePreservesPublication(t *testing.T) {
	t.Parallel()
	for _, tc := range []saFailureCase{
		{"not found", apierrors.NewNotFound(schema.GroupResource{Resource: "serviceaccounts"}, "caller"), "not found", false, false},
		{"forbidden", apierrors.NewForbidden(schema.GroupResource{Resource: "serviceaccounts"}, "caller", errors.New("denied")), "forbidden", true, true},
		{"transient", errors.New("temporary read failure"), "temporary read failure", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			scheme := proxyTestScheme(t)
			proxy := guardTestProxy()
			proxy.Generation = 1
			proxy.Spec.ServiceAccountName = "caller"
			proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "token"}}
			account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: proxy.Namespace, Name: "caller"}}
			base := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, account).Build()
			cached := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.ServiceAccount); ok {
					return errors.New("unexpected cached ServiceAccount read")
				}
				return c.Get(ctx, key, obj, opts...)
			}})
			var fault error
			reader := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.ServiceAccount); ok && fault != nil {
					return fault
				}
				return c.Get(ctx, key, obj, opts...)
			}})
			r := &ProxyReconciler{Client: cached, APIReader: reader, Scheme: scheme}
			key := client.ObjectKeyFromObject(proxy)
			reconcile := func() ctrl.Result {
				t.Helper()
				result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			reconcile()
			var originalProxy praxisv1alpha1.Proxy
			var originalDeployment appsv1.Deployment
			var originalMaps corev1.ConfigMapList
			if err := base.Get(ctx, key, &originalProxy); err != nil {
				t.Fatal(err)
			}
			if originalProxy.Status.PublishedRevision == "" {
				t.Fatal("initial publication failed")
			}
			if err := base.Get(ctx, key, &originalDeployment); err != nil {
				t.Fatal(err)
			}
			if err := base.List(ctx, &originalMaps, client.InNamespace(proxy.Namespace)); err != nil {
				t.Fatal(err)
			}
			proxy = originalProxy.DeepCopy()
			proxy.Spec.Image = "example.com/changed:latest"
			proxy.Generation++
			if err := base.Update(ctx, proxy); err != nil {
				t.Fatal(err)
			}
			fault = tc.err
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			var blocked praxisv1alpha1.Proxy
			var deployment appsv1.Deployment
			var maps corev1.ConfigMapList
			if err := base.Get(ctx, key, &blocked); err != nil {
				t.Fatal(err)
			}
			assertSAFailureOutcome(t, tc, result, err, &originalProxy, &blocked, proxy.Generation)
			if err := base.Get(ctx, key, &deployment); err != nil {
				t.Fatal(err)
			}
			if err := base.List(ctx, &maps, client.InNamespace(proxy.Namespace)); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(deployment, originalDeployment) || !reflect.DeepEqual(maps.Items, originalMaps.Items) {
				t.Fatal("blocked resolution changed published workload or configuration")
			}
			fault = nil
			reconcile()
			if err := base.Get(ctx, key, &blocked); err != nil {
				t.Fatal(err)
			}
			condition := apimeta.FindStatusCondition(blocked.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			if condition == nil || condition.Status != metav1.ConditionTrue || blocked.Status.PublishedRevision == originalProxy.Status.PublishedRevision {
				t.Fatalf("did not recover: %+v", blocked.Status)
			}
		})
	}
}

func TestExtractServiceAccountRef(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		obj  client.Object
		want []string
	}{
		{
			name: "proxy with no service account references nothing",
			obj:  saProxy("default", "gw", ""),
		},
		{
			name: "proxy with service account references it",
			obj:  saProxy("default", "gw", "my-sa"),
			want: []string{"default/my-sa"},
		},
		{
			name: "namespace is taken from the proxy",
			obj:  saProxy("other", "gw", "my-sa"),
			want: []string{"other/my-sa"},
		},
		{
			name: "a non-proxy object indexes nothing",
			obj:  &praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := extractServiceAccountRef(tt.obj)
			if len(got) != len(tt.want) {
				t.Fatalf("extractServiceAccountRef() = %v, want %v", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("extractServiceAccountRef()[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestMapServiceAccountToProxies(t *testing.T) {
	t.Parallel()

	// Two proxies in default reference "worker"; one is in "other" namespace.
	// A proxy in "default" references "private". A proxy has no SA.
	proxies := func() []client.Object {
		return []client.Object{
			saProxy("default", "gw-a", "worker"),
			saProxy("default", "gw-b", "worker"),
			saProxy("default", "gw-private", "private"),
			saProxy("default", "gw-no-sa", ""),
			saProxy("other", "gw-a", "worker"),
		}
	}

	tests := []struct {
		name string
		sa   types.NamespacedName
		want []types.NamespacedName
	}{
		{
			name: "shared SA enqueues every referencing proxy in that namespace",
			sa:   types.NamespacedName{Namespace: "default", Name: "worker"},
			want: []types.NamespacedName{
				{Namespace: "default", Name: "gw-a"},
				{Namespace: "default", Name: "gw-b"},
			},
		},
		{
			name: "private SA enqueues only its proxy",
			sa:   types.NamespacedName{Namespace: "default", Name: "private"},
			want: []types.NamespacedName{{Namespace: "default", Name: "gw-private"}},
		},
		{
			name: "unreferenced SA enqueues nothing",
			sa:   types.NamespacedName{Namespace: "default", Name: "unrelated"},
		},
		{
			name: "same-named SA in another namespace enqueues only that namespace proxy",
			sa:   types.NamespacedName{Namespace: "other", Name: "worker"},
			want: []types.NamespacedName{{Namespace: "other", Name: "gw-a"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cl := proxyTestClientBuilder(proxyTestScheme(t)).
				WithObjects(proxies()...).
				WithIndex(&praxisv1alpha1.Proxy{}, IndexServiceAccountRef, extractServiceAccountRef).
				Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: cl.Scheme()}

			// The informer delivers metadata, never a typed ServiceAccount.
			event := &metav1.PartialObjectMetadata{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
				ObjectMeta: metav1.ObjectMeta{Namespace: tt.sa.Namespace, Name: tt.sa.Name},
			}
			got := r.mapServiceAccountToProxies(context.Background(), event)

			want := make([]reconcile.Request, 0, len(tt.want))
			for _, nn := range tt.want {
				want = append(want, reconcile.Request{NamespacedName: nn})
			}
			if len(got) != len(want) {
				t.Fatalf("mapServiceAccountToProxies() = %v, want %v", got, want)
			}
			for _, expected := range want {
				var found bool
				for _, req := range got {
					if req == expected {
						found = true
					}
				}
				if !found {
					t.Errorf("mapServiceAccountToProxies() = %v, missing %v", got, expected)
				}
			}
		})
	}
}

func TestResolveReferences_ServiceAccount(t *testing.T) {
	t.Parallel()

	scheme := proxyTestScheme(t)

	tests := []struct {
		name          string
		saName        string // empty = no SA in spec
		objects       []client.Object
		readerFuncs   interceptor.Funcs
		wantLen       int
		wantContains  string // substring expected in first message or error, if any
		wantErr       bool
		wantForbidden bool
	}{
		{
			name:         "missing SA reports not found",
			saName:       "absent-sa",
			wantLen:      1,
			wantContains: "not found",
		},
		{
			name:   "SA get error returns error",
			saName: "forbidden-sa",
			readerFuncs: interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.ServiceAccount); ok {
						return apierrors.NewForbidden(schema.GroupResource{Resource: "serviceaccounts"}, key.Name, errors.New("rbac denied"))
					}
					return c.Get(ctx, key, obj, opts...)
				},
			},
			wantContains:  "forbidden-sa",
			wantErr:       true,
			wantForbidden: true,
		},
		{
			name:    "existing SA resolves",
			saName:  "present-sa",
			objects: []client.Object{&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "present-sa", Namespace: "default"}}},
			wantLen: 0,
		},
		{
			name:   "no SA in spec reads no SA",
			saName: "", // empty: spec.serviceAccountName unset
			readerFuncs: interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.ServiceAccount); ok {
						t.Errorf("SA Get called when spec has no serviceAccountName (key=%s)", key)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			},
			wantLen: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			proxy := saProxy("default", "gw", tt.saName)
			proxy.Spec.Image = "ghcr.io/praxis-proxy/praxis:latest"

			base := proxyTestClientBuilder(scheme).WithObjects(tt.objects...).Build()
			reader := interceptor.NewClient(base, tt.readerFuncs)
			r := &ProxyReconciler{Client: base, APIReader: reader, Scheme: scheme}

			got, err := r.resolveReferences(context.Background(), proxy, nil)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("resolveReferences() error = nil, want error")
				}
				if tt.wantForbidden && !apierrors.IsForbidden(err) {
					t.Errorf("resolveReferences() error = %v, want Forbidden", err)
				}
				if tt.wantContains != "" && !strings.Contains(err.Error(), tt.wantContains) {
					t.Errorf("resolveReferences() error = %q, want to contain %q", err.Error(), tt.wantContains)
				}
				if got != nil {
					t.Errorf("resolveReferences() unresolved = %v, want nil on error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveReferences() unexpected error: %v", err)
			}
			if len(got) != tt.wantLen {
				t.Fatalf("resolveReferences() len = %d, want %d: %v", len(got), tt.wantLen, got)
			}
			if tt.wantContains != "" && len(got) > 0 && !strings.Contains(got[0], tt.wantContains) {
				t.Errorf("resolveReferences()[0] = %q, want to contain %q", got[0], tt.wantContains)
			}
		})
	}
}
