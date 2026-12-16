package integration

import (
	"context"
	"fmt"
	"maps"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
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

func tokenDeclarations(count int) []praxisv1alpha1.ServiceAccountToken {
	tokens := make([]praxisv1alpha1.ServiceAccountToken, count)
	for i := range tokens {
		tokens[i].Name = fmt.Sprintf("token-%02d", i)
	}
	return tokens
}

func expectTokenInventoryInvalid(err error) {
	GinkgoHelper()
	Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected invalid inventory, got: %v", err)
	status, ok := err.(apierrors.APIStatus)
	Expect(ok).To(BeTrue())
	Expect(status.Status().Details).NotTo(BeNil())
	Expect(status.Status().Details.Causes).To(ContainElement(HaveField("Field", "spec.serviceAccountTokens")))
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
	It("enforces the 64 token inventory boundary on create and update", func(ctx context.Context) {
		proxy := newServiceAccountProxy()
		proxy.Spec.ServiceAccountName = "caller"
		proxy.Spec.ServiceAccountTokens = tokenDeclarations(65)
		err := k8sClient.Create(ctx, proxy)
		if err == nil {
			DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy)) })
		}
		expectTokenInventoryInvalid(err)

		proxy = newServiceAccountProxy()
		proxy.Spec.ServiceAccountName = "caller"
		proxy.Spec.ServiceAccountTokens = tokenDeclarations(64)
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy)) })
		key := client.ObjectKeyFromObject(proxy)
		got := &praxisv1alpha1.Proxy{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Spec.ServiceAccountTokens).To(HaveLen(64))
		for i, token := range got.Spec.ServiceAccountTokens {
			Expect(token.Name).To(Equal(fmt.Sprintf("token-%02d", i)))
		}
		err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &praxisv1alpha1.Proxy{}
			if getErr := k8sClient.Get(ctx, key, current); getErr != nil {
				return getErr
			}
			current.Spec.ServiceAccountTokens = tokenDeclarations(65)
			return k8sClient.Update(ctx, current)
		})
		expectTokenInventoryInvalid(err)
		for _, count := range []int{63, 0} {
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current := &praxisv1alpha1.Proxy{}
				if getErr := k8sClient.Get(ctx, key, current); getErr != nil {
					return getErr
				}
				current.Spec.ServiceAccountTokens = tokenDeclarations(count)
				return k8sClient.Update(ctx, current)
			})).To(Succeed())
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			Expect(got.Spec.ServiceAccountTokens).To(HaveLen(count))
		}
	})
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

func proxyWithAdmissionFile(ref praxisv1alpha1.FileReference) *praxisv1alpha1.Proxy {
	proxy := newServiceAccountProxy()
	proxy.Spec.FilterChains = []praxisv1alpha1.ProxyFilterChain{{
		Name: "main", Filters: []praxisv1alpha1.FilterEntry{{
			Name: "filter", InlineFilter: &praxisv1alpha1.InlineFilter{
				Type: "auth", Files: []praxisv1alpha1.FileReference{ref},
			},
		}},
	}}
	return proxy
}

