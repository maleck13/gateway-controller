package praxis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// An old pod restarting during a rollout still has its original probe and
// Secret references. Keep its config paired with them when a metrics bind
// moves the readiness port or the collector destination changes.
func publicationLayoutKey(rendered *renderedConfig, spec *praxisv1alpha1.ProxySpec) (string, error) {
	layout, err := mountLayoutKey(rendered.Projections, slices.Collect(maps.Keys(rendered.PolicyDocuments)),
		spec.ServiceAccountName, rendered.TokenProjections)
	if err != nil {
		return "", err
	}
	var metricsAddress, endpoint string
	if spec.Admin != nil {
		metricsAddress = spec.Admin.MetricsAddress
	}
	if spec.Telemetry != nil {
		endpoint = spec.Telemetry.OTLPEndpoint
	}
	if metricsAddress == "" && endpoint == "" {
		return layout, nil
	}
	return computeRevision(layout, metricsAddress, endpoint)
}

// configMapName returns the name the config ConfigMap publishes under.
// layoutKey is the key publicationLayoutKey derives from the proxy's
// mounts, identity, metrics bind and collector endpoint.
// A layout change selects a fresh ConfigMap for the new Deployment template.
func configMapName(proxy *praxisv1alpha1.Proxy, layoutKey string) string {
	return proxy.Name + "-config-" + layoutKey
}

// reconcileConfigMap publishes the live configuration at a stable name. Pods
// mount the directory so Kubernetes' atomic projection updates reach Praxis's
// config watcher without replacing the pod template.
func (r *ProxyReconciler) reconcileConfigMap(ctx context.Context, proxy *praxisv1alpha1.Proxy, configData, cmName string) error {
	desired := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cmName,
			Namespace: proxy.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, uncachedGetClient{Client: r.Client, reader: r.APIReader}, desired, func() error {
		if err := ensureControlledBy(desired, proxy, schema.GroupResource{Group: "", Resource: "configmaps"}); err != nil {
			return err
		}
		if err := controllerutil.SetControllerReference(proxy, desired, r.Scheme); err != nil {
			return err
		}
		setManagedByLabel(desired)
		desired.Data = map[string]string{configFileName: configData}
		return nil
	})
	return err
}

// policiesConfigMapName returns the name the per-proxy policy-documents
// ConfigMap publishes under. Like configMapName it carries the mount-layout key
// (mountLayoutKey). The key is non-empty whenever the proxy mounts any policy
// documents, so a filename or file-projection change publishes a fresh pair.
// Old pods keep reading the matching config and documents while their volumes
// update independently. A document-content edit leaves the key unchanged,
// so it updates in place and hot-reloads.
func policiesConfigMapName(proxy *praxisv1alpha1.Proxy, layoutKey string) string {
	return proxy.Name + "-policies-" + layoutKey
}

// reconcilePolicyDocuments publishes the rendered policy documents into the
// named per-proxy policy ConfigMap: one key per referenced policy, keyed by
// path.Base of the document's rendered config_path (policyDocumentKey), so the
// whole-mounted ConfigMap presents each file where the policy filter reads it.
// The Praxis policy filter re-reads config_path on hot reload, so a document
// edit that leaves the mount layout unchanged keeps the same name (see
// policiesConfigMapName) and updates in place without rolling the Deployment.
// When no documents are given this is a no-op: callers skip it for a Proxy with
// no policy references, and any prior controller-owned revision is reclaimed
// after rollout by pruneOrphanConfigMaps rather than deleted here.
func (r *ProxyReconciler) reconcilePolicyDocuments(ctx context.Context, proxy *praxisv1alpha1.Proxy, name string, documents map[string]string) error {
	if len(documents) == 0 {
		// Nothing to publish. A prior controller-owned revision is layout-keyed
		// (<proxy>-policies-<hash>) and reclaimed after rollout by
		// pruneOrphanConfigMaps; never issue a blind Delete here, which would
		// also remove a like-named user-owned ConfigMap the controller does
		// not own.
		return nil
	}

	data := make(map[string]string, len(documents))
	for configPath, document := range documents {
		data[path.Base(configPath)] = document
	}
	desired := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: proxy.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, uncachedGetClient{Client: r.Client, reader: r.APIReader}, desired, func() error {
		if err := ensureControlledBy(desired, proxy, schema.GroupResource{Group: "", Resource: "configmaps"}); err != nil {
			return err
		}
		if err := controllerutil.SetControllerReference(proxy, desired, r.Scheme); err != nil {
			return err
		}
		setManagedByLabel(desired)
		desired.Data = data
		return nil
	})
	return err
}

