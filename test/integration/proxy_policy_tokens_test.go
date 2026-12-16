package integration

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

var _ = Describe("Policy token references", func() {
	It("resolves a shared cross-namespace Policy independently for each Proxy", func(ctx context.Context) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "policy-tokens-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, ns)) })
		policy := &praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{GenerateName: "shared-", Namespace: ns.Name},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "token: praxis://files/credential\n", Files: []praxisv1alpha1.FileReference{{
					Name: "credential", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "api"},
				}},
			}}
		createPolicy(ctx, policy)
		account := createServiceAccount(ctx, "policy-token-worker")
		audience, lifetime := "receiver", int64(1200)
		withToken := proxyReferencingPolicy("policy-token-present", policy.Name)
		withToken.Spec.FilterChains[0].Filters[0].Ref.Namespace = ns.Name
		withToken.Spec.ServiceAccountName = account.Name
		withToken.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{
			Name: "api", Audience: &audience, ExpirationSeconds: &lifetime,
		}}
		withoutToken := proxyReferencingPolicy("policy-token-absent", policy.Name)
		withoutToken.Spec.FilterChains[0].Filters[0].Ref.Namespace = ns.Name
		withoutToken.Spec.ServiceAccountName = account.Name
		createProxy(ctx, withToken)
		createProxy(ctx, withoutToken)
		check := func(proxy *praxisv1alpha1.Proxy, status metav1.ConditionStatus, missing string, names ...string) {
			GinkgoHelper()
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), current)).To(Succeed())
				condition := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
				gom.Expect(condition).NotTo(BeNil())
				gom.Expect(condition.Status).To(Equal(status))
				gom.Expect(condition.ObservedGeneration).To(Equal(current.Generation))
				if missing != "" {
					gom.Expect(condition.Reason).To(Equal("UnresolvedRefs"))
					gom.Expect(condition.Message).To(ContainSubstring(missing))
				} else {
					gom.Expect(condition.Reason).To(Equal("ResolvedRefs"))
				}
				gom.Expect(current.Status.PublishedRevision).NotTo(BeEmpty())
				if len(names) == 0 {
					gom.Expect(current.Status.ServiceAccountTokens).To(BeEmpty())
				} else {
					gom.Expect(current.Status.ServiceAccountTokens).To(HaveLen(1))
					token := current.Status.ServiceAccountTokens[0]
					gom.Expect(token.Name).To(Equal("api"))
					gom.Expect(token.ReferenceStatus).To(Equal(praxisv1alpha1.TokenReferenced))
					gom.Expect(token.ReferenceCount).NotTo(BeNil())
					gom.Expect(*token.ReferenceCount).To(Equal(int32(1)))
					gom.Expect(token.ObservedGeneration).To(Equal(current.Generation))
				}
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deployment)).To(Succeed())
				gom.Expect(deployment.Spec.Template.Spec.ServiceAccountName).To(Equal(account.Name))
				var actual []string
				for _, volume := range deployment.Spec.Template.Spec.Volumes {
					if volume.Projected != nil {
						for _, source := range volume.Projected.Sources {
							if source.ServiceAccountToken != nil {
								actual = append(actual, source.ServiceAccountToken.Audience)
								gom.Expect(*source.ServiceAccountToken.ExpirationSeconds).To(Equal(lifetime))
							}
						}
					}
				}
				gom.Expect(actual).To(ConsistOf(names))
				documents := &corev1.ConfigMap{}
				name := policyDocumentMount(gom, deployment)
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: name}, documents)).To(Succeed())
				gom.Expect(documents.Data).To(HaveLen(1))
				for _, doc := range documents.Data {
					gom.Expect(doc).To(ContainSubstring("/var/run/praxis/service-account-tokens/api/token"))
					gom.Expect(doc).NotTo(ContainSubstring("praxis://files"))
				}
			}, proxyReconcileTimeout).Should(Succeed())
		}
		check(withToken, metav1.ConditionTrue, "", audience)
		check(withoutToken, metav1.ConditionFalse, `alias "credential"`)
		Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Policy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), current)).To(Succeed())
			accepted := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
			programmed := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(accepted).NotTo(BeNil())
			gom.Expect(accepted.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(programmed).NotTo(BeNil())
			gom.Expect(programmed.Status).To(Equal(metav1.ConditionTrue))
		}, proxyReconcileTimeout).Should(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &praxisv1alpha1.Policy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), current); err != nil {
				return err
			}
			current.Spec.Files = append(current.Spec.Files, praxisv1alpha1.FileReference{
				Name: "new", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: "new-token"},
			})
			return k8sClient.Update(ctx, current)
		})).To(Succeed())
		check(withToken, metav1.ConditionFalse, `alias "new"`, audience)
		check(withoutToken, metav1.ConditionFalse, `alias "new"`)
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &praxisv1alpha1.Policy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), current); err != nil {
				return err
			}
			current.Spec.Files = current.Spec.Files[:1]
			return k8sClient.Update(ctx, current)
		})).To(Succeed())
		check(withToken, metav1.ConditionTrue, "", audience)
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &praxisv1alpha1.Proxy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(withoutToken), current); err != nil {
				return err
			}
			current.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{
				Name: "api", Audience: &audience, ExpirationSeconds: &lifetime,
			}}
			return k8sClient.Update(ctx, current)
		})).To(Succeed())
		check(withoutToken, metav1.ConditionTrue, "", audience)
		editToken := func(tokens []praxisv1alpha1.ServiceAccountToken) {
			GinkgoHelper()
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current := &praxisv1alpha1.Proxy{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(withToken), current); err != nil {
					return err
				}
				current.Spec.ServiceAccountTokens = tokens
				return k8sClient.Update(ctx, current)
			})).To(Succeed())
		}
		updatedAudience := "receiver-updated"
		editToken([]praxisv1alpha1.ServiceAccountToken{{
			Name: "api", Audience: &updatedAudience, ExpirationSeconds: &lifetime,
		}})
		check(withToken, metav1.ConditionTrue, "", updatedAudience)
		editToken(nil)
		check(withToken, metav1.ConditionFalse, `alias "credential"`)
		editToken([]praxisv1alpha1.ServiceAccountToken{{Name: "api", Audience: &audience, ExpirationSeconds: &lifetime}})
		check(withToken, metav1.ConditionTrue, "", audience)
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &praxisv1alpha1.Policy{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), current); err != nil {
				return err
			}
			current.Spec.Files = nil
			current.Spec.Document = "token: removed\n"
			return k8sClient.Update(ctx, current)
		})).To(Succeed())
		for _, proxy := range []*praxisv1alpha1.Proxy{withToken, withoutToken} {
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), current)).To(Succeed())
				gom.Expect(current.Status.ServiceAccountTokens).To(HaveLen(1))
				token := current.Status.ServiceAccountTokens[0]
				gom.Expect(token.ReferenceStatus).To(Equal(praxisv1alpha1.TokenUnreferenced))
				gom.Expect(token.ReferenceCount).NotTo(BeNil())
				gom.Expect(*token.ReferenceCount).To(BeZero())
				gom.Expect(token.ObservedGeneration).To(Equal(current.Generation))
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deployment)).To(Succeed())
				var found bool
				for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
					if mount.MountPath == "/var/run/praxis/service-account-tokens/api" {
						found = true
					}
				}
				gom.Expect(found).To(BeTrue())
				documents := &corev1.ConfigMap{}
				name := policyDocumentMount(gom, deployment)
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: name}, documents)).To(Succeed())
				gom.Expect(documents.Data).To(HaveLen(1))
				for _, document := range documents.Data {
					gom.Expect(document).To(ContainSubstring("token: removed"))
				}
			}, proxyReconcileTimeout).Should(Succeed())
		}
	})
})
