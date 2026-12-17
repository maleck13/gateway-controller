package integration

import (
	"context"
	"fmt"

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

var _ = Describe("Proxy token projection status", func() {
	It("reports all 64 token declarations in sorted current-generation status", func(ctx context.Context) {
		account := createServiceAccount(ctx, "token-status-limit-worker")
		proxy := proxyWithAdmissionFile(praxisv1alpha1.FileReference{
			Name: "credential", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "token-17"},
		})
		proxy.Name = "token-status-limit"
		proxy.GenerateName = ""
		proxy.Spec.ServiceAccountName = account.Name
		for i := 63; i >= 0; i-- {
			proxy.Spec.ServiceAccountTokens = append(proxy.Spec.ServiceAccountTokens,
				praxisv1alpha1.ServiceAccountToken{Name: fmt.Sprintf("token-%02d", i)})
		}
		createProxy(ctx, proxy)
		key := client.ObjectKeyFromObject(proxy)
		Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			gom.Expect(current.Status.ServiceAccountTokens).To(HaveLen(64))
			for i, token := range current.Status.ServiceAccountTokens {
				gom.Expect(token.Name).To(Equal(fmt.Sprintf("token-%02d", i)))
				gom.Expect(token.ObservedGeneration).To(Equal(current.Generation))
				gom.Expect(token.ReferenceCount).NotTo(BeNil())
				if i == 17 {
					gom.Expect(token.ReferenceStatus).To(Equal(praxisv1alpha1.TokenReferenced))
					gom.Expect(*token.ReferenceCount).To(Equal(int32(1)))
				} else {
					gom.Expect(token.ReferenceStatus).To(Equal(praxisv1alpha1.TokenUnreferenced))
					gom.Expect(*token.ReferenceCount).To(BeZero())
				}
			}
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})
	It("updates references on Policy edits without changing the Proxy generation", func(ctx context.Context) {
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Name: "status-policy", Namespace: "default"},
			Spec:       praxisv1alpha1.PolicySpec{Document: "version: test\n"},
		}
		createPolicy(ctx, policy)
		account := createServiceAccount(ctx, "token-status-worker")
		proxy := proxyReferencingPolicy("policy-token-status", policy.Name)
		proxy.Spec.ServiceAccountName = account.Name
		proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "z"}, {Name: "api"}}
		createProxy(ctx, proxy)
		key := client.ObjectKeyFromObject(proxy)
		var generation int64
		check := func(want praxisv1alpha1.TokenReferenceStatus, count int32) {
			GinkgoHelper()
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				if generation != 0 {
					gom.Expect(current.Generation).To(Equal(generation))
				}
				generation = current.Generation
				gom.Expect(current.Status.ServiceAccountTokens).To(HaveLen(2))
				first, second := current.Status.ServiceAccountTokens[0], current.Status.ServiceAccountTokens[1]
				gom.Expect(first.Name).To(Equal("api"))
				gom.Expect(first.ReferenceStatus).To(Equal(want))
				gom.Expect(first.ReferenceCount).NotTo(BeNil())
				gom.Expect(*first.ReferenceCount).To(Equal(count))
				gom.Expect(first.ObservedGeneration).To(Equal(generation))
				gom.Expect(second.Name).To(Equal("z"))
				gom.Expect(second.ReferenceStatus).To(Equal(praxisv1alpha1.TokenUnreferenced))
				gom.Expect(second.ReferenceCount).NotTo(BeNil())
				gom.Expect(*second.ReferenceCount).To(BeZero())
				condition := meta.FindStatusCondition(
					current.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
				gom.Expect(condition).NotTo(BeNil())
				gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
				gom.Expect(condition.Reason).To(Equal(praxisv1alpha1.TokenProjectionsReasonApplied))
				gom.Expect(condition.ObservedGeneration).To(Equal(generation))
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(deployment.Spec.Template.Spec.ServiceAccountName).To(Equal(account.Name))
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		}
		check(praxisv1alpha1.TokenUnreferenced, 0)
		var before praxisv1alpha1.Proxy
		Expect(k8sClient.Get(ctx, key, &before)).To(Succeed())
		var beforeDeployment appsv1.Deployment
		Expect(k8sClient.Get(ctx, key, &beforeDeployment)).To(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, key, current); err != nil {
				return err
			}
			current.Spec.ServiceAccountTokens[0], current.Spec.ServiceAccountTokens[1] =
				current.Spec.ServiceAccountTokens[1], current.Spec.ServiceAccountTokens[0]
			current.Spec.ServiceAccountTokens[0].ExpirationSeconds = new(int64(3600))
			if err := k8sClient.Update(ctx, current); err != nil {
				return err
			}
			generation = current.Generation
			return nil
		})).To(Succeed())
		check(praxisv1alpha1.TokenUnreferenced, 0)
		Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			programmed := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(programmed).NotTo(BeNil())
			gom.Expect(programmed.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(programmed.Reason).To(Equal("ConfigPublished"))
			gom.Expect(programmed.ObservedGeneration).To(Equal(generation))
			gom.Expect(current.Status.PublishedRevision).To(Equal(before.Status.PublishedRevision))
			deployment := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
			gom.Expect(deployment.Generation).To(Equal(beforeDeployment.Generation))
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		setFiles := func(files []praxisv1alpha1.FileReference) {
			GinkgoHelper()
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current := &praxisv1alpha1.Policy{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), current); err != nil {
					return err
				}
				current.Spec.Files = files
				return k8sClient.Update(ctx, current)
			})).To(Succeed())
		}
		setFiles([]praxisv1alpha1.FileReference{{
			Name: "unused", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"},
		}})
		check(praxisv1alpha1.TokenReferenced, 1)
		setFiles(nil)
		check(praxisv1alpha1.TokenUnreferenced, 0)
	})
	It("tracks inline removal and recovery across a rejected update", func(ctx context.Context) {
		account := createServiceAccount(ctx, "token-status-inline-worker")
		proxy := proxyWithSA("token-status-inline", account.Name)
		proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
		inline := proxy.Spec.FilterChains[0].Filters[0].InlineFilter
		inline.Files = []praxisv1alpha1.FileReference{{
			Name: "credential", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"},
		}}
		inline.Config = &runtime.RawExtension{
			Raw: []byte(`{"credential":"praxis://files/credential","again":"praxis://files/credential"}`),
		}
		createProxy(ctx, proxy)
		key := client.ObjectKeyFromObject(proxy)
		var published string
		Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			gom.Expect(current.Status.ServiceAccountTokens).To(HaveLen(1))
			token := current.Status.ServiceAccountTokens[0]
			gom.Expect(token.ReferenceStatus).To(Equal(praxisv1alpha1.TokenReferenced))
			gom.Expect(token.ReferenceCount).NotTo(BeNil())
			gom.Expect(*token.ReferenceCount).To(Equal(int32(1)))
			applied := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
			gom.Expect(applied).NotTo(BeNil())
			gom.Expect(applied.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(current.Status.PublishedRevision).NotTo(BeEmpty())
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			config := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: name}, config)).To(Succeed())
			gom.Expect(config.Data["config.yaml"]).To(ContainSubstring("/var/run/praxis/service-account-tokens/api/token"))
			published = current.Status.PublishedRevision
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		update := func(edit func(*praxisv1alpha1.Proxy)) int64 {
			GinkgoHelper()
			var generation int64
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current := &praxisv1alpha1.Proxy{}
				if err := k8sClient.Get(ctx, key, current); err != nil {
					return err
				}
				edit(current)
				if err := k8sClient.Update(ctx, current); err != nil {
					return err
				}
				generation = current.Generation
				return nil
			})).To(Succeed())
			return generation
		}
		gen := update(func(p *praxisv1alpha1.Proxy) {
			p.Spec.ServiceAccountTokens[0].Audience = new("receiver-v2")
		})
		Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			applied := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
			gom.Expect(applied).NotTo(BeNil())
			gom.Expect(applied.ObservedGeneration).To(Equal(gen))
			gom.Expect(applied.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(current.Status.PublishedRevision).NotTo(Equal(published))
			published = current.Status.PublishedRevision
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		// Envtest has no Deployment controller; these writes model its observations.
		observeRollout := func(updated int32, progressing corev1.ConditionStatus, reason string) {
			GinkgoHelper()
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				deployment := &appsv1.Deployment{}
				if err := k8sClient.Get(ctx, key, deployment); err != nil {
					return err
				}
				deployment.Status = appsv1.DeploymentStatus{
					ObservedGeneration: deployment.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: updated,
					Conditions: []appsv1.DeploymentCondition{{
						Type: appsv1.DeploymentProgressing, Status: progressing, Reason: reason,
					}},
				}
				return k8sClient.Status().Update(ctx, deployment)
			})).To(Succeed())
		}
		expectReady := func(status metav1.ConditionStatus, reason string) {
			GinkgoHelper()
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				ready := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
				gom.Expect(ready).NotTo(BeNil())
				gom.Expect(ready.Status).To(Equal(status))
				gom.Expect(ready.Reason).To(Equal(reason))
				gom.Expect(ready.ObservedGeneration).To(Equal(gen))
				gom.Expect(current.Status.ServingReplicas).To(Equal(int32(1)))
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		}
		observeRollout(0, corev1.ConditionTrue, "ReplicaSetUpdated")
		expectReady(metav1.ConditionFalse, "RollingOut")
		observeRollout(1, corev1.ConditionTrue, "NewReplicaSetAvailable")
		expectReady(metav1.ConditionTrue, "DeploymentReady")
		observeRollout(0, corev1.ConditionFalse, "ProgressDeadlineExceeded")
		expectReady(metav1.ConditionFalse, "RollingOut")
		gen = update(func(p *praxisv1alpha1.Proxy) {
			p.Spec.ServiceAccountTokens = nil
			p.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte(`{"name":"invalid"}`)}
		})
		Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			accepted := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
			gom.Expect(accepted).NotTo(BeNil())
			gom.Expect(accepted.ObservedGeneration).To(Equal(gen))
			gom.Expect(accepted.Reason).To(Equal("ConfigRenderError"))
			gom.Expect(current.Status.PublishedRevision).To(Equal(published))
			gom.Expect(current.Status.ServiceAccountTokens).To(BeEmpty())
			applied := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
			gom.Expect(applied).NotTo(BeNil())
			gom.Expect(applied.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(applied.ObservedGeneration).To(Equal(gen))
			deployment := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
			for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
				gom.Expect(mount.MountPath).NotTo(Equal("/var/run/praxis/service-account-tokens/api"))
			}
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		gen = update(func(p *praxisv1alpha1.Proxy) {
			p.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
			p.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{
				Raw: []byte(`{"credential":"praxis://files/credential"}`),
			}
		})
		Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			gom.Expect(current.Status.ServiceAccountTokens).To(HaveLen(1))
			gom.Expect(current.Status.ServiceAccountTokens[0].ObservedGeneration).To(Equal(gen))
			applied := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
			gom.Expect(applied).NotTo(BeNil())
			gom.Expect(applied.ObservedGeneration).To(Equal(gen))
			gom.Expect(applied.Status).To(Equal(metav1.ConditionTrue))
			deployment := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
			var found bool
			for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
				if mount.MountPath == "/var/run/praxis/service-account-tokens/api" {
					found = true
				}
			}
			gom.Expect(found).To(BeTrue())
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		gen = update(func(p *praxisv1alpha1.Proxy) {
			p.Spec.FilterChains[0].Filters[0].InlineFilter.Files = nil
			p.Spec.FilterChains[0].Filters[0].InlineFilter.Config = nil
		})
		Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			gom.Expect(current.Status.ServiceAccountTokens).To(HaveLen(1))
			token := current.Status.ServiceAccountTokens[0]
			gom.Expect(token.ObservedGeneration).To(Equal(gen))
			gom.Expect(token.ReferenceStatus).To(Equal(praxisv1alpha1.TokenUnreferenced))
			gom.Expect(token.ReferenceCount).NotTo(BeNil())
			gom.Expect(*token.ReferenceCount).To(BeZero())
			deployment := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
			var found bool
			for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
				if mount.MountPath == "/var/run/praxis/service-account-tokens/api" {
					found = true
				}
			}
			gom.Expect(found).To(BeTrue())
			name, err := configCMName(ctx, proxy)
			gom.Expect(err).NotTo(HaveOccurred())
			config := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: name}, config)).To(Succeed())
			gom.Expect(config.Data["config.yaml"]).NotTo(ContainSubstring("/var/run/praxis/service-account-tokens/api/token"))
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("reports partial discovery during a render failure and recovers on Policy creation", func(ctx context.Context) {
		account := createServiceAccount(ctx, "token-status-partial-worker")
		proxy := proxyWithSA("token-status-partial", account.Name)
		proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}, {Name: "unused"}}
		inline := proxy.Spec.FilterChains[0].Filters[0].InlineFilter
		inline.Files = []praxisv1alpha1.FileReference{{
			Name: "credential", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"},
		}}
		proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters,
			policyRefEntry("token-status-late-policy"))
		createProxy(ctx, proxy)
		key := client.ObjectKeyFromObject(proxy)
		var generation int64
		check := func(complete bool) {
			GinkgoHelper()
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				if generation != 0 {
					gom.Expect(current.Generation).To(Equal(generation))
				}
				generation = current.Generation
				gom.Expect(current.Status.ServiceAccountTokens).To(HaveLen(2))
				known, unknown := current.Status.ServiceAccountTokens[0], current.Status.ServiceAccountTokens[1]
				gom.Expect(known.Name).To(Equal("api"))
				gom.Expect(known.ReferenceStatus).To(Equal(praxisv1alpha1.TokenReferenced))
				gom.Expect(known.ObservedGeneration).To(Equal(generation))
				gom.Expect(unknown.Name).To(Equal("unused"))
				if complete {
					gom.Expect(known.ReferenceCount).NotTo(BeNil())
					gom.Expect(*known.ReferenceCount).To(Equal(int32(1)))
					gom.Expect(unknown.ReferenceStatus).To(Equal(praxisv1alpha1.TokenUnreferenced))
					gom.Expect(unknown.ReferenceCount).NotTo(BeNil())
					gom.Expect(*unknown.ReferenceCount).To(BeZero())
				} else {
					gom.Expect(known.ReferenceCount).To(BeNil())
					gom.Expect(unknown.ReferenceStatus).To(Equal(praxisv1alpha1.TokenReferenceUnknown))
					gom.Expect(unknown.ReferenceCount).To(BeNil())
					accepted := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
					gom.Expect(accepted).NotTo(BeNil())
					gom.Expect(accepted.Reason).To(Equal("ConfigRenderError"))
					gom.Expect(accepted.ObservedGeneration).To(Equal(generation))
				}
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		}
		check(false)
		policy := &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Name: "token-status-late-policy", Namespace: "default"},
			Spec:       praxisv1alpha1.PolicySpec{Document: "version: test\n"},
		}
		createPolicy(ctx, policy)
		check(true)
	})

})
