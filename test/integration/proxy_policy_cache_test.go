package integration

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

var _ = Describe("Policy document cache scoping", func() {
	DescribeTable("refuses an existing policies ConfigMap without changing its contents or ownership",
		func(ctx context.Context, foreignOwned bool) {
			policy := documentPolicy()
			createPolicy(ctx, policy)
			// Discover the layout suffix from a published proxy with the same
			// mount layout, without duplicating the controller's hash algorithm.
			probe := proxyReferencingPolicy("policies-layout-probe", policy.Name)
			createProxy(ctx, probe)
			_, published := publishedPolicyDocuments(ctx, probe)
			suffix := strings.TrimPrefix(published.Name, probe.Name+"-policies-")
			Expect(suffix).NotTo(Equal(published.Name))
			proxy := proxyReferencingPolicy("policies-collision", policy.Name)
			proxy.GenerateName = ""
			proxy.Name = policy.Name + "-blocked"
			foreign := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Namespace: proxy.Namespace, Name: proxy.Name + "-policies-" + suffix},
				Data:       map[string]string{"intruder": "untouched"},
			}
			if foreignOwned {
				foreign.Labels = map[string]string{managedByLabel: managedByValue}
				foreign.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(
					policy, praxisv1alpha1.GroupVersion.WithKind(praxisv1alpha1.PolicyKind),
				)}
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, foreign)) })
			before := foreign.DeepCopy()
			createProxy(ctx, proxy)
			waitForCache(ctx, proxy)
			// Let the manager publish the native config first so the direct
			// reconcile cannot race its initial ConfigMap creation.
			Eventually(func(gom Gomega) {
				config := &corev1.ConfigMap{}
				key := client.ObjectKey{Namespace: proxy.Namespace, Name: proxy.Name + "-config-" + suffix}
				gom.Expect(k8sClient.Get(ctx, key, config)).To(Succeed())
				gom.Expect(metav1.IsControlledBy(config, proxy)).To(BeTrue())
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
			err := reconcilePolicyProxy(ctx, proxy)
			Expect(apierrors.IsConflict(err)).To(BeTrue(), "collision must report an ownership conflict: %v", err)
			Expect(err.Error()).To(ContainSubstring("refusing to adopt or overwrite"))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), foreign)).To(Succeed())
			Expect(foreign.Data).To(Equal(before.Data))
			Expect(foreign.OwnerReferences).To(Equal(before.OwnerReferences))
			Expect(foreign.Labels).To(Equal(before.Labels))
			Expect(foreign.UID).To(Equal(before.UID))
			Expect(apierrors.IsNotFound(k8sClient.Get(
				ctx, client.ObjectKeyFromObject(proxy), &appsv1.Deployment{},
			))).To(BeTrue())
			got := &praxisv1alpha1.Proxy{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			Expect(got.Status.PublishedRevision).To(BeEmpty())
		},
		Entry("unowned and unlabeled", false),
		Entry("controlled by another resource", true),
	)

	It("repairs a stripped policies label while preserving unrelated labels and the document", func(ctx context.Context) {
		policy := documentPolicy()
		createPolicy(ctx, policy)
		proxy := proxyReferencingPolicy("policies-label-repair", policy.Name)
		createProxy(ctx, proxy)
		_, documents := publishedPolicyDocuments(ctx, proxy)
		beforeData, beforeUID := documents.DeepCopy().Data, documents.UID
		Eventually(func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(documents), documents); err != nil {
				return err
			}
			delete(documents.Labels, managedByLabel)
			documents.Labels[unrelatedLabel] = unrelatedValue
			return k8sClient.Update(ctx, documents)
		}).Should(Succeed())
		// Leaving the scoped cache delivers a delete event. The resulting
		// reconcile must read the existing object directly and repair it.
		Eventually(func(gom Gomega) {
			got := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(documents), got)).To(Succeed())
			gom.Expect(got.Labels).To(HaveKeyWithValue(managedByLabel, managedByValue))
			gom.Expect(got.Labels).To(HaveKeyWithValue(unrelatedLabel, unrelatedValue))
			gom.Expect(got.UID).To(Equal(beforeUID))
			gom.Expect(got.Data).To(Equal(beforeData))
			gom.Expect(metav1.IsControlledBy(got, proxy)).To(BeTrue())
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})
})
