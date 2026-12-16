package praxis

import (
	"context"
	"errors"
	"reflect"
	"testing"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestTokenProjectionConditionDetectsPendingIdentityRemovalWithoutPriorStatus(t *testing.T) {
	proxy, deployment := withdrawalFixture(t)
	proxy.Generation = 9
	proxy.Spec.ServiceAccountName = ""
	proxy.Spec.ServiceAccountTokens = nil
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte(`{"name":"invalid"}`)}
	if condition := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied); condition != nil {
		t.Fatalf("fixture must have no prior token observation: %+v", condition)
	}
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, deployment).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
	var current praxisv1alpha1.Proxy
	for attempt := range 2 {
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if err := cl.Get(t.Context(), req.NamespacedName, &current); err != nil {
			t.Fatal(err)
		}
		accepted := apimeta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
		if accepted == nil || accepted.Status != metav1.ConditionFalse || accepted.Reason != "ConfigRenderError" || accepted.ObservedGeneration != proxy.Generation {
			t.Fatalf("attempt %d: render rejection = %+v", attempt, accepted)
		}
		var stored appsv1.Deployment
		if err := cl.Get(t.Context(), req.NamespacedName, &stored); err != nil {
			t.Fatal(err)
		}
		pod := &stored.Spec.Template.Spec
		if pod.ServiceAccountName != "identity" {
			t.Fatalf("attempt %d: pending ServiceAccount = %q", attempt, pod.ServiceAccountName)
		}
		if len(pod.Volumes) != 1 || pod.Volumes[0].Name != "default-token" || len(pod.Containers[0].VolumeMounts) != 1 || pod.Containers[0].VolumeMounts[0].Name != "default-token" {
			t.Fatalf("attempt %d: named tokens were not withdrawn: %+v", attempt, pod)
		}
		assertTokenProjectionsNotApplied(t, &current, proxy.Generation)
	}

	current.Spec.FilterChains[0].Filters[0].InlineFilter.Config = nil
	current.Generation++
	if err := cl.Update(t.Context(), &current); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), req.NamespacedName, &current); err != nil {
		t.Fatal(err)
	}
	programmed := apimeta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if programmed == nil || programmed.Status != metav1.ConditionTrue || programmed.Reason != "ConfigPublished" || programmed.ObservedGeneration != current.Generation {
		t.Fatalf("recovery publication = %+v", programmed)
	}
	if condition := apimeta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied); condition != nil {
		t.Fatalf("condition remains after empty publication: %+v", condition)
	}
	var stored appsv1.Deployment
	if err := cl.Get(t.Context(), req.NamespacedName, &stored); err != nil {
		t.Fatal(err)
	}
	if account := stored.Spec.Template.Spec.ServiceAccountName; account != "" && account != defaultServiceAccountName {
		t.Fatalf("old identity remains after publication: %q", account)
	}
}

func TestTokenProjectionConditionPreservesObservationAfterStaleDeploymentFailure(t *testing.T) {
	proxy := guardTestProxy()
	proxy.Generation = 1
	proxy.Spec.ServiceAccountName = "identity"
	proxy.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{Name: "api"}}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "identity", Namespace: proxy.Namespace}}
	writeErr := errors.New("deployment update failed")
	failWrite := false
	advanced := false
	originalImage := proxy.Spec.Image
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, account).
		WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok && failWrite {
				var current praxisv1alpha1.Proxy
				if err := c.Get(ctx, client.ObjectKeyFromObject(proxy), &current); err != nil {
					return err
				}
				if current.Generation != 2 {
					t.Fatalf("Deployment write must race generation 2, got %d", current.Generation)
				}
				current.Spec.Image = originalImage
				current.Generation = 3
				if err := c.Update(ctx, &current); err != nil {
					return err
				}
				advanced = true
				return writeErr
			}
			return c.Update(ctx, obj, opts...)
		}}).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), req.NamespacedName, proxy); err != nil {
		t.Fatal(err)
	}
	previous := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied).DeepCopy()
	if previous == nil || previous.Status != metav1.ConditionTrue || previous.Reason != praxisv1alpha1.TokenProjectionsReasonApplied || previous.ObservedGeneration != 1 {
		t.Fatalf("initial observation = %+v", previous)
	}
	proxy.Spec.Image = "example.invalid/updated-image:latest"
	proxy.Generation = 2
	if err := cl.Update(t.Context(), proxy); err != nil {
		t.Fatal(err)
	}
	failWrite = true
	if _, err := r.Reconcile(t.Context(), req); !errors.Is(err, writeErr) {
		t.Fatalf("expected Deployment write failure, got %v", err)
	}
	var current praxisv1alpha1.Proxy
	if err := cl.Get(t.Context(), req.NamespacedName, &current); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
	if !advanced || current.Generation != 3 || !reflect.DeepEqual(condition, previous) {
		t.Fatalf("stale failure changed observation at live generation %d: got %+v, want %+v (edit injected: %t)", current.Generation, condition, previous, advanced)
	}
}

