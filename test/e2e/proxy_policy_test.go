package e2e

import (
	"context"
	"fmt"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// policyMountDir is where the controller whole-mounts the per-proxy policy
// documents ConfigMap; the rendered policy filter reads its config_path from
// a flat "<namespace>_<name>.yaml" file beneath it. It duplicates the
// controller's internal constant because the e2e suite is a separate package.
const policyMountDir = "/etc/praxis/policies"

var _ = Describe("Proxy policy documents", func() {
	It("publishes a referenced Policy's document and mounts it where the filter reads it",
		SpecTimeout(10*time.Minute), func(ctx context.Context) {
			image := os.Getenv("PRAXIS_E2E_IMAGE")
			Expect(image).NotTo(BeEmpty(), "set PRAXIS_E2E_IMAGE to a verified Praxis runtime image available to the cluster")

			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-policy-e2e-"}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					dumpProxyDiagnostics(ctx, namespace.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
			})

			policy := &praxisv1alpha1.Policy{
				ObjectMeta: metav1.ObjectMeta{Name: "guard", Namespace: namespace.Name},
				Spec:       praxisv1alpha1.PolicySpec{Document: "engine_settings:\n  log_level: info\n"},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())

			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: namespace.Name},
				Spec: praxisv1alpha1.ProxySpec{
					Image: image, Replicas: new(int32(1)),
					Listeners: []praxisv1alpha1.Listener{{
						Name: "http", Port: proxyInitialPort, FilterChains: []string{"main"},
					}},
					FilterChains: []praxisv1alpha1.ProxyFilterChain{{
						Name: "main",
						Filters: []praxisv1alpha1.FilterEntry{{
							Name: "guard",
							Ref: &praxisv1alpha1.FilterReference{
								Group: praxisv1alpha1.Group,
								Kind:  praxisv1alpha1.PolicyKind,
								Name:  "guard",
							},
						}},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
			key := client.ObjectKeyFromObject(proxy)

			documentKey := fmt.Sprintf("%s_%s.yaml", namespace.Name, "guard")
			wantPath := policyMountDir + "/" + documentKey

			By("waiting for a running Proxy whose policy document is published and mounted")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)

				proxy := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, proxy)).To(Succeed())
				resolved := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
				gom.Expect(resolved).NotTo(BeNil())
				gom.Expect(resolved.Status).To(Equal(metav1.ConditionTrue))

				// The per-proxy policies ConfigMap carries the document under
				// the flat key the filter's config_path resolves to.
				policies := &corev1.ConfigMap{}
				policiesKey := client.ObjectKey{Namespace: namespace.Name, Name: "policy-policies"}
				gom.Expect(k8sClient.Get(ctx, policiesKey, policies)).To(Succeed())
				gom.Expect(policies.Data).To(HaveKey(documentKey))

				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())

				// The policies ConfigMap is whole-mounted read-only at the
				// policy mount directory (no Items), so the config_path file
				// exists in the pod.
				var mount *corev1.VolumeMount
				for i := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
					m := &deployment.Spec.Template.Spec.Containers[0].VolumeMounts[i]
					if m.MountPath == policyMountDir {
						mount = m
					}
				}
				gom.Expect(mount).NotTo(BeNil(), "expected a volume mounted at %q", policyMountDir)
				gom.Expect(mount.ReadOnly).To(BeTrue())

				var vol *corev1.Volume
				for i := range deployment.Spec.Template.Spec.Volumes {
					v := &deployment.Spec.Template.Spec.Volumes[i]
					if v.Name == mount.Name {
						vol = v
					}
				}
				gom.Expect(vol).NotTo(BeNil())
				gom.Expect(vol.ConfigMap).NotTo(BeNil(), "policy documents must project from a ConfigMap")
				gom.Expect(vol.ConfigMap.Name).To(Equal("policy-policies"))
				gom.Expect(vol.ConfigMap.Items).To(BeNil(), "the policies ConfigMap must be whole-mounted")

				// The published config points the policy filter at the mounted
				// document path.
				configName := configVolumeConfigMapName(deployment)
				gom.Expect(configName).NotTo(BeEmpty())
				config := &corev1.ConfigMap{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace.Name, Name: configName}, config)).To(Succeed())
				gom.Expect(config.Data["config.yaml"]).To(ContainSubstring(wantPath))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		})
})
