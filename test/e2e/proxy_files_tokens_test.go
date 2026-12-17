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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const filesTokenStabilityWindow = 30 * time.Second

type filesTokenFilter struct {
	chain, name, configSource, configKey, secretSource, secretKey, token string
}

var _ = Describe("Proxy files and service account tokens", func() {
	It("publishes file and token projections and preserves the workload after source content edits",
		SpecTimeout(10*time.Minute), func(ctx context.Context) {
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
				filesTokenLayout(gom, deployment.Spec.Template.Spec, ns.Name, false)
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
				filesTokenLayout(gom, active[0].Spec, ns.Name, true)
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
				filesTokenConfig(gom, config.Data["config.yaml"], ns.Name)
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
		})
})

func filesTokenSuccessConditions(gom Gomega, proxy *praxisv1alpha1.Proxy) {
	GinkgoHelper()
	gom.Expect(proxy.Status.ObservedGeneration).To(Equal(proxy.Generation))
	for kind, reason := range map[string]string{
		praxisv1alpha1.ConditionTypeAccepted: "Valid", praxisv1alpha1.ConditionTypeResolvedRefs: "ResolvedRefs",
		praxisv1alpha1.ConditionTypeProgrammed: "ConfigPublished", praxisv1alpha1.ConditionTypeReady: "DeploymentReady",
	} {
		condition := meta.FindStatusCondition(proxy.Status.Conditions, kind)
		gom.Expect(condition).NotTo(BeNil(), kind)
		gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue), kind)
		gom.Expect(condition.Reason).To(Equal(reason), kind)
		gom.Expect(condition.ObservedGeneration).To(Equal(proxy.Generation), kind)
	}
}

func filesTokenSources(
	gom Gomega, ctx context.Context, namespace string,
	configMaps map[string]map[string]string, secrets map[string]map[string][]byte,
	configMapUIDs, secretUIDs map[string]types.UID,
) {
	GinkgoHelper()
	for name, data := range configMaps {
		got := &corev1.ConfigMap{}
		gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, got)).To(Succeed())
		gom.Expect(got.UID).To(Equal(configMapUIDs[name]), name)
		gom.Expect(got.Data).To(Equal(data), name)
		gom.Expect(got.BinaryData).To(BeEmpty(), name)
		gom.Expect(got.OwnerReferences).To(BeEmpty(), name)
	}
	for name, data := range secrets {
		got := &corev1.Secret{}
		gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, got)).To(Succeed())
		gom.Expect(got.UID).To(Equal(secretUIDs[name]), name)
		gom.Expect(reflect.DeepEqual(got.Data, data)).To(BeTrue(), "Secret %s data changed", name)
		gom.Expect(got.OwnerReferences).To(BeEmpty(), name)
	}
}

func filesTokenPodsReady(
	gom Gomega, ctx context.Context, namespace string, selector client.MatchingLabels,
	baseline map[types.UID]map[string]int32,
) {
	GinkgoHelper()
	pods := &corev1.PodList{}
	gom.Expect(k8sClient.List(ctx, pods, client.InNamespace(namespace), selector)).To(Succeed())
	seen := map[types.UID]bool{}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil {
			continue
		}
		gom.Expect(baseline).To(HaveKey(pod.UID), "unexpected Pod %s", pod.Name)
		seen[pod.UID] = true
		ready := false
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		gom.Expect(ready).To(BeTrue(), "Pod %s is not Ready", pod.Name)
	}
	gom.Expect(seen).To(HaveLen(len(baseline)))
}

func filesTokenEntry(filter filesTokenFilter) praxisv1alpha1.FilterEntry {
	GinkgoHelper()
	config, err := json.Marshal(map[string]any{
		"status": 200, "body": "praxis://files/config",
		"headers": []map[string]string{
			{"name": "x-credential-file", "value": "praxis://files/credential"},
			{"name": "x-token-file", "value": "praxis://files/identity"},
		},
	})
	Expect(err).NotTo(HaveOccurred())
	var configKey *string
	if filter.configKey != "" {
		configKey = &filter.configKey
	}
	entry := praxisv1alpha1.FilterEntry{Name: filter.name, InlineFilter: &praxisv1alpha1.InlineFilter{
		Type: "static_response", Config: &runtime.RawExtension{Raw: config},
		Files: []praxisv1alpha1.FileReference{
			{Name: "config", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: filter.configSource, Key: configKey}},
			{Name: "credential", SecretRef: &praxisv1alpha1.FileSourceRef{Name: filter.secretSource, Key: &filter.secretKey}},
			{Name: "identity", ServiceAccountTokenRef: &praxisv1alpha1.ServiceAccountTokenReference{Name: filter.token}},
		},
	}}
	if filter.name == "first" {
		entry.Conditions = []praxisv1alpha1.RequestCondition{{
			When: &praxisv1alpha1.RequestMatch{Path: new("/first")},
		}}
	}
	return entry
}

