package praxis

import (
	"context"
	"errors"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const (
	reasonConfigMapPublicationFailed       = "ConfigMapPublicationFailed"
	reasonPolicyDocumentsPublicationFailed = "PolicyDocumentsPublicationFailed"
	reasonDeploymentPublicationFailed      = "DeploymentPublicationFailed"
	reasonServicePublicationFailed         = "ServicePublicationFailed"

	containerName                 = "praxis"
	defaultTerminationGracePeriod = int64(30)
	// volumeDefaultMode mirrors the mode the API server defaults
	// ConfigMap and Secret volumes to when it is left unset.
	volumeDefaultMode = 0o644
	// unresolvedRefRequeueInterval polls for referenced objects that do
	// not exist yet or whose updates are not watched: secretEnv-only
	// Secrets have no watch and rely on this poll, while listener TLS
	// Secrets, file-referenced Secrets/ConfigMaps, and explicit
	// ServiceAccounts have metadata watches (this poll backstops them).
	unresolvedRefRequeueInterval = 30 * time.Second
	// configMapPruneRequeueInterval backstops the prune of an orphaned
	// config ConfigMap that survived a reconcile because its Deployment
	// had not yet rolled out: the owned Deployment's status updates
	// normally re-trigger reconciliation as the rollout proceeds, but
	// this polls as a safety net in case that signal is ever missed.
	configMapPruneRequeueInterval = 15 * time.Second
)

// managedByLabel and managedByValue select the objects this
// controller owns; CacheOptions scopes the child informers on them.
const (
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "gateway-controller"
)

// startupRevisionAnnotation changes only for settings that Praxis cannot reload.
const startupRevisionAnnotation = "praxis.io/startup-revision"

type ProxyReconciler struct {
	client.Client

	// APIReader reads straight from the API server, bypassing the manager
	// cache. Referenced Secrets, ConfigMaps, ServiceAccounts, Deployments,
	// and Services are read through it so lookups do not start typed
	// informers or depend on label-scoped caches. This also works in
	// downstream managers that do not use the ClientOptions supplied by
	// this package.
	APIReader client.Reader

	Scheme *runtime.Scheme
	// metrics records the operator-facing outcome of each reconcile.
	// Nil means the process default, whose series are registered on
	// controller-runtime's metrics Registry.
	metrics *metricsRecorder
}

// recorder returns the reconciler's metrics, falling back to the
// process default when none was injected.
func (r *ProxyReconciler) recorder() *metricsRecorder {
	if r.metrics != nil {
		return r.metrics
	}
	return defaultMetrics
}

// +kubebuilder:rbac:groups=praxis.io,resources=proxies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=praxis.io,resources=proxies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=praxis.io,resources=proxies/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=praxis.io,resources=policies,verbs=get;list;watch
// +kubebuilder:rbac:groups=praxis.io,resources=policies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch

// Reconcile records the operator-facing outcome of the
// reconciliation around the work itself, so every exit path is
// classified exactly once and the unresolved-reference gauge
// converges on any outcome — including the NotFound no-op of a proxy
// deleted while its references were unresolved.
func (r *ProxyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	result, outcome, err := r.reconcile(ctx, req)
	r.recorder().recordProxyReconcile(req.NamespacedName, outcome, err)
	return result, err
}

func (r *ProxyReconciler) reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, _ reconcileOutcome, resultErr error) {
	logger := log.FromContext(ctx)

	var proxy praxisv1alpha1.Proxy
	if err := r.Get(ctx, req.NamespacedName, &proxy); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, outcomeNotFound, nil
		}
		return ctrl.Result{}, "", err
	}
	publication := priorPublicationFailure(&proxy)
	defer func() {
		r.recorder().observePublication(req.NamespacedName, proxy.UID, publication)
	}()
	observation := reconcileStatusObservation{}
	defer func() {
		resultErr = errors.Join(resultErr, r.refreshReconcileStatus(ctx, &proxy, observation))
	}()
	// Include discovered inventory in the eventual status patch without making
	// diagnostic persistence a prerequisite for publication.
	patch := client.MergeFromWithOptions(proxy.DeepCopy(), client.MergeFromWithOptimisticLock{})
	reader, failure, skip, err := r.prepareTokenReferences(ctx, &proxy)
	observation.projectionFailure, observation.skip = failure, skip
	if err != nil {
		if !skip {
			err = errors.Join(err, r.Status().Patch(ctx, &proxy, patch))
		}
		return ctrl.Result{}, "", err
	}

	logger.V(1).Info("reconciling proxy", "name", req.Name, "namespace", req.Namespace)

	proxy.Status.ObservedGeneration = proxy.Generation

	if validationErrs := validateProxySpec(&proxy.Spec); len(validationErrs) > 0 {
		setProxyValidationConditions(&proxy, joinValidationErrors(validationErrs))
		if err := r.Status().Patch(ctx, &proxy, patch); err != nil {
			return ctrl.Result{}, "", err
		}
		return ctrl.Result{}, outcomeValidationError, nil
	}
	apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
		Type:               praxisv1alpha1.ConditionTypeAccepted,
		Status:             metav1.ConditionTrue,
		Reason:             reasonValid,
		Message:            "Proxy specification is valid",
		ObservedGeneration: proxy.Generation,
	})

	// The pod network's primary family decides which wildcard the
	// readiness path can bind and which spec listeners the probe can
	// reach: an IPv6 wildcard needs IPv6 in the pod netns, which an
	// IPv4-primary network cannot promise. An absent signal (no
	// default/kubernetes Service) keeps the family-agnostic behavior.
	primary, err := clusterPrimaryIPFamily(ctx, r.APIReader)
	if err != nil {
		return ctrl.Result{}, "", fmt.Errorf("read cluster primary IP family: %w", err)
	}

	rendered, err := renderProxyConfig(ctx, reader, &proxy.Spec, proxy.Namespace, primary)
	if err != nil {
		// Render errors quote spec content (filter names, referenced
		// documents), which validation does not length-bound, so the
		// message is truncated to what the API server accepts in a
		// condition before it reaches status.
		message := truncateToRuneBoundary(err.Error(), maxConditionMessageLen)
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeAccepted,
			Status:             metav1.ConditionFalse,
			Reason:             reasonConfigRenderError,
			Message:            message,
			ObservedGeneration: proxy.Generation,
		})
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeResolvedRefs,
			Status:             metav1.ConditionFalse,
			Reason:             reasonConfigRenderError,
			Message:            message,
			ObservedGeneration: proxy.Generation,
		})
		if patchErr := r.Status().Patch(ctx, &proxy, patch); patchErr != nil {
			return ctrl.Result{}, "", patchErr
		}
		observation.blockedCondition = praxisv1alpha1.ConditionTypeAccepted
		return ctrl.Result{}, outcomeRenderError, nil
	}

	// Canonicalise the projection order once so reference resolution, the
	// mount-layout key, and the rendered volumes all see a stable ordering.
	// planProjections preserves declaration order, so without this a pure
	// reordering of file declarations — identical mount layout — would
	// reorder the pod template's volumes and roll the Deployment for nothing.
	sortProjections(rendered.Projections)

	// Reference resolution completes before anything is published.
	// Rendering resolved the policy references — their documents are
	// part of the rendered config — and the Secrets the Deployment
	// mounts and projects are resolved here. An unresolved reference
	// is reported in status rather than published as a pod that can
	// never start: the Deployment would block on a missing Secret
	// volume or env key. Some referenced sources are not watched, so the
	// unresolved path also requeues to poll for them.
	// Render-time unresolved references (a cross-namespace Policy declaring
	// files, which needs an M2 copy) join the missing-object references the
	// resolver finds, so both surface in one ResolvedRefs=false message.
	unresolved, err := r.resolveReferences(ctx, &proxy, rendered.Projections)
	if err != nil {
		return ctrl.Result{}, "", err
	}
	blocking := append(unresolved, rendered.UnresolvedRefs...)
	setProxyReferenceCondition(&proxy, blocking, rendered.MissingTokenProjections)
	if len(blocking) > 0 {
		if patchErr := r.Status().Patch(ctx, &proxy, patch); patchErr != nil {
			return ctrl.Result{}, "", patchErr
		}
		observation.blockedCondition = praxisv1alpha1.ConditionTypeResolvedRefs
		return ctrl.Result{RequeueAfter: unresolvedRefRequeueInterval}, outcomeUnresolvedRefs, nil
	}

	// The policy documents collected while rendering are carried through
	// the controller for the publication work that owns them (#19, #20).
	logger.V(1).Info("rendered praxis configuration",
		"policyDocuments", len(rendered.PolicyDocuments))
	configData := rendered.Config

	revision, err := desiredRevision(&proxy.Spec, configData, rendered.TokenProjections)
	if err != nil {
		return ctrl.Result{}, "", err
	}
	proxy.Status.DesiredRevision = revision

	// Reject oversized output before publishing either member of the ConfigMap
	// pair, preserving the running configuration and its PublishedRevision.
	if err := validateConfigMapSizes(configData, rendered.PolicyDocuments); err != nil {
		outcome, patchErr := r.reportConfigMapSizeFailure(ctx, &proxy, patch, err.Error())
		if patchErr == nil {
			observation.blockedCondition = praxisv1alpha1.ConditionTypeProgrammed
		}
		return ctrl.Result{}, outcome, patchErr
	}

	// Earlier writes may have succeeded. Report the failed stage without
	// exposing API error details or advancing the last published revision.
	publicationFailed := func(stage publicationStage, reason string, cause error) error {
		publication = publicationWriteFailed
		r.recorder().recordPublicationFailure(stage)
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeProgrammed,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            fmt.Sprintf("Publication failed at stage %s. The controller will retry.", stage),
			ObservedGeneration: proxy.Generation,
		})
		if err := r.Status().Patch(ctx, &proxy, patch); err != nil {
			return errors.Join(cause, fmt.Errorf("patch publication failure: %w", err))
		}
		observation.blockedCondition = praxisv1alpha1.ConditionTypeProgrammed
		return cause
	}

	// A Service's allocated families are immutable, so a bind change
	// that would change them — dropping a family the Service retains
	// or adding one it lacks — can never be published while that
	// Service exists. Reject the change before the ConfigMap and
	// Deployment are updated, and report it in status rather than
	// failing after they are already published.
	conflict, err := r.checkExistingService(ctx, &proxy, publicationFailed)
	if err != nil {
		return ctrl.Result{}, "", err
	}
	if conflict != nil {
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeProgrammed,
			Status:             metav1.ConditionFalse,
			Reason:             reasonServiceFamilyConflict,
			Message:            truncateToRuneBoundary(conflict.Error(), maxConditionMessageLen),
			ObservedGeneration: proxy.Generation,
		})
		if patchErr := r.Status().Patch(ctx, &proxy, patch); patchErr != nil {
			return ctrl.Result{}, "", patchErr
		}
		observation.blockedCondition = praxisv1alpha1.ConditionTypeProgrammed
		return ctrl.Result{}, outcomeServiceFamilyConflict, nil
	}

	// The config ConfigMap name is keyed on the pod's mount layout, not just
	// the config content: an edit that keeps the same mounts hot-reloads through
	// the existing ConfigMap, but one that changes which paths a pod must mount
	// can only take effect in a fresh pod, so it must publish under a new name
	// and roll the Deployment rather than mutate the ConfigMap pods have already
	// mounted. The layout covers file projections and the generated policy
	// document names: changing a config_path must publish a fresh pair so it
	// cannot race independent ConfigMap volume updates in running pods.
	layoutKey, err := publicationLayoutKey(rendered, &proxy.Spec)
	if err != nil {
		return ctrl.Result{}, "", err
	}
	cmName := configMapName(&proxy, layoutKey)

	if err := r.reconcileConfigMap(ctx, &proxy, configData, cmName); err != nil {
		return ctrl.Result{}, "", publicationFailed(stageConfigMap, reasonConfigMapPublicationFailed, fmt.Errorf("reconcile configmap: %w", err))
	}

	// Publish the policy documents the Deployment mounts before it is
	// reconciled, so the ConfigMap exists when the pod template references it.
	// The policy-documents ConfigMap is keyed on the same mount layout as the
	// config ConfigMap, so a changed document filename or file projection rolls
	// onto a fresh pair. When a Proxy references no policy
	// documents nothing is published: any prior <proxy>-policies-<hash>
	// revision is reclaimed after rollout by pruneOrphanConfigMaps, never
	// deleted eagerly here (an eager delete would also risk removing a
	// like-named user-owned ConfigMap the controller does not own).
	policyDocsCMName := ""
	if len(rendered.PolicyDocuments) > 0 {
		policiesName := policiesConfigMapName(&proxy, layoutKey)
		if err := r.reconcilePolicyDocuments(ctx, &proxy, policiesName, rendered.PolicyDocuments); err != nil {
			return ctrl.Result{}, "", publicationFailed(stagePolicyDocuments, reasonPolicyDocumentsPublicationFailed, fmt.Errorf("reconcile policy documents: %w", err))
		}
		policyDocsCMName = policiesName
	}

	startupRevision, err := startupRevisionWithTokens(&proxy.Spec, rendered.TokenProjections)
	if err != nil {
		return ctrl.Result{}, "", err
	}
	if err := r.reconcileDeployment(ctx, &proxy, startupRevision, cmName, rendered.Projections, policyDocsCMName, primary, rendered.TokenProjections); err != nil {
		observation.projectionFailure = praxisv1alpha1.TokenProjectionsReasonApplyFailed
		return ctrl.Result{}, "", publicationFailed(stageDeployment, reasonDeploymentPublicationFailed, fmt.Errorf("reconcile deployment: %w", err))
	}

	// A mount-layout change publishes a new ConfigMap name without
	// removing the one the previous generation of pods mounted; prune it
	// once it is safe to, i.e. once the Deployment rollout that moved
	// pods onto the new name has fully converged.
	pendingPrune, err := r.pruneOrphanConfigMaps(ctx, &proxy, cmName, policyDocsCMName)
	if err != nil {
		return ctrl.Result{}, "", fmt.Errorf("prune orphan configmaps: %w", err)
	}

	if err := r.reconcileService(ctx, &proxy); err != nil {
		return ctrl.Result{}, "", publicationFailed(stageService, reasonServicePublicationFailed, fmt.Errorf("reconcile service: %w", err))
	}
	observation.published = true
	publication = publicationSucceeded

	if err := r.completePublication(ctx, &proxy, patch); err != nil {
		return ctrl.Result{}, "", err
	}
	observation.readyPersisted = true

	// ProgrammedBy bookkeeping follows the proxy's own status: the
	// publication it records is already persisted, so a failure here
	// only delays the policy status update until the retry.
	if err := r.reconcilePolicyProgrammedBy(ctx, &proxy, rendered.RenderedPolicies); err != nil {
		return ctrl.Result{}, "", fmt.Errorf("reconcile policy programmedBy: %w", err)
	}

	result, outcome := publicationResult(rendered.MissingTokenProjections.Total > 0, pendingPrune)
	return result, outcome, nil
}

