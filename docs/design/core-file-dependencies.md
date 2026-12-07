# External file dependencies for Core API filters

Status: Draft.

Implementation scope: M1 supports same-namespace file sources. A cross-namespace
Policy without `spec.files` is supported; one declaring files reports
`ResolvedRefs=False`. Cross-namespace source copies described below are proposed
for M2. The mounted document paths below reflect the M1 implementation.

Related work: [Core filter file dependencies #93](https://github.com/praxis-proxy/gateway-controller/issues/93).

## Overview

Core API users need to supply configuration files, credentials and TLS material
to Praxis filters without editing controller-managed Deployments.

This proposal adds named file references to filter and Policy configuration.
The Core controller resolves each reference, renders its filesystem path and
creates the matching read-only mount. `praxis://files/<reference-name>` identifies
a declared reference; `praxis://files` identifies the filter chain's shared file
root.

The [Prometheus Operator's fixed mount convention](https://github.com/prometheus-operator/prometheus-operator/blob/main/pkg/prometheus/common.go)
is the reference for controller-owned placement. This proposal also lets the
controller resolve references while rendering native Praxis configuration.

See [Existing filter examples](example-mappings.md) for mappings of the filters
listed in issue #93.

## Use cases

- **Configuration files:** mount a routing-overlay ConfigMap and set
  `intelligent_route.overlay_file` to its path. Render a referenced Policy as
  a file and set the native policy filter's `config_path`.
- **Credentials:** supply a metering token, provider API key or service-account
  credential from a Secret.
- **Credentials selected at request time:** start `credential_inject` with an
  empty credential table and a directory root. `intelligent_route` supplies the
  selected credential's namespace, Secret name and key. Core projects the
  declared Secrets in the layout the credential filter expects. A route
  reference alone does not authorize adding another Secret to the projection.
  See the [projected credential example](https://github.com/praxis-proxy/ai/blob/main/examples/configs/intelligent-route-projected-credentials.yaml).
- **TLS material:** supply CA bundles, client certificates and private keys
  through ConfigMaps or Secrets.
- **AI Gateway generation:** let the AI Gateway layer declare file references
  through Core, including references inside generated Policy documents.
- **Updates and cleanup:** rotate credentials, update configuration and remove
  dependencies through the API. Report missing dependencies, preserve user-owned
  sources and distinguish files being projected from the runtime applying them.

## Proposal

### Constraints

- **Read-only mounts:** Secret and ConfigMap files use mode `0644`, matching the
  current controller default. This version has no per-reference permission
  settings.
- **Secret handling:** Secret values must not appear in generated ConfigMaps,
  status, events or logs.
- **Local reference names:** names in a filter's `files` list must be unique
  within that filter configuration. Names in `Policy.spec.files` must be unique
  within that Policy. Different configurations may reuse names; lookup is local
  to the declaring configuration.
- **Shared roots within a chain:** filters in one chain share its projected
  sources. Different chains have separate roots. This separates layouts and
  reference resolution, but filters run in the same process and can access
  other mounted paths.
- **Resource-local sources:** Secrets and ConfigMaps must be in the namespace
  of the resource declaring the reference. Inline Proxy references use the
  Proxy's namespace; Policy references use the Policy's namespace.
- **Cross-namespace Policy use:** a Proxy may reference a Policy in another
  namespace and consume its declared dependencies. Proxy authors are trusted
  with this access. This version requires no Policy-side grant or back-reference.

For example, a Proxy in `gateway-system` using a Policy in `team-alpha` resolves
that Policy's Secrets and ConfigMaps in `team-alpha`. The Policy cannot select
sources outside its own namespace.

### File references and paths

The examples below use proposed Core API fields.

```yaml
inlineFilter:
  type: external_metering
  files:
    - name: metering-auth
      secretRef:
        name: metering-provider
        key: token
  config:
    internal_auth_token:
      file: "praxis://files/metering-auth"
```

Each entry in `files` selects exactly one source through `secretRef` or
`configMapRef`. Both require `name` and accept an optional `key`:

- With `key`, project that data entry as a file.
- Without `key`, mount all current and future keys in the source as a directory.
  Do not enumerate its current keys in the Pod specification.

The entry's own `name` is the file reference name. It does not rename the source
object or its keys on disk.

Reference names and chain names must be valid
[DNS-1123 labels](https://github.com/kubernetes/apimachinery/blob/master/pkg/util/validation/validation.go#L146),
enforced by the CRD schema. Chain names become
filesystem components; reference names are lookup aliases. 

| Reference | Resolves to |
| --- | --- |
| `praxis://files/<reference-name>` | The selected file, or the source directory if `key` is omitted. |
| `praxis://files` | The consuming chain's file root. |

These are the only supported URI forms. Unknown names, extra path segments,
trailing slashes, query strings and fragments are errors. 

Construct paths from the validated chain name and original source identity.
Source object names and keys retain their Kubernetes constraints. Before
publishing configuration, verify that generated paths remain beneath the
consuming chain's intended `files` directory or `/etc/praxis/policies` for
generated Policy documents. Reject an unsafe path rather than cleaning it into a
different path.

The controller replaces complete string values in native filter configuration
and the parsed `Policy.spec.document`. It does not interpolate references within
larger strings. Stored Policy documents retain their URIs; only rendered copies
contain resolved paths.

Secret and ConfigMap contents remain unchanged, including in cross-namespace
copies. The controller does not parse or rewrite reference-looking source data.

Within a chain, references to the same source share one projection: key-specific
references project the union of their keys, and if any reference omits `key`, the
whole source is projected once. Either way, each named reference still resolves to
its own selected file or source directory.

Feature documentation must recommend grouping related files into shared Secrets
or ConfigMaps, rather than using a separate source for each file. Reusing a
source reduces the number of projections and mounts within a chain.

#### Reference an individual file

A ConfigMap reference uses the same structure:

```yaml
inlineFilter:
  type: intelligent_route
  files:
    - name: routing-overlay
      configMapRef:
        name: routing-overlay
        key: overlay.json
  config:
    overlay_file: "praxis://files/routing-overlay"
```

Secret and ConfigMap files use this layout:

```text
/var/run/praxis/filter-chains/<chain-name>/files/<namespace>/<source-name>/<key>
```

For chain `inference` and a source in `grid-demo`, the metering example resolves to
`/var/run/praxis/filter-chains/inference/files/grid-demo/metering-provider/token`.

The namespace, source name and key all come from the original source, and
references to the same source are combined. Different sources that would occupy
the same directory are rejected — including a same-name Secret and ConfigMap in
one namespace under the same chain root.

#### Reference the chain's file root

A filter that locates files at request time can use the root directly:

```yaml
inlineFilter:
  type: credential_inject
  files:
    - name: granite-credentials
      secretRef:
        name: granite-provider
  config:
    credentials: []
    projected_credential_mount_base: "praxis://files"
```

In chain `inference`, `praxis://files` resolves to
`/var/run/praxis/filter-chains/inference/files`. Omitting `key` projects every
entry in `granite-provider`:

```text
files/
└── grid-demo/
    └── granite-provider/
        ├── one
        └── two
```

This matches the runtime's `<root>/<namespace>/<secret-name>/<key>` lookup.
The namespace identifies the original source and preserves the required layout;
it does not allow a reference to select a source outside its declaring resource's
namespace.

#### Reference files from a Policy

A Policy declares references in `spec.files` and uses their URIs in
`spec.document`:

```yaml
apiVersion: praxis.io/v1alpha1
kind: Policy
metadata:
  name: gateway-auth
  namespace: security
spec:
  files:
    - name: api-keys
      secretRef:
        name: consumer-keys
        key: keys.yaml

  document: |
    engine_settings:
      dispatch: policy

    plugins:
      - name: api-key-auth
        kind: identity/api-key
        hooks: [identity.resolve]
        on_error: fail
        config:
          credential:
            kind: header
            name: X-API-Key
          provider:
            kind: file
            path: "praxis://files/api-keys"
            refresh_secs: 5
            max_staleness_secs: 30

    global:
      authentication: [api-key-auth]
      authorization:
        pre_invocation:
          - "require(authenticated)"
      assertions:
        request:
          strip: [X-API-Key]
```

The controller parses and validates every document, but only modifies and
re-emits YAML when an entire decoded string value is a file reference that
needs replacement. If no values need replacement, it publishes the
original document byte-for-byte, preserving comments, whitespace, quotes and
document markers, even when `spec.files` declares unused sources. URI text in
comments, mapping keys or embedded text does not trigger rewriting. Parsing
is still required to recognise escaped URI values and reject malformed YAML,
duplicate keys, additional documents and undeclared references.

References resolve against that Policy's `spec.files`. In chain `inference`,
the provider path becomes
`/var/run/praxis/filter-chains/inference/files/security/consumer-keys/keys.yaml`.
The source Secret is in `security`, even if the Proxy is in another namespace.

The stored document retains its URIs. Resolve each Policy identity
(namespace/name) once per render and reuse that snapshot for every consuming
chain's document, filter options and file projections. Record the generation
and UID from that same snapshot in `RenderedPolicies` for publication
bookkeeping. A later render resolves the Policy again; snapshots are not shared
between renders. Each consuming chain gets a rendered copy with its own
resolved paths. Repeated uses of the same Policy within a chain share that copy.

Generated Policy documents are whole-mounted read-only from one per-proxy
ConfigMap at `/etc/praxis/policies`, without `items` or `subPath`. A Policy with
files gets a document per consuming chain; a Policy without files shares one
document across chains:

```text
/etc/praxis/policies/<chain>_<namespace>_<policy-name>.yaml  # with files
/etc/praxis/policies/<namespace>_<policy-name>.yaml          # without files
```

For this example, the native policy filter's `config_path` is
`/etc/praxis/policies/inference_security_gateway-auth.yaml`.
Keys exceeding 253 bytes are shortened with a deterministic SHA-256 suffix;
keys at or below that limit retain these names.

The per-proxy Policy documents ConfigMap has an aggregate data limit of
1,048,576 bytes (1 MiB), matching the
[Kubernetes ConfigMap data limit](https://kubernetes.io/docs/concepts/configuration/configmap/#motivation).
Count the UTF-8 bytes of every rendered document stored in it: shared document
entries count once, while separate chain-specific entries each contribute their
contents. The native configuration ConfigMap has its own independent 1 MiB
data limit. Validate both outputs before creating or updating either ConfigMap.
If either exceeds its limit, set Proxy `Programmed=False` with reason
`ConfigMapSizeLimitExceeded` and a message identifying the output, byte count
and limit. Retain the last published ConfigMaps, workload and published revision;
a valid edit can resume publication. Sharding Policy documents across multiple
ConfigMaps is deferred; mounted paths remain unchanged.

Both generated ConfigMaps use the same mount-layout key:
`<proxy>-config-<layoutKey>` and `<proxy>-policies-<layoutKey>`. The key includes
file projections and the sorted generated Policy document paths, even for
Policies without files. Document contents are excluded. With neither
projections nor documents, the native config keeps its historical
`<proxy>-config` name. Content-only edits keep the layout key and update the
current ConfigMap in place. Adding, removing or renaming a document, or changing
file projections, changes the key and rolls the Deployment. Previous ConfigMaps
are retained unchanged until the rollout converges, then pruned if owned by the
Proxy.

For layouts with Policy documents, each file projection contributes `Chain`,
`Kind`, `Namespace`, `Source`, `Keys`, `WholeSource` and `Path` to the key.
`RequiredKeys` is validation-only and is excluded: changing which keys must
exist in an already whole-mounted source does not change its mount identity.
Missing required keys still prevent publication. Selected-key projections
remain distinguished by `Keys`. File-only layouts retain their existing hash
calculation for compatibility.

The document set participates because native configuration and Policy documents
arrive through separate volumes. Updating them in place could expose a new
`config_path` before its document arrives, or remove a document while the old
configuration still references it. A fresh ConfigMap pair preserves the old
paths for existing Pods while new Pods start with the matching pair. Adopting
document-set keying changes existing Policy-using Proxies' ConfigMap names and
causes a rollout; file-only layout keys remain unchanged.

#### Alternatives considered

| Approach | Pros | Cons |
| --- | --- | --- |
| User supplies the literal mount location, such as `/var/run/praxis/filter-chains/<chain>/files/<namespace>/<source>/<key>` | Removes URI rewriting and its YAML re-emission risks. The controller can publish the document verbatim while still validating dependencies and mounting sources. | Exposes the mount layout as a public compatibility contract. Chain-specific paths tie a reusable Policy to a deployment layout. Users must keep document paths aligned with file declarations. A layout change requires updating affected user-authored Policies and inline filter configs, or retaining the old mount paths for compatibility. |
| User supplies `praxis://files/<name>` or the chain-root form `praxis://files` | Keeps documents independent of physical mount locations. Named dependencies resolve against declared files, and a reusable Policy can resolve in each consuming chain. The controller can change mount locations without requiring users to rewrite document paths. Documents without reference values are published byte-for-byte after validation. | When reference values need replacement, the controller must rewrite and emit YAML while preserving unrelated meaning. This requires explicit handling and tests for scalar types, aliases, merge keys and document boundaries. Policies declaring files still need a document per consuming chain. |

**Decision (2026-12-07):** retain `praxis://` references. Literal paths simplify
the controller but move mount-layout coupling and compatibility obligations to
users. Keep the rewrite contained in the Policy rendering module and enforce
semantic preservation with regression and fuzz tests. YAML re-emission is
limited to documents whose reference values need replacement; declaring files
alone does not trigger it. Data-plane URI resolution is outside the current
scope.

### Deliver sources across namespaces

Kubernetes volumes can only reference Secrets and ConfigMaps in the Pod's
namespace, so for a Policy source in another namespace the controller creates a
copy in the Proxy's namespace. Secrets remain Secrets, ConfigMaps remain
ConfigMaps, and sources already in the Proxy's namespace are mounted directly.

Each copy is owned by the Proxy that consumes it. Chains that need the same
source share one copy. Copy names are stable, built from the source kind,
namespace, name and consuming Proxy. A user-owned object already at that name
is never adopted or overwritten.

Each managed copy mirrors all data keys from its source Secret or ConfigMap,
regardless of reference key selections. Pod volumes still project only the
requested keys, or the whole source when `key` is omitted. Changing key
selections does not prune the copy; changes and deletions in the original
source continue to synchronize.

All source keys therefore exist in the Proxy's namespace, even when a Policy
selects only one.

Mounted paths retain the original source identity, regardless of the copy's
name. A data update passes through copy synchronization, Kubernetes projection
and the consumer's reload mechanism. Adding source keys updates the copy without
changing the Pod template.

Copies remain as long as the desired Deployment or existing workloads need them.
Deleting the Proxy cleans up its copies, and confirmed source deletion removes
them too, even while references remain. The lifecycle below covers updates and
cleanup in detail.

### Cache filtering

To improve cache performance and reduce its size, the controller will label
Secrets referenced by Proxies or Policies, including
`inlineFilter.files[].secretRef`, for selection by a cache label filter.

References absent from the filtered cache are checked through uncached lookups.
Missing Secrets are retried periodically, allowing later-created Secrets to be
discovered and labelled without another Proxy or Policy edit. The detailed flow
belongs in the task breakdown.

### Status and runtime application

Use the existing status contract:

- `ResolvedRefs` reports whether required sources and selected keys resolve.
- `Programmed` and `publishedRevision` report successful publication of the
  desired configuration and workload resources, including required copies.
- `Ready` reports desired workload readiness. `servingReplicas` counts ready
  replicas reported by the Deployment.

None confirms that current file contents reached every Pod or were applied by
Praxis. Source contents can change without changing the Proxy's generation.
The controller reports dependency and publication failures it observes; this
version provides no runtime acknowledgement of file updates.

The controller resolves references and manages mounts independently of filter
type. Source-content changes alone do not trigger a rollout. Filters control
when they reread files; applying an update may require a configuration reload
or Pod restart.

### Mounts, file layout and file updates

A running Proxy Pod receives every file as a read-only mount. Three kinds of
content arrive, each in its own volume:

- **Native configuration** — the rendered Praxis config.
- **Rendered Policy documents** — one rendered copy per referenced Policy per
  consuming chain when it declares files, with its `praxis://files` URIs resolved
  to paths. Policies without files share a document across chains.
- **File sources** — the referenced Secrets and ConfigMaps themselves, mounted
  directly (a same-namespace source) or through a managed copy (a cross-namespace
  Policy source).

```mermaid
flowchart LR
    subgraph sources["Cluster objects"]
        cfg["Native configuration"]
        pol["Rendered Policy documents"]
        src["Secret / ConfigMap sources"]
    end

    subgraph pod["Proxy Pod (read-only mounts)"]
        m1["/etc/praxis/config"]
        m2["/etc/praxis/policies"]
        m3["/var/run/praxis/filter-chains/&lt;chain&gt;/files/..."]
    end

    cfg --> m1
    pol --> m2
    src --> m3

    m2 -. "document path points at" .-> m3
```

A rendered Policy document does not contain the file; it contains the path to the
file source mounted alongside it. The runtime reads the document, then follows
that path to the mounted source.

#### Mounted file layout

Each filter chain has its own file root. Sources sit under it keyed by their
original namespace and name, so two chains never share a layout:

```text
/etc/praxis/policies/
├── <namespace>_<policy-name>.yaml          # Policy without files
└── <chain>_<namespace>_<policy-name>.yaml  # Policy with files
/var/run/praxis/filter-chains/<chain>/files/
└── <namespace>/
    └── <source-name>/
        └── <key>
```

#### How updates are applied

Two kinds of change follow two different flows. The distinction is whether the
set of mounts changes — not whether the bytes change. Both flows apply to source
Secrets and ConfigMaps and to their managed copies.

```mermaid
flowchart TD
    start["A referenced source or configuration changes"] --> q{"Does the mount layout change?<br/>(a source added, removed, renamed,<br/>or different keys selected)"}

    q -- "No: content only" --> c1["Same mounts, same paths"]
    c1 --> c2["Source data or document text updated in place"]
    c2 --> c3["Kubernetes refreshes the projected files on existing Pods"]
    c3 --> c4["No rollout. The runtime applies the change<br/>on its next reload, if it rereads files"]

    q -- "Yes: layout change" --> r1["New configuration revision prepared<br/>(previous revision left intact)"]
    r1 --> r2["Pods rolled: new Pods mount the new layout,<br/>old Pods keep the old one until replaced"]
    r2 --> r3["Each Pod's documents always match the mounts it has"]
```

**Content-only changes** — rotating a credential, or editing a Policy document
that still fits its existing mounts — update in place with no rollout. Whether
the change takes effect immediately depends on whether the filter rereads its
files; the controller guarantees only that the updated content reaches the Pod.

**Layout changes** — adding, removing or renaming a source, or selecting
different keys, or adding/removing the policy-documents volume — produce a new
configuration revision and a rollout. This keeps every Pod's documents
consistent with the sources it actually mounts: a Pod is
never handed a document that points at a file it has not been given.

The six flows below cover these cases in detail, including failure, recovery and
cleanup.

#### 1. Create a Proxy

1. Resolve every required source and selected key.
2. Prepare managed copies, native configuration and rendered Policy files.
3. Create the Deployment with matching configuration and mounts.

If a dependency is missing, report it and retry when it becomes available.
Withhold Deployment creation until all required dependencies resolve.

**Reason:** a new Pod needs its files before Praxis starts. Supplying a missing
dependency should be enough to resume deployment without another Proxy edit.

#### 2. Update an existing source's contents

1. Keep the same source identity, paths and mount definitions.
2. Synchronize any cross-namespace copy, including confirmed key removals.
3. Kubernetes updates the directory projection asynchronously.
4. The consumer reads or reloads the contents through its supported mechanism.

Adding or removing keys in a whole-source mount is a content update. The
directory reference remains valid; the consumer handles requests for missing
files. If an explicitly selected key disappears, report an unresolved
dependency. Existing Pods may retain older projected data.

**Reason:** rotating a credential, or adding a key to a whole-source mount, needs
no volume change. Projection and runtime application are separate steps. A
filter that caches file contents may need a configuration reload or Pod restart
before changed contents take effect.

#### 3. Edit configuration without changing mounts

1. Resolve and validate the desired references.
2. If a source or selected key is missing, report it and retain the last
   published configuration and Pod template.
3. Otherwise, update the current native configuration and rendered Policy files
   for Praxis to reload.

Policy document content edits use this flow when their file requirements fit
the existing mounts and the set of generated document paths is unchanged.
Mounted source data remain live while an invalid edit is pending.

**Reason:** compatible edits can hot reload. An unresolved edit must not
partially replace a working configuration.

#### 4. Add, replace or change mounts

Use this flow when the rendered volume or mount definitions change: adding a
source, changing projected keys or paths, or switching between selected-key and
whole-source projection. Also use it when generated Policy document paths are
added, removed or renamed, even when the policy-documents volume is already
mounted. Source references already satisfied by existing mounts do not require
it unless they also change the generated document set.

A configuration revision contains the generated native configuration and
rendered Policy files for a mount layout.

1. Resolve the desired sources and prepare copies. If a dependency is
   unresolved, retain the previous configuration and mounts.
2. Prepare a new configuration revision. Leave the previous revision unchanged.
3. Update the Pod template to reference the new revision and required mounts.
4. Kubernetes replaces Pods through its normal Deployment rollout. Old Pods
   keep the previous generated configuration; new Pods receive the new
   configuration and mounts together.
5. Observe the rollout and retain objects still needed by the desired Deployment
   or existing workloads.

The startup command and container paths stay the same. For example,
`proxy-config-r1` and `proxy-config-r2` both expose
`/etc/praxis/config/config.yaml` in their respective Pods. Revisions group
generated configuration with mounts; Secret and ConfigMap source values remain
live.

If the rollout fails, report failure on the Proxy and keep reconciling the same
desired revision. Preserve objects still needed by workloads. This version has
no automatic rollback. Kubernetes owns Deployment status; availability depends
on rollout strategy and readiness checks.

**Reason:** updating a shared ConfigMap could make an old Pod reload paths
that only replacement Pods mount. Separate revisions keep each Pod's generated
configuration consistent with its mounts.

#### 5. Remove a reference from a Proxy or Policy

1. Validate the edit. If configuration still uses the removed reference name,
   report an error and retain the previous configuration.
2. Combine the remaining requirements within each chain. Keep projections
   needed by other references.
3. Apply the configuration update or rollout flow, as appropriate.
4. Remove generated configuration and copies only when no desired Deployment
   or existing workload needs them. Preserve user-owned sources.

**Reason:** removing a reference must not delete its source or break old Pods
that still need its files during a rollout.

#### 6. Delete a referenced source

1. Confirm source deletion and report the unresolved dependency on each
   consuming Proxy.
2. Delete its managed copies, even while references remain. Report temporary API
   read failures without deleting copies.
3. Keep the required reference in the desired mount plan. Do not hide the error
   by removing it, and do not force a Proxy shutdown or restart.
4. Keep reconciling. If the source returns, recreate the required copy and resume
   synchronization without another Proxy edit.

Report the original source kind, namespace and name, but never its contents.
Existing Pods may retain mounted data, while new Pods cannot start if a required
volume source is unavailable. If a credential file is missing, `credential_inject`
returns HTTP 503 for affected requests rather than crashing.

**Reason:** this version reports dependency loss and lets Kubernetes and the
consumer determine its runtime effect. Copy deletion follows the original
source's lifecycle; it does not guarantee immediate credential revocation.

### Configuration revision reuse and cleanup

Only mount-layout changes create a new configuration revision. Names are
deterministic for that layout, so retries reuse objects. Compatible
configuration edits hot reload through the current revision.

The controller uses normal Deployment reconciliation, with no revision queue,
serialized user edits or automatic rollback.

Retain generated configuration needed by the desired Deployment or existing
workloads, including Pods and ReplicaSets that need it to create Pods. Delete
unused controller-owned revisions and copies. A completed rollout normally
releases the old revision, but an abandoned revision can be collected during
another rollout if nothing needs it.

**Reason:** versioning prevents the configuration-versus-mount race; reuse and
cleanup prevent an indefinite history of unused objects. Revisions still needed
by workloads remain, so there is no fixed two-ConfigMap limit.

References: [Deployment rollout behaviour](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/#updating-a-deployment),
[versioned configuration during rollouts](https://kubernetes.io/docs/tutorials/configuration/updating-configuration-via-a-configmap/#update-configuration-via-an-immutable-configmap-that-is-mounted-as-a-volume)
and [Secret volume updates](https://kubernetes.io/docs/concepts/configuration/secret/#using-secrets-as-files-from-a-pod).

## Acceptance criteria

Unit tests, envtest integration tests and e2e tests must collectively validate
the six numbered scenarios in [Mounts, file layout and file updates](#mounts-file-layout-and-file-updates),
including their defined failure, recovery and cleanup behaviour. E2E tests must
verify file consumption and the stated update and rollout behaviour in a running
Proxy.

Detailed test cases, fixtures and test implementation belong in the individual
task breakdowns.

## Future considerations

[Kubernetes projected volumes](https://kubernetes.io/docs/concepts/storage/projected-volumes/)
could consolidate several sources into fewer mounts. This is an implementation
choice independent of the public API. Consolidation must preserve the documented
paths and update behaviour, including adding keys to a whole-source reference
without a Pod rollout.

Projected Kubernetes service-account tokens could be another source type when
a concrete consumer requires them. They are outside this version's scope; the
confirmed dependencies use Secrets, ConfigMaps or generated documents.

Policy-owner grants or back-references could restrict which Proxies or namespaces
may consume a Policy and its dependencies. This is beyond this version's trust
in Proxy authors.

Filter metadata identifying file-valued fields could enable validation to reject
hard-coded paths. This would extend the discovery work proposed in
[Praxis #1594](https://github.com/praxis-proxy/praxis/issues/1594).