func (r *ProxyReconciler) reconcileDeployment(ctx context.Context, proxy *praxisv1alpha1.Proxy, revision, cmName string, projections []sourceProjection, policyDocsCMName string, primary corev1.IPFamily, tokens []serviceAccountTokenPlan) error {
	desired := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      proxy.Name,
			Namespace: proxy.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, uncachedGetClient{Client: r.Client, reader: r.APIReader}, desired, func() error {
		if err := ensureControlledBy(desired, proxy, schema.GroupResource{Group: "apps", Resource: "deployments"}); err != nil {
			return err
		}
		if err := controllerutil.SetControllerReference(proxy, desired, r.Scheme); err != nil {
			return err
		}
		setManagedByLabel(desired)
		replicas := int32(1)
		if proxy.Spec.Replicas != nil {
			replicas = *proxy.Spec.Replicas
		}
		desired.Spec.Replicas = &replicas
		desired.Spec.Selector = &metav1.LabelSelector{
			MatchLabels: proxyLabels(proxy),
		}
		desired.Spec.Template = buildPodTemplate(proxy, revision, cmName, projections, policyDocsCMName, primary, tokens)
		return nil
	})
	return err
}

// deploymentRolledOut reports whether every pod the Deployment's spec
// calls for is running the latest template: the status has observed the
// current spec generation, and every replica is updated, present, and
// available. A Deployment the API server has not written any status
// onto yet (the zero value) reports false, matching a rollout that has
// not started. This is a prerequisite for deleting a ConfigMap an
// in-progress rollout's old pods might still have mounted — it does not
// by itself prove no old pod remains, only that the Deployment no
// longer schedules any.
func deploymentRolledOut(dep *appsv1.Deployment) bool {
	if dep.Status.ObservedGeneration < dep.Generation {
		return false
	}
	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	return dep.Status.UpdatedReplicas == desired &&
		dep.Status.Replicas == desired &&
		dep.Status.AvailableReplicas == desired
}