var _ = Describe("token file reference admission", func() {
	It("enforces exactly one valid source for Proxy and Policy", func(ctx context.Context) {
		secret := &praxisv1alpha1.FileSourceRef{Name: "s"}
		configMap := &praxisv1alpha1.FileSourceRef{Name: "c"}
		token := &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"}
		cases := []struct {
			name  string
			ref   praxisv1alpha1.FileReference
			valid bool
		}{
			{"secret", praxisv1alpha1.FileReference{SecretRef: secret}, true},
			{"configmap", praxisv1alpha1.FileReference{ConfigMapRef: configMap}, true},
			{"token", praxisv1alpha1.FileReference{ServiceAccountTokenRef: token}, true},
			{"none", praxisv1alpha1.FileReference{}, false},
			{"secret configmap", praxisv1alpha1.FileReference{SecretRef: secret, ConfigMapRef: configMap}, false},
			{"secret token", praxisv1alpha1.FileReference{SecretRef: secret, ServiceAccountTokenRef: token}, false},
			{"configmap token", praxisv1alpha1.FileReference{ConfigMapRef: configMap, ServiceAccountTokenRef: token}, false},
			{"all", praxisv1alpha1.FileReference{
				SecretRef: secret, ConfigMapRef: configMap, ServiceAccountTokenRef: token,
			}, false},
			{"empty token name", praxisv1alpha1.FileReference{
				ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: ""},
			}, false},
			{"invalid token name", praxisv1alpha1.FileReference{
				ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "Bad_Name"},
			}, false},
			{"long token name", praxisv1alpha1.FileReference{
				ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: strings.Repeat("a", 64)},
			}, false},
			{"max token name", praxisv1alpha1.FileReference{
				ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: strings.Repeat("a", 63)},
			}, true},
		}
		for _, tc := range cases {
			tc.ref.Name = "alias"
			proxy := proxyWithAdmissionFile(tc.ref)
			policy := documentPolicy()
			policy.Spec.Files = []praxisv1alpha1.FileReference{tc.ref}
			for _, obj := range []client.Object{proxy, policy} {
				err := k8sClient.Create(ctx, obj)
				if tc.valid {
					Expect(err).NotTo(HaveOccurred(), "%s %T", tc.name, obj)
					DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, obj)) })
				} else {
					Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%s %T: %v", tc.name, obj, err)
				}
			}
		}
	})
	It("rejects unknown token overrides in strict mode and prunes them otherwise", func(ctx context.Context) {
		for _, kind := range []string{"Proxy", "Policy"} {
			for _, field := range []string{"namespace", "key", "audience", "expirationSeconds", "serviceAccountName"} {
				for _, strict := range []bool{true, false} {
					var obj client.Object
					if kind == "Proxy" {
						p := proxyWithAdmissionFile(praxisv1alpha1.FileReference{
							Name: "alias", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"},
						})
						obj = p
					} else {
						p := documentPolicy()
						p.Spec.Files = []praxisv1alpha1.FileReference{{
							Name: "alias", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"},
						}}
						obj = p
					}
					data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
					Expect(err).NotTo(HaveOccurred())
					object := &unstructured.Unstructured{Object: data}
					object.SetGroupVersionKind(praxisv1alpha1.GroupVersion.WithKind(kind))
					var ref map[string]any
					spec := data["spec"].(map[string]any)
					if kind == "Proxy" {
						chain := spec["filterChains"].([]any)[0].(map[string]any)
						entry := chain["filters"].([]any)[0].(map[string]any)
						file := entry["inlineFilter"].(map[string]any)["files"].([]any)[0].(map[string]any)
						ref = file["serviceAccountTokenRef"].(map[string]any)
					} else {
						ref = spec["files"].([]any)[0].(map[string]any)["serviceAccountTokenRef"].(map[string]any)
					}
					ref[field] = "override"
					if strict {
						err = k8sClient.Create(ctx, object, client.FieldValidation("Strict"))
						Expect(err).To(HaveOccurred(), "%s %s", kind, field)
					} else {
						Expect(k8sClient.Create(ctx, object, client.FieldValidation("Ignore"))).To(Succeed())
						DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, object)) })
						stored := &unstructured.Unstructured{}
						stored.SetGroupVersionKind(object.GroupVersionKind())
						Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(object), stored)).To(Succeed())
						Expect(fmt.Sprint(stored.Object)).NotTo(ContainSubstring(field + ":override"))
					}
				}
			}
		}
	})

	It("allows removing still-referenced declarations including the last", func(ctx context.Context) {
		proxy := proxyWithAdmissionFile(praxisv1alpha1.FileReference{
			Name: "alias", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"},
		})
		proxy.Spec.ServiceAccountName = "worker"
		proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}, {Name: "other"}}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy)) })
		for _, tokens := range [][]praxisv1alpha1.ServiceAccountToken{{{Name: "other"}}, nil} {
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current := &praxisv1alpha1.Proxy{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), current); err != nil {
					return err
				}
				current.Spec.ServiceAccountTokens = tokens
				return k8sClient.Update(ctx, current)
			})).To(Succeed())
		}
	})
})
