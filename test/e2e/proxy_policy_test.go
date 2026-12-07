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

// policyResponseBody is the body the chain's terminal static_response filter
// returns, used to prove a request traverses the policy chain and the pod
// serves traffic.
const policyResponseBody = "guarded"

// filterChainsRoot is where the controller projects per-chain file references
// (a Policy's spec.files included): <root>/<chain>/files/<namespace>/<source>.
// It duplicates the controller's internal constant because the e2e suite is a
// separate package.
const filterChainsRoot = "/var/run/praxis/filter-chains"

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
				Spec:       praxisv1alpha1.PolicySpec{Document: "engine_settings:\n  dispatch: policy\n"},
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
						Filters: []praxisv1alpha1.FilterEntry{
							{
								Name: "guard",
								Ref: &praxisv1alpha1.FilterReference{
									Group: praxisv1alpha1.Group,
									Kind:  praxisv1alpha1.PolicyKind,
									Name:  "guard",
								},
							},
							// Terminal filter so a request through the policy
							// chain produces a response, proving the pod booted
							// the mounted policy document and serves traffic.
							{Name: "response", InlineFilter: staticResponse(policyResponseBody)},
						},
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
				// The policies ConfigMap carries the mount-layout key suffix
				// (policiesConfigMapName): a Proxy that mounts any policy
				// document always keys the name, so resolve it from the volume
				// rather than assuming the unkeyed "<proxy>-policies".
				gom.Expect(vol.ConfigMap.Name).To(HavePrefix("policy-policies-"))
				gom.Expect(vol.ConfigMap.Items).To(BeNil(), "the policies ConfigMap must be whole-mounted")

				// The per-proxy policies ConfigMap carries the document under
				// the flat key the filter's config_path resolves to.
				policies := &corev1.ConfigMap{}
				policiesKey := client.ObjectKey{Namespace: namespace.Name, Name: vol.ConfigMap.Name}
				gom.Expect(k8sClient.Get(ctx, policiesKey, policies)).To(Succeed())
				gom.Expect(policies.Data).To(HaveKeyWithValue(documentKey, ContainSubstring("dispatch: policy")))

				// The published config points the policy filter at the mounted
				// document path.
				configName := configVolumeConfigMapName(deployment)
				gom.Expect(configName).NotTo(BeEmpty())
				config := &corev1.ConfigMap{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace.Name, Name: configName}, config)).To(Succeed())
				gom.Expect(config.Data["config.yaml"]).To(ContainSubstring(wantPath))

				// The running pod booted the mounted policy document and serves
				// traffic: a request through the policy chain reaches the
				// terminal filter, and the pod stayed up (no container restarts).
				body, err := proxyServiceBody(ctx, key, proxyInitialPort)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(body).To(Equal(policyResponseBody))

				restarts, err := proxyPodRestarts(ctx, namespace.Name)
				gom.Expect(err).NotTo(HaveOccurred())
				for uid, containers := range restarts {
					for name, count := range containers {
						gom.Expect(count).To(BeZero(), "container %q in pod %s restarted", name, uid)
					}
				}
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		})

	It("resolves a Policy's spec.files in the published document and mounts the source",
		SpecTimeout(10*time.Minute), func(ctx context.Context) {
			// Pending Praxis Policy Engine support. Booting this spec needs a
			// registered policy-document plugin whose config can carry the
			// praxis://files reference (e.g. audit/logger or an api-key
			// provider); the pinned PPE image registers none, so a
			// file-referencing document fails config load ("no factory
			// registered for plugin kind"). The controller-side contract this
			// spec asserts — URI rewrite, per-chain document keying, and source
			// projection/mount — is covered by the unit and integration tests;
			// un-skip once PPE ships a suitable plugin.
			Skip("pending Praxis Policy Engine support for a policy-document plugin that accepts a file reference")

			image := os.Getenv("PRAXIS_E2E_IMAGE")
			Expect(image).NotTo(BeEmpty(), "set PRAXIS_E2E_IMAGE to a verified Praxis runtime image available to the cluster")

			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-policy-files-e2e-"}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					dumpProxyDiagnostics(ctx, namespace.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
			})

			// The file source the Policy document references through
			// praxis://files/keys, resolved in the Policy's (same) namespace.
			source := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "api-keys", Namespace: namespace.Name},
				Data:       map[string]string{"api-keys.json": "{}"},
			}
			Expect(k8sClient.Create(ctx, source)).To(Succeed())

			// The document rides the praxis://files/keys reference in the audit
			// logger's config.source — a free-form label string the runtime
			// accepts (destination is stderr, so nothing on disk is opened).
			// rewriteFileURIs rewrites any string equal to a praxis://files URI
			// regardless of field name, so this exercises controller-side
			// resolution, projection, and mounting without asserting the runtime
			// consumes the file. The rest of the document is lifted from a
			// verified Praxis policy example.
			policy := &praxisv1alpha1.Policy{
				ObjectMeta: metav1.ObjectMeta{Name: "guard", Namespace: namespace.Name},
				Spec: praxisv1alpha1.PolicySpec{
					Document: `engine_settings:
  dispatch: policy
plugins:
  - name: audit-log
    kind: audit/logger
    hooks:
      - cmf.tool_pre_invoke
    mode: sequential
    on_error: ignore
    capabilities:
      - read_subject
      - read_client
      - read_meta
      - read_delegated_tokens
    config:
      destination: stderr
      source: praxis://files/keys
`,
					Files: []praxisv1alpha1.FileReference{{
						Name:         "keys",
						ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys"},
					}},
				},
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

			// The chain-scoped mount path the document's file URI resolves to.
			sourceMount := fmt.Sprintf("%s/main/files/%s/api-keys", filterChainsRoot, namespace.Name)
			// A file-referencing policy's document is published per consuming
			// chain, so the key carries the chain name ("main") as well.
			documentKey := fmt.Sprintf("main_%s_%s.yaml", namespace.Name, "guard")

			By("waiting for a running Proxy whose policy document resolves and mounts its file source")
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)

				updated := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
				resolved := meta.FindStatusCondition(updated.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
				gom.Expect(resolved).NotTo(BeNil())
				gom.Expect(resolved.Status).To(Equal(metav1.ConditionTrue))

				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())

				// A file-referencing policy's documents ConfigMap is layout-keyed,
				// so read its name from the policy volume the Deployment mounts.
				var policyVol *corev1.Volume
				for i := range deployment.Spec.Template.Spec.Volumes {
					v := &deployment.Spec.Template.Spec.Volumes[i]
					if v.Name == "policies" {
						policyVol = v
					}
				}
				gom.Expect(policyVol).NotTo(BeNil(), "expected a policies volume projecting from a ConfigMap")
				gom.Expect(policyVol.ConfigMap).NotTo(BeNil())

				// The published document points the policy at the mounted file.
				policies := &corev1.ConfigMap{}
				policiesKey := client.ObjectKey{Namespace: namespace.Name, Name: policyVol.ConfigMap.Name}
				gom.Expect(k8sClient.Get(ctx, policiesKey, policies)).To(Succeed())
				gom.Expect(policies.Data).To(HaveKey(documentKey))
				gom.Expect(policies.Data[documentKey]).To(ContainSubstring(sourceMount))
				gom.Expect(policies.Data[documentKey]).NotTo(ContainSubstring("praxis://files"))

				// The file source is mounted read-only where the document points.
				var mount *corev1.VolumeMount
				for i := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
					m := &deployment.Spec.Template.Spec.Containers[0].VolumeMounts[i]
					if m.MountPath == sourceMount {
						mount = m
					}
				}
				gom.Expect(mount).NotTo(BeNil(), "expected the policy file source mounted at %q", sourceMount)
				gom.Expect(mount.ReadOnly).To(BeTrue())
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		})
})
