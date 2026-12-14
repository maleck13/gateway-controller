package integration

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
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

	It("refreshes workload status when token withdrawal is blocked by a missing Secret", func(ctx context.Context) {
		account := createServiceAccount(ctx, "withdraw-status-worker")
		proxy := proxyWithSA("withdraw-status", account.Name)
		proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
		createProxy(ctx, proxy)
		key := client.ObjectKeyFromObject(proxy)
		var published string
		var tokenVolumeName string
		Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			gom.Expect(current.Status.PublishedRevision).NotTo(BeEmpty())
			published = current.Status.PublishedRevision
			deployment := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
			for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
				if mount.MountPath == "/var/run/praxis/service-account-tokens/api" {
					tokenVolumeName = mount.Name
				}
			}
			gom.Expect(tokenVolumeName).NotTo(BeEmpty())
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// envtest has no Deployment controller: these status writes model its
		// observations and do not prove a real rollout occurred.
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			deployment := &appsv1.Deployment{}
			if err := k8sClient.Get(ctx, key, deployment); err != nil {
				return err
			}
			deployment.Status = appsv1.DeploymentStatus{
				ObservedGeneration: deployment.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1,
			}
			return k8sClient.Status().Update(ctx, deployment)
		})).To(Succeed())
		Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			ready := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(current.Status.ServingReplicas).To(Equal(int32(1)))
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, key, current); err != nil {
				return err
			}
			current.Spec.ServiceAccountTokens = nil
			current.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{
				CertificateRef: praxisv1alpha1.LocalReference{Name: "withdraw-status-missing"},
			}
			return k8sClient.Update(ctx, current)
		})).To(Succeed())
		Eventually(func(gom Gomega) {
			deployment := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
			for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
				gom.Expect(mount.MountPath).NotTo(Equal("/var/run/praxis/service-account-tokens/api"))
			}
			for _, volume := range deployment.Spec.Template.Spec.Volumes {
				gom.Expect(volume.Name).NotTo(Equal(tokenVolumeName))
			}
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			refs := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(refs).NotTo(BeNil())
			gom.Expect(refs.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(refs.Reason).To(Equal("UnresolvedRefs"))
			gom.Expect(current.Status.PublishedRevision).To(Equal(published))
			ready := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			deployment := &appsv1.Deployment{}
			if err := k8sClient.Get(ctx, key, deployment); err != nil {
				return err
			}
			deployment.Status.ReadyReplicas = 0
			deployment.Status.UpdatedReplicas = 0
			deployment.Status.UnavailableReplicas = 1
			return k8sClient.Status().Update(ctx, deployment)
		})).To(Succeed())
		Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			gom.Expect(current.Status.ServingReplicas).To(Equal(int32(0)))
			ready := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(ready.Reason).To(Equal("NoReadyReplicas"))
			refs := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(refs).NotTo(BeNil())
			gom.Expect(refs.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(refs.Reason).To(Equal("UnresolvedRefs"))
			gom.Expect(current.Status.PublishedRevision).To(Equal(published))
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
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
