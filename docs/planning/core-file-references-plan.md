# Core API File References — Phased Implementation Plan

**Goal:** Let Core API users declare named file references on filters and
Policies, have the controller resolve them to deterministic paths, mount the
backing Secrets/ConfigMaps read-only, and report resolution through status —
without manual Deployment edits.

**Spec:** [docs/design/core-file-dependencies.md](../design/core-file-dependencies.md),
[docs/design/example-mappings.md](../design/example-mappings.md) (PR #113).
Tracking issue: [#93](https://github.com/praxis-proxy/gateway-controller/issues/93).

**Architecture:** Additive API fields (`files` on inline filters and
`Policy.spec.files`). A `praxis://files/<name>` URI resolves to a path under a
new per-chain tree `/var/run/praxis/filter-chains/<chain>/files/<ns>/<source>/<key>`.
The controller rewrites URI string values in native filter config and in the
rendered Policy document, projects the sources into the pod, and reports
`ResolvedRefs`. Delivered in three milestones, each shippable on its own.

**Tech stack:** Go, controller-runtime, kubebuilder CRDs + CEL, envtest, kind e2e.

## Global Constraints

- **≤750 lines of production code per PR** (tests/docs/generated excluded). Primary driver of PR count.
- Conventional commits; human-authored and cryptographically signed (`git commit -s`; signing is enforced by the author's git config, not a `-S` flag); **no AI authorship, co-author, or sign-off**.
- New capabilities require unit + envtest; runtime behaviour requires e2e.
- Run `make generate manifests verify` on any API change; commit generated code.
- Secret values must never appear in generated ConfigMaps, status, events or logs.

## Phasing (agreed)

| Milestone | Scope | Explicitly out |
| --- | --- | --- |
| **M1 — Steel thread** | Same-namespace Secret/ConfigMap refs on inline filters **and** Policies; URI resolution + path rendering; read-only mounts; config + Policy-document rewrite; **policy-document publication** (closes current gap); **mount-layout-keyed config revision isolation** (prevents the hot-reload race, see below); label-informer watch + `ResolvedRefs` retry. Includes with-key and whole-source (`praxis://files` root). | Cross-namespace copies (M2); revision GC/reuse semantics + reload refinements (M3) |
| **M2 — Cross-namespace** | Managed Secret/ConfigMap copies into the Proxy's namespace; copy sync/cleanup lifecycle; cross-namespace Policy consumption; cross-namespace label-informer + uncached fallback. | Revision GC/reuse + reload refinements (M3) |
| **M3 — Revisions & reload** | Revision GC/reuse semantics (collect abandoned revisions, deterministic reuse); reload refinements building on the M1 isolation base. | — |

**Coupling note (corrected).** Filter-config hot reload **already exists**:
`computeStartupRevision` excludes `FilterChains`, so a filter-config edit updates
the shared ConfigMap in place and all running pods hot-reload it without a
rollout (`TestReconcileProxy_RolloutTriggers`). Today that is safe because
hot-reloadable config is self-contained — it never references a pod-local mount.
File references break that invariant: a hot-reloadable config edit can now also
require a new mount, so an in-place update would make old pods reload config
referencing files only new pods mount. Therefore mount-layout-keyed config
revision isolation must land in **M1, before the first mounting PR** — it is not
deferrable. The ConfigMap name is keyed on the **mount layout** (not full config
content): mount-compatible edits keep the name → in-place hot reload (preserves
today's behaviour); mount-changing edits get a fresh ConfigMap + rollout with the
old one untouched. M3 keeps only the broader GC/reuse semantics and reload
refinements that build on this base.

## Cross-cutting decisions (apply to all milestones)

1. **New per-chain path tree.** Today config mounts at `/etc/praxis/config` and
   policy docs render a `config_path` of `/etc/praxis/policies/<ns>/<name>.yaml`
   that is **never mounted**. The design introduces
   `/var/run/praxis/filter-chains/<chain>/{files,policies}/...`. M1 adopts this
   tree. `policyConfigPath` becomes per-chain (same Policy used in two chains →
   one rendered copy per chain).
2. **Reference resolution is string-value replacement**, not interpolation:
   replace a complete string value equal to a `praxis://files/...` URI; never
   rewrite substrings. Applies to inline `config` (walk the decoded map) and to
   the parsed Policy `document`.
3. **Path safety:** construct from validated chain name + original source
   identity; verify the result stays beneath the chain's `files`/`policies` root;
   reject unsafe paths rather than cleaning them.
4. **Shared projection within a chain:** references to the same source share one
   projection (union of keys; whole-source wins if any ref omits `key`). Each
   named reference still resolves to its own file/dir.

## Review Focus (cross-cutting failure modes)

Each gets a test in the PR that owns the code, listed most-likely-to-bite first:

- **Secret leakage** — a missing/invalid Secret ref must surface in status/events/logs with kind/ns/name/key only, never contents. (Owner: M1 1d/1e resolution + status tests.)
- **Path traversal / collision** — crafted source names, a same-name Secret and ConfigMap under one chain root, or a reference escaping the root must be rejected, not silently merged/cleaned. (Owner: M1 1b path-safety tests.)
- **Missing key vs missing source** — distinct `ResolvedRefs` messages; an explicitly selected key that disappears is unresolved, a whole-source mount tolerates it. (Owner: M1 1d + M1 1f.)
- **Cross-namespace boundary in M1** — a cross-namespace Policy that declares `spec.files` must be rejected/unresolved in M1 (its files need M2 copies); a cross-namespace Policy **without** files must keep rendering as it does today (`resolvePolicy`/`TestRenderProxyConfig_PolicyRef`). (Owner: M1 1e validation test.)
- **Hot-reload mount race** — a mount-changing edit must not update the shared ConfigMap in place; old pods must keep config consistent with their mounts. (Owner: M1 1c isolation tests.)
- **DNS-1123 / reserved keys** — invalid reference or chain names, and `files`/URI colliding with controller-owned native keys, rejected at admission. (Owner: M1 1a CEL tests.)

---

## Milestone 1 — Steel thread (same-namespace)

Target: a Proxy with an inline filter, and a Policy with `spec.files`, each
referencing a same-namespace Secret/ConfigMap, produce correct native config and
mounted files in a running Praxis pod — with mount-changing edits isolated from
the existing hot-reload path. Watch labelled sources; retry late ones. No
cross-namespace.

### PR 1a — API types, CEL validation, CRD generation

- **Files:** `api/proxy/v1alpha1/filterchain_types.go` (add `Files` to `PraxisInlineFilter`), `api/proxy/v1alpha1/policy_types.go` (add `Files` to `PolicySpec`), new shared `PraxisFileReference` + source-key types in `common_types.go`; regenerate `zz_generated.deepcopy.go` + `config/crd/bases` + RBAC.
- **Scope:** `PraxisFileReference{Name, SecretRef, ConfigMapRef}`, source `{Name, Key *string}`. CEL: exactly one of `secretRef`/`configMapRef`; `name` DNS-1123 label; `name` unique within a `files` list. Field docs for `kubectl explain`.
- **Acceptance:** envtest schema/CEL tests — reject both/neither source, duplicate names, non-label names; accept valid with and without `key`. `make verify` clean.
- **Deps:** none. **Boundary:** no controller behaviour yet.

### PR 1b — URI parsing, path rendering, projection planning (pure)

- **Files:** new `internal/controller/filerefs.go` + test.
- **Scope:** parse `praxis://files/<name>` and `praxis://files` (reject extra segments, trailing slash, query, fragment, unknown name); `filesRoot(chain)` / `filePath(chain, ns, source, key)`; path-safety check; build a per-chain projection plan from a `files` list (key union, whole-source precedence, same-name Secret/ConfigMap collision detection).
- **Acceptance:** table-driven unit tests for every URI form, path output, traversal/collision rejection. No k8s client.
- **Deps:** 1a (types). **Boundary:** pure functions; not wired into reconcile.

### PR 1c — Mount-layout-keyed config revision isolation

- **Files:** `internal/controller/proxy_controller.go` (`configMapName` → keyed on mount layout; `reconcileConfigMap`; `reconcileDeployment` references the layout revision; orphan cleanup), `internal/controller/helpers.go`/`filerefs.go` (compute the mount-layout key, independent of config content).
- **Scope:** behaviour-preserving refactor that lands *before* any file mount. The config ConfigMap name incorporates a hash of the pod's **mount layout** (today: config volume + per-listener TLS). Mount-compatible config edits keep the name → in-place update → hot reload unchanged. Mount-changing edits (currently a TLS-listener change) get a fresh ConfigMap + rollout, old ConfigMap untouched; prune orphaned controller-owned config revisions. No file projections yet — 1d feeds file mounts into the same layout key and gets isolation for free.
- **Acceptance:** unit/envtest — config-only edit does **not** change the ConfigMap name and does not roll (preserves `TestReconcileProxy_RolloutTriggers`); a mount-layout change produces a new ConfigMap name + rollout and cleans up the old one. Existing hot-reload tests still pass.
- **Deps:** 1a. **Boundary:** mechanism only; file volumes added in 1d.

### PR 1d — Inline-filter steel thread, end-to-end

- **Files:** `internal/controller/proxy_config.go` (`renderFilterEntry` — resolve inline `Files`, rewrite URI values in decoded config, record projection), `internal/controller/proxy_controller.go` (`buildVolumes` — emit per-chain Secret/ConfigMap volumes+mounts, feeding the 1c mount-layout key; `resolveReferences` — report inline file refs), e2e test.
- **Scope:** same-namespace `secretRef`/`configMapRef`, with-key and whole-source; mount read-only mode 0644 under the chain `files` root; `ResolvedRefs` for missing source/key. Adding/removing a file mount flows through 1c isolation (new revision + rollout, old pods consistent).
- **Acceptance:** unit — config rewrite + volume building; envtest — `ResolvedRefs` true/false paths; mount-adding edit creates a new config revision + rollout (no old-pod poisoning); **e2e** — proxy + same-ns secret → resolved path present and file readable in the Praxis container.
- **Deps:** 1a, 1b, 1c. **Boundary:** no Policy, no cross-ns. *May split config-rewrite vs volume-building if >750.*

### PR 1e — Policy-document publication + `Policy.spec.files` + document rewrite

- **Files:** `internal/controller/proxy_controller.go` (publish `rendered.PolicyDocuments` to a ConfigMap and mount at the per-chain `policies` path — closes the never-implemented gap; the policy mount feeds the 1c layout key), `internal/controller/proxy_config.go` (`policyConfigPath` → per-chain; parse `spec.document`, resolve `praxis://files/<name>` against `Policy.spec.files`, rewrite rendered copy, leave stored doc unchanged), e2e.
- **Scope:** the M1 restriction applies **only to a Policy that declares `spec.files`**: if such a Policy is consumed from another namespace, its files can't be mounted in M1 (copies are M2) → report unresolved. A cross-namespace Policy **without** `files` keeps rendering exactly as today — M1 must not regress it. A same-namespace Policy's `files` resolve in its own namespace. `ResolvedRefs` reports missing Policy source/key, same as inline. Repeated Policy use within a chain shares one rendered copy.
- **Acceptance:** unit — document rewrite, stored-doc unchanged; envtest — same-ns Policy files resolve; a files-declaring cross-ns Policy reports unresolved **while a no-files cross-ns Policy still renders** (`TestRenderProxyConfig_PolicyRef` stays green); missing Policy source/key → `ResolvedRefs=false`; **e2e** — Policy with `spec.files` consumed via a Proxy, policy file mounted and readable.
- **Deps:** 1b, 1c, 1d (shared projection/mount + isolation). **Boundary:** same-ns **file sources** only; existing cross-ns Policy references without files are untouched. *Likely two PRs: (i) policy-doc publication+mount, (ii) `spec.files` rewrite.*

### PR 1f — Label-informer watch + late-source retry

- **Files:** manager cache setup (`cmd/` / manager wiring), `internal/controller/proxy_controller.go` (`SetupWithManager` watches + mapping handlers; label referenced sources during reconcile).
- **Scope:** Secret informer `ByObject` with label selector + `DisableFor` Secrets (direct reads during reconcile), per [#93 comment](https://github.com/praxis-proxy/gateway-controller/issues/93#issuecomment); ConfigMap watch; map source events → referencing Proxies/Policies; requeue/discovery so a later-created, later-labelled source resolves without a Proxy edit.
- **Acceptance:** envtest — create a Proxy with a missing source (`ResolvedRefs=false`), then create the source and assert reconcile resolves without editing the Proxy; assert status-only writes don't fan out.
- **Deps:** 1d, 1e. **Boundary:** same-ns sources only (cross-ns watch → M2). Note: for a normal (non-subPath) Secret/ConfigMap volume, Kubernetes *does* eventually update the mounted file content on an already-mounted source; what M1 does **not** provide is the filter *applying* that change (reload refinements are M3). Watch value here is status accuracy + initial availability + re-render on source change.

---

## Milestone 2 — Cross-namespace delivery

Target: a Proxy consuming a Policy (and its Secrets/ConfigMaps) from another
namespace, via controller-managed copies into the Proxy's namespace.

### PR 2a — Managed copy creation
Stable deterministic copy names (source kind+ns+name+consuming Proxy); create copy in Proxy ns; Proxy ownership; mirror all source data keys; never adopt/overwrite a user-owned object at that name. Acceptance: envtest create + ownership + no-adopt.

### PR 2b — Copy sync & cleanup lifecycle
Source change → copy update (incl. confirmed key removal); copies shared across chains; retain while any desired/existing workload needs them; delete on Proxy delete and on confirmed source deletion (even while refs remain); report-don't-delete on transient API read failure. Acceptance: envtest update/delete/recreate paths.

### PR 2c — Cross-namespace Policy consumption
Resolve a Policy in another namespace; resolve its `files` in the Policy's namespace via copies; mount at paths preserving original source identity; lift M1's same-ns restriction; source-deletion status. Acceptance: envtest + e2e cross-ns Policy.

### PR 2d — Cross-namespace informer + uncached fallback
Extend label-informer across namespaces; uncached lookups for refs absent from the filtered cache; periodic retry for missing/later-labelled sources. Acceptance: envtest discovery across namespaces.

---

## Milestone 3 — Revision GC/reuse & reload refinements

The core revision-isolation mechanism (mount-layout-keyed ConfigMap, new
revision + rollout on mount change) ships in **M1 PR 1c**. M3 builds on that
base with the broader lifecycle and reload work the steel thread does not need.

### PR 3a — Revision reuse & garbage collection
Deterministic revision names so retries reuse objects; delete controller-owned revisions no longer needed by any desired Deployment, ReplicaSet or Pod; collect abandoned revisions during a later rollout. Acceptance: envtest GC + reuse (beyond the basic orphan prune added in 1c).

### PR 3b — Compatible-edit hot reload refinements (design flow #3)
Formalize that mount-compatible edits update the current revision in place for Praxis to reload, and that an unresolved edit retains the last-published config rather than partially replacing it; wire reload for any filter needing it. Acceptance: e2e — rotate a credential / edit config, assert the running filter picks it up.

### PR 3c — Copy revision interactions (with M2)
Ensure cross-namespace copies participate correctly in revision retention/GC. Acceptance: envtest copy+revision retention across a rollout.

---

## Filter mappings are not code PRs

The 11 filters in [example-mappings.md](../design/example-mappings.md) are
covered by generic resolution. Only two need attention, both inside existing
PRs: `credential_inject` whole-source directory (M1 1d/1f) and `gcp_adc`'s
`GOOGLE_APPLICATION_CREDENTIALS` env-var form (explicitly unsupported — document
`key_file` only). The rest are docs + e2e fixtures.

## Execution

Detailed TDD step-by-step plans are written per milestone at execution time,
**M1 first**, once this breakdown is approved. Each PR above becomes a task set
with failing-test-first steps and acceptance commands.