// pruneOrphanConfigMaps deletes config ConfigMaps this proxy controls
// that are no longer the one it just published (keepName): the
// leftovers of a mount-layout change, which publishes under a new name
// rather than reusing the old one. Deletion is gated on the Deployment
// having fully rolled out (deploymentRolledOut): an orphan is kept
// until then, because a pod from the previous rollout generation can
// still have it mounted, and deleting it out from under a running pod
// would break that pod's config reload. The returned bool reports
// whether an orphan exists that this call did not delete, so the caller
// can schedule a follow-up check; full garbage collection — reclaiming
// every orphan regardless of age, and across proxy renames — is
// deferred to a later milestone.
func (r *ProxyReconciler) pruneOrphanConfigMaps(ctx context.Context, proxy *praxisv1alpha1.Proxy, keepNames ...string) (bool, error) {
	// The ownership watch already maintains this metadata informer. A typed
	// list would create a second informer retaining complete ConfigMap data.
	configMaps := metav1.PartialObjectMetadataList{}
	configMaps.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMapList"))
	if err := r.List(ctx, &configMaps, client.InNamespace(proxy.Namespace), client.MatchingLabels{managedByLabel: managedByValue}); err != nil {
		return false, fmt.Errorf("list configmaps: %w", err)
	}

	keep := make(map[string]bool, len(keepNames))
	for _, name := range keepNames {
		if name != "" {
			keep[name] = true
		}
	}
	// Both the layout-keyed config ConfigMaps and the layout-keyed policy
	// ConfigMaps leave a prior-revision name behind when the mount layout
	// changes; both are reclaimed here once the rollout onto the kept names has
	// converged.
	bases := []string{proxy.Name + "-config", proxy.Name + "-policies"}
	belongsToBase := func(name string) bool {
		for _, base := range bases {
			// Match the exact base and its layout-keyed revisions
			// (<base>-<hash>) only, never <base>foo (e.g. "-configmap-"
			// from M2 cross-namespace copies) which shares a prefix.
			if name == base || strings.HasPrefix(name, base+"-") {
				return true
			}
		}
		return false
	}
	var orphans []metav1.PartialObjectMetadata
	for _, cm := range configMaps.Items {
		if keep[cm.Name] {
			continue
		}
		if !belongsToBase(cm.Name) {
			continue
		}
		if !metav1.IsControlledBy(&cm, proxy) {
			continue
		}
		cm.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMap"))
		orphans = append(orphans, cm)
	}
	if len(orphans) == 0 {
		return false, nil
	}

	var deploy appsv1.Deployment
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(proxy), &deploy); err != nil {
		if apierrors.IsNotFound(err) {
			// Nothing has been rolled out yet; nothing can be pruned yet
			// either.
			return true, nil
		}
		return false, fmt.Errorf("get deployment: %w", err)
	}
	if !deploymentRolledOut(&deploy) {
		return true, nil
	}

	for i := range orphans {
		if err := r.Delete(ctx, &orphans[i]); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("delete orphan configmap %s: %w", orphans[i].Name, err)
		}
	}
	return false, nil
}

// buildPodTemplate returns the pod template for the Praxis Deployment.
// reconcileDeployment replaces the stored template wholesale, so every
// field the API server defaults on a stored pod template — pull policy
// and termination message on the container; restart policy, DNS
// policy, scheduler, termination grace period, security context, and
// volume defaultMode on the pod — is rendered here with the value the
// server defaults it to. An unrendered default would differ from the
// stored object on every reconcile and churn Deployment updates;
// TestReconcileProxy_UnchangedReconcileSkipsDeploymentUpdate simulates
// the server's defaulting and fails if an unchanged reconcile writes.
func buildPodTemplate(proxy *praxisv1alpha1.Proxy, revision, cmName string, projections []sourceProjection, policyDocsCMName string, primary corev1.IPFamily, tokens []serviceAccountTokenPlan) corev1.PodTemplateSpec {
	volumes, mounts := buildVolumes(proxy, cmName, projections, policyDocsCMName, tokens)
	gracePeriod := defaultTerminationGracePeriod
	container := corev1.Container{
		Name:                     containerName,
		Image:                    proxy.Spec.Image,
		Command:                  []string{containerName},
		Args:                     []string{"--config", configMountPath + "/" + configFileName},
		Ports:                    buildContainerPorts(proxy, primary),
		VolumeMounts:             mounts,
		Env:                      buildEnvVars(proxy),
		ReadinessProbe:           buildReadinessProbe(proxy, primary),
		ImagePullPolicy:          corev1.PullIfNotPresent,
		TerminationMessagePath:   corev1.TerminationMessagePathDefault,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
	}
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: proxyLabels(proxy),
			Annotations: map[string]string{
				startupRevisionAnnotation: revision,
			},
		},
		Spec: corev1.PodSpec{
			ServiceAccountName: proxy.Spec.ServiceAccountName,
			// The API server mirrors serviceAccountName into its deprecated alias.
			DeprecatedServiceAccount:      proxy.Spec.ServiceAccountName,
			Containers:                    []corev1.Container{container},
			Volumes:                       volumes,
			RestartPolicy:                 corev1.RestartPolicyAlways,
			DNSPolicy:                     corev1.DNSClusterFirst,
			TerminationGracePeriodSeconds: &gracePeriod,
			SchedulerName:                 corev1.DefaultSchedulerName,
			// The API server defaults an unset pod securityContext to
			// the empty value on the stored template; emit it explicitly
			// so an unchanged reconcile does not clear it and send a
			// Deployment update the API server only absorbs as a no-op.
			SecurityContext: &corev1.PodSecurityContext{},
		},
	}
}