func filesTokenNoSecrets(gom Gomega, text string, secrets map[string]map[string][]byte, where string) {
	GinkgoHelper()
	for name, data := range secrets {
		for key, value := range data {
			gom.Expect(strings.Contains(text, string(value))).To(BeFalse(), "%s contains Secret %s key %s", where, name, key)
		}
	}
}

func filesTokenConfig(gom Gomega, document, namespace string) {
	GinkgoHelper()
	var config struct {
		FilterChains []struct {
			Name    string `json:"name"`
			Filters []struct {
				Name       string                         `json:"name"`
				Filter     string                         `json:"filter"`
				Status     int                            `json:"status"`
				Body       string                         `json:"body"`
				Conditions []map[string]map[string]string `json:"conditions"`
				Headers    []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"headers"`
			} `json:"filters"`
		} `json:"filter_chains"`
	}
	gom.Expect(yaml.Unmarshal([]byte(document), &config)).To(Succeed())
	gom.Expect(config.FilterChains).To(HaveLen(2))
	dirA := "/var/run/praxis/filter-chains/a/files/" + namespace + "/"
	dirB := "/var/run/praxis/filter-chains/b/files/" + namespace + "/"
	backend := "/var/run/praxis/service-account-tokens/backend/token"
	audit := "/var/run/praxis/service-account-tokens/audit/token"
	want := map[string][3]string{
		"a/first":  {dirA + "settings/routes", dirA + "credentials/primary", backend},
		"a/second": {dirA + "settings/limits", dirA + "signing/key", audit},
		"b/first":  {dirB + "templates", dirB + "credentials/secondary", backend},
		"b/second": {dirB + "settings/routes", dirB + "signing/key", audit},
	}
	chains := map[string]int{}
	for _, chain := range config.FilterChains {
		chains[chain.Name]++
		gom.Expect(chain.Filters).To(HaveLen(2), chain.Name)
		gom.Expect(chain.Filters[0].Name).To(Equal("first"), chain.Name)
		gom.Expect(chain.Filters[1].Name).To(Equal("second"), chain.Name)
		seen := map[string]int{}
		for _, got := range chain.Filters {
			seen[got.Name]++
			expected, found := want[chain.Name+"/"+got.Name]
			gom.Expect(found).To(BeTrue(), "%s/%s", chain.Name, got.Name)
			gom.Expect(got.Filter).To(Equal("static_response"), "%s/%s", chain.Name, got.Name)
			gom.Expect(got.Status).To(Equal(200), "%s/%s", chain.Name, got.Name)
			if got.Name == "first" {
				gom.Expect(got.Conditions).To(Equal([]map[string]map[string]string{
					{"when": {"path": "/first"}},
				}), "%s/%s conditions", chain.Name, got.Name)
			} else {
				gom.Expect(got.Conditions).To(BeEmpty(), "%s/%s conditions", chain.Name, got.Name)
			}
			gom.Expect(got.Body).To(Equal(expected[0]), "%s/%s body", chain.Name, got.Name)
			gom.Expect(got.Headers).To(HaveLen(2), "%s/%s", chain.Name, got.Name)
			headers := map[string]string{}
			for _, header := range got.Headers {
				headers[header.Name] = header.Value
			}
			gom.Expect(headers).To(Equal(map[string]string{
				"x-credential-file": expected[1],
				"x-token-file":      expected[2],
			}), "%s/%s headers", chain.Name, got.Name)
		}
		gom.Expect(seen).To(Equal(map[string]int{"first": 1, "second": 1}), chain.Name)
	}
	gom.Expect(chains).To(Equal(map[string]int{"a": 1, "b": 1}))
}

type filesTokenSource struct {
	kind string
	name string
	keys []string
}

func filesTokenLayout(gom Gomega, pod corev1.PodSpec, namespace string, admitted bool) {
	GinkgoHelper()
	gom.Expect(pod.ServiceAccountName).To(Equal("runtime"))
	var runtimeContainer *corev1.Container
	for i := range pod.Containers {
		if pod.Containers[i].Name == "praxis" {
			runtimeContainer = &pod.Containers[i]
		}
	}
	gom.Expect(runtimeContainer).NotTo(BeNil())
	root := "/var/run/praxis/filter-chains/"
	projectionRoot := "/var/run/praxis/service-account-tokens/"
	path := func(chain, name string) string { return root + chain + "/files/" + namespace + "/" + name }
	expected := map[string]filesTokenSource{
		path("a", "settings"):    {kind: "configmap", name: "settings", keys: []string{"routes", "limits"}},
		path("a", "credentials"): {kind: "secret", name: "credentials", keys: []string{"primary"}},
		path("a", "signing"):     {kind: "secret", name: "signing", keys: []string{"key"}},
		path("b", "templates"):   {kind: "configmap", name: "templates"},
		path("b", "credentials"): {kind: "secret", name: "credentials", keys: []string{"secondary"}},
		path("b", "settings"):    {kind: "configmap", name: "settings", keys: []string{"routes"}},
		path("b", "signing"):     {kind: "secret", name: "signing", keys: []string{"key"}},
	}
	tokens := map[string]struct {
		audience string
		seconds  int64
	}{
		projectionRoot + "backend": {audience: "backend.example.test", seconds: 3600},
		projectionRoot + "audit":   {audience: "audit.example.test", seconds: 1200},
	}
	volumes := map[string]corev1.Volume{}
	for _, volume := range pod.Volumes {
		gom.Expect(volumes).NotTo(HaveKey(volume.Name), "duplicate volume %s", volume.Name)
		volumes[volume.Name] = volume
	}
	seen := map[string]int{}
	usedVolumes := map[string]bool{}
	for _, mount := range runtimeContainer.VolumeMounts {
		isFile := strings.HasPrefix(mount.MountPath, root)
		isToken := strings.HasPrefix(mount.MountPath, projectionRoot)
		if !isFile && !isToken {
			continue
		}
		seen[mount.MountPath]++
		gom.Expect(usedVolumes).NotTo(HaveKey(mount.Name), "volume reused at %s", mount.MountPath)
		usedVolumes[mount.Name] = true
		gom.Expect(mount.ReadOnly).To(BeTrue(), mount.MountPath)
		gom.Expect(mount.SubPath).To(BeEmpty(), mount.MountPath)
		gom.Expect(mount.SubPathExpr).To(BeEmpty(), mount.MountPath)
		volume, found := volumes[mount.Name]
		gom.Expect(found).To(BeTrue(), mount.MountPath)
		if isFile {
			want, ok := expected[mount.MountPath]
			gom.Expect(ok).To(BeTrue(), "unexpected file mount %s", mount.MountPath)
			var items []corev1.KeyToPath
			if want.kind == "secret" {
				gom.Expect(volume.Secret).NotTo(BeNil(), mount.MountPath)
				gom.Expect(volume.Secret.SecretName).To(Equal(want.name), mount.MountPath)
				gom.Expect(volume.Secret.Optional == nil || !*volume.Secret.Optional).To(BeTrue(), mount.MountPath)
				items = volume.Secret.Items
			} else {
				gom.Expect(volume.ConfigMap).NotTo(BeNil(), mount.MountPath)
				gom.Expect(volume.ConfigMap.Name).To(Equal(want.name), mount.MountPath)
				gom.Expect(volume.ConfigMap.Optional == nil || !*volume.ConfigMap.Optional).To(BeTrue(), mount.MountPath)
				items = volume.ConfigMap.Items
			}
			if want.keys == nil {
				gom.Expect(items).To(BeEmpty(), mount.MountPath)
			} else {
				keys := make([]corev1.KeyToPath, 0, len(want.keys))
				for _, key := range want.keys {
					keys = append(keys, corev1.KeyToPath{Key: key, Path: key})
				}
				gom.Expect(items).To(ConsistOf(keys), mount.MountPath)
			}
		} else {
			want, ok := tokens[mount.MountPath]
			gom.Expect(ok).To(BeTrue(), "unexpected token mount %s", mount.MountPath)
			gom.Expect(volume.Projected).NotTo(BeNil(), mount.MountPath)
			gom.Expect(volume.Projected.DefaultMode).NotTo(BeNil(), mount.MountPath)
			gom.Expect(*volume.Projected.DefaultMode).To(Equal(int32(0644)), mount.MountPath)
			gom.Expect(volume.Projected.Sources).To(HaveLen(1), mount.MountPath)
			projection := volume.Projected.Sources[0].ServiceAccountToken
			gom.Expect(projection).NotTo(BeNil(), mount.MountPath)
			gom.Expect(projection.Audience).To(Equal(want.audience), mount.MountPath)
			gom.Expect(projection.ExpirationSeconds).NotTo(BeNil(), mount.MountPath)
			gom.Expect(*projection.ExpirationSeconds).To(Equal(want.seconds), mount.MountPath)
			gom.Expect(projection.Path).To(Equal("token"), mount.MountPath)
		}
	}
	gom.Expect(seen).To(HaveLen(9))
	for name := range expected {
		gom.Expect(seen[name]).To(Equal(1), name)
	}
	for name := range tokens {
		gom.Expect(seen[name]).To(Equal(1), name)
	}
	if !admitted {
		// The fixture has only the main config volume beyond these nine.
		gom.Expect(pod.Volumes).To(HaveLen(10))
		gom.Expect(runtimeContainer.VolumeMounts).To(HaveLen(10))
	}
}

// Admission may add mounts; each controller-defined mount must still name the
// same volume in the admitted Pod as it does in the Deployment template.
func filesTokenPodMountNames(gom Gomega, template, pod corev1.PodSpec) {
	GinkgoHelper()
	mounts := func(spec corev1.PodSpec) map[string]string {
		result := map[string]string{}
		for _, container := range spec.Containers {
			if container.Name != "praxis" {
				continue
			}
			for _, mount := range container.VolumeMounts {
				result[mount.MountPath] = mount.Name
			}
		}
		return result
	}
	actual := mounts(pod)
	for path, name := range mounts(template) {
		gom.Expect(actual).To(HaveKeyWithValue(path, name), "Pod mount %s", path)
	}
}

// Diagnostics deliberately omit object data and logs, which could contain Secret values.
func filesTokensDiagnostics(ctx context.Context, namespace string) {
	diagnosticCtx, cancel := context.WithTimeout(ctx, proxyRequestTimeout)
	defer cancel()
	proxies := &praxisv1alpha1.ProxyList{}
	if err := k8sClient.List(diagnosticCtx, proxies, client.InNamespace(namespace)); err != nil {
		GinkgoWriter.Printf("list proxies: %v\n", err)
	} else {
		for _, proxy := range proxies.Items {
			GinkgoWriter.Printf("Proxy %s generation %d observed %d desired %s published %s\n", proxy.Name,
				proxy.Generation, proxy.Status.ObservedGeneration, proxy.Status.DesiredRevision, proxy.Status.PublishedRevision)
			for _, condition := range proxy.Status.Conditions {
				GinkgoWriter.Printf("  condition %s=%s reason=%s generation=%d\n",
					condition.Type, condition.Status, condition.Reason, condition.ObservedGeneration)
			}
		}
	}
	deployments := &appsv1.DeploymentList{}
	if err := k8sClient.List(diagnosticCtx, deployments, client.InNamespace(namespace)); err == nil {
		for _, deployment := range deployments.Items {
			GinkgoWriter.Printf("Deployment %s generation %d observed %d updated %d ready %d\n", deployment.Name,
				deployment.Generation, deployment.Status.ObservedGeneration,
				deployment.Status.UpdatedReplicas, deployment.Status.ReadyReplicas)
		}
	}
	pods := &corev1.PodList{}
	if err := k8sClient.List(diagnosticCtx, pods, client.InNamespace(namespace)); err == nil {
		for _, pod := range pods.Items {
			GinkgoWriter.Printf("Pod %s phase %s\n", pod.Name, pod.Status.Phase)
		}
	}
}
