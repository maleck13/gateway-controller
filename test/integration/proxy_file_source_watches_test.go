package integration

import (
	"context"
	"errors"
	"fmt"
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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
	"github.com/praxis-proxy/gateway-controller/test/utils"
)

type fileSourceLogWriter struct {
	logs chan<- string
	stop <-chan struct{}
}

func (w fileSourceLogWriter) Write(data []byte) (int, error) {
	select {
	case w.logs <- string(data):
	case <-w.stop:
	}
	return len(data), nil
}

type fileSourceLogResult struct {
	reconciled bool
	leaked     bool
}

type fileSourceTransport struct {
	next   http.RoundTripper
	reads  chan<- string
	writes chan<- string
}

func (t fileSourceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := t.next.RoundTrip(req)
	if req.Method == http.MethodGet && (strings.Contains(req.URL.Path, "/configmaps/") ||
		strings.Contains(req.URL.Path, "/secrets/")) {
		select {
		case t.reads <- req.URL.Path:
		default:
		}
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		select {
		case t.writes <- req.URL.Path:
		default:
		}
	}
	return response, err
}

// Omit ClientOptions deliberately: every content GET must still bypass the
// manager cache, and the metadata watch must deliver source and ownership events.
func TestFileSourceWatchesWithDefaultClient(t *testing.T) {
	assertions := NewWithT(t)
	c, cfg := utils.StartEnvtest(t)
	logs := captureFileSourceLogs(t, c)
	reads := make(chan string, 1024)
	writes := make(chan string, 1024)
	cfg = rest.CopyConfig(cfg)
	cfg.WrapTransport = func(next http.RoundTripper) http.RoundTripper {
		return fileSourceTransport{next: next, reads: reads, writes: writes}
	}
	cacheOptions := praxis.CacheOptions()
	cacheOptions.ReaderFailOnMissingInformer = true
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: utils.NewScheme(t), Cache: cacheOptions,
		Logger:  zap.New(zap.UseDevMode(true), zap.WriteTo(logs)),
		Metrics: metricsserver.Options{BindAddress: "0"}, Controller: config.Controller{SkipNameValidation: new(true)}})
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
	assertions.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other"}})).To(Succeed())

	key := "entry"
	for _, kind := range []string{"secret", "configmap"} {
		t.Run(kind, func(t *testing.T) {
			assertions := NewWithT(t)
			waitCondition := func(p *praxisv1alpha1.Proxy, status metav1.ConditionStatus, reason string) {
				t.Helper()
				assertions.Eventually(func(assertions Gomega) {
					current := &praxisv1alpha1.Proxy{}
					assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(p), current)).To(Succeed())
					cond := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
					assertions.Expect(cond).NotTo(BeNil())
					assertions.Expect(cond.Status).To(Equal(status))
					assertions.Expect(cond.Reason).To(Equal(reason))
					assertions.Expect(cond.ObservedGeneration).To(Equal(current.Generation))
				}, proxyReconcileTimeout).Should(Succeed())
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
				}, proxyReconcileTimeout, 10*time.Millisecond).Should(BeTrue(), "expected direct read %s", path)
			}
			waitQuiet := func() {
				t.Helper()
				quiet := time.NewTimer(300 * time.Millisecond)
				defer quiet.Stop()
				deadline := time.NewTimer(proxyReconcileTimeout)
				defer deadline.Stop()
				for {
					select {
					case <-reads:
						quiet.Reset(300 * time.Millisecond)
					case <-quiet.C:
						return
					case <-deadline.C:
						t.Fatal("direct reads did not settle")
					}
				}
			}
			sourceName := "watch-" + kind
			ref := praxisv1alpha1.FileReference{Name: "credential"}
			if kind == "secret" {
				ref.SecretRef = &praxisv1alpha1.FileSourceRef{Name: sourceName, Key: &key}
			} else {
				ref.ConfigMapRef = &praxisv1alpha1.FileSourceRef{Name: sourceName, Key: &key}
			}
			inline := validProxy("inline-" + kind)
			inline.Spec.FilterChains[0].Filters[0].InlineFilter.Files = []praxisv1alpha1.FileReference{ref}
			inline.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{
				Raw: []byte("{\"path\":\"praxis://files/credential\"}"),
			}
			policy := documentPolicy()
			policy.Spec.Document = "path: praxis://files/credential\n"
			policy.Spec.Files = []praxisv1alpha1.FileReference{ref}
			assertions.Expect(c.Create(ctx, policy)).To(Succeed())
			consumer := validProxy("policy-" + kind)
			consumer.Spec.FilterChains[0].Filters = append(consumer.Spec.FilterChains[0].Filters, policyRefEntry(policy.Name))
			assertions.Expect(c.Create(ctx, inline)).To(Succeed())
			assertions.Expect(c.Create(ctx, consumer)).To(Succeed())
			other := validProxy("other-" + kind)
			other.Namespace = "other"
			other.Spec.FilterChains[0].Filters[0].InlineFilter.Files = []praxisv1alpha1.FileReference{ref}
			other.Spec.FilterChains[0].Filters[0].InlineFilter.Config =
				inline.Spec.FilterChains[0].Filters[0].InlineFilter.Config.DeepCopy()
			assertions.Expect(c.Create(ctx, other)).To(Succeed())
			proxies := []*praxisv1alpha1.Proxy{inline, consumer}
			for _, p := range proxies {
				waitCondition(p, metav1.ConditionFalse, "UnresolvedRefs")
			}
			waitCondition(other, metav1.ConditionFalse, "UnresolvedRefs")
			var source client.Object
			if kind == "secret" {
				source = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: sourceName, Namespace: "default",
					Annotations: map[string]string{"payload": "private-value"}}, Data: map[string][]byte{key: []byte("private-value")}}
			} else {
				source = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: sourceName, Namespace: "default",
					Annotations: map[string]string{"payload": "private-value"}}, Data: map[string]string{key: "public-value"}}
			}
			assertions.Expect(c.Create(ctx, source)).To(Succeed())
			for _, p := range proxies {
				waitCondition(p, metav1.ConditionTrue, "ResolvedRefs")
			}
			waitCondition(other, metav1.ConditionFalse, "UnresolvedRefs")
			otherSource := source.DeepCopyObject().(client.Object)
			otherSource.SetNamespace("other")
			otherSource.SetResourceVersion("")
			otherSource.SetUID("")
			otherSource.SetCreationTimestamp(metav1.Time{})
			otherSource.SetManagedFields(nil)
			assertions.Expect(c.Create(ctx, otherSource)).To(Succeed())
			waitCondition(other, metav1.ConditionTrue, "ResolvedRefs")
			metadata := &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "v1",
				Kind: map[string]string{"secret": "Secret", "configmap": "ConfigMap"}[kind]}}
			assertions.Eventually(func() bool {
				err := mgr.GetCache().Get(ctx, client.ObjectKeyFromObject(source), metadata)
				return err == nil && metadata.ResourceVersion == source.GetResourceVersion()
			}, proxyReconcileTimeout).Should(BeTrue())
			assertions.Expect(metadata.Annotations).To(BeEmpty())
			assertions.Expect(metadata.ManagedFields).To(BeEmpty())
			storedSource := source.DeepCopyObject().(client.Object)
			assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(source), storedSource)).To(Succeed())
			assertions.Expect(storedSource.GetLabels()).To(BeEmpty())
			assertions.Expect(storedSource.GetAnnotations()).To(Equal(map[string]string{"payload": "private-value"}))

			// Remove and restore a key, then delete and recreate. Each transition starts
			// from the opposite condition, so stale status cannot satisfy the check.
			if s, ok := source.(*corev1.Secret); ok {
				delete(s.Data, key)
			} else {
				delete(source.(*corev1.ConfigMap).Data, key)
			}
			assertions.Expect(c.Update(ctx, source)).To(Succeed())
			for _, p := range proxies {
				waitCondition(p, metav1.ConditionFalse, "UnresolvedRefs")
			}
			if s, ok := source.(*corev1.Secret); ok {
				s.Data = map[string][]byte{key: []byte("private-value")}
			} else {
				source.(*corev1.ConfigMap).Data = map[string]string{key: "public-value"}
			}
			assertions.Expect(c.Update(ctx, source)).To(Succeed())
			for _, p := range proxies {
				waitCondition(p, metav1.ConditionTrue, "ResolvedRefs")
			}
			assertions.Expect(c.Delete(ctx, source)).To(Succeed())
			for _, p := range proxies {
				waitCondition(p, metav1.ConditionFalse, "UnresolvedRefs")
			}
			source.SetResourceVersion("")
			source.SetUID("")
			source.SetCreationTimestamp(metav1.Time{})
			source.SetManagedFields(nil)
			assertions.Expect(c.Create(ctx, source)).To(Succeed())
			for _, p := range proxies {
				waitCondition(p, metav1.ConditionTrue, "ResolvedRefs")
			}

			// Capture the published deployment and show metadata edits cause direct reads
			// while preserving the desired state and avoiding Deployment writes.
			deployment := &appsv1.Deployment{}
			assertions.Eventually(func() error {
				return c.Get(ctx, client.ObjectKeyFromObject(consumer), deployment)
			}, proxyReconcileTimeout).Should(Succeed())
			before := deployment.DeepCopy()
			current := &praxisv1alpha1.Proxy{}
			assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(consumer), current)).To(Succeed())
			beforeStatus := current.Status.DeepCopy()
			assertions.Expect(fmt.Sprintf("%+v", current.Status)).NotTo(ContainSubstring("private-value"))
			inlineDeployment := &appsv1.Deployment{}
			assertions.Eventually(func() error {
				return c.Get(ctx, client.ObjectKeyFromObject(inline), inlineDeployment)
			}, proxyReconcileTimeout).Should(Succeed())
			inlineBefore := inlineDeployment.DeepCopy()
			inlineStatus := &praxisv1alpha1.Proxy{}
			assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(inline), inlineStatus)).To(Succeed())
			inlineBeforeStatus := inlineStatus.Status.DeepCopy()
			policyName := policyDocumentMount(assertions, deployment)
			var nativeName string
			for _, volume := range deployment.Spec.Template.Spec.Volumes {
				if volume.Name == "praxis-config" && volume.ConfigMap != nil {
					nativeName = volume.ConfigMap.Name
				}
			}
			assertions.Expect(nativeName).NotTo(BeEmpty())
			path := fmt.Sprintf("/api/v1/namespaces/default/%ss/%s", kind, sourceName)
			for _, field := range []string{"labels", "annotations"} {
				waitQuiet()
				for len(writes) > 0 {
					<-writes
				}
				if field == "labels" {
					source.SetLabels(map[string]string{"user": "changed"})
				} else {
					source.SetAnnotations(map[string]string{"user": "changed"})
				}
				assertions.Expect(c.Update(ctx, source)).To(Succeed())
				assertions.Eventually(func() bool {
					err := mgr.GetCache().Get(ctx, client.ObjectKeyFromObject(source), metadata)
					return err == nil && metadata.ResourceVersion == source.GetResourceVersion()
				}, proxyReconcileTimeout).Should(BeTrue())
				waitRead(path)
				waitRead("/api/v1/namespaces/default/configmaps/" + nativeName)
				waitQuiet()
				for len(writes) > 0 {
					write := <-writes
					assertions.Expect(write).NotTo(Equal(path), "controller wrote a user-owned source")
					assertions.Expect(write).NotTo(Equal("/apis/apps/v1/namespaces/default/deployments/" + consumer.Name))
					assertions.Expect(write).NotTo(Equal("/apis/apps/v1/namespaces/default/deployments/" + inline.Name))
				}
				assertNoSourceOrDeploymentWrites(t, writes, path, consumer.Name, inline.Name)
				assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(consumer), deployment)).To(Succeed())
				assertions.Expect(deployment.ResourceVersion).To(Equal(before.ResourceVersion))
				assertions.Expect(reflect.DeepEqual(deployment.Spec.Template, before.Spec.Template)).To(BeTrue())
				assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(consumer), current)).To(Succeed())
				assertions.Expect(current.Status.DesiredRevision).To(Equal(beforeStatus.DesiredRevision))
				assertions.Expect(current.Status.PublishedRevision).To(Equal(beforeStatus.PublishedRevision))
				assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(inline), inlineDeployment)).To(Succeed())
				assertions.Expect(inlineDeployment.ResourceVersion).To(Equal(inlineBefore.ResourceVersion))
				assertions.Expect(inlineDeployment.Spec.Template).To(Equal(inlineBefore.Spec.Template))
				assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(inline), inlineStatus)).To(Succeed())
				assertions.Expect(inlineStatus.Status.DesiredRevision).To(Equal(inlineBeforeStatus.DesiredRevision))
				assertions.Expect(inlineStatus.Status.PublishedRevision).To(Equal(inlineBeforeStatus.PublishedRevision))
				assertions.Expect(fmt.Sprintf("%+v", inlineStatus.Status)).NotTo(ContainSubstring("private-value"))
				assertions.Expect(c.Get(ctx, client.ObjectKeyFromObject(source), storedSource)).To(Succeed())
				assertions.Expect(storedSource.GetLabels()).To(Equal(source.GetLabels()))
				assertions.Expect(storedSource.GetAnnotations()).To(Equal(source.GetAnnotations()))
			}
			unrelated := source.DeepCopyObject().(client.Object)
			unrelated.SetName("unrelated-" + kind)
			unrelated.SetResourceVersion("")
			unrelated.SetUID("")
			unrelated.SetCreationTimestamp(metav1.Time{})
			unrelated.SetManagedFields(nil)
			assertions.Expect(c.Create(ctx, unrelated)).To(Succeed())
			waitQuiet()
			unrelated.SetLabels(map[string]string{"unrelated": "changed"})
			assertions.Expect(c.Update(ctx, unrelated)).To(Succeed())
			assertions.Eventually(func() bool {
				err := mgr.GetCache().Get(ctx, client.ObjectKeyFromObject(unrelated), metadata)
				return err == nil && metadata.ResourceVersion == unrelated.GetResourceVersion()
			}, proxyReconcileTimeout).Should(BeTrue())
			assertions.Consistently(func() bool {
				select {
				case read := <-reads:
					return read != path
				default:
					return true
				}
			}, 500*time.Millisecond, 10*time.Millisecond).Should(BeTrue(), "unrelated source enqueued a consumer")
			verifyFilePublications(t, ctx, c, consumer, policy, nativeName, policyName)
			typed := &corev1.ConfigMap{}
			var notCached *cache.ErrResourceNotCached
			err := mgr.GetCache().Get(ctx, client.ObjectKeyFromObject(source), typed)
			assertions.Expect(errors.As(err, &notCached)).To(BeTrue(), "typed ConfigMap informer must not exist: %v", err)
		})
	}
}