func priorPublicationFailure(proxy *praxisv1alpha1.Proxy) publicationOutcome {
	programmed := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if programmed == nil || programmed.Status != metav1.ConditionFalse {
		return publicationNotAttempted
	}
	switch programmed.Reason {
	case reasonConfigMapPublicationFailed, reasonPolicyDocumentsPublicationFailed,
		reasonDeploymentPublicationFailed, reasonServicePublicationFailed:
		return publicationStoredFailure
	default:
		return publicationNotAttempted
	}
}

// completePublication assigns PublishedRevision only after all child writes,
// including the Deployment and Service, have succeeded. A partial publication
// leaves PublishedRevision at the last successful revision. DesiredRevision,
// set before the writes, records intent.
func (r *ProxyReconciler) completePublication(ctx context.Context, proxy *praxisv1alpha1.Proxy, patch client.Patch) error {
	proxy.Status.PublishedRevision = proxy.Status.DesiredRevision
	apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
		Type:               praxisv1alpha1.ConditionTypeProgrammed,
		Status:             metav1.ConditionTrue,
		Reason:             reasonConfigPublished,
		Message:            "Configuration published to ConfigMap, Deployment, and Service",
		ObservedGeneration: proxy.Generation,
	})
	if err := r.updateReadyStatus(ctx, proxy); err != nil {
		return err
	}
	// Even an unchanged cached success must check the resource version.
	// An earlier attempt may have persisted a failure since that read.
	return r.Status().Patch(ctx, proxy, patch)
}

