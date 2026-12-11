package e2e

import (
	"context"
	"encoding/json"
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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// inlineFilterWithFileRef builds a static_response filter whose config carries
// a praxis://files reference the controller must rewrite, plus the matching
// files declaration. The reference rides in the response body — a valid
// static_response field (the runtime rejects unknown keys) — because
// rewriteFileURIs replaces any string value equal to a praxis://files URI
// regardless of field name. The test exercises controller-side resolution,
// projection, and mounting; it does not assert the runtime consumes the file.
func inlineFilterWithFileRef(uri string) *praxisv1alpha1.InlineFilter {
	key := "token"
	config, err := json.Marshal(map[string]any{
		"status": 200,
		"body":   uri,
	})
	Expect(err).NotTo(HaveOccurred())
	return &praxisv1alpha1.InlineFilter{
		Type:   "static_response",
		Config: &runtime.RawExtension{Raw: config},
		Files: []praxisv1alpha1.FileReference{{
			Name:      "creds",
			SecretRef: &praxisv1alpha1.FileSourceRef{Name: "api-creds", Key: &key},
		}},
	}
}

var _ = Describe("Proxy file references", func() {
	It("projects a same-namespace Secret and rewrites the reference to its mounted path",
		SpecTimeout(10*time.Minute), func(ctx context.Context) {
			image := praxisImage()

			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-files-e2e-"}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					dumpProxyDiagnostics(ctx, namespace.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
			})

			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "api-creds", Namespace: namespace.Name},
				Data:       map[string][]byte{"token": []byte("s3cr3t")},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())

			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "files", Namespace: namespace.Name},
				Spec: praxisv1alpha1.ProxySpec{
					Image: image, Replicas: new(int32(1)),
					Listeners: []praxisv1alpha1.Listener{{
						Name: "http", Port: proxyInitialPort, FilterChains: []string{"main"},
					}},
					FilterChains: []praxisv1alpha1.ProxyFilterChain{{
						Name: "main",
						Filters: []praxisv1alpha1.FilterEntry{{
							Name:         "response",
							InlineFilter: inlineFilterWithFileRef("praxis://files/creds"),
						}},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
			key := client.ObjectKeyFromObject(proxy)

			wantPath := fmt.Sprintf("/var/run/praxis/filter-chains/main/files/%s/api-creds", namespace.Name)
			wantFile := wantPath + "/token"

			By("waiting for a running Proxy that resolved and mounted the file reference")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)

				proxy := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, proxy)).To(Succeed())
				resolved := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
				gom.Expect(resolved).NotTo(BeNil())
				gom.Expect(resolved.Status).To(Equal(metav1.ConditionTrue))

				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())

				// The declared file projects as a read-only volume, mounted
				// at the per-chain source directory, selecting only the key.
				var mount *corev1.VolumeMount
				for i := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
					m := &deployment.Spec.Template.Spec.Containers[0].VolumeMounts[i]
					if m.MountPath == wantPath {
						mount = m
					}
				}
				gom.Expect(mount).NotTo(BeNil(), "expected a volume mounted at %q", wantPath)
				gom.Expect(mount.ReadOnly).To(BeTrue())

				var vol *corev1.Volume
				for i := range deployment.Spec.Template.Spec.Volumes {
					v := &deployment.Spec.Template.Spec.Volumes[i]
					if v.Name == mount.Name {
						vol = v
					}
				}
				gom.Expect(vol).NotTo(BeNil())
				gom.Expect(vol.Secret).NotTo(BeNil(), "keyed reference must project the Secret source")
				gom.Expect(vol.Secret.SecretName).To(Equal("api-creds"))
				gom.Expect(vol.Secret.Items).To(ConsistOf(corev1.KeyToPath{Key: "token", Path: "token"}))

				// The published config carries the resolved path, never the
				// praxis:// URI.
				configName := configVolumeConfigMapName(deployment)
				gom.Expect(configName).NotTo(BeEmpty())
				config := &corev1.ConfigMap{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace.Name, Name: configName}, config)).To(Succeed())
				gom.Expect(config.Data["config.yaml"]).To(ContainSubstring(wantFile))
				gom.Expect(config.Data["config.yaml"]).NotTo(ContainSubstring("praxis://files/creds"))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		})

	It("rolls the Proxy only when the file mount layout changes, not on content edits",
		SpecTimeout(12*time.Minute), func(ctx context.Context) {
			image := praxisImage()

			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-files-lifecycle-e2e-"}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					dumpProxyDiagnostics(ctx, namespace.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
			})

			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "api-creds", Namespace: namespace.Name},
				Data:       map[string][]byte{"token": []byte("s3cr3t")},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())

			tokenKey := "token"
			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "files", Namespace: namespace.Name},
				Spec: praxisv1alpha1.ProxySpec{
					Image: image, Replicas: new(int32(1)),
					Listeners: []praxisv1alpha1.Listener{{
						Name: "http", Port: proxyInitialPort, FilterChains: []string{"main"},
					}},
					FilterChains: []praxisv1alpha1.ProxyFilterChain{{
						Name: "main",
						Filters: []praxisv1alpha1.FilterEntry{{
							Name: "response",
							InlineFilter: &praxisv1alpha1.InlineFilter{
								Type:   "static_response",
								Config: staticResponseFileConfig(200, "praxis://files/creds"),
								Files: []praxisv1alpha1.FileReference{{
									Name:      "creds",
									SecretRef: &praxisv1alpha1.FileSourceRef{Name: "api-creds", Key: &tokenKey},
								}},
							},
						}},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
			objKey := client.ObjectKeyFromObject(proxy)

			sourceDir := fmt.Sprintf("/var/run/praxis/filter-chains/main/files/%s/api-creds", namespace.Name)
			keyedFile := sourceDir + "/token"

			var baselineConfigName string
			var baselinePods map[types.UID]map[string]int32
			By("waiting for the created Proxy to resolve and mount the keyed reference")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, objKey)
				updated := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, objKey, updated)).To(Succeed())
				resolved := meta.FindStatusCondition(updated.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
				gom.Expect(resolved).NotTo(BeNil())
				gom.Expect(resolved.Status).To(Equal(metav1.ConditionTrue))

				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, objKey, deployment)).To(Succeed())
				baselineConfigName = configVolumeConfigMapName(deployment)
				gom.Expect(baselineConfigName).NotTo(BeEmpty())

				config := &corev1.ConfigMap{}
				cmKey := client.ObjectKey{Namespace: namespace.Name, Name: baselineConfigName}
				gom.Expect(k8sClient.Get(ctx, cmKey, config)).To(Succeed())
				gom.Expect(config.Data["config.yaml"]).To(ContainSubstring(keyedFile))

				var err error
				baselinePods, err = proxyPodRestarts(ctx, namespace.Name)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(baselinePods).To(HaveLen(1))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("rotating the Secret content and editing a non-mount filter field")
			current := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace.Name, Name: "api-creds"}, current)).To(Succeed())
			current.Data["token"] = []byte("r0tated")
			Expect(k8sClient.Update(ctx, current)).To(Succeed())
			updateProxy(ctx, objKey, func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains[0].Filters[0].InlineFilter.Config = staticResponseFileConfig(418, "praxis://files/creds")
			})

			By("observing the controller republish in place without changing the mount layout")
			Eventually(func(gom Gomega, ctx context.Context) {
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, objKey, deployment)).To(Succeed())
				gom.Expect(configVolumeConfigMapName(deployment)).To(Equal(baselineConfigName))
				config := &corev1.ConfigMap{}
				cmKey := client.ObjectKey{Namespace: namespace.Name, Name: baselineConfigName}
				gom.Expect(k8sClient.Get(ctx, cmKey, config)).To(Succeed())
				gom.Expect(config.Data["config.yaml"]).To(ContainSubstring("418"))
			}).WithContext(ctx).WithTimeout(proxyReloadTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("confirming no rollout or container restart followed the content edits")
			Consistently(func(gom Gomega, ctx context.Context) {
				pods, err := proxyPodRestarts(ctx, namespace.Name)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(pods).To(Equal(baselinePods),
					"content edits must preserve pod UIDs and container restart counts")
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, objKey, deployment)).To(Succeed())
				gom.Expect(configVolumeConfigMapName(deployment)).To(Equal(baselineConfigName))
			}).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(proxyPollInterval).Should(Succeed())

			By("switching the reference from a single key to the whole source (a mount-layout change)")
			updateProxy(ctx, objKey, func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains[0].Filters[0].InlineFilter.Files[0].SecretRef.Key = nil
			})

			By("waiting for a rollout onto a new revision that mounts the whole source")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, objKey)
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, objKey, deployment)).To(Succeed())

				newConfigName := configVolumeConfigMapName(deployment)
				gom.Expect(newConfigName).NotTo(BeEmpty())
				gom.Expect(newConfigName).NotTo(Equal(baselineConfigName),
					"a mount-layout change must roll onto a new config revision")

				// The source still mounts at the same chain path, now as the
				// whole source: the rewritten reference resolves to the
				// directory, not the single-key file.
				var mount *corev1.VolumeMount
				for i := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
					m := &deployment.Spec.Template.Spec.Containers[0].VolumeMounts[i]
					if m.MountPath == sourceDir {
						mount = m
					}
				}
				gom.Expect(mount).NotTo(BeNil(), "expected the source mounted at %q", sourceDir)

				var vol *corev1.Volume
				for i := range deployment.Spec.Template.Spec.Volumes {
					v := &deployment.Spec.Template.Spec.Volumes[i]
					if v.Name == mount.Name {
						vol = v
					}
				}
				gom.Expect(vol).NotTo(BeNil())
				gom.Expect(vol.Secret).NotTo(BeNil())
				gom.Expect(vol.Secret.Items).To(BeNil(), "whole-source projection must not select individual keys")

				config := &corev1.ConfigMap{}
				cmKey := client.ObjectKey{Namespace: namespace.Name, Name: newConfigName}
				gom.Expect(k8sClient.Get(ctx, cmKey, config)).To(Succeed())
				gom.Expect(config.Data["config.yaml"]).To(ContainSubstring(sourceDir))
				gom.Expect(config.Data["config.yaml"]).NotTo(ContainSubstring(keyedFile))

				// The baseline pod was replaced: the surviving pod is a fresh one.
				pods, err := proxyPodRestarts(ctx, namespace.Name)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(pods).To(HaveLen(1))
				for uid := range pods {
					gom.Expect(baselinePods).NotTo(HaveKey(uid), "expected a rolled pod, found a surviving baseline pod")
				}
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("deleting the source and observing unresolved references without editing the Proxy")
			sourceKey := client.ObjectKey{Namespace: namespace.Name, Name: "api-creds"}
			beforeDelete := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, sourceKey, beforeDelete)).To(Succeed())
			Expect(beforeDelete.OwnerReferences).To(BeEmpty())
			Expect(beforeDelete.Data).To(Equal(map[string][]byte{"token": []byte("r0tated")}))
			currentProxy := &praxisv1alpha1.Proxy{}
			Expect(k8sClient.Get(ctx, objKey, currentProxy)).To(Succeed())
			generation := currentProxy.Generation
			published := currentProxy.Status.PublishedRevision
			Expect(k8sClient.Delete(ctx, beforeDelete)).To(Succeed())
			Eventually(func(gom Gomega, ctx context.Context) {
				got := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, objKey, got)).To(Succeed())
				gom.Expect(got.Generation).To(Equal(generation))
				condition := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
				gom.Expect(condition).NotTo(BeNil())
				gom.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				gom.Expect(condition.Reason).To(Equal("UnresolvedRefs"))
				gom.Expect(condition.ObservedGeneration).To(Equal(generation))
				gom.Expect(got.Status.PublishedRevision).To(Equal(published))
			}).WithContext(ctx).WithTimeout(25 * time.Second).WithPolling(proxyPollInterval).Should(Succeed())

			By("recreating the source and observing recovery without editing the Proxy")
			replacement := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: sourceKey.Name, Namespace: sourceKey.Namespace},
				Data:       map[string][]byte{"token": []byte("r0tated")},
			}
			Expect(k8sClient.Create(ctx, replacement)).To(Succeed())
			Expect(replacement.UID).NotTo(Equal(beforeDelete.UID))
			Eventually(func(gom Gomega, ctx context.Context) {
				got := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, objKey, got)).To(Succeed())
				gom.Expect(got.Generation).To(Equal(generation))
				condition := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
				gom.Expect(condition).NotTo(BeNil())
				gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
				gom.Expect(condition.Reason).To(Equal("ResolvedRefs"))
				gom.Expect(condition.ObservedGeneration).To(Equal(generation))
				source := &corev1.Secret{}
				gom.Expect(k8sClient.Get(ctx, sourceKey, source)).To(Succeed())
				gom.Expect(source.UID).To(Equal(replacement.UID))
				gom.Expect(source.OwnerReferences).To(BeEmpty())
				gom.Expect(source.Data).To(Equal(replacement.Data))
			}).WithContext(ctx).WithTimeout(25 * time.Second).WithPolling(proxyPollInterval).Should(Succeed())

			By("removing the inline reference and its use")
			deployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, objKey, deployment)).To(Succeed())
			previousConfig := configVolumeConfigMapName(deployment)
			previousPods, err := proxyPodRestarts(ctx, namespace.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(previousPods).To(HaveLen(1))
			updateProxy(ctx, objKey, func(spec *praxisv1alpha1.ProxySpec) {
				filter := spec.FilterChains[0].Filters[0].InlineFilter
				filter.Files = nil
				filter.Config = staticResponseFileConfig(200, "removed")
			})
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, objKey)
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, objKey, deployment)).To(Succeed())
				newConfig := configVolumeConfigMapName(deployment)
				gom.Expect(newConfig).NotTo(BeEmpty())
				gom.Expect(newConfig).NotTo(Equal(previousConfig))
				for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
					gom.Expect(mount.MountPath).NotTo(Equal(sourceDir))
				}
				pods, err := proxyPodRestarts(ctx, namespace.Name)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(pods).To(HaveLen(1))
				for uid := range pods {
					gom.Expect(previousPods).NotTo(HaveKey(uid))
				}
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace.Name, Name: previousConfig}, &corev1.ConfigMap{})
				gom.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "old config: %v", err)
				source := &corev1.Secret{}
				gom.Expect(k8sClient.Get(ctx, sourceKey, source)).To(Succeed())
				gom.Expect(source.UID).To(Equal(replacement.UID))
				gom.Expect(source.OwnerReferences).To(BeEmpty())
				gom.Expect(source.Data).To(Equal(replacement.Data))
				body, err := proxyServiceBody(ctx, objKey, proxyInitialPort)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(body).To(Equal("removed"))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		})
})

// staticResponseFileConfig builds a static_response filter config carrying a
// praxis://files URI in the response body. The URI is a valid string value the
// controller rewrites to the mounted path; the status lets a test observe an
// in-place configuration edit.
func staticResponseFileConfig(status int, uri string) *runtime.RawExtension {
	GinkgoHelper()
	raw, err := json.Marshal(map[string]any{"status": status, "body": uri})
	Expect(err).NotTo(HaveOccurred())
	return &runtime.RawExtension{Raw: raw}
}

// configVolumeConfigMapName returns the ConfigMap name the Deployment's config
// volume references. The name is mount-layout-keyed when file references exist,
// so it is read from the pod template rather than derived from the proxy name.
func configVolumeConfigMapName(deployment *appsv1.Deployment) string {
	for _, vol := range deployment.Spec.Template.Spec.Volumes {
		if vol.ConfigMap != nil && strings.HasPrefix(vol.ConfigMap.Name, deployment.Name+"-config") {
			return vol.ConfigMap.Name
		}
	}
	return ""
}