func buildVolumes(proxy *praxisv1alpha1.Proxy, cmName string, projections []sourceProjection, policyDocsCMName string, tokens []serviceAccountTokenPlan) ([]corev1.Volume, []corev1.VolumeMount) {
	// The API server defaults an unset ConfigMap or Secret volume
	// defaultMode to 0644 on the stored template; emit it explicitly so
	// an unchanged reconcile does not clear it and send a Deployment
	// update the API server only absorbs as a no-op.
	defaultMode := new(int32(volumeDefaultMode))
	volumes := []corev1.Volume{{
		Name: configVolumeName,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: cmName},
				DefaultMode:          defaultMode,
			},
		},
	}}
	mounts := []corev1.VolumeMount{{
		Name:      configVolumeName,
		MountPath: configMountPath,
		ReadOnly:  true,
	}}

	for _, listener := range proxy.Spec.Listeners {
		if listener.TLS == nil {
			continue
		}
		volName := "tls-" + listener.Name
		volumes = append(volumes, corev1.Volume{
			Name: volName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  listener.TLS.CertificateRef.Name,
					DefaultMode: defaultMode,
				},
			},
		})
		mounts = append(mounts, corev1.VolumeMount{
			Name:      volName,
			MountPath: fmt.Sprintf("%s/%s", tlsMountPrefix, listener.Name),
			ReadOnly:  true,
		})
	}

	// One read-only volume per file projection, mounted at the source's
	// validated directory under the chain files root. A keyed projection
	// selects only its keys (each landing at its key name); a whole-source
	// projection mounts the entire Secret/ConfigMap.
	for _, proj := range projections {
		volName := projectionVolumeName(proj)
		var items []corev1.KeyToPath
		if !proj.WholeSource {
			items = make([]corev1.KeyToPath, 0, len(proj.Keys))
			for _, key := range proj.Keys {
				items = append(items, corev1.KeyToPath{Key: key, Path: key})
			}
		}
		var source corev1.VolumeSource
		switch proj.Kind {
		case sourceKindSecret:
			source = corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  proj.Source,
				DefaultMode: defaultMode,
				Items:       items,
			}}
		case sourceKindConfigMap:
			source = corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: proj.Source},
				DefaultMode:          defaultMode,
				Items:                items,
			}}
		}
		volumes = append(volumes, corev1.Volume{Name: volName, VolumeSource: source})
		mounts = append(mounts, corev1.VolumeMount{
			Name:      volName,
			MountPath: proj.Path,
			ReadOnly:  true,
		})
	}

	// One read-only volume whole-mounting the per-proxy policy documents
	// ConfigMap (no Items) at policyMountPath, present only when the proxy
	// references at least one Policy. A document edit that leaves the mount
	// layout unchanged reuses the same ConfigMap name and updates in place
	// (hot reload); a change that moves which file a pod mounts rolls onto a
	// new name (see policiesConfigMapName), as does crossing the has-policies
	// boundary.
	if policyDocsCMName != "" {
		volumes = append(volumes, corev1.Volume{
			Name: policyVolumeName,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: policyDocsCMName},
					DefaultMode:          defaultMode,
				},
			},
		})
		mounts = append(mounts, corev1.VolumeMount{
			Name:      policyVolumeName,
			MountPath: policyMountPath,
			ReadOnly:  true,
		})
	}
	for _, token := range tokens {
		volumes = append(volumes, token.Volume)
		mounts = append(mounts, token.Mount)
	}
	return volumes, mounts
}