func setProxyValidationConditions(proxy *praxisv1alpha1.Proxy, message string) {
	for _, conditionType := range []string{
		praxisv1alpha1.ConditionTypeAccepted, praxisv1alpha1.ConditionTypeResolvedRefs,
		praxisv1alpha1.ConditionTypeProgrammed, praxisv1alpha1.ConditionTypeReady,
	} {
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               conditionType,
			Status:             metav1.ConditionFalse,
			Reason:             reasonValidationError,
			Message:            message,
			ObservedGeneration: proxy.Generation,
		})
	}
}

func publicationResult(missingTokens, pendingPrune bool) (ctrl.Result, reconcileOutcome) {
	if missingTokens {
		requeue := unresolvedRefRequeueInterval
		if pendingPrune && configMapPruneRequeueInterval < requeue {
			requeue = configMapPruneRequeueInterval
		}
		return ctrl.Result{RequeueAfter: requeue}, outcomeUnresolvedRefs
	}
	if pendingPrune {
		return ctrl.Result{RequeueAfter: configMapPruneRequeueInterval}, outcomeSucceeded
	}
	return ctrl.Result{}, outcomeSucceeded
}

func (r *ProxyReconciler) checkExistingService(ctx context.Context, proxy *praxisv1alpha1.Proxy, fail func(publicationStage, string, error) error) (error, error) {
	var existingSvc corev1.Service
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(proxy), &existingSvc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get service: %w", err)
	}
	if !metav1.IsControlledBy(&existingSvc, proxy) {
		return nil, fail(stageService, reasonServicePublicationFailed, fmt.Errorf("reconcile service: %w", ownershipConflict(&existingSvc, proxy, schema.GroupResource{Group: "", Resource: "services"})))
	}
	return retainedFamilyConflict(proxy, &existingSvc), nil
}

