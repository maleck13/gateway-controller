package integration

import (
	"context"
	"maps"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func newServiceAccountProxy() *praxisv1alpha1.Proxy {
	return &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "sa-admission-", Namespace: "default"},
		Spec:       validProxySpec(),
	}
}

// rawServiceAccountProxy preserves omitted and explicitly empty fields on the wire.
func rawServiceAccountProxy(fields map[string]any) *unstructured.Unstructured {
	proxy := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"image":     "example.com/praxis:latest",
			"listeners": []any{map[string]any{"name": "http", "port": int64(8080)}},
		},
	}}
	proxy.SetGroupVersionKind(praxisv1alpha1.GroupVersion.WithKind("Proxy"))
	proxy.SetNamespace("default")
	proxy.SetGenerateName("sa-admission-")
	maps.Copy(proxy.Object["spec"].(map[string]any), fields)
	return proxy
}

var _ = Describe("Proxy service account admission", func() {
	It("preserves the legacy representation when identity and inventory are omitted", func(ctx context.Context) {
		proxy := newServiceAccountProxy()
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy)) })

		got := rawServiceAccountProxy(nil)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
		spec := got.Object["spec"].(map[string]any)
		Expect(spec).NotTo(HaveKey("serviceAccountName"))
		Expect(spec).NotTo(HaveKey("serviceAccountTokens"))
	})

	It("admits an identity without an inventory", func(ctx context.Context) {
		proxy := newServiceAccountProxy()
		proxy.Spec.ServiceAccountName = "caller.example"
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy)) })

		got := &praxisv1alpha1.Proxy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
		Expect(got.Spec.ServiceAccountName).To(Equal("caller.example"))
		Expect(got.Spec.ServiceAccountTokens).To(BeEmpty())
	})

	DescribeTable("admits an explicitly empty inventory",
		func(ctx context.Context, identity string) {
			fields := map[string]any{"serviceAccountTokens": []any{}}
			if identity != "" {
				fields["serviceAccountName"] = identity
			}
			proxy := rawServiceAccountProxy(fields)
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy)) })
			got := rawServiceAccountProxy(nil)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			Expect(got.Object["spec"].(map[string]any)).To(HaveKeyWithValue("serviceAccountTokens", []any{}))
		},
		Entry("without identity", ""),
		Entry("with identity", "caller"),
	)

	DescribeTable("admits and defaults token declarations",
		func(ctx context.Context, identity string, declaration praxisv1alpha1.ServiceAccountToken, expectedExpiration int64) {
			proxy := newServiceAccountProxy()
			proxy.Spec.ServiceAccountName = identity
			proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{declaration}
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy)) })

			got := &praxisv1alpha1.Proxy{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			Expect(got.Spec.ServiceAccountName).To(Equal(identity))
			Expect(got.Spec.ServiceAccountTokens).To(HaveLen(1))
			gotToken := got.Spec.ServiceAccountTokens[0]
			Expect(gotToken.Name).To(Equal(declaration.Name))
			Expect(gotToken.Audience).To(Equal(declaration.Audience))
			Expect(gotToken.ExpirationSeconds).To(Equal(new(expectedExpiration)))
		},
		Entry("default lifetime and omitted audience", "caller", praxisv1alpha1.ServiceAccountToken{Name: "a"}, int64(3600)),
		Entry("maximum identity and declaration lengths", strings.Repeat("a", 253),
			praxisv1alpha1.ServiceAccountToken{Name: strings.Repeat("a", 63)}, int64(3600)),
		Entry("explicit default and audience", "caller", praxisv1alpha1.ServiceAccountToken{
			Name: "api-2", Audience: new("receiver"), ExpirationSeconds: new(int64(3600)),
		}, int64(3600)),
		Entry("minimum lifetime", "caller",
			praxisv1alpha1.ServiceAccountToken{Name: "low", ExpirationSeconds: new(int64(600))}, int64(600)),
		Entry("maximum lifetime", "caller",
			praxisv1alpha1.ServiceAccountToken{Name: "high", ExpirationSeconds: new(int64(4294967296))},
			int64(4294967296)),
	)

	DescribeTable("rejects invalid identity and inventory fields",
		func(ctx context.Context, breakSpec func(*praxisv1alpha1.ProxySpec)) {
			proxy := newServiceAccountProxy()
			proxy.Spec.ServiceAccountName = "caller"
			proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
			breakSpec(&proxy.Spec)
			err := k8sClient.Create(ctx, proxy)
			if err == nil {
				DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy)) })
			}
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected admission validation error, got: %v", err)
		},
		Entry("inventory without identity", func(spec *praxisv1alpha1.ProxySpec) { spec.ServiceAccountName = "" }),
		Entry("invalid identity", func(spec *praxisv1alpha1.ProxySpec) { spec.ServiceAccountName = "Bad_Name" }),
		Entry("identity over 253 characters", func(spec *praxisv1alpha1.ProxySpec) {
			spec.ServiceAccountName = strings.Repeat("a", 254)
		}),
		Entry("empty declaration name", func(spec *praxisv1alpha1.ProxySpec) { spec.ServiceAccountTokens[0].Name = "" }),
		Entry("invalid declaration name", func(spec *praxisv1alpha1.ProxySpec) { spec.ServiceAccountTokens[0].Name = "a.b" }),
		Entry("declaration name over 63 characters", func(spec *praxisv1alpha1.ProxySpec) {
			spec.ServiceAccountTokens[0].Name = strings.Repeat("a", 64)
		}),
		Entry("duplicate declaration names", func(spec *praxisv1alpha1.ProxySpec) {
			spec.ServiceAccountTokens = append(spec.ServiceAccountTokens, praxisv1alpha1.ServiceAccountToken{Name: "api"})
		}),
		Entry("empty audience", func(spec *praxisv1alpha1.ProxySpec) { spec.ServiceAccountTokens[0].Audience = new("") }),
		Entry("lifetime below minimum", func(spec *praxisv1alpha1.ProxySpec) {
			spec.ServiceAccountTokens[0].ExpirationSeconds = new(int64(599))
		}),
		Entry("lifetime above maximum", func(spec *praxisv1alpha1.ProxySpec) {
			spec.ServiceAccountTokens[0].ExpirationSeconds = new(int64(4294967297))
		}),
	)

	DescribeTable("rejects explicit empty or omitted fields",
		func(ctx context.Context, fields map[string]any) {
			proxy := rawServiceAccountProxy(fields)
			err := k8sClient.Create(ctx, proxy)
			if err == nil {
				DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy)) })
			}
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected admission validation error, got: %v", err)
		},
		Entry("empty identity", map[string]any{"serviceAccountName": ""}),
		Entry("missing declaration name", map[string]any{
			"serviceAccountName": "caller", "serviceAccountTokens": []any{map[string]any{}},
		}),
	)

	// Removal of a still-referenced declaration is deferred to 2B-1, when token references exist.
	It("admits removal of declarations including the last one", func(ctx context.Context) {
		proxy := newServiceAccountProxy()
		proxy.Spec.ServiceAccountName = "caller"
		proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "first"}, {Name: "last"}}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy)) })
		for _, remaining := range [][]praxisv1alpha1.ServiceAccountToken{{{Name: "last"}}, nil} {
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current := &praxisv1alpha1.Proxy{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), current); err != nil {
					return err
				}
				current.Spec.ServiceAccountTokens = remaining
				return k8sClient.Update(ctx, current)
			})).To(Succeed())
			got := &praxisv1alpha1.Proxy{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			Expect(got.Spec.ServiceAccountTokens).To(HaveLen(len(remaining)))
			if len(remaining) > 0 {
				Expect(got.Spec.ServiceAccountTokens[0].Name).To(Equal("last"))
			}
		}
	})
})
