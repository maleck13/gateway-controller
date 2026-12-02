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
- Conventional commits; `git commit -s`; **no AI co-author / signoff**.
- New capabilities require unit + envtest; runtime behaviour requires e2e.
- Run `make generate manifests verify` on any API change; commit generated code.
- Secret values must never appear in generated ConfigMaps, status, events or logs.

## Phasing (agreed)

| Milestone | Scope | Explicitly out |
| --- | --- | --- |
| **M1 — Steel thread** | Same-namespace Secret/ConfigMap refs on inline filters **and** Policies; URI resolution + path rendering; read-only mounts; config + Policy-document rewrite; **policy-document publication** (closes current gap); label-informer watch + `ResolvedRefs` retry. Includes with-key and whole-source (`praxis://files` root). | Cross-namespace copies (M2); config revisions + filter reload (M3) |
| **M2 — Cross-namespace** | Managed Secret/ConfigMap copies into the Proxy's namespace; copy sync/cleanup lifecycle; cross-namespace Policy consumption; cross-namespace label-informer + uncached fallback. | Config revisions + reload (M3) |
| **M3 — Revisions & reload** | Immutable versioned config revisions (`r1`/`r2`); mount-layout-change rollout flow; compatible-edit hot reload; revision/copy GC. | — |

**Coupling note:** reload and config revisions ship together in M3. The revision
machinery exists to prevent the shared-ConfigMap reload race; with nothing
reloading in M1/M2, that race cannot occur, so both defer safely. In M1/M2, new
mounts reach pods through the existing pod-template-change → rollout path.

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

- **Secret leakage** — a missing/invalid Secret ref must surface in status/events/logs with kind/ns/name/key only, never contents. (Owner: M1 1c/1d resolution + status tests.)
- **Path traversal / collision** — crafted source names, a same-name Secret and ConfigMap under one chain root, or a reference escaping the root must be rejected, not silently merged/cleaned. (Owner: M1 1b path-safety tests.)
- **Missing key vs missing source** — distinct `ResolvedRefs` messages; an explicitly selected key that disappears is unresolved, a whole-source mount tolerates it. (Owner: M1 1c + M1 1e.)
- **Cross-namespace boundary in M1** — a Policy referenced from another namespace must be rejected/unresolved in M1, not silently half-work. (Owner: M1 1d validation test.)
- **DNS-1123 / reserved keys** — invalid reference or chain names, and `files`/URI colliding with controller-owned native keys, rejected at admission. (Owner: M1 1a CEL tests.)

---

## Milestone 1 — Steel thread (same-namespace)

Target: a Proxy with an inline filter, and a Policy with `spec.files`, each
referencing a same-namespace Secret/ConfigMap, produce correct native config and
mounted files in a running Praxis pod. Watch labelled sources; retry late ones.
No reload, no revisions, no cross-namespace.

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

### PR 1c — Inline-filter steel thread, end-to-end

- **Files:** `internal/controller/proxy_config.go` (`renderFilterEntry` — resolve inline `Files`, rewrite URI values in decoded config, record projection), `internal/controller/proxy_controller.go` (`buildVolumes` — emit per-chain Secret/ConfigMap volumes+mounts; `resolveReferences` — report inline file refs), e2e test.
- **Scope:** same-namespace `secretRef`/`configMapRef`, with-key and whole-source; mount read-only mode 0644 under the chain `files` root; `ResolvedRefs` for missing source/key.
- **Acceptance:** unit — config rewrite + volume building; envtest — `ResolvedRefs` true/false paths; **e2e** — proxy + same-ns secret → resolved path present and file readable in the Praxis container.
- **Deps:** 1a, 1b. **Boundary:** no Policy, no cross-ns, no reload. *May split config-rewrite vs volume-building if >750.*

### PR 1d — Policy-document publication + `Policy.spec.files` + document rewrite