// ensureControlledBy guards a reconciliation callback against adopting or
// overwriting objects this Proxy does not control. Objects that have not
// been persisted yet (the create path of controllerutil.CreateOrUpdate,
// where the object was never fetched) always pass. An existing object with
// no controller owner, or one controlled by a different controller, yields
// a conflict error and is never written.
func ensureControlledBy(obj client.Object, proxy *praxisv1alpha1.Proxy, resource schema.GroupResource) error {
	created := obj.GetCreationTimestamp()
	if created.IsZero() {
		return nil
	}
	if metav1.IsControlledBy(obj, proxy) {
		return nil
	}
	return ownershipConflict(obj, proxy, resource)
}

func ownershipConflict(obj client.Object, proxy *praxisv1alpha1.Proxy, resource schema.GroupResource) error {
	ownerDesc := "none"
	if ref := metav1.GetControllerOf(obj); ref != nil {
		ownerDesc = fmt.Sprintf("%s %q (uid %s)", ref.Kind, ref.Name, ref.UID)
	}
	return apierrors.NewConflict(resource, obj.GetName(),
		fmt.Errorf("object exists but is not controlled by proxy %s/%s (controller owner: %s); refusing to adopt or overwrite",
			proxy.Namespace, proxy.Name, ownerDesc))
}

