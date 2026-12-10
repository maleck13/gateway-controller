package integration

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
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

	It("publishes a dangling inline token path and recovers when declared", func(ctx context.Context) {
		account := createServiceAccount(ctx, "token-alias-worker")
		proxy := proxyWithSA("token-alias", account.Name)
		inline := proxy.Spec.FilterChains[0].Filters[0].InlineFilter
		inline.Files = []praxisv1alpha1.FileReference{{
			Name: "credential", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"},
		}}
		inline.Config = &runtime.RawExtension{Raw: []byte(`{"token":"praxis://files/credential"}`)}
		createProxy(ctx, proxy)
		message := expectResolvedRefs(ctx, proxy, metav1.ConditionFalse)
		Expect(message).To(ContainSubstring(`alias "credential"`))
		Expect(message).To(ContainSubstring(`projection "api"`))
		key := client.ObjectKeyFromObject(proxy)
		Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			gom.Expect(current.Status.PublishedRevision).NotTo(BeEmpty())
			deployment := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
			var configName string
			for _, volume := range deployment.Spec.Template.Spec.Volumes {
				if volume.Name == "praxis-config" && volume.ConfigMap != nil {
					configName = volume.ConfigMap.Name
				}
				if volume.Projected != nil {
					for _, source := range volume.Projected.Sources {
						gom.Expect(source.ServiceAccountToken).To(BeNil())
					}
				}
			}
			gom.Expect(configName).NotTo(BeEmpty())
			config := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: configName}, config)).To(Succeed())
			gom.Expect(config.Data).To(HaveLen(1))
			for _, value := range config.Data {
				gom.Expect(value).To(ContainSubstring("/var/run/praxis/service-account-tokens/api/token"))
			}
		}, proxyReconcileTimeout).Should(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, key, current); err != nil {
				return err
			}
			current.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
			return k8sClient.Update(ctx, current)
		})).To(Succeed())
		expectResolvedRefs(ctx, proxy, metav1.ConditionTrue)
		Eventually(func(gom Gomega) {
			deployment := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
			found := false
			for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
				if mount.MountPath == "/var/run/praxis/service-account-tokens/api" {
					found = true
				}
			}
			gom.Expect(found).To(BeTrue())
		}, proxyReconcileTimeout).Should(Succeed())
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
