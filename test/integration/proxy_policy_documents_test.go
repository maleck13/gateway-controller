package integration

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

func documentPolicy() *praxisv1alpha1.Policy {
	return &praxisv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "document-", Namespace: "default"},
		Spec:       praxisv1alpha1.PolicySpec{Document: "engine_settings:\n  dispatch: policy\n"},
	}
}

// policyDocumentMount checks the public mount contract and returns the backing
// ConfigMap name discovered from the Deployment, rather than repeating its hash.
func policyDocumentMount(gom Gomega, deploy *appsv1.Deployment) string {
	for _, mount := range deploy.Spec.Template.Spec.Containers[0].VolumeMounts {
		if mount.MountPath != "/etc/praxis/policies" {
			continue
		}
		gom.Expect(mount.ReadOnly).To(BeTrue())
		gom.Expect(mount.SubPath).To(BeEmpty())
		for _, volume := range deploy.Spec.Template.Spec.Volumes {
			if volume.Name != mount.Name {
				continue
			}
			gom.Expect(volume.ConfigMap).NotTo(BeNil())
			gom.Expect(volume.ConfigMap.Items).To(BeNil(), "policy documents must be whole-mounted")
			return volume.ConfigMap.Name
		}
	}
	gom.Expect(false).To(BeTrue(), "Deployment must mount policy documents")
	return ""
}

func publishedPolicyDocuments(
	ctx context.Context, proxy *praxisv1alpha1.Proxy,
) (*appsv1.Deployment, *corev1.ConfigMap) {
	deploy, documents := &appsv1.Deployment{}, &corev1.ConfigMap{}
	Eventually(func(gom Gomega) {
		gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
		gom.Expect(deploy.Spec.Template.Spec.Containers).NotTo(BeEmpty())
		name := policyDocumentMount(gom, deploy)
		gom.Expect(name).To(HavePrefix(proxy.Name + "-policies-"))
		gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: name}, documents)).To(Succeed())
		gom.Expect(metav1.IsControlledBy(documents, proxy)).To(BeTrue())
		gom.Expect(documents.Labels).To(HaveKeyWithValue(managedByLabel, managedByValue))
	}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	return deploy, documents
}

func reconcilePolicyProxy(ctx context.Context, proxy *praxisv1alpha1.Proxy) error {
	r := &praxis.ProxyReconciler{Client: mgrClient, APIReader: k8sClient, Scheme: mgrClient.Scheme()}
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(proxy)})
	return err
}

// enqueuePolicyFileRecovery changes test-owned metadata so dependency recovery
// runs through the manager's queue, serialised with any pending reconciliation.
func enqueuePolicyFileRecovery(ctx context.Context, proxy *praxisv1alpha1.Proxy, stage string) {
	got := &praxisv1alpha1.Proxy{}
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
	patch := client.MergeFrom(got.DeepCopy())
	if got.Annotations == nil {
		got.Annotations = make(map[string]string)
	}
	got.Annotations["test.praxis.io/file-source-stage"] = stage
	Expect(k8sClient.Patch(ctx, got, patch)).To(Succeed())
}

