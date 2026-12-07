package e2e

import (
	"context"
	"os"
	"time"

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

// deletionTimeout bounds the post-delete waits; publishTimeout bounds
// the wait before it, since publication precedes any rollout.
const (
	deletionTimeout = 2 * time.Minute
	deletionPoll    = 2 * time.Second
	publishTimeout  = 2 * time.Minute
	deletionPort    = int32(18080)
)

var _ = Describe("Proxy deletion", func() {
	It("prunes policy tracking and garbage-collects owned children", SpecTimeout(5*time.Minute),
		func(ctx context.Context) {
			// Publication precedes any rollout, so the runtime never
			// has to start for this story; the pinned image is used
			// when the suite provides one, any image serves alone.
			image := os.Getenv("PRAXIS_E2E_IMAGE")
			if image == "" {
				image = "ghcr.io/praxis-proxy/praxis:latest"
			}

			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-deletion-"}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					dumpProxyDiagnostics(ctx, namespace.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
			})

			policy := &praxisv1alpha1.Policy{
				ObjectMeta: metav1.ObjectMeta{Name: "tracked", Namespace: namespace.Name},
				Spec: praxisv1alpha1.PolicySpec{
					Document: "engine_settings:\n  dispatch: policy\n",
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())

			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "gateway", Namespace: namespace.Name},
				Spec: praxisv1alpha1.ProxySpec{
					Image: image,
					Listeners: []praxisv1alpha1.Listener{{
						Name: "http", Port: deletionPort, FilterChains: []string{"main"},
					}},
					FilterChains: []praxisv1alpha1.ProxyFilterChain{{
						Name: "main",
						Filters: []praxisv1alpha1.FilterEntry{
							{
								Name: "policy",
								Ref: &praxisv1alpha1.FilterReference{
									Group: praxisv1alpha1.Group,
									Kind:  praxisv1alpha1.PolicyKind,
									Name:  policy.Name,
								},
							},
							{Name: "response", InlineFilter: staticResponse(policyResponseBody)},
						},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
			key := client.ObjectKeyFromObject(proxy)

			// Pin both mounted ConfigMap names before deletion so the GC check
			// below verifies these exact objects were collected.
			var configName, policiesName string
			Eventually(func(gom Gomega, ctx context.Context) {
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				configName = configVolumeConfigMapName(deployment)
				gom.Expect(configName).NotTo(BeEmpty())
				gom.Expect(deployment.Spec.Template.Spec.Containers).NotTo(BeEmpty())
				policiesName = ""
				for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
					if mount.MountPath != policyMountDir {
						continue
					}
					for _, volume := range deployment.Spec.Template.Spec.Volumes {
						if volume.Name == mount.Name && volume.ConfigMap != nil {
							policiesName = volume.ConfigMap.Name
						}
					}
				}
				gom.Expect(policiesName).NotTo(BeEmpty())
				gom.Expect(policiesName).NotTo(Equal(configName))
			}).WithContext(ctx).WithTimeout(publishTimeout).WithPolling(deletionPoll).Should(Succeed())

			children := []struct {
				kind string
				obj  client.Object
				key  client.ObjectKey
			}{
				{"config ConfigMap", &corev1.ConfigMap{}, client.ObjectKey{Namespace: key.Namespace, Name: configName}},
				{"policies ConfigMap", &corev1.ConfigMap{}, client.ObjectKey{Namespace: key.Namespace, Name: policiesName}},
				{"Deployment", &appsv1.Deployment{}, key},
				{"Service", &corev1.Service{}, key},
			}

			By("waiting for the policy to record the proxy and the owned children to exist")
			Eventually(func(gom Gomega, ctx context.Context) {
				gotPolicy := &praxisv1alpha1.Policy{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), gotPolicy)).To(Succeed())
				gom.Expect(gotPolicy.Status.ProgrammedBy).To(ConsistOf(key.String()))
				cond := meta.FindStatusCondition(gotPolicy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
				gom.Expect(cond).NotTo(BeNil())
				gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				gom.Expect(cond.Reason).To(Equal("Rendered"))

				gotProxy := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, gotProxy)).To(Succeed())
				for _, child := range children {
					gom.Expect(k8sClient.Get(ctx, child.key, child.obj)).To(Succeed())
					gom.Expect(metav1.IsControlledBy(child.obj, gotProxy)).To(BeTrue(),
						"%s must be controlled by the Proxy for the garbage collector to collect it", child.kind)
				}
			}).WithContext(ctx).WithTimeout(publishTimeout).WithPolling(deletionPoll).Should(Succeed())

			By("deleting the proxy")
			Expect(k8sClient.Delete(ctx, proxy)).To(Succeed())

			By("waiting for the owned children to be garbage-collected")
			// envtest runs no kube-controller-manager, so only this
			// suite can prove the children are collected.
			Eventually(func(gom Gomega, ctx context.Context) {
				for _, child := range children {
					err := k8sClient.Get(ctx, child.key, child.obj)
					gom.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
						"%s should be garbage-collected with its owner, get returned %v", child.kind, err)
				}
			}).WithContext(ctx).WithTimeout(deletionTimeout).WithPolling(deletionPoll).Should(Succeed())

			By("waiting for the policy to prune the tracking entry")
			// Only the policy reconcile mapped from the delete event
			// can prune the entry.
			Eventually(func(gom Gomega, ctx context.Context) {
				gotPolicy := &praxisv1alpha1.Policy{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), gotPolicy)).To(Succeed())
				gom.Expect(gotPolicy.Status.ProgrammedBy).To(BeEmpty())
				cond := meta.FindStatusCondition(gotPolicy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
				gom.Expect(cond).NotTo(BeNil())
				gom.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				gom.Expect(cond.Reason).To(Equal("NotRendered"))
				gom.Expect(gotPolicy.Status.UsedBy).To(BeEmpty())
			}).WithContext(ctx).WithTimeout(deletionTimeout).WithPolling(deletionPoll).Should(Succeed())
		})
})
