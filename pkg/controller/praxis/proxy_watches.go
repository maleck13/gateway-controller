package praxis

import (
	"context"
	"strings"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// mapSecretToProxies maps Secret metadata events to file and TLS consumers.
func (r *ProxyReconciler) mapSecretToProxies(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.mapFileSourceToProxies(ctx, obj, sourceKindSecret)
}

// mapServiceAccountToProxies returns the proxies whose spec explicitly
// selects the ServiceAccount the event carries. The index key is
// "namespace/name", so only same-namespace proxies are returned.
func (r *ProxyReconciler) mapServiceAccountToProxies(ctx context.Context, obj client.Object) []reconcile.Request {
	saKey := client.ObjectKeyFromObject(obj).String()
	var proxies praxisv1alpha1.ProxyList
	if err := r.List(ctx, &proxies, client.MatchingFields{IndexServiceAccountRef: saKey}); err != nil {
		log.FromContext(ctx).Error(err, "list proxies referencing service account", "serviceAccount", saKey)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(proxies.Items))
	for i := range proxies.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: proxies.Items[i].Namespace,
				Name:      proxies.Items[i].Name,
			},
		})
	}
	return requests
}

// ignoreStatusOnlyProxyUpdates skips reconciles for Proxy updates that
// changed only status: reconciling the controller's own status write
// just repeats the same render against unchanged inputs. Spec and
// other metadata changes still pass through, as does the periodic
// resync — it carries the same object on both sides, so it is matched
// on resourceVersion rather than filtered as an unchanged object.
func ignoreStatusOnlyProxyUpdates() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldProxy, oldOK := e.ObjectOld.(*praxisv1alpha1.Proxy)
			newProxy, newOK := e.ObjectNew.(*praxisv1alpha1.Proxy)
			if !oldOK || !newOK {
				return true
			}
			if oldProxy.ResourceVersion == newProxy.ResourceVersion {
				return true
			}
			return !statusOnlyProxyUpdate(oldProxy, newProxy)
		},
	}
}

// statusOnlyProxyUpdate reports whether an update changed only the
// proxy's status.
//
// Proxy models status as a subresource, so the API server bumps
// generation on writes to spec and on nothing else: an unchanged
// generation rules out a spec change without walking the filter
// chains. What remains is metadata — labels, annotations, finalizers,
// owner references, a deletion timestamp — compared with the two
// fields every write touches zeroed. This runs on every Proxy update
// event the informer delivers, so it compares metadata in place
// rather than deep-copying the object to clear its status.
func statusOnlyProxyUpdate(oldProxy, newProxy *praxisv1alpha1.Proxy) bool {
	if oldProxy.Generation != newProxy.Generation {
		return false
	}
	// Shallow struct copies: the assignments below rebind the copies'
	// own fields, and nothing here mutates the maps and slices the
	// copies share with the informer's objects.
	oldMeta, newMeta := oldProxy.ObjectMeta, newProxy.ObjectMeta
	oldMeta.ResourceVersion, newMeta.ResourceVersion = "", ""
	oldMeta.ManagedFields, newMeta.ManagedFields = nil, nil
	return apiequality.Semantic.DeepEqual(oldMeta, newMeta)
}

// enqueuePolicyCreateProxies maps a Policy create event to the
// proxies referencing the policy. A deleted and recreated policy is
// replaced, not updated: the replacement is announced only by a
// create event, so referencing proxies must be enqueued to render
// the new incarnation's document and record its UID. The same
// mapping picks up proxies referencing a policy that did not exist
// when they last rendered.
func (r *ProxyReconciler) enqueuePolicyCreateProxies(ctx context.Context, e event.CreateEvent, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	policy, ok := e.Object.(*praxisv1alpha1.Policy)
	if !ok {
		return
	}
	for _, req := range r.referencingProxies(ctx, policy) {
		queue.Add(req)
	}
}