// projectionVolumeName returns a deterministic, DNS-1123-label volume name
// for a file projection. The name hashes the projection's identity so it is
// stable across reconciles and distinct per source: (chain, source) is
// unique within a chain (planProjections rejects a same-name Secret and
// ConfigMap collision) and the chain differs across chains.
func projectionVolumeName(proj sourceProjection) string {
	// The NUL separator keeps distinct identities from colliding after
	// concatenation; the 12-hex digest keeps the name at 18 characters,
	// well under the 63-character DNS-1123 label limit.
	sum := sha256.Sum256([]byte(strings.Join(
		[]string{proj.Chain, string(proj.Kind), proj.Namespace, proj.Source}, "\x00")))
	return "files-" + hex.EncodeToString(sum[:])[:12]
}

// buildReadinessProbe gates pod readiness on Praxis actually serving.
// The metrics and health listener is optional. The probe uses a TCP
// connection to a listener the kubelet can reach through the pod IP
// (it dials the pod IP from the node): the first listener bound to a
// wildcard of the pod network's primary family. Listeners bound to
// specific addresses such as loopback, or to a wildcard of a family the
// pod IP does not have, cannot be reached, so the controller renders a
// dedicated wildcard-bound readiness listener into the config and the
// probe targets that instead. The port is referenced by name in both
// cases, so the wiring survives port renumbering; a replacement pod
// therefore stays unready during startup until Praxis has bound the
// listener and can accept traffic.
func buildReadinessProbe(proxy *praxisv1alpha1.Proxy, primary corev1.IPFamily) *corev1.Probe {
	if len(proxy.Spec.Listeners) == 0 {
		return nil
	}
	portName := listenerPortName(&proxy.Spec, readinessListenerBase)
	if reachable := podIPListener(&proxy.Spec, primary); reachable != nil {
		portName = reachable.Name
	}
	const (
		initialDelaySeconds = 5
		periodSeconds       = 5
		timeoutSeconds      = 2
		successThreshold    = 1
		failureThreshold    = 3
	)
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			TCPSocket: &corev1.TCPSocketAction{
				Port: intstr.FromString(portName),
			},
		},
		InitialDelaySeconds: initialDelaySeconds,
		PeriodSeconds:       periodSeconds,
		TimeoutSeconds:      timeoutSeconds,
		SuccessThreshold:    successThreshold,
		FailureThreshold:    failureThreshold,
	}
}

func buildContainerPorts(proxy *praxisv1alpha1.Proxy, primary corev1.IPFamily) []corev1.ContainerPort {
	ports := make([]corev1.ContainerPort, 0, len(proxy.Spec.Listeners))
	for _, listener := range proxy.Spec.Listeners {
		ports = append(ports, corev1.ContainerPort{
			Name:          listener.Name,
			ContainerPort: listener.Port,
			Protocol:      corev1.ProtocolTCP,
		})
	}
	// The metrics listener is scrape-relevant only when pod-network
	// consumers can reach it: a loopback bind answers nothing through the
	// pod IP. The named port gives scrapers and future NetworkPolicies a
	// stable reference that survives renumbering.
	if proxy.Spec.Admin != nil && proxy.Spec.Admin.MetricsAddress != "" {
		if parsed, err := parseAdminAddress(proxy.Spec.Admin.MetricsAddress); err == nil && podIPWildcard(parsed.Addr().AsSlice(), primary) {
			ports = append(ports, corev1.ContainerPort{
				Name:          listenerPortName(&proxy.Spec, metricsPortBase),
				ContainerPort: int32(parsed.Port()),
				Protocol:      corev1.ProtocolTCP,
			})
		}
	}
	// The readiness probe targets the controller-rendered readiness
	// listener when no spec listener is reachable through the pod IP;
	// declare its port so the probe's named reference resolves.
	if len(proxy.Spec.Listeners) > 0 && podIPListener(&proxy.Spec, primary) == nil {
		ports = append(ports, corev1.ContainerPort{
			Name:          listenerPortName(&proxy.Spec, readinessListenerBase),
			ContainerPort: readinessPort(&proxy.Spec),
			Protocol:      corev1.ProtocolTCP,
		})
	}
	return ports
}