func TestTokenProjectionConditionReportsUnmountedObsoleteTokenOnRejectedEdit(t *testing.T) {
	proxy, deployment := withdrawalFixture(t)
	proxy.Generation = 5
	proxy.Spec.ServiceAccountName = "identity"
	proxy.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte(`{"name":"invalid"}`)}
	plans, err := planServiceAccountTokens(proxy.Spec.ServiceAccountTokens)
	if err != nil {
		t.Fatal(err)
	}
	// The desired token has its canonical mount. The obsolete token has none,
	// so conservative withdrawal must leave its dedicated volume untouched.
	deployment.Spec.Template.Spec.Containers = []corev1.Container{{Name: containerName, VolumeMounts: []corev1.VolumeMount{plans[0].Mount}}}
	before := deployment.DeepCopy()
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy, deployment).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(proxy)}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	var current praxisv1alpha1.Proxy
	if err := cl.Get(t.Context(), req.NamespacedName, &current); err != nil {
		t.Fatal(err)
	}
	var stored appsv1.Deployment
	if err := cl.Get(t.Context(), req.NamespacedName, &stored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored.Spec, before.Spec) {
		t.Fatal("conservative withdrawal changed unidentified token volume")
	}
	accepted := apimeta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
	if accepted == nil || accepted.Status != metav1.ConditionFalse || accepted.Reason != "ConfigRenderError" || accepted.ObservedGeneration != proxy.Generation {
		t.Fatalf("render rejection = %+v", accepted)
	}
	assertTokenProjectionsNotApplied(t, &current, proxy.Generation)
}

func assertTokenProjectionsNotApplied(t *testing.T, proxy *praxisv1alpha1.Proxy, generation int64) {
	t.Helper()
	condition := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != praxisv1alpha1.TokenProjectionsReasonNotApplied || condition.ObservedGeneration != generation || condition.Message == "" {
		t.Fatalf("pending identity or token projection update = %+v", condition)
	}
}

func TestTokenProjectionConditionInfersRelevanceFromOwnedTemplate(t *testing.T) {
	for _, tc := range []struct {
		name, scenario, reason string
		prior, published       bool
		wantError              bool
		deploymentReads        int
	}{
		{name: "empty account", deploymentReads: 1},
		{name: "default account", scenario: "default", deploymentReads: 1},
		{name: "pending identity", scenario: "identity", reason: praxisv1alpha1.TokenProjectionsReasonNotApplied, deploymentReads: 1},
		{name: "pending unmounted token", scenario: "token", reason: praxisv1alpha1.TokenProjectionsReasonNotApplied, deploymentReads: 1},
		{name: "missing", scenario: "missing", deploymentReads: 1},
		{name: "foreign identity and tokens", scenario: "foreign", deploymentReads: 1},
		{name: "discovery read failure", scenario: "read", wantError: true, deploymentReads: 1},
		{name: "known feature read failure", scenario: "read", prior: true, reason: praxisv1alpha1.TokenProjectionsReasonReadFailed, wantError: true, deploymentReads: 1},
		{name: "published empty spec", published: true},
		{name: "publication removes prior condition", prior: true, published: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, deployment := withdrawalFixture(t)
			proxy.Generation = 7
			proxy.Spec.ServiceAccountName = ""
			proxy.Spec.ServiceAccountTokens = nil
			if tc.prior {
				proxy.Status.Conditions = []metav1.Condition{{Type: praxisv1alpha1.ConditionTypeTokenProjectionsApplied, Status: metav1.ConditionTrue, Reason: praxisv1alpha1.TokenProjectionsReasonApplied, Message: "previous observation", ObservedGeneration: 6, LastTransitionTime: metav1.Now()}}
			}
			pod := &deployment.Spec.Template.Spec
			pod.ServiceAccountName = ""
			pod.DeprecatedServiceAccount = ""
			pod.Volumes = nil
			pod.Containers = []corev1.Container{{Name: containerName}}
			switch tc.scenario {
			case "default":
				pod.ServiceAccountName = defaultServiceAccountName
			case "identity", "foreign":
				pod.ServiceAccountName = "identity"
			case "token":
				plans, err := planServiceAccountTokens([]praxisv1alpha1.ServiceAccountToken{{Name: "obsolete"}})
				if err != nil {
					t.Fatal(err)
				}
				pod.Volumes = []corev1.Volume{plans[0].Volume}
			}
			if tc.scenario == "foreign" {
				deployment.OwnerReferences[0].UID = "foreign"
				plans, err := planServiceAccountTokens([]praxisv1alpha1.ServiceAccountToken{{Name: "obsolete"}})
				if err != nil {
					t.Fatal(err)
				}
				pod.Volumes = []corev1.Volume{plans[0].Volume}
			}
			objects := []client.Object{proxy}
			if tc.scenario != "missing" {
				objects = append(objects, deployment)
			}
			reads := 0
			readErr := errors.New("deployment discovery failed")
			cl := proxyTestClientBuilder(proxyTestScheme(t)).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*appsv1.Deployment); ok {
						reads++
						if tc.scenario == "read" {
							return readErr
						}
					}
					return c.Get(ctx, key, obj, opts...)
				}}).Build()
			r := &ProxyReconciler{Client: cl, APIReader: cl}
			err := r.refreshTokenProjectionStatus(t.Context(), proxy, tc.published, "")
			if (err != nil) != tc.wantError || (tc.wantError && !errors.Is(err, readErr)) {
				t.Fatalf("refresh error = %v, want read error: %t", err, tc.wantError)
			}
			if reads != tc.deploymentReads {
				t.Fatalf("Deployment reads = %d, want %d", reads, tc.deploymentReads)
			}
			var current praxisv1alpha1.Proxy
			if err := cl.Get(t.Context(), client.ObjectKeyFromObject(proxy), &current); err != nil {
				t.Fatal(err)
			}
			condition := apimeta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
			if tc.reason == "" {
				if condition != nil {
					t.Fatalf("unexpected feature condition: %+v", condition)
				}
				return
			}
			status := metav1.ConditionFalse
			if tc.reason == praxisv1alpha1.TokenProjectionsReasonReadFailed {
				status = metav1.ConditionUnknown
			}
			if condition == nil || condition.Status != status || condition.Reason != tc.reason || condition.ObservedGeneration != proxy.Generation || condition.Message == "" {
				t.Fatalf("condition = %+v, want %s/%s at generation %d", condition, status, tc.reason, proxy.Generation)
			}
		})
	}
}
