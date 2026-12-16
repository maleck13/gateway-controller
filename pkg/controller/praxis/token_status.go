package praxis

import (
	"context"
	"errors"
	"slices"
	"strings"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const maxTokenReferenceLogs = 20

const defaultServiceAccountName = "default"

func (r *ProxyReconciler) finishTokenObservations(ctx context.Context, proxy *praxisv1alpha1.Proxy,
	skip, readyPublished bool, blocked string, published bool, failure string,
) error {
	if skip {
		return nil
	}
	var err error
	if !readyPublished {
		err = r.refreshBlockedReadyStatus(ctx, proxy, blocked)
	}
	return errors.Join(err, r.refreshTokenProjectionStatus(ctx, proxy, published, failure))
}

// prepareTokenReferences withdraws obsolete tokens before recording discovery.
// It skips status writes if withdrawal could not establish Proxy identity.
func (r *ProxyReconciler) prepareTokenReferences(ctx context.Context, proxy *praxisv1alpha1.Proxy) (*policySnapshotReader, string, bool, error) {
	withdrawErr := r.withdrawServiceAccountTokens(ctx, proxy)
	var withdrawal *withdrawalError
	if errors.As(withdrawErr, &withdrawal) && withdrawal.unsafeStatus {
		return nil, "", true, withdrawErr
	}
	before := proxy.DeepCopy()
	reader := newPolicySnapshotReader(r.Client)
	failure := ""
	if withdrawErr == nil {
		proxy.Status.ServiceAccountTokens = discoverTokenReferences(ctx, reader, proxy)
	} else {
		proxy.Status.ServiceAccountTokens = unknownTokenReferences(proxy)
		if errors.As(withdrawErr, &withdrawal) && withdrawal.read {
			failure = praxisv1alpha1.TokenProjectionsReasonReadFailed
		} else {
			failure = praxisv1alpha1.TokenProjectionsReasonApplyFailed
		}
	}
	if !apiequality.Semantic.DeepEqual(before.Status, proxy.Status) {
		if err := r.Status().Patch(ctx, proxy, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return reader, failure, false, errors.Join(withdrawErr, err)
		}
	}
	return reader, failure, false, withdrawErr
}

type policySnapshot struct {
	policy *praxisv1alpha1.Policy
	err    error
}

// policySnapshotReader shares successful and failed lookups across discovery and rendering.
type policySnapshotReader struct {
	client.Reader
	policies map[types.NamespacedName]policySnapshot
}

func newPolicySnapshotReader(reader client.Reader) *policySnapshotReader {
	return &policySnapshotReader{Reader: reader, policies: make(map[types.NamespacedName]policySnapshot)}
}

func (r *policySnapshotReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	policy, ok := obj.(*praxisv1alpha1.Policy)
	if !ok {
		return r.Reader.Get(ctx, key, obj, opts...)
	}
	snapshot, found := r.policies[key]
	if !found {
		snapshot.policy = &praxisv1alpha1.Policy{}
		snapshot.err = r.Reader.Get(ctx, key, snapshot.policy, opts...)
		r.policies[key] = snapshot
	}
	if snapshot.err == nil {
		snapshot.policy.DeepCopyInto(policy)
	}
	return snapshot.err
}

// discoverTokenReferences counts declarations, independently of configuration rendering.
func discoverTokenReferences(ctx context.Context, reader client.Reader, proxy *praxisv1alpha1.Proxy) []praxisv1alpha1.ServiceAccountTokenStatus {
	if len(proxy.Spec.ServiceAccountTokens) == 0 {
		return nil
	}
	counts := make(map[string]int32, len(proxy.Spec.ServiceAccountTokens))
	for _, token := range proxy.Spec.ServiceAccountTokens {
		counts[token.Name] = 0
	}
	complete := true
	policies := make(map[types.NamespacedName]policySnapshot)
	logged, omitted := 0, 0
	logger := log.FromContext(ctx).V(1)
	count := func(files []praxisv1alpha1.FileReference, chain, filter string, policy types.NamespacedName) {
		for _, file := range files {
			if file.ServiceAccountTokenRef == nil {
				continue
			}
			name := file.ServiceAccountTokenRef.Name
			if _, declared := counts[name]; declared {
				counts[name]++
			}
			if logged < maxTokenReferenceLogs {
				logger.Info("service account token reference", "proxyNamespace", proxy.Namespace, "proxyName", proxy.Name, "projection", name, "chain", chain, "filter", filter, "alias", file.Name, "policyNamespace", policy.Namespace, "policyName", policy.Name)
				logged++
			} else {
				omitted++
			}
		}
	}
	for _, chain := range proxy.Spec.FilterChains {
		for _, entry := range chain.Filters {
			if entry.InlineFilter != nil {
				count(entry.InlineFilter.Files, chain.Name, entry.Name, types.NamespacedName{})
				continue
			}
			if !isPolicyRef(entry.Ref) {
				continue
			}
			key := types.NamespacedName{Namespace: refNamespace(entry.Ref, proxy.Namespace), Name: entry.Ref.Name}
			snapshot, found := policies[key]
			if !found {
				snapshot.policy = &praxisv1alpha1.Policy{}
				snapshot.err = reader.Get(ctx, key, snapshot.policy)
				policies[key] = snapshot
			}
			if snapshot.err != nil {
				complete = false
				continue
			}
			count(snapshot.policy.Spec.Files, chain.Name, entry.Name, key)
		}
	}
	if !complete || omitted > 0 {
		logger.Info("service account token reference discovery", "proxyNamespace", proxy.Namespace, "proxyName", proxy.Name, "incomplete", !complete, "omitted", omitted)
	}
	result := make([]praxisv1alpha1.ServiceAccountTokenStatus, 0, len(counts))
	for name, count := range counts {
		status := praxisv1alpha1.ServiceAccountTokenStatus{Name: name, ObservedGeneration: proxy.Generation}
		switch {
		case count > 0:
			status.ReferenceStatus = praxisv1alpha1.TokenReferenced
		case complete:
			status.ReferenceStatus = praxisv1alpha1.TokenUnreferenced
		default:
			status.ReferenceStatus = praxisv1alpha1.TokenReferenceUnknown
		}
		if complete {
			status.ReferenceCount = new(count)
		}
		result = append(result, status)
	}
	slices.SortFunc(result, func(a, b praxisv1alpha1.ServiceAccountTokenStatus) int { return strings.Compare(a.Name, b.Name) })
	return result
}

func unknownTokenReferences(proxy *praxisv1alpha1.Proxy) []praxisv1alpha1.ServiceAccountTokenStatus {
	if len(proxy.Spec.ServiceAccountTokens) == 0 {
		return nil
	}
	result := make([]praxisv1alpha1.ServiceAccountTokenStatus, 0, len(proxy.Spec.ServiceAccountTokens))
	for _, token := range proxy.Spec.ServiceAccountTokens {
		result = append(result, praxisv1alpha1.ServiceAccountTokenStatus{Name: token.Name, ReferenceStatus: praxisv1alpha1.TokenReferenceUnknown, ObservedGeneration: proxy.Generation})
	}
	slices.SortFunc(result, func(a, b praxisv1alpha1.ServiceAccountTokenStatus) int { return strings.Compare(a.Name, b.Name) })
	return result
}

// refreshTokenProjectionStatus reads the stored Deployment and patches only a
// current Proxy. A failed write takes precedence over a matching old template.
func (r *ProxyReconciler) refreshTokenProjectionStatus(ctx context.Context, reconciled *praxisv1alpha1.Proxy, published bool, failure string) error {
	var proxy praxisv1alpha1.Proxy
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(reconciled), &proxy); err != nil {
		return client.IgnoreNotFound(err)
	}
	if proxy.UID != reconciled.UID || proxy.Generation != reconciled.Generation {
		return nil
	}
	relevant := proxy.Spec.ServiceAccountName != "" || len(proxy.Spec.ServiceAccountTokens) > 0
	existing := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
	if !relevant && existing == nil && published {
		return nil
	}
	before := proxy.DeepCopy()
	var readErr error
	if !relevant && published {
		apimeta.RemoveStatusCondition(&proxy.Status.Conditions, praxisv1alpha1.ConditionTypeTokenProjectionsApplied)
	} else {
		status, reason, message := metav1.ConditionFalse, praxisv1alpha1.TokenProjectionsReasonNotApplied, "Deployment template does not match the requested identity and token projections"
		var deploy appsv1.Deployment
		err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(&proxy), &deploy)
		if !relevant && existing == nil {
			if err != nil {
				return client.IgnoreNotFound(err)
			}
			// An interrupted publication may leave identity or tokens behind
			// before the first condition was recorded. Only owned state counts.
			if !ownedByProxy(&deploy, &proxy) || tokenTemplateMatches(&deploy, &proxy.Spec) {
				return nil
			}
		}
		switch {
		case failure == praxisv1alpha1.TokenProjectionsReasonApplyFailed:
			reason, message = praxisv1alpha1.TokenProjectionsReasonApplyFailed, "Failed to apply the Deployment template"
		case failure == praxisv1alpha1.TokenProjectionsReasonReadFailed:
			status, reason, message = metav1.ConditionUnknown, praxisv1alpha1.TokenProjectionsReasonReadFailed, "Unable to read the Deployment template"
		case apierrors.IsNotFound(err):
			reason, message = praxisv1alpha1.TokenProjectionsReasonDeploymentNotFound, "Owned Deployment not found"
		case err != nil:
			status, reason, message = metav1.ConditionUnknown, praxisv1alpha1.TokenProjectionsReasonReadFailed, "Unable to read the Deployment template"
			readErr = err
		case !ownedByProxy(&deploy, &proxy):
			reason, message = praxisv1alpha1.TokenProjectionsReasonDeploymentNotFound, "Owned Deployment not found"
		case tokenTemplateMatches(&deploy, &proxy.Spec):
			status, reason, message = metav1.ConditionTrue, praxisv1alpha1.TokenProjectionsReasonApplied, "Deployment template matches the requested identity and token projections"
		}
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{Type: praxisv1alpha1.ConditionTypeTokenProjectionsApplied, Status: status, Reason: reason, Message: message, ObservedGeneration: proxy.Generation})
	}
	if apiequality.Semantic.DeepEqual(before.Status, proxy.Status) {
		return readErr
	}
	return errors.Join(readErr, r.Status().Patch(ctx, &proxy, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})))
}