func expectUnresolvedPolicyFiles(ctx context.Context, proxy *praxisv1alpha1.Proxy, message string) {
	Eventually(func(gom Gomega) {
		got := &praxisv1alpha1.Proxy{}
		gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
		accepted := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
		gom.Expect(accepted).NotTo(BeNil())
		gom.Expect(accepted.Status).To(Equal(metav1.ConditionTrue))
		condition := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
		gom.Expect(condition).NotTo(BeNil())
		gom.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		gom.Expect(condition.Reason).To(Equal("UnresolvedRefs"))
		gom.Expect(condition.Message).To(ContainSubstring(message))
		gom.Expect(condition.ObservedGeneration).To(Equal(got.Generation))
		gom.Expect(apierrors.IsNotFound(k8sClient.Get(
			ctx, client.ObjectKeyFromObject(proxy), &appsv1.Deployment{},
		))).To(BeTrue())
		cms := &corev1.ConfigMapList{}
		gom.Expect(k8sClient.List(ctx, cms, client.InNamespace(proxy.Namespace))).To(Succeed())
		for _, cm := range cms.Items {
			gom.Expect(metav1.IsControlledBy(&cm, proxy)).To(BeFalse(),
				"no owned ConfigMap may be published with unresolved policy files")
			gom.Expect(strings.HasPrefix(cm.Name, proxy.Name+"-config") ||
				strings.HasPrefix(cm.Name, proxy.Name+"-policies")).To(BeFalse(),
				"no generated ConfigMap may be published with unresolved policy files")
		}
	}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
}

var _ = Describe("Policy document publication", func() {
	It("updates documents through the Policy watch and prunes them after rollout", func(ctx context.Context) {
		policy := documentPolicy()
		createPolicy(ctx, policy)
		proxy := proxyReferencingPolicy("document-lifecycle", policy.Name)
		createProxy(ctx, proxy)
		deploy, documents := publishedPolicyDocuments(ctx, proxy)
		key := policy.Namespace + "_" + policy.Name + ".yaml"
		Expect(documents.Data).To(Equal(map[string]string{key: policy.Spec.Document}))
		beforeTemplate := deploy.Spec.Template.DeepCopy()
		beforeUID := documents.UID
		configName, err := configCMName(ctx, proxy)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() error {
			got := &praxisv1alpha1.Policy{}
			if getErr := k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), got); getErr != nil {
				return getErr
			}
			got.Spec.Document = "engine_settings:\n  dispatch: updated\n"
			return k8sClient.Update(ctx, got)
		}).Should(Succeed())
		// No direct reconcile or Proxy edit: only the Policy watch can publish this.
		Eventually(func(gom Gomega) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(documents), documents)).To(Succeed())
			gom.Expect(documents.Data[key]).To(Equal("engine_settings:\n  dispatch: updated\n"))
			gom.Expect(documents.UID).To(Equal(beforeUID))
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			gom.Expect(deploy.Spec.Template).To(Equal(*beforeTemplate))
			gom.Expect(policyDocumentMount(gom, deploy)).To(Equal(documents.Name))
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		dropPolicyReference(ctx, proxy)
		Eventually(func(gom Gomega) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)).To(Succeed())
			for _, mount := range deploy.Spec.Template.Spec.Containers[0].VolumeMounts {
				gom.Expect(mount.MountPath).NotTo(Equal("/etc/praxis/policies"))
			}
			name, getErr := configCMName(ctx, proxy)
			gom.Expect(getErr).NotTo(HaveOccurred())
			gom.Expect(name).NotTo(Equal(configName))
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		// Envtest has no Deployment controller, so the rollout is still pending.
		Consistently(func(gom Gomega) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(documents), &corev1.ConfigMap{})).To(Succeed())
			gom.Expect(k8sClient.Get(ctx,
				client.ObjectKey{Namespace: proxy.Namespace, Name: configName}, &corev1.ConfigMap{},
			)).To(Succeed())
		}).WithTimeout(200 * time.Millisecond).Should(Succeed())
		Eventually(func() error {
			got := &appsv1.Deployment{}
			if getErr := k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got); getErr != nil {
				return getErr
			}
			desired := *got.Spec.Replicas
			got.Status = appsv1.DeploymentStatus{
				ObservedGeneration: got.Generation, Replicas: desired, UpdatedReplicas: desired,
				AvailableReplicas: desired, ReadyReplicas: desired,
			}
			return k8sClient.Status().Update(ctx, got)
		}).Should(Succeed())
		Eventually(func(gom Gomega) {
			gom.Expect(apierrors.IsNotFound(k8sClient.Get(
				ctx, client.ObjectKeyFromObject(documents), &corev1.ConfigMap{},
			))).To(BeTrue())
			gom.Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
				client.ObjectKey{Namespace: proxy.Namespace, Name: configName}, &corev1.ConfigMap{},
			))).To(BeTrue())
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("gates on missing sources and keys, then publishes read-only files", func(ctx context.Context) {
		policy := documentPolicy()
		createPolicy(ctx, policy)
		secretName, configName := policy.Name+"-secret", policy.Name+"-source"
		config := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: policy.Namespace, Name: configName},
			Data:       map[string]string{"settings": "public"},
		}
		Expect(k8sClient.Create(ctx, config)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, config)) })
		key := "token"
		Eventually(func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
				return err
			}
			policy.Spec.Document = "secret: praxis://files/credentials\nsettings: praxis://files/settings\n"
			policy.Spec.Files = []praxisv1alpha1.FileReference{
				{Name: "credentials", SecretRef: &praxisv1alpha1.FileSourceRef{Name: secretName, Key: &key}},
				{Name: "settings", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: configName}},
			}
			return k8sClient.Update(ctx, policy)
		}).Should(Succeed())
		proxy := proxyReferencingPolicy("document-files", policy.Name)
		createProxy(ctx, proxy)
		expectUnresolvedPolicyFiles(ctx, proxy, secretName)
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: policy.Namespace, Name: secretName},
			Data:       map[string][]byte{"other": []byte("private-value")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, secret)) })
		// Sources are polled every 30s rather than watched. A metadata update
		// enqueues recovery without bypassing the manager's serialisation.
		enqueuePolicyFileRecovery(ctx, proxy, "secret-created")
		expectUnresolvedPolicyFiles(ctx, proxy, `lacks key "token"`)
		secret.Data[key] = []byte("private-value")
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		enqueuePolicyFileRecovery(ctx, proxy, "key-added")
		deploy, documents := publishedPolicyDocuments(ctx, proxy)
		documentKey := "main_" + policy.Namespace + "_" + policy.Name + ".yaml"
		root := "/var/run/praxis/filter-chains/main/files/" + policy.Namespace + "/"
		Expect(documents.Data[documentKey]).To(ContainSubstring(root + secretName + "/token"))
		Expect(documents.Data[documentKey]).To(ContainSubstring(root + configName))
		Expect(documents.Data[documentKey]).NotTo(ContainSubstring("private-value"))
		stored := &praxisv1alpha1.Policy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), stored)).To(Succeed())
		Expect(stored.Spec.Document).To(Equal(policy.Spec.Document))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(config), config)).To(Succeed())
		Expect(config.Labels).NotTo(HaveKey(managedByLabel))
		for _, tc := range []struct {
			source, mount string
			secret        bool
		}{{secretName, root + secretName, true}, {configName, root + configName, false}} {
			found := false
			for _, volume := range deploy.Spec.Template.Spec.Volumes {
				if tc.secret {
					if volume.Secret == nil || volume.Secret.SecretName != tc.source {
						continue
					}
					Expect(volume.Secret.Items).To(Equal([]corev1.KeyToPath{{Key: "token", Path: "token"}}))
				} else {
					if volume.ConfigMap == nil || volume.ConfigMap.Name != tc.source {
						continue
					}
					Expect(volume.ConfigMap.Items).To(BeNil())
				}
				for _, mount := range deploy.Spec.Template.Spec.Containers[0].VolumeMounts {
					if mount.Name == volume.Name {
						Expect(mount.ReadOnly).To(BeTrue())
						Expect(mount.MountPath).To(Equal(tc.mount))
						found = true
					}
				}
			}
			Expect(found).To(BeTrue(), fmt.Sprintf("missing read-only mount for %s", tc.source))
		}
	})

	It("rejects cross-namespace files and accepts file-less policies", func(ctx context.Context) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "shared-policies-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, ns)) })
		policy := documentPolicy()
		policy.Namespace = ns.Name
		policy.Spec.Files = []praxisv1alpha1.FileReference{{
			Name: "keys", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "keys"},
		}}
		createPolicy(ctx, policy)
		proxy := proxyReferencingPolicy("cross-namespace-document", policy.Name)
		proxy.Spec.FilterChains[0].Filters[0].Ref.Namespace = ns.Name
		createProxy(ctx, proxy)
		expectUnresolvedPolicyFiles(ctx, proxy, "cross-namespace")
		Eventually(func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
				return err
			}
			policy.Spec.Files = nil
			return k8sClient.Update(ctx, policy)
		}).Should(Succeed())
		_, documents := publishedPolicyDocuments(ctx, proxy)
		Expect(documents.Data).To(HaveKeyWithValue(ns.Name+"_"+policy.Name+".yaml", policy.Spec.Document))
		Eventually(func(gom Gomega) {
			got := &praxisv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			condition := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(condition).NotTo(BeNil())
			gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})
})
