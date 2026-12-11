# Importing the praxis core layer

This project's praxis core layer — the `Proxy` and `Policy` APIs in group
`praxis.io`, and the controllers that reconcile them — is importable as an
ordinary Go module, so a downstream controller can run it inside its own
manager rather than deploying this project's binary alongside its own.

The two layers are siblings in both trees, and the directory names match:

| Layer | API | Controllers | Group |
| --- | --- | --- | --- |
| Praxis | `api/praxis/v1alpha1` | `pkg/controller/praxis` | `praxis.io` |
| AI Gateway | `api/aigateway/v1alpha1` | `pkg/controller/aigateway` | `aigateway.praxis.io` |

The AI Gateway layer is not part of this contract. It is a facade that lowers
to the praxis API, so the dependency runs one way only: praxis never imports
it, and a lint rule enforces the direction.

A worked example lives in
[`examples/praxis-core-consumer`](../examples/praxis-core-consumer). CI compiles it on every
change, so the snippets below are kept honest.

## 1. Depend on the module

```console
go get github.com/praxis-proxy/gateway-controller@<commit>
```

There are no semver tags yet, so pin a pseudo-version off `main`. Tagged
releases will follow; until then treat the API as unstable and expect to move
with us.

We track the latest controller-runtime and Kubernetes libraries rather than
declaring a support floor, so minimal version selection may pull your build
up. At the time of writing the praxis core layer needs nothing newer than
controller-runtime v0.25.2 and Kubernetes v0.37.0.

## 2. Register the types and the controllers

```go
import praxiscore "github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"

scheme := runtime.NewScheme()
utilruntime.Must(clientgoscheme.AddToScheme(scheme))
utilruntime.Must(praxiscore.AddToScheme(scheme))

mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme /* and yours */})
// ...
if err := praxiscore.AddToManager(mgr, praxiscore.Options{}); err != nil {
    return err
}
```

`AddToManager` is the supported entry point. It registers both controllers and
the field indexes they rely on. The reconciler types are exported only so that
tests can drive them directly — construct them yourself and you are outside
the contract, because a field added later will compile to its zero value in
your repository.

`Options` is empty today. It exists so that adding a setting later does not
change the signature.

## 3. Generate the CRDs and RBAC

Rather than vendoring YAML, generate both from the markers in the imported
packages. `go.mod` then pins the code and the manifests together, so they
cannot drift:

```make
$(CONTROLLER_GEN) crd \
  paths=github.com/praxis-proxy/gateway-controller/api/praxis/... \
  output:crd:artifacts:config=config/crd/bases

$(CONTROLLER_GEN) rbac:roleName=praxis-core-role \
  paths=github.com/praxis-proxy/gateway-controller/pkg/controller/praxis/... \
  output:rbac:artifacts:config=config/rbac/praxis-core
```

Both paths are recursive and name the praxis core layer explicitly. The two layers
are sibling packages, so selecting one never depends on excluding the other.
This repo generates `config/rbac/role.yaml` from the same path, so that file
is the reference copy of the role.

Generating a separate role rather than merging into your own keeps your
hand-written rules and their justifications untouched; bind both.

Any controller-gen from v0.19.0 to v0.23.0 produces identical output from
these markers apart from the `controller-gen.kubebuilder.io/version`
annotation.

## 4. Manager options

This layer ships `CacheOptions()` and `ClientOptions()`. The cache options
label-scope Deployment and Service informers to controller-managed children.
ConfigMaps, Secrets and ServiceAccounts use unscoped metadata-only informers.
The client options route typed reads of these built-in types past the cache.
You can merge these settings into your own manager configuration.

If you adopt the Deployment and Service label selectors, retain the matching
direct-read client settings. A scoped cache reports an unlabelled or foreign
child as absent, leading to repeated `AlreadyExists` failures when publication
attempts to create it. Live reads let the ownership guard report the conflict.

ConfigMap publication and Secret/ServiceAccount content reads use
`mgr.GetAPIReader()` independently of `ClientOptions()`. This includes the
GETs inside `CreateOrUpdate` for native-configuration and Policy-document
ConfigMaps. ConfigMap pruning lists metadata through the existing informer;
it does not start a typed ConfigMap informer. Avoid typed ConfigMap or Secret
cache reads in your own code too: they create a second informer holding full
objects.

The proxy controller watches ConfigMap and Secret metadata to re-resolve file
dependencies, and retains listener certificate routing on the same Secret
informer. Field indexes select the inline consumers and Policies, then the
Proxies referencing those Policies. Sources need no controller labels or writes.

Metadata alone can contain the payload: `kubectl apply` records the whole
object in `kubectl.kubernetes.io/last-applied-configuration`. `CacheOptions()`
therefore strips annotations and managed fields from both ConfigMap and Secret
metadata, retaining labels, identity, resourceVersion and owner references.
If you do not adopt `CacheOptions()`, install equivalent transforms yourself:

```go
ctrl.Options{Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
    &corev1.Secret{}: {Transform: yourStrip},  // nil annotations, nil managedFields
    &corev1.ConfigMap{}: {Transform: yourStrip},
}}}
```

`AddToManager` cannot check this for you — `cache.Cache` exposes no way to
read the transforms a manager was built with — so it is a contract rather
than an assertion.

The proxy controller also runs a cluster-wide metadata-only watch on
ServiceAccounts, so that a referenced account appearing or disappearing
reaches the reconcile loop without an edit to the Proxy. Like the Secret
watch, it fires no informer that holds typed data; `AddToManager` registers
the watch and the field index it uses. Your RBAC role must include `get`,
`list`, and `watch` on `serviceaccounts` — the generated role in
`config/rbac/role.yaml` includes this. Regenerate your role (section 3) to
pick it up.

The shipped manager's ConfigMap, Secret and ServiceAccount metadata watches
are cluster-wide; indexed lookups bound event fan-out, not cache scope. An
importer that scopes its manager must cover the namespaces whose resources it
serves. The generated role's existing ConfigMap permissions cover both source
watching and owned-child publication. The role includes `get`, `list`, and
`watch` on `secrets` and `serviceaccounts`; treat these as broad read grants.
Metadata-only requests reduce retained data, not Kubernetes API authority.

## What is not covered

- **Running both controllers in one cluster.** This project and a downstream
  controller both install cluster-scoped `praxis.io` CRDs, and two managers
  reconciling the same `Proxy` would fight. Treat the installs as mutually
  exclusive.
- **Your manager's MVS outcome.** `examples/praxis-core-consumer` proves the layer
  compiles and generates; it cannot reproduce dependency resolution against
  your module graph.
