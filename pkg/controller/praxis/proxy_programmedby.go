package praxis

import (
	"context"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// reconcilePolicyProgrammedBy records this proxy on the status of the
// policies its published configuration renders: each policy the render
// resolved gains the "{namespace}/{name}" of the proxy in ProgrammedBy
// and a Programmed=True condition reporting the generation the render
// consumed. Policies that still list this proxy in ProgrammedBy but
// are no longer referenced lose the entry, and a policy whose
// ProgrammedBy becomes empty reports Programmed=False with reason
// NotRendered.
func (r *ProxyReconciler) reconcilePolicyProgrammedBy(ctx context.Context, proxy *praxisv1alpha1.Proxy, renderedPolicies map[types.NamespacedName]renderedPolicy) error {
	proxyKey := client.ObjectKeyFromObject(proxy).String()

	// The index finds every policy that still records this proxy,
	// including ones in other namespaces the spec used to reference.
	var tracked praxisv1alpha1.PolicyList
	if err := r.List(ctx, &tracked, client.MatchingFields{IndexProgrammedBy: proxyKey}); err != nil {
		return fmt.Errorf("list policies tracking proxy: %w", err)
	}

	// Each policy's bookkeeping is an independent write; a failure on
	// one must not block the others. The errors are combined so the
	// reconcile still retries the failures.
	var errs []error
	for nn, state := range renderedPolicies {
		if err := r.recordProxyOnPolicy(ctx, nn, proxyKey, state); err != nil {
			errs = append(errs, err)
		}
	}
	for i := range tracked.Items {
		policy := &tracked.Items[i]
		if _, ok := renderedPolicies[types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name}]; ok {
			continue
		}
		if err := r.removeProxyFromPolicy(ctx, policy, proxyKey); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// recordProxyOnPolicy adds the proxy key to the policy's ProgrammedBy
// and sets its Programmed condition, unless the status already reports
// the generation the render consumed. A policy missing from the
// cluster was deleted after rendering resolved it, so there is nothing
// to record.
func (r *ProxyReconciler) recordProxyOnPolicy(ctx context.Context, nn types.NamespacedName, proxyKey string, rendered renderedPolicy) error {
	policy := &praxisv1alpha1.Policy{}
	if err := r.Get(ctx, nn, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get policy %s: %w", nn, err)
	}

	// A UID differing from the rendered one means the policy was
	// deleted and recreated between the render and this write —
	// including a recreation at the same generation number, which a
	// generation comparison cannot see. The rendered document belongs
	// to the previous incarnation, and no generation of the current
	// object is rendered, so fail and let the reconcile rerun the
	// render against the new object. A matching UID with a newer
	// generation is an ordinary edit: the rendered generation is
	// still the honest claim.
	if policy.UID != rendered.UID {
		return fmt.Errorf("policy %s was replaced during the reconcile: rendered uid %q, current uid %q",
			nn, rendered.UID, policy.UID)
	}

	tracked := slices.Contains(policy.Status.ProgrammedBy, proxyKey)
	cond := apimeta.FindStatusCondition(policy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if tracked && cond != nil && cond.Status == metav1.ConditionTrue &&
		cond.ObservedGeneration == rendered.Generation {
		return nil
	}

	patch := client.MergeFromWithOptions(policy.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if !tracked {
		policy.Status.ProgrammedBy = append(policy.Status.ProgrammedBy, proxyKey)
		slices.Sort(policy.Status.ProgrammedBy)
	}
	// The condition reports the generation the render consumed — the
	// generation whose document the published configuration contains —
	// never the policy's current generation: the render and this write
	// read the cache at different times, and a policy edit in between
	// must not make status claim an unrendered generation.
	apimeta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               praxisv1alpha1.ConditionTypeProgrammed,
		Status:             metav1.ConditionTrue,
		Reason:             reasonRendered,
		Message:            "Policy is rendered into published proxy configurations",
		ObservedGeneration: rendered.Generation,
	})
	if err := r.Status().Patch(ctx, policy, patch); err != nil {
		r.recorder().recordPolicyStatusConflict(writerProxy, err)
		// The Get read the cache, so the policy can be deleted before
		// the patch lands; a missing policy has nothing to record on.
		return client.IgnoreNotFound(fmt.Errorf("patch policy %s status: %w", nn, err))
	}
	return nil
}

// removeProxyFromPolicy drops the proxy key from the policy's
// ProgrammedBy; a policy left with no proxies reports Programmed=False
// with reason NotRendered.
func (r *ProxyReconciler) removeProxyFromPolicy(ctx context.Context, policy *praxisv1alpha1.Policy, proxyKey string) error {
	remaining := slices.DeleteFunc(slices.Clone(policy.Status.ProgrammedBy),
		func(entry string) bool { return entry == proxyKey })
	if len(remaining) == len(policy.Status.ProgrammedBy) {
		return nil
	}

	patch := client.MergeFromWithOptions(policy.DeepCopy(), client.MergeFromWithOptimisticLock{})
	policy.Status.ProgrammedBy = remaining
	if len(remaining) == 0 {
		setPolicyNotRenderedCondition(policy)
	}
	if err := r.Status().Patch(ctx, policy, patch); err != nil {
		r.recorder().recordPolicyStatusConflict(writerProxy, err)
		// The tracked list read the cache, so the policy can be gone
		// by the time this patch lands; a missing policy has nothing
		// left to untrack. Ignoring the NotFound avoids requeueing the
		// proxy until the cache drops the deleted policy.
		return client.IgnoreNotFound(fmt.Errorf("patch policy %s status: %w",
			types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name}, err))
	}
	return nil
}