- **Files:** `internal/controller/proxy_controller.go` (publish `rendered.PolicyDocuments` to a ConfigMap and mount at the per-chain `policies` path — closes the never-implemented gap), `internal/controller/proxy_config.go` (`policyConfigPath` → per-chain; parse `spec.document`, resolve `praxis://files/<name>` against `Policy.spec.files`, rewrite rendered copy, leave stored doc unchanged), e2e.
- **Scope:** Policy must be same-namespace as the Proxy in M1 (cross-ns consumption → M2) — reject/unresolve otherwise. Policy `files` sources resolved in the Policy's namespace. Repeated Policy use within a chain shares one rendered copy.
- **Acceptance:** unit — document rewrite, stored-doc unchanged; envtest — same-ns resolve, cross-ns Policy rejected; **e2e** — Policy with `spec.files` consumed via a Proxy, policy file mounted and readable.
- **Deps:** 1b, 1c (shared projection/mount). **Boundary:** same-ns only. *Likely two PRs: (i) policy-doc publication+mount, (ii) `spec.files` rewrite.*

### PR 1e — Label-informer watch + late-source retry

- **Files:** manager cache setup (`cmd/` / manager wiring), `internal/controller/proxy_controller.go` (`SetupWithManager` watches + mapping handlers; label referenced sources during reconcile).
- **Scope:** Secret informer `ByObject` with label selector + `DisableFor` Secrets (direct reads during reconcile), per [#93 comment](https://github.com/praxis-proxy/gateway-controller/issues/93#issuecomment); ConfigMap watch; map source events → referencing Proxies/Policies; requeue/discovery so a later-created, later-labelled source resolves without a Proxy edit.
- **Acceptance:** envtest — create a Proxy with a missing source (`ResolvedRefs=false`), then create the source and assert reconcile resolves without editing the Proxy; assert status-only writes don't fan out.
- **Deps:** 1c, 1d. **Boundary:** same-ns sources only (cross-ns watch → M2). Note: in M1 a content change to an *already-mounted* source does not reach running pods (reload is M3); watch value here is status accuracy + initial availability.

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

## Milestone 3 — Config revisions & reload

Target: content/mount changes reach running pods safely; the config-vs-mount
race is eliminated; unused objects are collected.

### PR 3a — Immutable versioned config revisions
Deterministic revision names per mount layout; versioned ConfigMap(s) (`proxy-config-r1`/`-r2`) exposing a stable in-pod path; pod template references the current revision. Acceptance: envtest revision creation + stable path.

### PR 3b — Mount-layout-change rollout (design flow #4)
New layout → new revision + pod-template update → Deployment rollout; old pods keep old revision+mounts; retain objects still needed by workloads; report rollout failure, no auto-rollback. Acceptance: envtest + e2e rollout with new mount.

### PR 3c — Compatible-edit hot reload (design flow #3)
Edits that fit existing mounts update the current revision in place for Praxis to reload; unresolved edits retain last-published config. Wire reload for filters that support it. Acceptance: e2e — rotate a credential / edit config, assert running filter picks it up.

### PR 3d — Revision & copy garbage collection
Reuse deterministic objects on retry; delete controller-owned revisions/copies no longer needed by any desired Deployment, ReplicaSet or Pod; collect abandoned revisions during a later rollout. Acceptance: envtest GC + reuse.

---

## Filter mappings are not code PRs

The 11 filters in [example-mappings.md](../design/example-mappings.md) are
covered by generic resolution. Only two need attention, both inside existing
PRs: `credential_inject` whole-source directory (M1 1c/1e) and `gcp_adc`'s
`GOOGLE_APPLICATION_CREDENTIALS` env-var form (explicitly unsupported — document
`key_file` only). The rest are docs + e2e fixtures.

## Execution

Detailed TDD step-by-step plans are written per milestone at execution time,
**M1 first**, once this breakdown is approved. Each PR above becomes a task set
with failing-test-first steps and acceptance commands.
