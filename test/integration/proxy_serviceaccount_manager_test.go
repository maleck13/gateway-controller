package integration

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
	"github.com/praxis-proxy/gateway-controller/test/utils"
)

type accountReadTransport struct {
	next            http.RoundTripper
	reads           chan<- string
	forbiddenWrites chan<- string
}

func (t accountReadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := t.next.RoundTrip(req)
	if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/serviceaccounts/") {
		select {
		case t.reads <- req.URL.Path:
		default:
		}
	}
	if req.Method != http.MethodGet && (strings.Contains(req.URL.Path, "/serviceaccounts") ||
		strings.HasPrefix(req.URL.Path, "/apis/rbac.authorization.k8s.io/")) {
		select {
		case t.forbiddenWrites <- req.Method + " " + req.URL.Path:
		default:
		}
	}
	return response, err
}

// This manager deliberately omits praxis.ClientOptions. A typed cache read
// fails instead of implicitly starting an informer; successful reconciliation
// therefore requires the APIReader wired by AddToManager.
func TestServiceAccountWatchWithDefaultClient(t *testing.T) {
	assertions := NewWithT(t)
	c, cfg := utils.StartEnvtest(t)
	reads := make(chan string, 256)
	forbiddenWrites := make(chan string, 16)
	cfg = rest.CopyConfig(cfg)
	cfg.WrapTransport = func(next http.RoundTripper) http.RoundTripper {
		return accountReadTransport{next: next, reads: reads, forbiddenWrites: forbiddenWrites}
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     utils.NewScheme(t),
		Cache:      cache.Options{ReaderFailOnMissingInformer: true},
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	assertions.Expect(err).NotTo(HaveOccurred())
	assertions.Expect(praxis.AddToManager(mgr, praxis.Options{})).To(Succeed())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("stop manager: %v", err)
		}
	})
	assertions.Expect(mgr.GetCache().WaitForCacheSync(ctx)).To(BeTrue())

	other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other"}}
	assertions.Expect(c.Create(ctx, other)).To(Succeed())
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "default"}}
	otherAccount := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "other"}}
	assertions.Expect(c.Create(ctx, account)).To(Succeed())
	assertions.Expect(c.Create(ctx, otherAccount)).To(Succeed())
	policy := documentPolicy()
	assertions.Expect(c.Create(ctx, policy)).To(Succeed())
	proxy := validProxy("sa-manager")
	proxy.Spec.ServiceAccountName = account.Name
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	proxy.Spec.FilterChains[0].Filters = append(proxy.Spec.FilterChains[0].Filters, policyRefEntry(policy.Name))
	assertions.Expect(c.Create(ctx, proxy)).To(Succeed())
	otherProxy := validProxy("sa-manager-other")
	otherProxy.Namespace = "other"
	otherProxy.Spec.ServiceAccountName = otherAccount.Name
	assertions.Expect(c.Create(ctx, otherProxy)).To(Succeed())

	waitResolved := func(p *praxisv1alpha1.Proxy, want metav1.ConditionStatus) {
		t.Helper()
		assertions.Eventually(func() bool {
			got := &praxisv1alpha1.Proxy{}
			if c.Get(ctx, client.ObjectKeyFromObject(p), got) != nil {
				return false
			}
			cond := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			return cond != nil && cond.Status == want && cond.ObservedGeneration == got.Generation
		}, proxyReconcileTimeout).Should(BeTrue())
	}
	waitRead := func(path string) {
		t.Helper()
		assertions.Eventually(func() bool {
			select {
			case got := <-reads:
				return got == path
			default:
				return false
			}
		}, proxyReconcileTimeout, 10*time.Millisecond).Should(BeTrue(), "expected APIReader GET %s", path)
	}
	drainReads := func() {
		for {
			select {
			case <-reads:
			default:
				return
			}
		}
	}
	waitResolved(proxy, metav1.ConditionTrue)
	waitResolved(otherProxy, metav1.ConditionTrue)
	defaultPath := "/api/v1/namespaces/default/serviceaccounts/worker"
	otherPath := "/api/v1/namespaces/other/serviceaccounts/worker"
	var notCached *cache.ErrResourceNotCached
	err = mgr.GetCache().Get(ctx, client.ObjectKeyFromObject(account), &corev1.ServiceAccount{})
	assertions.Expect(errors.As(err, &notCached)).To(BeTrue(), "typed ServiceAccount informer must not exist: %v", err)

	// Wait for child-triggered reconciles to settle before checking no-op edits.
	time.Sleep(500 * time.Millisecond)
	drainReads()
	before := &appsv1.Deployment{}
	assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(proxy), before)).To(Succeed())
	assertions.Expect(before.Spec.Template.Spec.ServiceAccountName).To(Equal("worker"))
	assertions.Expect(before.Spec.Template.Spec.AutomountServiceAccountToken).To(BeNil())
	var tokenVolume *corev1.Volume
	for i := range before.Spec.Template.Spec.Volumes {
		volume := &before.Spec.Template.Spec.Volumes[i]
		if volume.Projected != nil && len(volume.Projected.Sources) == 1 &&
			volume.Projected.Sources[0].ServiceAccountToken != nil {
			assertions.Expect(tokenVolume).To(BeNil(), "only the declared token volume is expected")
			tokenVolume = volume
		}
	}
	assertions.Expect(tokenVolume).NotTo(BeNil())
	assertions.Expect(tokenVolume.Projected.DefaultMode).NotTo(BeNil())
	assertions.Expect(*tokenVolume.Projected.DefaultMode).To(Equal(int32(0644)))
	token := tokenVolume.Projected.Sources[0].ServiceAccountToken
	assertions.Expect(token.Path).To(Equal("token"))
	assertions.Expect(token.Audience).To(BeEmpty())
	assertions.Expect(token.ExpirationSeconds).NotTo(BeNil())
	assertions.Expect(*token.ExpirationSeconds).To(Equal(int64(3600)))
	var tokenMount *corev1.VolumeMount
	for i := range before.Spec.Template.Spec.Containers[0].VolumeMounts {
		mount := &before.Spec.Template.Spec.Containers[0].VolumeMounts[i]
		if mount.Name == tokenVolume.Name {
			tokenMount = mount
		}
	}
	assertions.Expect(tokenMount).NotTo(BeNil())
	assertions.Expect(tokenMount.MountPath).To(Equal("/var/run/praxis/service-account-tokens/api"))
	assertions.Expect(tokenMount.ReadOnly).To(BeTrue())
	assertions.Expect(tokenMount.SubPath).To(BeEmpty())
	assertions.Expect(tokenMount.SubPathExpr).To(BeEmpty())
	beforePolicyName := policyDocumentMount(assertions, before)
	var beforeConfigName string
	for _, volume := range before.Spec.Template.Spec.Volumes {
		if volume.Name == "praxis-config" && volume.ConfigMap != nil {
			beforeConfigName = volume.ConfigMap.Name
		}
	}
	assertions.Expect(beforeConfigName).NotTo(BeEmpty())
	beforeProxy := &praxisv1alpha1.Proxy{}
	assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(proxy), beforeProxy)).To(Succeed())
	account.Labels = map[string]string{"changed": "yes"}
	account.Annotations = map[string]string{"changed": "yes"}
	assertions.Expect(c.Update(ctx, account)).To(Succeed())
	waitRead(defaultPath)
	assertions.Consistently(func() bool {
		select {
		case path := <-reads:
			return path != otherPath
		default:
			return true
		}
	}, time.Second, 20*time.Millisecond).Should(BeTrue(), "same name in another namespace must not reconcile")
	after := &appsv1.Deployment{}
	assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(proxy), after)).To(Succeed())
	afterProxy := &praxisv1alpha1.Proxy{}
	assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(proxy), afterProxy)).To(Succeed())
	assertions.Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
	assertions.Expect(reflect.DeepEqual(after.Spec.Template, before.Spec.Template)).To(BeTrue())
	assertions.Expect(policyDocumentMount(assertions, after)).To(Equal(beforePolicyName))
	var afterConfigName string
	for _, volume := range after.Spec.Template.Spec.Volumes {
		if volume.Name == "praxis-config" && volume.ConfigMap != nil {
			afterConfigName = volume.ConfigMap.Name
		}
	}
	assertions.Expect(afterConfigName).To(Equal(beforeConfigName))
	assertions.Expect(afterProxy.Status.DesiredRevision).To(Equal(beforeProxy.Status.DesiredRevision))
	assertions.Expect(afterProxy.Status.PublishedRevision).To(Equal(beforeProxy.Status.PublishedRevision))

	// Deletion and recreation drive resolution without touching the Proxy.
	assertions.Expect(c.Delete(ctx, account)).To(Succeed())
	waitResolved(proxy, metav1.ConditionFalse)
	account = &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "default"}}
	assertions.Expect(c.Create(ctx, account)).To(Succeed())
	waitResolved(proxy, metav1.ConditionTrue)

	// Switch the selection; events for the old and unrelated accounts must not
	// read the new account, while an event for the new account must read it.
	replacement := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "replacement", Namespace: "default"}}
	unrelated := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "default"}}
	assertions.Expect(c.Create(ctx, replacement)).To(Succeed())
	assertions.Expect(c.Create(ctx, unrelated)).To(Succeed())
	current := &praxisv1alpha1.Proxy{}
	assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(proxy), current)).To(Succeed())
	current.Spec.ServiceAccountName = replacement.Name
	assertions.Expect(c.Update(ctx, current)).To(Succeed())
	waitResolved(proxy, metav1.ConditionTrue)
	replacementPath := "/api/v1/namespaces/default/serviceaccounts/replacement"
	waitRead(replacementPath)
	time.Sleep(500 * time.Millisecond)
	drainReads()
	account.Labels = map[string]string{"old": "changed"}
	assertions.Expect(c.Update(ctx, account)).To(Succeed())
	unrelated.Labels = map[string]string{"unrelated": "changed"}
	assertions.Expect(c.Update(ctx, unrelated)).To(Succeed())
	for _, changed := range []*corev1.ServiceAccount{account, unrelated} {
		metadata := &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}}
		assertions.Eventually(func() bool {
			err := mgr.GetCache().Get(ctx, client.ObjectKeyFromObject(changed), metadata)
			return err == nil && metadata.ResourceVersion == changed.ResourceVersion
		}, proxyReconcileTimeout).Should(BeTrue())
	}
	assertions.Consistently(func() bool {
		select {
		case path := <-reads:
			return path != replacementPath
		default:
			return true
		}
	}, time.Second, 20*time.Millisecond).Should(BeTrue(), "old or unrelated account triggered the selected proxy")
	replacement.Labels = map[string]string{"new": "changed"}
	assertions.Expect(c.Update(ctx, replacement)).To(Succeed())
	waitRead(replacementPath)
	assertions.Consistently(forbiddenWrites, 250*time.Millisecond).ShouldNot(Receive(),
		"the controller must not mutate accounts or RBAC, or request tokens")
}
