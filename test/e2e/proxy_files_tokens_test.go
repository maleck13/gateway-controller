package e2e

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const filesTokenStabilityWindow = 30 * time.Second

var _ = Describe("Proxy files and service account tokens", func() {
	It("publishes file and token projections, rejects incomplete updates, and recovers after repair",
		SpecTimeout(25*time.Minute), func(ctx context.Context) {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-files-tokens-"}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					filesTokensDiagnostics(ctx, ns.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, ns))
			})

			By("creating the service account and independent file sources")
			sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: ns.Name}}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())
			configMaps := map[string]map[string]string{
				"settings":  {"routes": "routes-content", "limits": "limits-content", "sentinel": "settings-unused"},
				"templates": {"one": "template-one", "two": "template-two", "sentinel": "templates-unused"},
			}
			secrets := map[string]map[string][]byte{
				"credentials": {
					"primary": []byte("credential-primary-value"), "secondary": []byte("credential-secondary-value"),
					"sentinel": []byte("credential-unused-value"),
				},
				"signing": {"key": []byte("signing-key-value"), "sentinel": []byte("signing-unused-value")},
			}
			for name, data := range configMaps {
				source := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name}, Data: maps.Clone(data),
				}
				Expect(k8sClient.Create(ctx, source)).To(Succeed())
			}
			for name, data := range secrets {
				source := (&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name}, Data: data,
				}).DeepCopy()
				Expect(k8sClient.Create(ctx, source)).To(Succeed())
			}

			filters := []filesTokenFilter{
				{chain: "a", name: "first", configSource: "settings", configKey: "routes",
					secretSource: "credentials", secretKey: "primary", token: "backend"},
				{chain: "a", name: "second", configSource: "settings", configKey: "limits",
					secretSource: "signing", secretKey: "key", token: "audit"},
				{chain: "b", name: "first", configSource: "templates",
					secretSource: "credentials", secretKey: "secondary", token: "backend"},
				{chain: "b", name: "second", configSource: "settings", configKey: "routes",
					secretSource: "signing", secretKey: "key", token: "audit"},
			}
			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "files", Namespace: ns.Name},
				Spec: praxisv1alpha1.ProxySpec{
					Image: praxisImage(), Replicas: new(int32(1)), ServiceAccountName: sa.Name,
					ServiceAccountTokens: []praxisv1alpha1.ServiceAccountToken{
						{Name: "backend", Audience: new("backend.example.test"), ExpirationSeconds: new(int64(3600))},
						{Name: "audit", Audience: new("audit.example.test"), ExpirationSeconds: new(int64(1200))},
					},
					Listeners: []praxisv1alpha1.Listener{
						{Name: "a", Port: proxyInitialPort, FilterChains: []string{"a"}},
						{Name: "b", Port: proxyUpdatedPort, FilterChains: []string{"b"}},
					},
					FilterChains: []praxisv1alpha1.ProxyFilterChain{{Name: "a"}, {Name: "b"}},
				},
			}
			for index := range proxy.Spec.FilterChains {
				chain := &proxy.Spec.FilterChains[index]
				for _, filter := range filters {
					if filter.chain == chain.Name {
						chain.Filters = append(chain.Filters, filesTokenEntry(filter))
					}
				}
			}
			initial := filesTokenExpectations{
				credentialSource: "credentials", templateSource: "templates", backendAudience: "backend.example.test",
			}
			By("publishing the Proxy and waiting for a completed rollout")
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
			key := client.ObjectKeyFromObject(proxy)
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
				got := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
				gom.Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
				gom.Expect(got.Status.PublishedRevision).NotTo(BeEmpty())
				gom.Expect(got.Status.PublishedRevision).To(Equal(got.Status.DesiredRevision))
				filesTokenSuccessConditions(gom, got)
				status, err := json.Marshal(got.Status)
				gom.Expect(err).NotTo(HaveOccurred())
				filesTokenNoSecrets(gom, string(status), secrets, "Proxy status")

				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				filesTokenLayout(gom, deployment.Spec.Template.Spec, ns.Name, false, initial)
				pods := &corev1.PodList{}
				gom.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name),
					client.MatchingLabels(deployment.Spec.Selector.MatchLabels))).To(Succeed())
				active := []corev1.Pod{}
				for _, pod := range pods.Items {
					if pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning {
						active = append(active, pod)
					}
				}
				gom.Expect(active).To(HaveLen(1))
				ready := false
				for _, condition := range active[0].Status.Conditions {
					if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
						ready = true
					}
				}
				gom.Expect(ready).To(BeTrue(), "running Pod is not Ready")
				filesTokenLayout(gom, active[0].Spec, ns.Name, true, initial)
				filesTokenPodMountNames(gom, deployment.Spec.Template.Spec, active[0].Spec)

				configName := configVolumeConfigMapName(deployment)
				gom.Expect(configName).NotTo(BeEmpty())
				config := &corev1.ConfigMap{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: configName}, config)).To(Succeed())
				for _, value := range config.Data {
					gom.Expect(strings.Contains(value, "praxis://files")).To(BeFalse(), "unresolved URI in generated config")
					filesTokenNoSecrets(gom, value, secrets, "generated config")
				}
				for _, value := range config.BinaryData {
					gom.Expect(strings.Contains(string(value), "praxis://files")).To(BeFalse(),
						"unresolved URI in generated binary data")
					filesTokenNoSecrets(gom, string(value), secrets, "generated binary data")
				}
				filesTokenConfig(gom, config.Data["config.yaml"], ns.Name, initial)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("checking that the source objects retain their data and ownership")
			configMapUIDs := map[string]types.UID{}
			secretUIDs := map[string]types.UID{}
			for name, data := range configMaps {
				got := &corev1.ConfigMap{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: name}, got)).To(Succeed())
				Expect(got.Data).To(Equal(data), name)
				Expect(got.BinaryData).To(BeEmpty(), name)
				configMapUIDs[name] = got.UID
				Expect(got.OwnerReferences).To(BeEmpty(), name)
			}
			for name, data := range secrets {
				got := &corev1.Secret{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: name}, got)).To(Succeed())
				Expect(reflect.DeepEqual(got.Data, data)).To(BeTrue(), "Secret %s data changed", name)
				secretUIDs[name] = got.UID
				Expect(got.OwnerReferences).To(BeEmpty(), name)
			}

			By("capturing the published configuration and running workload")
			baselineProxy := &praxisv1alpha1.Proxy{}
			Expect(k8sClient.Get(ctx, key, baselineProxy)).To(Succeed())
			filesTokenSuccessConditions(Default, baselineProxy)
			Expect(baselineProxy.Status.PublishedRevision).NotTo(BeEmpty())
			Expect(baselineProxy.Status.DesiredRevision).To(Equal(baselineProxy.Status.PublishedRevision))
			baselineProxy = baselineProxy.DeepCopy()
			baselineDeployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, baselineDeployment)).To(Succeed())
			baselineDeployment = baselineDeployment.DeepCopy()
			configName := configVolumeConfigMapName(baselineDeployment)
			Expect(configName).NotTo(BeEmpty())
			configKey := client.ObjectKey{Namespace: ns.Name, Name: configName}
			baselineConfig := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, configKey, baselineConfig)).To(Succeed())
			baselineConfig = baselineConfig.DeepCopy()
			selector := client.MatchingLabels(baselineDeployment.Spec.Selector.MatchLabels)
			baselinePods, err := proxyPodRestarts(ctx, ns.Name, selector)
			Expect(err).NotTo(HaveOccurred())
			Expect(baselinePods).To(HaveLen(1))
			filesTokenPodsReady(Default, ctx, ns.Name, selector, baselinePods)
			expectRuntimeReady(Default, ctx, key)

			newConfigMaps := map[string]map[string]string{
				"settings":  {"routes": "routes-content-v2", "limits": "limits-content-v2", "sentinel": "settings-unused"},
				"templates": {"one": "template-one-v2", "two": "template-two-v2", "sentinel": "templates-unused"},
			}
			newSecrets := map[string]map[string][]byte{
				"credentials": {
					"primary": []byte("credential-primary-v2"), "secondary": []byte("credential-secondary-v2"),
					"sentinel": []byte("credential-unused-value"),
				},
				"signing": {"key": []byte("signing-key-v2"), "sentinel": []byte("signing-unused-value")},
			}
			By("updating the four source contents without changing their keys")
			for _, name := range []string{"settings", "templates"} {
				current := &corev1.ConfigMap{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: name}, current)).To(Succeed())
				Expect(current.UID).To(Equal(configMapUIDs[name]), name)
				current.Data = maps.Clone(newConfigMaps[name])
				Expect(k8sClient.Update(ctx, current)).To(Succeed())
			}
			for _, name := range []string{"credentials", "signing"} {
				current := &corev1.Secret{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: name}, current)).To(Succeed())
				Expect(current.UID).To(Equal(secretUIDs[name]), name)
				current.Data = (&corev1.Secret{Data: newSecrets[name]}).DeepCopy().Data
				Expect(k8sClient.Update(ctx, current)).To(Succeed())
			}
			filesTokenSources(Default, ctx, ns.Name, newConfigMaps, newSecrets, configMapUIDs, secretUIDs)

			By("observing unchanged publication and workload after the content edits")
			// Unchanged output cannot prove source-watch delivery or a completed reconcile;
			// source-watch integration tests cover event delivery.
			Consistently(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
				currentProxy := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, currentProxy)).To(Succeed())
				gom.Expect(currentProxy.Generation).To(Equal(baselineProxy.Generation))
				gom.Expect(currentProxy.Status.DesiredRevision).To(Equal(baselineProxy.Status.DesiredRevision))
				gom.Expect(currentProxy.Status.PublishedRevision).To(Equal(baselineProxy.Status.PublishedRevision))
				filesTokenSuccessConditions(gom, currentProxy)
				status, err := json.Marshal(currentProxy.Status)
				gom.Expect(err).NotTo(HaveOccurred())
				filesTokenNoSecrets(gom, string(status), secrets, "Proxy status")
				filesTokenNoSecrets(gom, string(status), newSecrets, "Proxy status")

				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(deployment.UID).To(Equal(baselineDeployment.UID))
				gom.Expect(deployment.Generation).To(Equal(baselineDeployment.Generation))
				gom.Expect(reflect.DeepEqual(deployment.Spec.Template, baselineDeployment.Spec.Template)).To(BeTrue(),
					"Deployment pod template changed")
				gom.Expect(configVolumeConfigMapName(deployment)).To(Equal(configName))
				config := &corev1.ConfigMap{}
				gom.Expect(k8sClient.Get(ctx, configKey, config)).To(Succeed())
				gom.Expect(config.UID).To(Equal(baselineConfig.UID))
				gom.Expect(reflect.DeepEqual(config.Data, baselineConfig.Data)).To(BeTrue(), "generated ConfigMap data changed")
				gom.Expect(reflect.DeepEqual(config.BinaryData, baselineConfig.BinaryData)).To(BeTrue(),
					"generated ConfigMap binary data changed")
				for _, value := range config.Data {
					filesTokenNoSecrets(gom, value, secrets, "generated config")
					filesTokenNoSecrets(gom, value, newSecrets, "generated config")
				}
				for _, value := range config.BinaryData {
					filesTokenNoSecrets(gom, string(value), secrets, "generated binary data")
					filesTokenNoSecrets(gom, string(value), newSecrets, "generated binary data")
				}
				pods, err := proxyPodRestarts(ctx, ns.Name, selector)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(pods).To(Equal(baselinePods))
				filesTokenPodsReady(gom, ctx, ns.Name, selector, baselinePods)
				filesTokenSources(gom, ctx, ns.Name, newConfigMaps, newSecrets, configMapUIDs, secretUIDs)
			}).WithContext(ctx).WithTimeout(filesTokenStabilityWindow).WithPolling(proxyPollInterval).Should(Succeed())

			By("creating replacement sources and checking their identities")
			nextTemplates := map[string]string{
				"one": "template-next-one", "two": "template-next-two", "sentinel": "template-next-unused",
			}
			nextCredentials := map[string][]byte{
				"primary": []byte("credential-next-primary"), "sentinel": []byte("credential-next-unused"),
			}
			Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "templates-next", Namespace: ns.Name}, Data: maps.Clone(nextTemplates),
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, (&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "credentials-next", Namespace: ns.Name}, Data: nextCredentials,
			}).DeepCopy())).To(Succeed())
			templatesNext := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "templates-next"}, templatesNext)).To(Succeed())
			Expect(templatesNext.UID).NotTo(BeEmpty())
			credentialsNext := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "credentials-next"},
				credentialsNext)).To(Succeed())
			Expect(credentialsNext.UID).NotTo(BeEmpty())
			configMapUIDs["templates-next"] = templatesNext.UID
			secretUIDs["credentials-next"] = credentialsNext.UID
			newConfigMaps["templates-next"] = nextTemplates
			newSecrets["credentials-next"] = nextCredentials
			filesTokenSources(Default, ctx, ns.Name, newConfigMaps, newSecrets, configMapUIDs, secretUIDs)

			By("updating both references and the backend token audience together")
			updated := filesTokenExpectations{
				credentialSource: "credentials-next", templateSource: "templates-next",
				backendAudience: "backend-v2.example.test",
			}
			expectedSpec := baselineProxy.Spec.DeepCopy()
			expectedSpec.FilterChains[0].Filters[0].InlineFilter.Files[1].SecretRef.Name = "credentials-next"
			expectedSpec.FilterChains[1].Filters[0].InlineFilter.Files[0].ConfigMapRef.Name = "templates-next"
			expectedSpec.ServiceAccountTokens[0].Audience = new("backend-v2.example.test")
			updateProxy(ctx, key, func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains[0].Filters[0].InlineFilter.Files[1].SecretRef.Name = "credentials-next"
				spec.FilterChains[1].Filters[0].InlineFilter.Files[0].ConfigMapRef.Name = "templates-next"
				spec.ServiceAccountTokens[0].Audience = new("backend-v2.example.test")
			})

			By("waiting for the updated publication and replacement Pod")
			var updatedConfigName string
			Eventually(func(gom Gomega, ctx context.Context) {
				updatedConfigName = filesTokenRollout(gom, ctx, key, filesTokenRolloutExpectation{
					proxy: baselineProxy, deployment: baselineDeployment, pods: baselinePods,
					configName: configName, spec: expectedSpec, layout: updated,
					secrets: []map[string]map[string][]byte{secrets, newSecrets},
				})
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("waiting for the old generated ConfigMap to be pruned and preserving all sources")
			Eventually(func(gom Gomega, ctx context.Context) {
				err := k8sClient.Get(ctx, configKey, &corev1.ConfigMap{})
				gom.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "old generated ConfigMap: %v", err)
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: updatedConfigName},
					&corev1.ConfigMap{})).To(Succeed())
				filesTokenSources(gom, ctx, ns.Name, newConfigMaps, newSecrets, configMapUIDs, secretUIDs)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("creating the final sources with a missing Secret key")
			finalTemplates := map[string]string{
				"one": "final-template-one", "two": "final-template-two", "sentinel": "final-template-unused",
			}
			missingCredentials := map[string][]byte{"sentinel": []byte("final-credential-unused")}
			repairedCredentials := map[string][]byte{
				"sentinel": []byte("final-credential-unused"), "primary": []byte("final-credential-primary"),
			}
			Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "templates-final", Namespace: ns.Name}, Data: maps.Clone(finalTemplates),
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, (&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "credentials-final", Namespace: ns.Name}, Data: missingCredentials,
			}).DeepCopy())).To(Succeed())
			finalTemplatesObj := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "templates-final"},
				finalTemplatesObj)).To(Succeed())
			Expect(finalTemplatesObj.UID).NotTo(BeEmpty())
			finalCredentialsObj := &corev1.Secret{}
			finalSecretKey := client.ObjectKey{Namespace: ns.Name, Name: "credentials-final"}
			Expect(k8sClient.Get(ctx, finalSecretKey, finalCredentialsObj)).To(Succeed())
			Expect(finalCredentialsObj.UID).NotTo(BeEmpty())
			configMapUIDs["templates-final"] = finalTemplatesObj.UID
			secretUIDs["credentials-final"] = finalCredentialsObj.UID
			newConfigMaps["templates-final"] = finalTemplates
			newSecrets["credentials-final"] = missingCredentials
			filesTokenSources(Default, ctx, ns.Name, newConfigMaps, newSecrets, configMapUIDs, secretUIDs)
			allSecrets := []map[string]map[string][]byte{
				secrets, newSecrets, {"credentials-final": repairedCredentials},
			}

			By("capturing the current publication and workload before the rejected update")
			phase3Proxy := &praxisv1alpha1.Proxy{}
			Expect(k8sClient.Get(ctx, key, phase3Proxy)).To(Succeed())
			filesTokenSuccessConditions(Default, phase3Proxy)
			Expect(phase3Proxy.Status.PublishedRevision).NotTo(BeEmpty())
			Expect(phase3Proxy.Status.DesiredRevision).To(Equal(phase3Proxy.Status.PublishedRevision))
			phase3Proxy = phase3Proxy.DeepCopy()
			phase3Deployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, phase3Deployment)).To(Succeed())
			phase3Deployment = phase3Deployment.DeepCopy()
			phase3ConfigName := configVolumeConfigMapName(phase3Deployment)
			Expect(phase3ConfigName).To(Equal(updatedConfigName))
			phase3ConfigKey := client.ObjectKey{Namespace: ns.Name, Name: phase3ConfigName}
			phase3Config := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, phase3ConfigKey, phase3Config)).To(Succeed())
			phase3Config = phase3Config.DeepCopy()
			phase3Selector := client.MatchingLabels(phase3Deployment.Spec.Selector.MatchLabels)
			phase3Pods, err := proxyPodRestarts(ctx, ns.Name, phase3Selector)
			Expect(err).NotTo(HaveOccurred())
			Expect(phase3Pods).To(HaveLen(1))
			filesTokenPodsReady(Default, ctx, ns.Name, phase3Selector, phase3Pods)
			expectRuntimeReady(Default, ctx, key)
			ownedConfigMaps := filesTokenOwnedConfigMaps(Default, ctx, ns.Name, phase3Proxy)
			Expect(ownedConfigMaps).To(Equal(map[string]types.UID{phase3ConfigName: phase3Config.UID}))

			By("submitting a valid ConfigMap reference with an unresolved Secret key")
			pendingSpec := phase3Proxy.Spec.DeepCopy()
			pendingSpec.FilterChains[0].Filters[0].InlineFilter.Files[1].SecretRef.Name = "credentials-final"
			pendingSpec.FilterChains[1].Filters[0].InlineFilter.Files[0].ConfigMapRef.Name = "templates-final"
			updateProxy(ctx, key, func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains[0].Filters[0].InlineFilter.Files[1].SecretRef.Name = "credentials-final"
				spec.FilterChains[1].Filters[0].InlineFilter.Files[0].ConfigMapRef.Name = "templates-final"
			})

			By("observing reference rejection for the new generation")
			Eventually(func(gom Gomega, ctx context.Context) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				filesTokenBlockedStatus(gom, current, phase3Proxy, pendingSpec)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("holding the last publication and workload while the reference remains unresolved")
			Consistently(func(gom Gomega, ctx context.Context) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				filesTokenBlockedStatus(gom, current, phase3Proxy, pendingSpec)
				status, err := json.Marshal(current.Status)
				gom.Expect(err).NotTo(HaveOccurred())
				for _, data := range allSecrets {
					filesTokenNoSecrets(gom, string(status), data, "Proxy status")
				}
				expectRuntimeReady(gom, ctx, key)
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(deployment.UID).To(Equal(phase3Deployment.UID))
				gom.Expect(deployment.Generation).To(Equal(phase3Deployment.Generation))
				gom.Expect(reflect.DeepEqual(deployment.Spec.Template, phase3Deployment.Spec.Template)).To(BeTrue(),
					"Deployment pod template changed while blocked")
				gom.Expect(configVolumeConfigMapName(deployment)).To(Equal(phase3ConfigName))
				filesTokenLayout(gom, deployment.Spec.Template.Spec, ns.Name, false, updated)
				config := &corev1.ConfigMap{}
				gom.Expect(k8sClient.Get(ctx, phase3ConfigKey, config)).To(Succeed())
				gom.Expect(config.UID).To(Equal(phase3Config.UID))
				gom.Expect(reflect.DeepEqual(config.Data, phase3Config.Data)).To(BeTrue(), "generated config changed while blocked")
				gom.Expect(reflect.DeepEqual(config.BinaryData, phase3Config.BinaryData)).To(BeTrue(),
					"generated binary data changed while blocked")
				for _, value := range config.Data {
					for _, data := range allSecrets {
						filesTokenNoSecrets(gom, value, data, "generated config")
					}
				}
				for _, value := range config.BinaryData {
					for _, data := range allSecrets {
						filesTokenNoSecrets(gom, string(value), data, "generated binary data")
					}
				}
				filesTokenConfig(gom, config.Data["config.yaml"], ns.Name, updated)
				gom.Expect(filesTokenOwnedConfigMaps(gom, ctx, ns.Name, phase3Proxy)).To(Equal(ownedConfigMaps))
				pods, err := proxyPodRestarts(ctx, ns.Name, phase3Selector)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(pods).To(Equal(phase3Pods))
				filesTokenPodsReady(gom, ctx, ns.Name, phase3Selector, phase3Pods)
				podList := &corev1.PodList{}
				gom.Expect(k8sClient.List(ctx, podList, client.InNamespace(ns.Name), phase3Selector)).To(Succeed())
				for _, pod := range podList.Items {
					if pod.DeletionTimestamp == nil {
						gom.Expect(phase3Pods).To(HaveKey(pod.UID))
						filesTokenLayout(gom, pod.Spec, ns.Name, true, updated)
						filesTokenPodMountNames(gom, deployment.Spec.Template.Spec, pod.Spec)
					}
				}
				filesTokenSources(gom, ctx, ns.Name, newConfigMaps, newSecrets, configMapUIDs, secretUIDs)
			}).WithContext(ctx).WithTimeout(rejectedUpdateHoldDuration).WithPolling(proxyPollInterval).Should(Succeed())

			By("repairing only the missing Secret key")
			repair := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, finalSecretKey, repair)).To(Succeed())
			Expect(repair.UID).To(Equal(secretUIDs["credentials-final"]))
			Expect(reflect.DeepEqual(repair.Data, missingCredentials)).To(BeTrue(), "final Secret changed before repair")
			repair.Data["primary"] = []byte("final-credential-primary")
			Expect(k8sClient.Update(ctx, repair)).To(Succeed())
			newSecrets["credentials-final"] = repairedCredentials

			By("waiting for recovery and a replacement Pod without another Proxy update")
			finalLayout := filesTokenExpectations{
				credentialSource: "credentials-final", templateSource: "templates-final",
				backendAudience: "backend-v2.example.test",
			}
			var finalConfigName string
			Eventually(func(gom Gomega, ctx context.Context) {
				finalConfigName = filesTokenRollout(gom, ctx, key, filesTokenRolloutExpectation{
					proxy: phase3Proxy, deployment: phase3Deployment, pods: phase3Pods,
					configName: phase3ConfigName, spec: pendingSpec, layout: finalLayout, secrets: allSecrets,
				})
				filesTokenSources(gom, ctx, ns.Name, newConfigMaps, newSecrets, configMapUIDs, secretUIDs)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("waiting for the previous generated ConfigMap to be pruned")
			Eventually(func(gom Gomega, ctx context.Context) {
				err := k8sClient.Get(ctx, phase3ConfigKey, &corev1.ConfigMap{})
				gom.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "previous generated ConfigMap: %v", err)
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: finalConfigName},
					&corev1.ConfigMap{})).To(Succeed())
				filesTokenSources(gom, ctx, ns.Name, newConfigMaps, newSecrets, configMapUIDs, secretUIDs)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

		})
})
