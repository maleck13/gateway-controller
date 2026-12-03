package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
			image := os.Getenv("PRAXIS_E2E_IMAGE")
			Expect(image).NotTo(BeEmpty(), "set PRAXIS_E2E_IMAGE to a verified Praxis runtime image available to the cluster")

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
})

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
