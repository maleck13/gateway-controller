package praxis

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// tlsRefProxy returns a proxy with one listener per name, each
// referencing that certificate Secret. An empty name gives a plaintext
// listener.
func tlsRefProxy(namespace, name string, certificateRefs ...string) *praxisv1alpha1.Proxy {
	proxy := &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: praxisv1alpha1.ProxySpec{
			Image: "ghcr.io/praxis-proxy/praxis:latest",
		},
	}
	for i, ref := range certificateRefs {
		listener := praxisv1alpha1.Listener{
			Name: "l" + string(rune('a'+i)),
			Port: int32(8443 + i),
		}
		if ref != "" {
			listener.TLS = &praxisv1alpha1.ListenerTLS{
				CertificateRef: praxisv1alpha1.LocalReference{Name: ref},
			}
		}
		proxy.Spec.Listeners = append(proxy.Spec.Listeners, listener)
	}
	return proxy
}

func TestExtractTLSSecretRefs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		obj  client.Object
		want []string
	}{
		{
			name: "proxy with no listeners references nothing",
			obj:  tlsRefProxy("default", "gw"),
		},
		{
			name: "plaintext listener references nothing",
			obj:  tlsRefProxy("default", "gw", ""),
		},
		{
			name: "one TLS listener references its secret",
			obj:  tlsRefProxy("default", "gw", "cert"),
			want: []string{"default/cert"},
		},
		{
			name: "distinct certificates are both indexed",
			obj:  tlsRefProxy("default", "gw", "cert-a", "cert-b"),
			want: []string{"default/cert-a", "default/cert-b"},
		},
		{
			name: "a shared certificate is indexed once",
			obj:  tlsRefProxy("default", "gw", "cert", "cert"),
			want: []string{"default/cert"},
		},
		{
			name: "keys are namespaced by the proxy",
			obj:  tlsRefProxy("other", "gw", "cert"),
			want: []string{"other/cert"},
		},
		{
			name: "a mixed spec indexes only the TLS listeners",
			obj:  tlsRefProxy("default", "gw", "", "cert", ""),
			want: []string{"default/cert"},
		},
		{
			name: "a non-proxy object indexes nothing",
			obj:  &praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := extractTLSSecretRefs(tt.obj)
			if len(got) != len(tt.want) {
				t.Fatalf("extractTLSSecretRefs() = %v, want %v", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("extractTLSSecretRefs()[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestMapSecretToProxies(t *testing.T) {
	t.Parallel()

	// Two proxies share default/shared, one holds a private certificate,
	// and a same-named proxy in another namespace covers namespacing.
	// Each subtest builds its own copies: the fake client's tracker
	// writes resourceVersion onto the objects it is handed, so parallel
	// subtests sharing them race.
	proxies := func() []client.Object {
		return []client.Object{
			tlsRefProxy("default", "gw-a", "shared"),
			tlsRefProxy("default", "gw-b", "shared", "private"),
			tlsRefProxy("default", "gw-plaintext"),
			tlsRefProxy("other", "gw-a", "shared"),
		}
	}

	tests := []struct {
		name   string
		secret types.NamespacedName
		want   []types.NamespacedName
	}{
		{
			name:   "a shared certificate enqueues every referencing proxy",
			secret: types.NamespacedName{Namespace: "default", Name: "shared"},
			want: []types.NamespacedName{
				{Namespace: "default", Name: "gw-a"},
				{Namespace: "default", Name: "gw-b"},
			},
		},
		{
			name:   "a private certificate enqueues only its proxy",
			secret: types.NamespacedName{Namespace: "default", Name: "private"},
			want:   []types.NamespacedName{{Namespace: "default", Name: "gw-b"}},
		},
		{
			name:   "an unreferenced secret enqueues nothing",
			secret: types.NamespacedName{Namespace: "default", Name: "unrelated"},
		},
		{
			name:   "a same-named secret in another namespace enqueues only that namespace",
			secret: types.NamespacedName{Namespace: "other", Name: "shared"},
			want:   []types.NamespacedName{{Namespace: "other", Name: "gw-a"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cl := proxyTestClientBuilder(proxyTestScheme(t)).
				WithObjects(proxies()...).
				WithIndex(&praxisv1alpha1.Proxy{}, IndexTLSSecretRef, extractTLSSecretRefs).
				WithIndex(&praxisv1alpha1.Proxy{}, indexFileSource, extractFileSourceRefs).
				WithIndex(&praxisv1alpha1.Policy{}, indexFileSource, extractFileSourceRefs).
				Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: cl.Scheme()}

			// The informer delivers metadata, never a typed Secret.
			event := &metav1.PartialObjectMetadata{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
				ObjectMeta: metav1.ObjectMeta{Namespace: tt.secret.Namespace, Name: tt.secret.Name},
			}
			got := r.mapSecretToProxies(context.Background(), event)

			want := make([]reconcile.Request, 0, len(tt.want))
			for _, nn := range tt.want {
				want = append(want, reconcile.Request{NamespacedName: nn})
			}
			if len(got) != len(want) {
				t.Fatalf("mapSecretToProxies() = %v, want %v", got, want)
			}
			for _, expected := range want {
				var found bool
				for _, req := range got {
					if req == expected {
						found = true
					}
				}
				if !found {
					t.Errorf("mapSecretToProxies() = %v, missing %v", got, expected)
				}
			}
		})
	}
}
