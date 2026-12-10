package integration

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func createServiceAccount(ctx context.Context, name string) *corev1.ServiceAccount {
	GinkgoHelper()
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
	}
	Expect(k8sClient.Create(ctx, sa)).To(Succeed())
	DeferCleanup(func(ctx context.Context) error {
		return client.IgnoreNotFound(k8sClient.Delete(ctx, sa))
	})
	return sa
}

func proxyWithSA(name, serviceAccountName string) *praxisv1alpha1.Proxy {
	proxy := validProxy(name)
	proxy.Spec.ServiceAccountName = serviceAccountName
	return proxy
}

var _ = Describe("Proxy ServiceAccount resolution", func() {
	It("publishes when the referenced ServiceAccount exists", func(ctx context.Context) {
		createServiceAccount(ctx, "my-sa")
		proxy := proxyWithSA("sa-resolve-exists", "my-sa")
		createProxy(ctx, proxy)

		expectResolvedRefs(ctx, proxy, metav1.ConditionTrue)
	})

	It("reports ResolvedRefs=False when the ServiceAccount is missing", func(ctx context.Context) {
		proxy := proxyWithSA("sa-resolve-missing", "absent-sa")
		createProxy(ctx, proxy)

		message := expectResolvedRefs(ctx, proxy, metav1.ConditionFalse)
		Expect(message).To(ContainSubstring("absent-sa"),
			"the condition must name the missing ServiceAccount")
	})

	It("recovers when a missing ServiceAccount is created later", func(ctx context.Context) {
		proxy := proxyWithSA("sa-resolve-late", "late-sa")
		createProxy(ctx, proxy)

		expectResolvedRefs(ctx, proxy, metav1.ConditionFalse)

		createServiceAccount(ctx, "late-sa")

		expectResolvedRefs(ctx, proxy, metav1.ConditionTrue)
	})

	It("reverts when the ServiceAccount is deleted", func(ctx context.Context) {
		sa := createServiceAccount(ctx, "deletable-sa")
		proxy := proxyWithSA("sa-resolve-delete", sa.Name)
		createProxy(ctx, proxy)

		expectResolvedRefs(ctx, proxy, metav1.ConditionTrue)

		Expect(k8sClient.Delete(ctx, sa)).To(Succeed())

		message := expectResolvedRefs(ctx, proxy, metav1.ConditionFalse)
		Expect(message).To(ContainSubstring(sa.Name))
	})

})
