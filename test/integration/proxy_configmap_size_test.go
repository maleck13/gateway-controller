package integration

import (
	"context"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

var _ = Describe("ConfigMap output size preflight", func() {
	It("rejects oversized policy output and recovers through the Policy watch", func(ctx context.Context) {
		const prefix = "payload: "
		first, second := documentPolicy(), documentPolicy()
		first.Spec.Document = prefix + strings.Repeat("x", corev1.MaxSecretSize/2+1-len(prefix))
		second.Spec.Document = first.Spec.Document
		Expect(len(first.Spec.Document)).To(BeNumerically("<", corev1.MaxSecretSize))
		Expect(len(second.Spec.Document)).To(BeNumerically("<", corev1.MaxSecretSize))
		createPolicy(ctx, first)
		createPolicy(ctx, second)
		proxy := proxyReferencingPolicy("document-size-limit", first.Name)
		entry := policyRefEntry(second.Name)
		entry.Name = "second"
		proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, entry)
		createProxy(ctx, proxy)
		measured := len(first.Spec.Document) + len(second.Spec.Document)
		Expect(measured).To(BeNumerically(">", corev1.MaxSecretSize))

		Eventually(func(gom Gomega) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			condition := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(condition).NotTo(BeNil())
			gom.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(condition.Reason).To(Equal("ConfigMapSizeLimitExceeded"))
			gom.Expect(condition.ObservedGeneration).To(Equal(got.Generation))
			gom.Expect(condition.Message).To(ContainSubstring("policy documents"))
			gom.Expect(condition.Message).To(ContainSubstring(strconv.Itoa(measured) + " bytes"))
			gom.Expect(condition.Message).To(ContainSubstring(strconv.Itoa(corev1.MaxSecretSize) + " bytes"))
			gom.Expect(condition.Message).NotTo(ContainSubstring("xxxxxxxx"))
			for _, conditionType := range []string{
				praxisv1alpha1.ConditionTypeAccepted, praxisv1alpha1.ConditionTypeResolvedRefs,
			} {
				valid := meta.FindStatusCondition(got.Status.Conditions, conditionType)
				gom.Expect(valid).NotTo(BeNil())
				gom.Expect(valid.Status).To(Equal(metav1.ConditionTrue))
			}
			gom.Expect(got.Status.DesiredRevision).NotTo(BeEmpty())
			gom.Expect(got.Status.PublishedRevision).To(BeEmpty())
			for _, child := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}} {
				gom.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), child))).To(BeTrue())
			}
			var configMaps corev1.ConfigMapList
			gom.Expect(k8sClient.List(ctx, &configMaps, client.InNamespace(proxy.Namespace))).To(Succeed())
			for _, configMap := range configMaps.Items {
				gom.Expect(metav1.IsControlledBy(&configMap, proxy)).To(BeFalse(), "preflight must precede ConfigMap writes")
			}
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// Only the Policy changes: its watch must enqueue publication recovery.
		const recovered = "payload: recovered\n"
		Eventually(func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(second), second); err != nil {
				return err
			}
			second.Spec.Document = recovered
			return k8sClient.Update(ctx, second)
		}).Should(Succeed())
		_, documents := publishedPolicyDocuments(ctx, proxy)
		Expect(documents.Data).To(HaveKeyWithValue(first.Namespace+"_"+first.Name+".yaml", first.Spec.Document))
		Expect(documents.Data).To(HaveKeyWithValue(second.Namespace+"_"+second.Name+".yaml", recovered))
		Eventually(func(gom Gomega) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			condition := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			gom.Expect(condition).NotTo(BeNil())
			gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(condition.Reason).To(Equal("ConfigPublished"))
			gom.Expect(got.Status.PublishedRevision).NotTo(BeEmpty())
			gom.Expect(got.Status.PublishedRevision).To(Equal(got.Status.DesiredRevision))
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})
})