func verifyFilePublications(t *testing.T, ctx context.Context, c client.Client, consumer *praxisv1alpha1.Proxy,
	policy *praxisv1alpha1.Policy, nativeName, policyName string) {
	t.Helper()
	assertions := NewWithT(t)
	// Publication of both ConfigMaps must use the APIReader even with a default client.
	for _, name := range []string{nativeName, policyName} {
		cm := &corev1.ConfigMap{}
		cmKey := client.ObjectKey{Namespace: consumer.Namespace, Name: name}
		assertions.Expect(c.Get(ctx, cmKey, cm)).To(Succeed())
		assertions.Expect(metav1.IsControlledBy(cm, consumer)).To(BeTrue())
		for _, value := range cm.Data {
			assertions.Expect(value).NotTo(ContainSubstring("private-value"))
		}
		for key := range cm.Data {
			cm.Data[key] = "tampered"
			break
		}
		cm.Labels = nil
		assertions.Expect(c.Update(ctx, cm)).To(Succeed())
		assertions.Eventually(func() bool {
			got := &corev1.ConfigMap{}
			if c.Get(ctx, cmKey, got) != nil {
				return false
			}
			if len(got.Labels) == 0 {
				return false
			}
			for _, value := range got.Data {
				if value == "tampered" {
					return false
				}
			}
			return true
		}, proxyReconcileTimeout).Should(BeTrue())
	}
	// Spec edits update both existing publications through the default client.
	assertions.Eventually(func() error {
		updated := &praxisv1alpha1.Policy{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(policy), updated); err != nil {
			return err
		}
		updated.Spec.Document += "marker: policy-update\n"
		return c.Update(ctx, updated)
	}, proxyReconcileTimeout).Should(Succeed())
	assertions.Eventually(func() error {
		updated := &praxisv1alpha1.Proxy{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(consumer), updated); err != nil {
			return err
		}
		updated.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{
			Raw: []byte("{\"marker\":\"native-update\"}"),
		}
		return c.Update(ctx, updated)
	}, proxyReconcileTimeout).Should(Succeed())
	publications := []struct{ name, marker string }{{nativeName, "native-update"}, {policyName, "policy-update"}}
	for _, publication := range publications {
		assertions.Eventually(func() bool {
			got := &corev1.ConfigMap{}
			if c.Get(ctx, client.ObjectKey{Namespace: consumer.Namespace, Name: publication.name}, got) != nil {
				return false
			}
			for _, value := range got.Data {
				if strings.Contains(value, publication.marker) {
					return true
				}
			}
			return false
		}, proxyReconcileTimeout).Should(BeTrue(), "publication %s must contain %s", publication.name, publication.marker)
	}

}

