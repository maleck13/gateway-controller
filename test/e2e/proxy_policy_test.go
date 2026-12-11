package e2e

import (
	"bytes"
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"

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
			image := praxisImage()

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

	It("uses a Policy file and removes its projection after a rollout",
		SpecTimeout(10*time.Minute), func(ctx context.Context) {
			image := praxisImage()

			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-policy-files-e2e-"}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					dumpProxyDiagnostics(ctx, namespace.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
			})

			const allow = "data:\n  demo:\n    allow_requests: true\n"
			const deny = "data:\n  demo:\n    allow_requests: false\n"
			source := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "api-keys", Namespace: namespace.Name},
				Data:       map[string]string{"settings.yaml": allow},
			}
			Expect(k8sClient.Create(ctx, source)).To(Succeed())

			keyName := "settings.yaml"
			const document = `engine_settings:
  dispatch: policy
global:
  attribute_files:
    - "praxis://files/keys"
  authorization:
    pre_invocation:
      - "require(data.demo.allow_requests == true)"
`
			policy := &praxisv1alpha1.Policy{
				ObjectMeta: metav1.ObjectMeta{Name: "guard", Namespace: namespace.Name},
				Spec: praxisv1alpha1.PolicySpec{
					Document: document,
					Files: []praxisv1alpha1.FileReference{{
						Name:         "keys",
						ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys", Key: &keyName},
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
						}, {Name: "response", InlineFilter: staticResponse(policyResponseBody)}},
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
			var oldConfig, oldPolicies string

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
				oldConfig = configVolumeConfigMapName(deployment)
				oldPolicies = policyVol.ConfigMap.Name
				gom.Expect(oldConfig).NotTo(BeEmpty())

				// The published document points the policy at the mounted file.
				policies := &corev1.ConfigMap{}
				policiesKey := client.ObjectKey{Namespace: namespace.Name, Name: policyVol.ConfigMap.Name}
				gom.Expect(k8sClient.Get(ctx, policiesKey, policies)).To(Succeed())
				gom.Expect(policies.Data).To(HaveKey(documentKey))
				gom.Expect(policies.Data[documentKey]).To(ContainSubstring(sourceMount + "/settings.yaml"))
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
				original := &praxisv1alpha1.Policy{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), original)).To(Succeed())
				gom.Expect(original.Spec.Document).To(Equal(document))
				body, err := proxyServiceBody(ctx, key, proxyInitialPort)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(body).To(Equal(policyResponseBody))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("updating the source and explicitly replacing the Pod to reload startup attributes")
			sourceKey := client.ObjectKeyFromObject(source)
			currentSource := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, sourceKey, currentSource)).To(Succeed())
			currentSource.Data["settings.yaml"] = deny
			Expect(k8sClient.Update(ctx, currentSource)).To(Succeed())
			var pod corev1.Pod
			Eventually(func(gom Gomega, ctx context.Context) {
				pods := &corev1.PodList{}
				gom.Expect(k8sClient.List(ctx, pods, client.InNamespace(namespace.Name))).To(Succeed())
				gom.Expect(pods.Items).To(HaveLen(1))
				pod = pods.Items[0]
				contents, err := readPolicyFixtureFile(ctx, &pod, sourceMount+"/settings.yaml")
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(contents).To(Equal(deny))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
			oldPod := pod.UID
			Expect(k8sClient.Delete(ctx, &pod)).To(Succeed())
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
				currentPods, err := proxyPodRestarts(ctx, namespace.Name)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(currentPods).To(HaveLen(1))
				gom.Expect(currentPods).NotTo(HaveKey(oldPod))
				requestCtx, cancel := context.WithTimeout(ctx, proxyRequestTimeout)
				defer cancel()
				_, err = coreClient.Services(key.Namespace).
					ProxyGet("http", key.Name, fmt.Sprint(proxyInitialPort), "/", nil).DoRaw(requestCtx)
				gom.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected HTTP 403, got: %v", err)
				gom.Expect(err.Error()).To(ContainSubstring("global.pre_invocation[0]: access denied"))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("pausing rollout and removing both the file declaration and its use")
			beforeRollout, err := proxyPodRestarts(ctx, namespace.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(beforeRollout).To(HaveLen(1))
			deployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
			deployment.Spec.Paused = true
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
			currentPolicy := &praxisv1alpha1.Policy{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), currentPolicy)).To(Succeed())
			currentPolicy.Spec.Document = "engine_settings:\n  dispatch: policy\n"
			currentPolicy.Spec.Files = nil
			Expect(k8sClient.Update(ctx, currentPolicy)).To(Succeed())
			Eventually(func(gom Gomega, ctx context.Context) {
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(deployment.Spec.Paused).To(BeTrue())
				gom.Expect(configVolumeConfigMapName(deployment)).NotTo(BeEmpty())
				gom.Expect(configVolumeConfigMapName(deployment)).NotTo(Equal(oldConfig))
				for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
					gom.Expect(mount.MountPath).NotTo(Equal(sourceMount))
				}
				for _, name := range []string{oldConfig, oldPolicies} {
					cmKey := client.ObjectKey{Namespace: namespace.Name, Name: name}
					gom.Expect(k8sClient.Get(ctx, cmKey, &corev1.ConfigMap{})).To(Succeed())
				}
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
			Consistently(func(gom Gomega, ctx context.Context) {
				for _, name := range []string{oldConfig, oldPolicies} {
					cmKey := client.ObjectKey{Namespace: namespace.Name, Name: name}
					gom.Expect(k8sClient.Get(ctx, cmKey, &corev1.ConfigMap{})).To(Succeed())
				}
			}).WithContext(ctx).WithTimeout(6 * time.Second).WithPolling(proxyPollInterval).Should(Succeed())

			By("resuming rollout and waiting for both old revisions to be pruned")
			Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
			deployment.Spec.Paused = false
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(configVolumeConfigMapName(deployment)).NotTo(Equal(oldConfig))
				currentPods, err := proxyPodRestarts(ctx, namespace.Name)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(currentPods).To(HaveLen(1))
				for uid := range currentPods {
					gom.Expect(beforeRollout).NotTo(HaveKey(uid))
				}
				for _, name := range []string{oldConfig, oldPolicies} {
					err := k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace.Name, Name: name}, &corev1.ConfigMap{})
					gom.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "old ConfigMap %s: %v", name, err)
				}
				current := &corev1.ConfigMap{}
				gom.Expect(k8sClient.Get(ctx, sourceKey, current)).To(Succeed())
				gom.Expect(current.UID).To(Equal(source.UID))
				gom.Expect(current.OwnerReferences).To(BeEmpty())
				gom.Expect(current.Data).To(Equal(map[string]string{"settings.yaml": deny}))
				body, err := proxyServiceBody(ctx, key, proxyInitialPort)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(body).To(Equal(policyResponseBody))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		})
})

// readPolicyFixtureFile waits on the kubelet's projection of the test data;
// the policy engine reads the projected file only when the process starts.
func readPolicyFixtureFile(ctx context.Context, pod *corev1.Pod, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, proxyRequestTimeout)
	defer cancel()
	config, err := ctrlconfig.GetConfig()
	if err != nil {
		return "", fmt.Errorf("load Kubernetes config: %w", err)
	}
	request := coreClient.RESTClient().Post().Namespace(pod.Namespace).Resource("pods").Name(pod.Name).
		SubResource("exec").VersionedParams(&corev1.PodExecOptions{
		Container: pod.Spec.Containers[0].Name, Command: []string{"/bin/cat", path}, Stdout: true, Stderr: true,
	}, scheme.ParameterCodec)
	executor, err := remotecommand.NewSPDYExecutor(config, "POST", request.URL())
	if err != nil {
		return "", fmt.Errorf("create exec for Pod %s: %w", pod.Name, err)
	}
	var stdout, stderr bytes.Buffer
	if err := executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr}); err != nil {
		return "", fmt.Errorf("read projected fixture in Pod %s: %w: %s", pod.Name, err, stderr.String())
	}
	return stdout.String(), nil
}