func buildEnvVars(proxy *praxisv1alpha1.Proxy) []corev1.EnvVar {
	if len(proxy.Spec.SecretEnv) == 0 {
		return nil
	}
	envVars := make([]corev1.EnvVar, 0, len(proxy.Spec.SecretEnv))
	for _, secretEnv := range proxy.Spec.SecretEnv {
		envVars = append(envVars, corev1.EnvVar{
			Name: secretEnv.Name,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: secretEnv.SecretRef.Name},
					Key:                  secretEnv.SecretRef.Key,
				},
			},
		})
	}
	return envVars
}

func (r *ProxyReconciler) updateReadyStatus(ctx context.Context, proxy *praxisv1alpha1.Proxy) error {
	var deploy appsv1.Deployment
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(proxy), &deploy); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("get deployment: %w", err)
		}
		return setDeploymentReadyStatus(proxy, nil)
	}
	return setDeploymentReadyStatus(proxy, &deploy)
}

type reconcileStatusObservation struct {
	readyPersisted    bool
	blockedCondition  string
	published         bool
	projectionFailure string
	skip              bool
}

func (r *ProxyReconciler) refreshReconcileStatus(ctx context.Context, proxy *praxisv1alpha1.Proxy, observation reconcileStatusObservation) error {
	if observation.skip {
		return nil
	}
	var readyErr error
	if !observation.readyPersisted {
		readyErr = r.refreshBlockedReadyStatus(ctx, proxy, observation.blockedCondition)
	}
	tokenErr := r.refreshTokenProjectionStatus(ctx, proxy, observation.published, observation.projectionFailure)
	return errors.Join(readyErr, tokenErr)
}

// refreshBlockedReadyStatus observes the workload even when publication stops
// early. Read the persisted Proxy so this patch preserves the failure status.
func (r *ProxyReconciler) refreshBlockedReadyStatus(ctx context.Context, reconciled *praxisv1alpha1.Proxy, blockedCondition string) error {
	var proxy praxisv1alpha1.Proxy
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(reconciled), &proxy); err != nil {
		return client.IgnoreNotFound(err)
	}
	if proxy.UID != reconciled.UID {
		return nil
	}
	var deploy appsv1.Deployment
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(&proxy), &deploy)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("get deployment for blocked readiness: %w", err)
	}
	var observed *appsv1.Deployment
	if err == nil {
		if !ownedByProxy(&deploy, &proxy) {
			return nil
		}
		observed = &deploy
	}
	err = nil
	before := proxy.DeepCopy()
	// Validation owns all four conditions, but the replica count remains an
	// independent observation even when the spec cannot be rendered.
	if len(validateProxySpec(&proxy.Spec)) > 0 {
		proxy.Status.ServingReplicas = 0
		if observed != nil {
			proxy.Status.ServingReplicas = observed.Status.ReadyReplicas
		}
	} else {
		err = setDeploymentReadyStatus(&proxy, observed)
		ready := apimeta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
		// A False condition can describe nonblocking diagnostics. Only the
		// reconcile path that persisted an actual blocker supplies its type.
		// Recompute from the base observation so context cannot accumulate or
		// survive recovery, and do not attribute a prior generation's blocker.
		blocked := apimeta.FindStatusCondition(proxy.Status.Conditions, blockedCondition)
		if err == nil && ready != nil && proxy.Generation == reconciled.Generation && blocked != nil && blocked.Status == metav1.ConditionFalse && blocked.ObservedGeneration == proxy.Generation {
			ready.Message += fmt.Sprintf(". Configuration publication is blocked by %s=False (%s); ", blocked.Type, blocked.Reason)
			if ready.Status == metav1.ConditionTrue {
				ready.Message += "the ready workload matches the requested startup settings, which does not confirm the latest filter configuration is active"
			} else {
				ready.Message += "resolve the publication failure before further workload changes can be applied"
			}
		}
	}
	if !apiequality.Semantic.DeepEqual(before.Status, proxy.Status) {
		patchErr := r.Status().Patch(ctx, &proxy, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
		err = errors.Join(err, patchErr)
	}
	return err
}

