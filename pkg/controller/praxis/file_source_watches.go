package praxis

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// indexFileSource indexes both consumer kinds by source kind/namespace/name.
// It is derived from the spec, so missing sources and failed renders remain
// discoverable. Token aliases and SecretEnv references have separate lifecycles.
const indexFileSource = ".spec.fileSource"

func fileSourceKey(kind sourceKind, namespace, name string) string {
	return string(kind) + "/" + namespace + "/" + name
}

func extractFileSourceRefs(obj client.Object) []string {
	var keys []string
	seen := make(map[string]bool)
	add := func(kind sourceKind, name string) {
		key := fileSourceKey(kind, obj.GetNamespace(), name)
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	addFiles := func(files []praxisv1alpha1.FileReference) {
		for _, ref := range files {
			if ref.SecretRef != nil {
				add(sourceKindSecret, ref.SecretRef.Name)
			}
			if ref.ConfigMapRef != nil {
				add(sourceKindConfigMap, ref.ConfigMapRef.Name)
			}
		}
	}
	switch consumer := obj.(type) {
	case *praxisv1alpha1.Proxy:
		for _, chain := range consumer.Spec.FilterChains {
			for _, entry := range chain.Filters {
				if entry.InlineFilter != nil {
					addFiles(entry.InlineFilter.Files)
				}
			}
		}
	case *praxisv1alpha1.Policy:
		addFiles(consumer.Spec.Files)
	}
	return keys
}

func (r *ProxyReconciler) mapConfigMapToProxies(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.mapFileSourceToProxies(ctx, obj, sourceKindConfigMap)
}

// mapFileSourceToProxies unions inline, Policy and TLS consumers. All lookups
// use spec indexes: no successful render or source contents are needed, and a
// shared source costs one lookup per affected Policy rather than a full scan.
func (r *ProxyReconciler) mapFileSourceToProxies(ctx context.Context, obj client.Object, kind sourceKind) []reconcile.Request {
	key := fileSourceKey(kind, obj.GetNamespace(), obj.GetName())
	var requests []reconcile.Request
	seen := make(map[reconcile.Request]bool)
	add := func(request reconcile.Request) {
		if !seen[request] {
			seen[request] = true
			requests = append(requests, request)
		}
	}
	indexes := []client.MatchingFields{{indexFileSource: key}}
	if kind == sourceKindSecret {
		indexes = append(indexes, client.MatchingFields{IndexTLSSecretRef: client.ObjectKeyFromObject(obj).String()})
	}
	for _, index := range indexes {
		var proxies praxisv1alpha1.ProxyList
		if err := r.List(ctx, &proxies, client.InNamespace(obj.GetNamespace()), index); err != nil {
			log.FromContext(ctx).Error(err, "list proxies referencing source", "source", key, "index", index)
			continue
		}
		for i := range proxies.Items {
			add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&proxies.Items[i])})
		}
	}
	var policies praxisv1alpha1.PolicyList
	if err := r.List(ctx, &policies, client.InNamespace(obj.GetNamespace()), client.MatchingFields{indexFileSource: key}); err != nil {
		log.FromContext(ctx).Error(err, "list policies referencing source", "source", key)
		return requests
	}
	for i := range policies.Items {
		for _, request := range r.referencingProxies(ctx, &policies.Items[i]) {
			add(request)
		}
	}
	return requests
}