func ownedByProxy(deploy *appsv1.Deployment, proxy *praxisv1alpha1.Proxy) bool {
	owner := metav1.GetControllerOf(deploy)
	return owner != nil && owner.APIVersion == praxisv1alpha1.GroupVersion.String() && owner.Kind == "Proxy" && owner.Name == proxy.Name && owner.UID == proxy.UID && proxy.UID != ""
}

func tokenTemplateMatches(deploy *appsv1.Deployment, spec *praxisv1alpha1.ProxySpec) bool {
	account := spec.ServiceAccountName
	if account == "" {
		account = defaultServiceAccountName
	}
	actual := deploy.Spec.Template.Spec.ServiceAccountName
	if actual == "" {
		actual = defaultServiceAccountName
	}
	if actual != account || !hasDesiredTokenProjections(deploy, spec) {
		return false
	}
	plans, err := planServiceAccountTokens(spec.ServiceAccountTokens)
	if err != nil {
		return false
	}
	desired := make(map[string]struct{}, len(plans))
	for _, plan := range plans {
		desired[plan.Volume.Name] = struct{}{}
	}
	pod := &deploy.Spec.Template.Spec
	for _, volume := range pod.Volumes {
		if dedicatedTokenVolume(volume) {
			if _, exists := desired[volume.Name]; !exists {
				return false
			}
		}
	}
	return true
}