// enqueuePolicyDeleteProxies maps a Policy delete event to the proxies
// whose published configuration still renders it. The policy's own
// bookkeeping dies with it, but the proxy side outlives the deletion:
// its ConfigMap still embeds the document and its status still reports
// Accepted=True, and no other watch enqueues it. Each enqueued proxy
// re-renders, fails on the missing reference and reports
// ConfigRenderError while the last valid configuration stays
// published. A delete and recreate can surface that state in between,
// though one close enough together is collapsed by the workqueue into
// a single reconcile that sees only the replacement. IndexPolicyRef
// indexes Proxy objects, so it still resolves once the Policy is gone.
func (r *ProxyReconciler) enqueuePolicyDeleteProxies(ctx context.Context, e event.DeleteEvent, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	policy, ok := e.Object.(*praxisv1alpha1.Policy)
	if !ok {
		return
	}
	for _, req := range r.referencingProxies(ctx, policy) {
		queue.Add(req)
	}
}

// enqueuePolicyUpdateProxies maps a Policy update event to the proxies
// that must reconcile because of it.
func (r *ProxyReconciler) enqueuePolicyUpdateProxies(ctx context.Context, e event.UpdateEvent, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	oldPolicy, oldOK := e.ObjectOld.(*praxisv1alpha1.Policy)
	newPolicy, newOK := e.ObjectNew.(*praxisv1alpha1.Policy)
	if !oldOK || !newOK {
		return
	}
	for _, req := range r.mapPolicyUpdateToProxies(ctx, oldPolicy, newPolicy) {
		queue.Add(req)
	}
}

// mapPolicyUpdateToProxies returns the proxies to reconcile for a
// policy update:
//
//   - A spec change (generation bump) enqueues every proxy that
//     currently references the policy, so their renders pick up the
//     new document.
//   - A ProgrammedBy membership change enqueues only the proxies whose
//     membership changed. The bookkeeping lists tracked policies
//     through the cache, so a tracking write can land after the
//     reconciling proxy has already missed it; the delayed observation
//     of that write re-enqueues the proxy to clean up after itself.
//   - Unrelated status changes enqueue nothing.
//
// One informer update can combine a spec change with a membership
// change, so the branches are evaluated independently. A proxy can
// land in both sets; the workqueue deduplicates identical requests.
func (r *ProxyReconciler) mapPolicyUpdateToProxies(ctx context.Context, oldPolicy, newPolicy *praxisv1alpha1.Policy) []reconcile.Request {
	var requests []reconcile.Request
	if newPolicy.Generation != oldPolicy.Generation {
		requests = append(requests, r.referencingProxies(ctx, newPolicy)...)
	}
	for _, key := range programmedByDifference(oldPolicy.Status.ProgrammedBy, newPolicy.Status.ProgrammedBy) {
		if nn, ok := parseProxyKey(key); ok {
			requests = append(requests, reconcile.Request{NamespacedName: nn})
		}
	}
	return requests
}

// referencingProxies returns a request for every proxy whose filter
// chains currently reference the policy.
func (r *ProxyReconciler) referencingProxies(ctx context.Context, policy *praxisv1alpha1.Policy) []reconcile.Request {
	policyKey := client.ObjectKeyFromObject(policy).String()
	var proxies praxisv1alpha1.ProxyList
	if err := r.List(ctx, &proxies, client.MatchingFields{IndexPolicyRef: policyKey}); err != nil {
		log.FromContext(ctx).Error(err, "list proxies referencing policy", "policy", policyKey)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(proxies.Items))
	for i := range proxies.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: proxies.Items[i].Namespace,
				Name:      proxies.Items[i].Name,
			},
		})
	}
	return requests
}

// programmedByDifference returns the entries whose membership differs
// between two ProgrammedBy lists.
func programmedByDifference(oldEntries, newEntries []string) []string {
	inOld := make(map[string]bool, len(oldEntries))
	for _, entry := range oldEntries {
		inOld[entry] = true
	}
	inNew := make(map[string]bool, len(newEntries))
	for _, entry := range newEntries {
		inNew[entry] = true
	}
	var diff []string
	for _, entry := range oldEntries {
		if !inNew[entry] {
			diff = append(diff, entry)
		}
	}
	for _, entry := range newEntries {
		if !inOld[entry] {
			diff = append(diff, entry)
		}
	}
	return diff
}

// parseProxyKey splits a "{namespace}/{name}" ProgrammedBy entry.
// Status is user-writable, so malformed entries are skipped rather
// than enqueued.
func parseProxyKey(key string) (types.NamespacedName, bool) {
	namespace, name, found := strings.Cut(key, "/")
	if !found || namespace == "" || name == "" || strings.Contains(name, "/") {
		return types.NamespacedName{}, false
	}
	return types.NamespacedName{Namespace: namespace, Name: name}, true
}
