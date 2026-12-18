package praxis

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const (
	// tlsCertificateKey and tlsPrivateKeyKey are the keys a
	// kubernetes.io/tls Secret carries; the Deployment mounts them at
	// the paths the rendered config points Praxis at.
	tlsCertificateKey = "tls.crt"
	tlsPrivateKeyKey  = "tls.key"
)

// setProxyReferenceCondition reports missing tokens independently of blocking dependencies.
func setProxyReferenceCondition(proxy *praxisv1alpha1.Proxy, blocking []string, uses missingTokenProjections) {
	budget := maxConditionMessageLen
	if len(blocking) > 0 && uses.Total > 0 {
		budget /= 2
	}
	message := formatMissingTokenProjections(uses, budget)
	if sources := strings.Join(blocking, "; "); sources != "" {
		const separator = "; "
		if message != "" {
			message += separator
		}
		message += truncateToRuneBoundary(sources, maxConditionMessageLen-len(message))
	}
	condition := metav1.Condition{Type: praxisv1alpha1.ConditionTypeResolvedRefs,
		Status: metav1.ConditionFalse, Reason: reasonUnresolvedRefs, Message: message,
		ObservedGeneration: proxy.Generation}
	if message == "" {
		condition.Status = metav1.ConditionTrue
		condition.Reason = reasonResolvedRefs
		condition.Message = "All references resolved"
	}
	apimeta.SetStatusCondition(&proxy.Status.Conditions, condition)
}

// resolveReferences reports the spec references that do not resolve
// against the cluster: missing objects (NotFound) and missing required
// keys are returned in the unresolved slice so the caller can report
// ResolvedRefs=False and poll for them. Unexpected read errors (such as
// Forbidden or API server failures) fail fast and are returned as an
// error so the caller retries with backoff rather than issuing more
// calls against a failing or throttled API server. Policy references are
// resolved while rendering the configuration, because their documents are
// part of the rendered config. An empty slice and nil error mean every
// reference resolves — trivially so for inline-only proxies, which
// reference nothing.
func (r *ProxyReconciler) resolveReferences(ctx context.Context, proxy *praxisv1alpha1.Proxy, projections []sourceProjection) ([]string, error) {
	var unresolved []string
	for i := range proxy.Spec.Listeners {
		listener := &proxy.Spec.Listeners[i]
		if listener.TLS == nil {
			continue
		}
		name := listener.TLS.CertificateRef.Name
		secret := &corev1.Secret{}
		err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: name}, secret)
		switch {
		case apierrors.IsNotFound(err):
			unresolved = append(unresolved, fmt.Sprintf("listener %q: TLS certificate secret %q not found", listener.Name, name))
		case err != nil:
			return nil, fmt.Errorf("listener %q: get TLS certificate secret %q: %w", listener.Name, name, err)
		default:
			for _, key := range []string{tlsCertificateKey, tlsPrivateKeyKey} {
				if _, ok := secret.Data[key]; !ok {
					unresolved = append(unresolved, fmt.Sprintf("listener %q: TLS certificate secret %q lacks key %q", listener.Name, name, key))
				}
			}
		}
	}
	for _, env := range proxy.Spec.SecretEnv {
		secret := &corev1.Secret{}
		err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: env.SecretRef.Name}, secret)
		switch {
		case apierrors.IsNotFound(err):
			unresolved = append(unresolved, fmt.Sprintf("secretEnv %q: secret %q not found", env.Name, env.SecretRef.Name))
		case err != nil:
			return nil, fmt.Errorf("secretEnv %q: get secret %q: %w", env.Name, env.SecretRef.Name, err)
		default:
			if _, ok := secret.Data[env.SecretRef.Key]; !ok {
				unresolved = append(unresolved, fmt.Sprintf("secretEnv %q: secret %q lacks key %q", env.Name, env.SecretRef.Name, env.SecretRef.Key))
			}
		}
	}
	// File projections resolve against same-namespace Secrets/ConfigMaps.
	// Both are read uncached via APIReader, like the TLS and SecretEnv
	// Secrets above: both source informers retain metadata only. Every key a
	// reference explicitly requested (proj.RequiredKeys) must be present, even
	// when the whole source is mounted — a sibling reference may mount the
	// whole source while another names a specific key, and that key is still
	// required. A projection that requests no explicit key (pure whole-source)
	// has no RequiredKeys and so tolerates any contents. Messages name only the
	// kind, source and key — never values — so an unresolved reference never
	// leaks Secret contents.
	for _, proj := range projections {
		switch proj.Kind {
		case sourceKindSecret:
			secret := &corev1.Secret{}
			err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: proj.Namespace, Name: proj.Source}, secret)
			switch {
			case apierrors.IsNotFound(err):
				unresolved = append(unresolved, fmt.Sprintf("filter chain %q: file secret %q not found", proj.Chain, proj.Source))
			case err != nil:
				return nil, fmt.Errorf("filter chain %q: get file secret %q: %w", proj.Chain, proj.Source, err)
			default:
				for _, key := range proj.RequiredKeys {
					if _, ok := secret.Data[key]; !ok {
						unresolved = append(unresolved, fmt.Sprintf("filter chain %q: file secret %q lacks key %q", proj.Chain, proj.Source, key))
					}
				}
			}
		case sourceKindConfigMap:
			cm := &corev1.ConfigMap{}
			err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: proj.Namespace, Name: proj.Source}, cm)
			switch {
			case apierrors.IsNotFound(err):
				unresolved = append(unresolved, fmt.Sprintf("filter chain %q: file configmap %q not found", proj.Chain, proj.Source))
			case err != nil:
				return nil, fmt.Errorf("filter chain %q: get file configmap %q: %w", proj.Chain, proj.Source, err)
			default:
				for _, key := range proj.RequiredKeys {
					_, inData := cm.Data[key]
					_, inBinary := cm.BinaryData[key]
					if !inData && !inBinary {
						unresolved = append(unresolved, fmt.Sprintf("filter chain %q: file configmap %q lacks key %q", proj.Chain, proj.Source, key))
					}
				}
			}
		}
	}

	// If an explicit ServiceAccount is selected, verify it exists. The
	// SA watch is metadata-only, so reads go
	// through APIReader rather than the manager cache. A missing account
	// blocks publication but does not delete the account; creation of the
	// account cannot trigger a reconcile without the metadata watch.
	if proxy.Spec.ServiceAccountName != "" {
		sa := &corev1.ServiceAccount{}
		err := r.APIReader.Get(ctx, client.ObjectKey{
			Namespace: proxy.Namespace,
			Name:      proxy.Spec.ServiceAccountName,
		}, sa)
		switch {
		case apierrors.IsNotFound(err):
			unresolved = append(unresolved, fmt.Sprintf("serviceAccount %q not found", proxy.Spec.ServiceAccountName))
		case err != nil:
			return nil, fmt.Errorf("get serviceAccount %q: %w", proxy.Spec.ServiceAccountName, err)
		}
	}

	return unresolved, nil
}