func proxyLabels(proxy *praxisv1alpha1.Proxy) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":     containerName,
		"app.kubernetes.io/instance": proxy.Name,
		managedByLabel:               managedByValue,
	}
}

// setManagedByLabel converges a child object onto the managed-by
// label the scoped child caches select on. It merges rather than
// replaces, so labels other actors placed on an owned child survive;
// the label itself is asserted, because an owned child without it is
// invisible to the child informers.
func setManagedByLabel(obj metav1.Object) {
	l := obj.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	l[managedByLabel] = managedByValue
	obj.SetLabels(l)
}

func (r *ProxyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&praxisv1alpha1.Proxy{}, builder.WithPredicates(ignoreStatusOnlyProxyUpdates())).
		Owns(&corev1.ConfigMap{}, builder.OnlyMetadata).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Watches(&praxisv1alpha1.Policy{}, &handler.Funcs{
			CreateFunc: r.enqueuePolicyCreateProxies,
			UpdateFunc: r.enqueuePolicyUpdateProxies,
			DeleteFunc: r.enqueuePolicyDeleteProxies,
		}).
		// User-owned sources have no owner reference to enqueue consumers.
		// Metadata resource versions signal changes without caching contents;
		// source and TLS indexes bound fan-out.
		WatchesMetadata(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.mapSecretToProxies),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		WatchesMetadata(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.mapConfigMapToProxies),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		// Same rationale for ServiceAccounts: the watch retains only metadata;
		// IndexServiceAccountRef bounds
		// the fan-out to proxies that reference the changed account.
		WatchesMetadata(&corev1.ServiceAccount{}, handler.EnqueueRequestsFromMapFunc(r.mapServiceAccountToProxies)).
		Complete(r)
}