func assertNoSourceOrDeploymentWrites(t *testing.T, writes <-chan string, path, consumer, inline string) {
	t.Helper()
	assertions := NewWithT(t)
	assertions.Consistently(func() bool {
		select {
		case write := <-writes:
			return write != path &&
				write != "/apis/apps/v1/namespaces/default/deployments/"+consumer &&
				write != "/apis/apps/v1/namespaces/default/deployments/"+inline
		default:
			return true
		}
	}, 500*time.Millisecond, 10*time.Millisecond).Should(BeTrue())
}

func TestCaptureFileSourceLogsShutdown(t *testing.T) {
	const writers = 8
	start := make(chan struct{})
	done := make(chan error, writers)
	var logs fileSourceLogWriter
	t.Run("capture", func(t *testing.T) {
		logs = captureFileSourceLogs(t, fake.NewClientBuilder().WithScheme(utils.NewScheme(t)).Build())
		for range 64 {
			data := []byte("reconciling proxy inline-secret-completed\n")
			if n, err := logs.Write(data); err != nil || n != len(data) {
				t.Fatalf("write active log: n=%d, err=%v", n, err)
			}
		}
		for range writers {
			go func() {
				<-start
				for range 64 {
					data := []byte("shutdown log\n")
					written, err := logs.Write(data)
					if err != nil {
						done <- fmt.Errorf("write shutdown log: n=%d: %w", written, err)
						return
					}
					if written != len(data) {
						done <- fmt.Errorf("write shutdown log: wrote %d of %d bytes", written, len(data))
						return
					}
				}
				done <- nil
			}()
		}
		// Release writers immediately before the collector's cleanup runs.
		t.Cleanup(func() { close(start) })
	})
	for range writers {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	data := []byte("late shutdown log\n")
	if n, err := logs.Write(data); err != nil || n != len(data) {
		t.Errorf("write after collection stopped: n=%d, err=%v", n, err)
	}
}

func captureFileSourceLogs(t *testing.T, c client.Client) fileSourceLogWriter {
	t.Helper()
	// An unbuffered send ensures completed writes have reached the collector.
	// Keep logs open: the manager can still log after Start returns.
	logs := make(chan string)
	stop := make(chan struct{})
	logResult := make(chan fileSourceLogResult, 1)
	go func() {
		var result fileSourceLogResult
		for {
			select {
			case line := <-logs:
				result.reconciled = result.reconciled ||
					(strings.Contains(line, "reconciling proxy") && strings.Contains(line, "inline-secret-"))
				result.leaked = result.leaked || strings.Contains(line, "private-value")
			case <-stop:
				logResult <- result
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		result := <-logResult
		if !result.reconciled {
			t.Error("manager logs did not capture a Secret consumer reconcile")
		}
		if result.leaked {
			t.Error("manager logs contained the Secret value")
		}
		var events corev1.EventList
		if err := c.List(context.Background(), &events); err != nil {
			t.Errorf("list events: %v", err)
		} else if strings.Contains(fmt.Sprintf("%+v", events.Items), "private-value") {
			t.Error("events contained the Secret value")
		}
	})
	return fileSourceLogWriter{logs: logs, stop: stop}
}
