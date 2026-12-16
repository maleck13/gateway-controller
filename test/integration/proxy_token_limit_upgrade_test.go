package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
	"github.com/praxis-proxy/gateway-controller/test/utils"
)

// An inventory accepted before the limit remains readable and receives full
// status after the CRD is tightened. This uses a separate API server so schema
// changes cannot interfere with the integration suite.
func TestTokenInventorySchemaUpgrade(t *testing.T) {
	gom := NewWithT(t)
	ctx := t.Context()
	c, cfg := utils.StartEnvtest(t)
	crds, err := apiextensionsclient.NewForConfig(cfg)
	gom.Expect(err).NotTo(HaveOccurred())
	crdClient := crds.ApiextensionsV1().CustomResourceDefinitions()
	crd, err := crdClient.Get(ctx, "proxies.praxis.io", metav1.GetOptions{})
	gom.Expect(err).NotTo(HaveOccurred())
	version := &crd.Spec.Versions[0]
	spec := version.Schema.OpenAPIV3Schema.Properties["spec"]
	inventory := spec.Properties["serviceAccountTokens"]
	gom.Expect(inventory.MaxItems).NotTo(BeNil())
	gom.Expect(*inventory.MaxItems).To(Equal(int64(64)))
	inventory.MaxItems = nil
	spec.Properties["serviceAccountTokens"] = inventory
	version.Schema.OpenAPIV3Schema.Properties["spec"] = spec
	_, err = crdClient.Update(ctx, crd, metav1.UpdateOptions{})
	gom.Expect(err).NotTo(HaveOccurred())

	proxy := &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-token-inventory", Namespace: "default"},
		Spec:       validProxySpec(),
	}
	proxy.Spec.ServiceAccountName = "legacy-token-worker"
	proxy.Spec.ServiceAccountTokens = tokenDeclarations(65)
	gom.Eventually(func() error { return c.Create(ctx, proxy, client.DryRunAll) }, 15*time.Second).Should(Succeed())
	gom.Expect(c.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name: proxy.Spec.ServiceAccountName, Namespace: proxy.Namespace,
	}})).To(Succeed())
	gom.Expect(c.Create(ctx, proxy)).To(Succeed())

	crd, err = crdClient.Get(ctx, crd.Name, metav1.GetOptions{})
	gom.Expect(err).NotTo(HaveOccurred())
	version = &crd.Spec.Versions[0]
	spec = version.Schema.OpenAPIV3Schema.Properties["spec"]
	inventory = spec.Properties["serviceAccountTokens"]
	inventory.MaxItems = new(int64(64))
	spec.Properties["serviceAccountTokens"] = inventory
	version.Schema.OpenAPIV3Schema.Properties["spec"] = spec
	_, err = crdClient.Update(ctx, crd, metav1.UpdateOptions{})
	gom.Expect(err).NotTo(HaveOccurred())
	gom.Eventually(func() bool {
		candidate := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{Name: "new-oversized", Namespace: "default"}, Spec: proxy.Spec,
		}
		return apierrors.IsInvalid(c.Create(ctx, candidate, client.DryRunAll))
	}, 15*time.Second).Should(BeTrue())

	options := praxis.ManagerOptions(utils.NewScheme(t), "0", "", false)
	// Other tests in this process also register controllers with these names.
	options.Controller.SkipNameValidation = new(true)
	mgr, err := ctrl.NewManager(cfg, options)
	gom.Expect(err).NotTo(HaveOccurred())
	gom.Expect(praxis.AddToManager(mgr, praxis.Options{})).To(Succeed())
	managerCtx, stopManager := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(managerCtx) }()
	t.Cleanup(func() {
		stopManager()
		if err := <-done; err != nil {
			t.Errorf("stop manager: %v", err)
		}
	})
	gom.Expect(mgr.GetCache().WaitForCacheSync(managerCtx)).To(BeTrue())
	key := client.ObjectKeyFromObject(proxy)
	checkStatus := func(count int) {
		t.Helper()
		gom.Eventually(func(assert Gomega) {
			current := &praxisv1alpha1.Proxy{}
			assert.Expect(c.Get(ctx, key, current)).To(Succeed())
			assert.Expect(current.Spec.ServiceAccountTokens).To(HaveLen(count))
			assert.Expect(current.Status.ServiceAccountTokens).To(HaveLen(count))
			for i, token := range current.Status.ServiceAccountTokens {
				assert.Expect(token.Name).To(Equal(fmt.Sprintf("token-%02d", i)))
				assert.Expect(token.ObservedGeneration).To(Equal(current.Generation))
				assert.Expect(token.ReferenceStatus).To(Equal(praxisv1alpha1.TokenUnreferenced))
				assert.Expect(token.ReferenceCount).NotTo(BeNil())
				assert.Expect(*token.ReferenceCount).To(BeZero())
			}
		}, 30*time.Second).Should(Succeed())
	}
	checkStatus(65)
	gom.Eventually(func() error {
		current := &praxisv1alpha1.Proxy{}
		if err := c.Get(ctx, key, current); err != nil {
			return err
		}
		current.Spec.ServiceAccountTokens = current.Spec.ServiceAccountTokens[:64]
		return c.Update(ctx, current)
	}, 15*time.Second).Should(Succeed())
	checkStatus(64)
}