func setDeploymentReadyStatus(proxy *praxisv1alpha1.Proxy, deploy *appsv1.Deployment) error {
	if deploy == nil {
		proxy.Status.ServingReplicas = 0
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             reasonNoReadyReplicas,
			Message:            "Deployment not found",
			ObservedGeneration: proxy.Generation,
		})
		return nil
	}
	proxy.Status.ServingReplicas = deploy.Status.ReadyReplicas

	desired := int32(1)
	if proxy.Spec.Replicas != nil {
		desired = *proxy.Spec.Replicas
	}
	startupRevision, err := computeStartupRevision(&proxy.Spec)
	if err != nil {
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             reasonRollingOut,
			Message:            "Cannot determine the desired startup revision",
			ObservedGeneration: proxy.Generation,
		})
		return err
	}
	rolloutComplete := deploy.Spec.Replicas != nil && *deploy.Spec.Replicas == desired &&
		deploy.Spec.Template.Annotations[startupRevisionAnnotation] == startupRevision &&
		deploy.Status.ObservedGeneration >= deploy.Generation &&
		deploy.Status.UpdatedReplicas == desired &&
		deploy.Status.ReadyReplicas == desired &&
		deploy.Status.UnavailableReplicas == 0 &&
		hasDesiredTokenProjections(deploy, &proxy.Spec)
	rolloutFailure := ""
	if deploy.Status.ObservedGeneration >= deploy.Generation && slices.ContainsFunc(deploy.Status.Conditions, func(condition appsv1.DeploymentCondition) bool {
		return condition.Type == appsv1.DeploymentProgressing && condition.Status == corev1.ConditionFalse && condition.Reason == "ProgressDeadlineExceeded"
	}) {
		rolloutFailure = ". Deployment progress deadline exceeded"
	}

	switch {
	case rolloutComplete:
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeReady,
			Status:             metav1.ConditionTrue,
			Reason:             reasonDeploymentReady,
			Message:            fmt.Sprintf("%d/%d replicas ready", deploy.Status.ReadyReplicas, desired),
			ObservedGeneration: proxy.Generation,
		})
	case deploy.Status.ReadyReplicas == 0:
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             reasonNoReadyReplicas,
			Message:            fmt.Sprintf("0/%d replicas ready", desired) + rolloutFailure,
			ObservedGeneration: proxy.Generation,
		})
	default:
		apimeta.SetStatusCondition(&proxy.Status.Conditions, metav1.Condition{
			Type:               praxisv1alpha1.ConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             reasonRollingOut,
			Message:            fmt.Sprintf("%d/%d updated, %d/%d ready", deploy.Status.UpdatedReplicas, desired, deploy.Status.ReadyReplicas, desired) + rolloutFailure,
			ObservedGeneration: proxy.Generation,
		})
	}
	return nil
}

// Withdrawal can remove a projection without changing the startup annotation.
// A restored declaration is ready only once its volume and mount exist again.
func hasDesiredTokenProjections(deploy *appsv1.Deployment, spec *praxisv1alpha1.ProxySpec) bool {
	tokens, err := planServiceAccountTokens(spec.ServiceAccountTokens)
	if err != nil {
		return false
	}
	if len(tokens) == 0 {
		return true
	}
	volumes := make(map[string]corev1.Volume, len(deploy.Spec.Template.Spec.Volumes))
	for _, volume := range deploy.Spec.Template.Spec.Volumes {
		volumes[volume.Name] = volume
	}
	mounts := make(map[string][]corev1.VolumeMount)
	for _, container := range deploy.Spec.Template.Spec.Containers {
		if container.Name == containerName {
			for _, mount := range container.VolumeMounts {
				mounts[mount.Name] = append(mounts[mount.Name], mount)
			}
			break
		}
	}
	for _, token := range tokens {
		volume, hasVolume := volumes[token.Volume.Name]
		hasMount := slices.ContainsFunc(mounts[token.Mount.Name], func(mount corev1.VolumeMount) bool {
			return apiequality.Semantic.DeepEqual(mount, token.Mount)
		})
		if !hasVolume || !hasMount || !apiequality.Semantic.DeepEqual(volume, token.Volume) {
			return false
		}
	}
	return true
}
