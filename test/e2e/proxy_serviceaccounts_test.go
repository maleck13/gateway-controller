package e2e

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	praxis "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Proxy service account token configuration", func() {
	It("publishes token settings and resolved alias paths", SpecTimeout(5*time.Minute), func(ctx context.Context) {
		const audience = "proxy-e2e.example"
		const path = "/var/run/praxis/service-account-tokens/credential/token"
		lifetime := int64(1800)
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-token-e2e-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error { return client.IgnoreNotFound(k8sClient.Delete(ctx, ns)) })
		sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: ns.Name}}
		Expect(k8sClient.Create(ctx, sa)).To(Succeed())
		proxy := &praxis.Proxy{ObjectMeta: metav1.ObjectMeta{Name: "token", Namespace: ns.Name}, Spec: praxis.ProxySpec{
			Image: praxisImage(), Replicas: new(int32(1)), ServiceAccountName: sa.Name,
			ServiceAccountTokens: []praxis.ServiceAccountToken{{
				Name: "credential", Audience: new(audience), ExpirationSeconds: &lifetime,
			}},
			Listeners: []praxis.Listener{{Name: "http", Port: proxyInitialPort, FilterChains: []string{"main"}}},
			FilterChains: []praxis.ProxyFilterChain{{Name: "main", Filters: []praxis.FilterEntry{
				{Name: "guard", Ref: &praxis.FilterReference{
					Group: praxis.Group, Kind: praxis.PolicyKind, Name: "guard",
				}},
				{Name: "response", InlineFilter: &praxis.InlineFilter{
					Type: "static_response", Config: staticResponseFileConfig(200, "praxis://files/credential"),
					Files: []praxis.FileReference{{
						Name: "credential", ServiceAccountTokenRef: &praxis.ServiceAccountTokenReference{Name: "credential"},
					}},
				}},
			}}},
		}}
		// Use a route selector as an ordinary string to exercise Policy URI
		// rewriting without requiring a token-consuming Policy component.
		policy := &praxis.Policy{
			ObjectMeta: metav1.ObjectMeta{Name: "guard", Namespace: ns.Name},
			Spec: praxis.PolicySpec{
				Document: "engine_settings:\n  dispatch: policy\nroutes:\n" +
					"  - llm: praxis://files/policy-credential\n    authorization:\n" +
					"      pre_invocation:\n        - require(meta.method == 'GET')\n",
				Files: []praxis.FileReference{{
					Name: "policy-credential", ServiceAccountTokenRef: &praxis.ServiceAccountTokenReference{Name: "credential"},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		key := client.ObjectKeyFromObject(proxy)
		Eventually(func(gom Gomega, ctx context.Context) {
			dep := &appsv1.Deployment{}
			gom.Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			gom.Expect(metav1.IsControlledBy(dep, proxy)).To(BeTrue())
			gom.Expect(dep.Spec.Template.Spec.ServiceAccountName).To(Equal(sa.Name))
			var mount *corev1.VolumeMount
			for i := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
				m := &dep.Spec.Template.Spec.Containers[0].VolumeMounts[i]
				if m.MountPath == strings.TrimSuffix(path, "/token") {
					mount = m
				}
			}
			gom.Expect(mount).NotTo(BeNil())
			gom.Expect(mount.ReadOnly).To(BeTrue())
			var projection *corev1.ServiceAccountTokenProjection
			for _, v := range dep.Spec.Template.Spec.Volumes {
				if v.Name == mount.Name && v.Projected != nil {
					for _, s := range v.Projected.Sources {
						if s.ServiceAccountToken != nil {
							projection = s.ServiceAccountToken
						}
					}
				}
			}
			gom.Expect(projection).NotTo(BeNil())
			gom.Expect(projection.Audience).To(Equal(audience))
			gom.Expect(projection.ExpirationSeconds).NotTo(BeNil())
			gom.Expect(*projection.ExpirationSeconds).To(Equal(lifetime))
			gom.Expect(projection.Path).To(Equal("token"))
			cm := &corev1.ConfigMap{}
			cmKey := client.ObjectKey{Namespace: ns.Name, Name: configVolumeConfigMapName(dep)}
			gom.Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())
			gom.Expect(cm.Data["config.yaml"]).To(ContainSubstring(path))
			gom.Expect(cm.Data["config.yaml"]).NotTo(ContainSubstring("praxis://files/credential"))
			// Inspect the published Policy document through the ConfigMap
			// mounted by the workload; no container filesystem probe is needed.
			var policyConfigName string
			for _, policyMount := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
				if policyMount.MountPath != policyMountDir {
					continue
				}
				for _, volume := range dep.Spec.Template.Spec.Volumes {
					if volume.Name == policyMount.Name && volume.ConfigMap != nil {
						policyConfigName = volume.ConfigMap.Name
					}
				}
			}
			gom.Expect(policyConfigName).NotTo(BeEmpty())
			policyConfig := &corev1.ConfigMap{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: ns.Name, Name: policyConfigName,
			}, policyConfig)).To(Succeed())
			gom.Expect(metav1.IsControlledBy(policyConfig, proxy)).To(BeTrue())
			gom.Expect(policyConfig.Data).To(HaveLen(1))
			for _, document := range policyConfig.Data {
				gom.Expect(document).To(ContainSubstring(path))
				gom.Expect(document).NotTo(ContainSubstring("praxis://files/"))
			}
			pods := &corev1.PodList{}
			gom.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(Succeed())
			found := false
			var pod corev1.Pod
			for _, candidate := range pods.Items {
				owner := metav1.GetControllerOf(&candidate)
				if owner == nil || owner.Kind != "ReplicaSet" || candidate.DeletionTimestamp != nil {
					continue
				}
				rs := &appsv1.ReplicaSet{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: owner.Name}, rs)).To(Succeed())
				if rs.UID == owner.UID && metav1.IsControlledBy(rs, dep) {
					pod = candidate
					found = true
					break
				}
			}
			gom.Expect(found).To(BeTrue())
			gom.Expect(pod.Spec.ServiceAccountName).To(Equal(sa.Name))
			gom.Expect(pod.Spec.Containers[0].VolumeMounts).To(ContainElement(*mount))
			for _, volume := range dep.Spec.Template.Spec.Volumes {
				if volume.Name == mount.Name {
					gom.Expect(pod.Spec.Volumes).To(ContainElement(volume))
				}
			}
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
	})
})
