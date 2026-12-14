package integration

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

var _ = Describe("Proxy readiness publication context", func() {
	It("explains rejected publication without changing workload observations and clears on recovery",
		func(ctx context.Context) {
			proxy := validProxy("ready-publication")
			valid := proxy.DeepCopy()
			createProxy(ctx, proxy)
			key := client.ObjectKeyFromObject(proxy)
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				gom.Expect(current.Status.PublishedRevision).NotTo(BeEmpty())
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

			// envtest has no Deployment controller. Model a completed rollout to
			// test persisted status semantics, without claiming real pod readiness.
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
			var published string
			var publishedGeneration int64
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				for _, conditionType := range []string{"Accepted", "ResolvedRefs", "Programmed", "Ready"} {
					condition := meta.FindStatusCondition(current.Status.Conditions, conditionType)
					gom.Expect(condition).NotTo(BeNil())
					gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
					gom.Expect(condition.ObservedGeneration).To(Equal(current.Generation))
				}
				gom.Expect(meta.FindStatusCondition(current.Status.Conditions, "Ready").Message).To(Equal("1/1 replicas ready"))
				gom.Expect(current.Status.DesiredRevision).To(Equal(current.Status.PublishedRevision))
				published, publishedGeneration = current.Status.PublishedRevision, current.Generation
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
			originalDeployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, originalDeployment)).To(Succeed())
			updateSpec := func(edit func(*praxisv1alpha1.ProxySpec)) {
				Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
					current := &praxisv1alpha1.Proxy{}
					if err := k8sClient.Get(ctx, key, current); err != nil {
						return err
					}
					edit(&current.Spec)
					return k8sClient.Update(ctx, current)
				})).To(Succeed())
			}
			expectRejected := func(gom Gomega, readyStatus metav1.ConditionStatus, readyReason, message string) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				for _, conditionType := range []string{"Accepted", "ResolvedRefs"} {
					condition := meta.FindStatusCondition(current.Status.Conditions, conditionType)
					gom.Expect(condition).NotTo(BeNil())
					gom.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
					gom.Expect(condition.Reason).To(Equal("ConfigRenderError"))
					gom.Expect(condition.ObservedGeneration).To(Equal(current.Generation))
				}
				programmed := meta.FindStatusCondition(current.Status.Conditions, "Programmed")
				gom.Expect(programmed).NotTo(BeNil())
				gom.Expect(programmed.Status).To(Equal(metav1.ConditionTrue))
				gom.Expect(programmed.Reason).To(Equal("ConfigPublished"))
				gom.Expect(programmed.ObservedGeneration).To(Equal(publishedGeneration))
				gom.Expect(current.Status.DesiredRevision).To(Equal(published))
				gom.Expect(current.Status.PublishedRevision).To(Equal(published))
				ready := meta.FindStatusCondition(current.Status.Conditions, "Ready")
				gom.Expect(ready).NotTo(BeNil())
				gom.Expect(ready.Status).To(Equal(readyStatus))
				gom.Expect(ready.Reason).To(Equal(readyReason))
				gom.Expect(ready.ObservedGeneration).To(Equal(current.Generation))
				gom.Expect(ready.Message).To(Equal(message))
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(deployment.Spec).To(Equal(originalDeployment.Spec),
					"rejected publication must leave the existing workload unchanged")
			}

			By("reporting a rejected filter update alongside the ready workload")
			updateSpec(func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains[0].Filters = append(spec.FilterChains[0].Filters, policyRefEntry(proxy.Name+"-missing"))
			})
			Eventually(func(gom Gomega) {
				expectRejected(gom, metav1.ConditionTrue, "DeploymentReady",
					"1/1 replicas ready. Configuration publication is blocked by Accepted=False (ConfigRenderError); "+
						"the ready workload matches the requested startup settings, "+
						"which does not confirm the latest filter configuration is active")
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

			By("explaining blocked workload changes without claiming a rollout started")
			updateSpec(func(spec *praxisv1alpha1.ProxySpec) { spec.Listeners[0].Port++ })
			Eventually(func(gom Gomega) {
				expectRejected(gom, metav1.ConditionFalse, "RollingOut",
					"1/1 updated, 1/1 ready. Configuration publication is blocked by Accepted=False (ConfigRenderError); "+
						"resolve the publication failure before further workload changes can be applied")
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

			By("clearing blocked context when the valid configuration is restored")
			updateSpec(func(spec *praxisv1alpha1.ProxySpec) { *spec = valid.Spec })
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				for _, conditionType := range []string{"Accepted", "ResolvedRefs", "Programmed", "Ready"} {
					condition := meta.FindStatusCondition(current.Status.Conditions, conditionType)
					gom.Expect(condition).NotTo(BeNil())
					gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
					gom.Expect(condition.ObservedGeneration).To(Equal(current.Generation))
				}
				ready := meta.FindStatusCondition(current.Status.Conditions, "Ready")
				gom.Expect(ready.Reason).To(Equal("DeploymentReady"))
				gom.Expect(ready.Message).To(Equal("1/1 replicas ready"))
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		})
})
