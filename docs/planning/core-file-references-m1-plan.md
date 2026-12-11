# M1 Steel Thread — Implementation Plan

> **For agentic workers:** Use applicable agent-skills for implementation,
> testing and review, load `.agents/skills/gateway-controller-craft/SKILL.md`,
> and follow the repository's required Go-agent workflow.
> Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Resolve same-namespace `praxis://files/...` references on inline filters and Policies into deterministic per-chain paths, mount the backing Secrets/ConfigMaps read-only, publish+mount rendered Policy documents, and report `ResolvedRefs` — with metadata watches and direct reads that re-resolve late sources.

## User capabilities by implementation stage

Each row describes the outcome once that stage's implementation and required
checks are complete. The status column distinguishes current code from evidence
still required; publication and mounting do not prove that a runtime reads a file.

| Stage | What a Core API user can do | Current status and limits |
| --- | --- | --- |
| 1A–1C — API and layout foundation | Submit file declarations using the validated Core API fields. | Implemented foundation; usable file delivery starts at 1D. Parsing and layout planning alone do not publish mounts. |
| 1D — Inline file references | Declare same-namespace Secret/ConfigMap dependencies on an inline filter, use `praxis://files/<alias>` in its configuration and receive read-only mounts with missing-source/key status. | Implemented; E2E verifies projection and lifecycle. Actual file consumption is demonstrated by the Policy attribute-file consumer. |
| 1E-i / 1E-ii — Policy documents and files | Reference a Policy whose document is published and mounted; use aliases for files in the Policy's namespace when the consuming Proxy is in that namespace. | Implemented; the active E2E fixture verifies file-backed allow/deny decisions. Cross-namespace Policies declaring source files remain blocked until M3. |
| 1F-i — Metadata cache and importer safety | Embed Core in another manager while ConfigMap publication reads remain uncached and ownership watches retain metadata only, including without `ClientOptions()`. | Implemented and verified together with 1F-ii. ConfigMap/Secret annotations and managed fields are stripped; both ConfigMap publishers and pruning avoid typed cache reads. |
| 1F-ii — Dependency event routing | Create, update, delete or recreate referenced sources and have affected inline/Policy consumers re-resolve without editing their Proxy or Policy. | Implemented with indexed metadata-event routing and real-manager coverage. Source metadata edits recheck dependencies without Deployment writes. Data updates do not themselves imply a rollout or runtime reload. |
| 1G / 1H — Operator guidance and runtime closeout | Follow the operator guide and check update/rollout behaviour on a real cluster. | Complete. The pinned Policy consumer and lifecycle checks pass under kind, together with the full IPv4 E2E suite. Reload behaviour remains consumer-specific. |

## Implementation context

**Architecture:** Additive API fields (`files`). Pure URI/path/projection functions in a new `filerefs.go`. `renderFilterEntry` rewrites URI string values and emits a per-chain projection plan carried on `renderedConfig`; reconcile threads the plan into `buildVolumes`. Rendered Policy documents are published to a ConfigMap and mounted. Because filter config already hot-reloads in place (`computeStartupRevision` excludes `FilterChains`), the config ConfigMap is **keyed on the mount layout** so a mount-changing edit gets a fresh ConfigMap + rollout instead of poisoning old pods mid-rollout; mount-compatible edits still hot-reload. Metadata-only Secret/ConfigMap informers map source events through reference indexes to consuming Proxies. Contents are read directly; user-owned sources are not labelled or modified.

**Tech Stack:** Go, controller-runtime, kubebuilder CRDs + CEL, envtest, kind e2e.

**Spec:** [docs/design/core-file-dependencies.md](../design/core-file-dependencies.md), [docs/design/example-mappings.md](../design/example-mappings.md). Breakdown: [core-file-references-plan.md](core-file-references-plan.md).

**Current status (2026-12-11):** The combined 1F implementation has passed
verification, and its implementation and test files are committed. Task 1G
operator guidance is committed as `196e8f1`. Task 1H completes the remaining
runtime acceptance checks: four focused specs and the full IPv4 E2E suite
pass. M1 implementation and acceptance coverage are complete. Deliver 1H as a
separate commit in the same eventual PR as 1G.
The following earlier audit records the pre-1F baseline.

**Status audit (2026-12-10):** The 1A–1E controller implementation is committed
in this checkout; remaining Policy runtime checks are still open. PR
[#146](https://github.com/praxis-proxy/gateway-controller/pull/146) is merged
as `e3ef03f` and supplies the Secret metadata/TLS watch foundation, cache
stripping, RBAC, tests and import documentation. General file-source routing
and ConfigMap metadata caching remain open. Task 1F now has two implementation
handoffs: 1F-i for cache/importer safety and 1F-ii for routing with integration
coverage. M2 account resolution, inline and Policy token aliases are implemented;
checkpoints A and B passed. Cross-namespace source files remain blocked until M3.
The existing guide's remaining work is tracked in 1G; 1H's skipped/unverified
runtime cases remain open. No test suites were rerun for this consolidation.

## Global Constraints

- ≤750 lines production code per PR (tests/docs/generated excluded).
- Conventional commits; human-authored and cryptographically signed (`git commit -s`; signing is enforced by the author's git config, not a `-S` flag); **no AI authorship, co-author, or sign-off**.
- `make generate manifests verify` on any API change; commit generated output.
- Secret values never in generated ConfigMaps, status, events or logs.
- Same-namespace sources only in M1 (cross-namespace is M3).
- Validation includes `make lint`, `make tidy` and `go mod tidy -diff` alongside
  each task's focused tests. Retain necessary tidy corrections; inspect any
  dependency changes rather than restoring a known untidy file.

## Review Focus

- **Secret leakage** — unresolved/invalid refs report kind/ns/name/key only → Task 1D, 1F tests.
- **Path traversal / collision** — crafted names, same-name Secret+ConfigMap under one chain root, escape above root → rejected → Task 1B tests.
- **Missing key vs missing source** — distinct messages; selected-key-gone = unresolved, whole-source tolerates → Task 1D, 1F tests.
- **Cross-namespace Policy in M1** — a cross-ns Policy *declaring `spec.files`* is unresolved (files need M3 copies); a cross-ns Policy *without* files keeps rendering as today, not regressed → Task 1E-ii test.
- **Hot-reload mount race** — a mount-changing edit must not update the shared ConfigMap in place; old pods keep config consistent with their mounts → Task 1C tests.
- **DNS-1123 / reserved keys** — invalid reference names and `files`/URI colliding with controller-owned native keys rejected at admission → Task 1A tests.

---

## Task 1A — API types, CEL validation, CRD generation

**Files:**
- Modify: `api/praxis/v1alpha1/common_types.go` (add `FileReference`, `FileSourceRef`)
- Modify: `api/praxis/v1alpha1/filterchain_types.go` (`InlineFilter.Files`)
- Modify: `api/praxis/v1alpha1/policy_types.go` (`PolicySpec.Files`)
- Generated: `zz_generated.deepcopy.go`, `config/crd/bases/*`, `config/rbac/*`
- Test: `test/integration/...` (CRD/CEL envtest, alongside existing schema tests)

**Interfaces — Produces:**
```go
// Exactly one of SecretRef/ConfigMapRef set.
type FileReference struct {
    Name         string               // DNS-1123 label, unique within its files list
    SecretRef    *FileSourceRef `json:"secretRef,omitempty"`
    ConfigMapRef *FileSourceRef `json:"configMapRef,omitempty"`
}
// Key nil => whole source projected as a directory.
type FileSourceRef struct {
    Name string  // required, MinLength=1
    Key  *string `json:"key,omitempty"`
}
```
`Files []FileReference` added to `InlineFilter` and `PolicySpec` (both `+optional`).

- [x] **Step 1 — Write failing envtest cases** in the CRD validation suite:
  - `accepts files with secretRef and a key`
  - `accepts files with configMapRef and no key` (whole source)
  - `rejects a files entry setting both secretRef and configMapRef`
  - `rejects a files entry setting neither`
  - `rejects duplicate reference names within one files list`
  - `rejects a reference name that is not a DNS-1123 label` (e.g. `Bad_Name`)
  Each applies a `Proxy`/`Policy` and asserts the apiserver error (or success).

- [x] **Step 2 — Run, verify fail** (`Files` field unknown / no CEL): `make test-integration` for the suite. Expected: FAIL.

- [x] **Step 3 — Add the types + markers.** `FileReference`: CEL `has(self.secretRef) != has(self.configMapRef)` (message "exactly one of secretRef or configMapRef must be set"); `name` `Pattern=^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, `MaxLength=63`. For name uniqueness, mark `Files` `+listType=map` / `+listMapKey=name` (native, mirrors the existing `Listeners` pattern — a CEL uniqueness rule exceeds the apiserver CEL cost budget when nested under the unbounded `filterChains[]`/`filters[]` arrays). Add field docs (become `kubectl explain`).

  **DONE** — shipped in `9f632c3` using `listType=map`/`listMapKey=name`.

- [x] **Step 4 — Generate:** `make generate manifests verify`. Expected: clean, generated files updated.

- [x] **Step 5 — Run, verify pass:** `make test-integration`. Expected: PASS.

- [x] **Step 6 — Commit:** `feat(api): add file references to inline filters and policies`

---

## Task 1B — URI parsing, path rendering, projection planning (pure)

**Files:**
- Create: `pkg/controller/praxis/filerefs.go`
- Test: `pkg/controller/praxis/filerefs_test.go`

**Interfaces — Consumes:** `FileReference` (1A). **Produces:**
```go
const filterChainsRoot = "/var/run/praxis/filter-chains"
func chainFilesRoot(chain string) string     // <root>/<chain>/files
// Policy documents use /etc/praxis/policies, not a per-chain policies directory.

// parseFileURI reports whether value is a praxis://files URI, the referenced
// name ("" for the bare root), and whether it is the chain-root form.
func parseFileURI(value string) (name string, isRoot, ok bool)

// filePath builds <filesRoot>/<ns>/<source>[/<key>] and errors if the result
// escapes the chain files root.
func filePath(chain, namespace, source string, key *string) (string, error)

type sourceKind string // "Secret" | "ConfigMap"
type sourceProjection struct {
    Chain       string
    Kind        sourceKind
    Namespace   string
    Source      string
    Keys        []string // selected keys (sorted, de-duped); empty => whole source
    WholeSource bool
}
// planProjections merges a chain's references into one projection per source:
// union of keys, WholeSource if any reference omits key; errors on a same-name
// Secret and ConfigMap colliding under one chain root. namespace is the resolving
// (same-)namespace applied to every projection (FileSourceRef carries none).
func planProjections(chain, namespace string, refs []praxisv1alpha1.FileReference) ([]sourceProjection, error)
```

**DONE** — shipped on `gh-issue-93-phase-1` (`filerefs.go`). `planProjections` takes `namespace`; Policy document publication is covered by 1E-i.

- [x] **Step 1 — Write failing table tests:**
  - `parseFileURI`: `praxis://files/metering-auth` → (`metering-auth`,false,true); `praxis://files` → (``,true,true); rejects (`ok=false`) extra segments, trailing slash, query, fragment, non-`files` host, empty name.
  - `filePath`: builds the metering example path exactly; errors on a source name containing `..` or `/` that escapes the root.
  - `planProjections`: two refs to one Secret (keys `a`,`b`) → one projection, Keys `[a b]`; one keyed + one whole → WholeSource true; same-name Secret and ConfigMap → error.

- [x] **Step 2 — Run, verify fail:** `go test ./pkg/controller/praxis/ -run TestFileRefs -v`. Expected: FAIL (undefined).

- [x] **Step 3 — Implement** `filerefs.go`. Path safety: build from validated parts, then verify `strings.HasPrefix(cleaned, root+"/")`; reject rather than clean.

- [x] **Step 4 — Run, verify pass:** same command. Expected: PASS.

- [x] **Step 5 — Commit:** resolution and projection planning are committed in
  the current ancestry (including the file-mounting work merged in #137).

---

## Task 1C — Mount-layout-keyed config revision isolation

> **DECISION (folded into 1D, extended by 1E).** The layout key covers file
> projections and the presence of the policy-documents volume, not every mount:
> TLS-listener changes already force a rollout
> (`Listeners` is in `computeStartupRevision`) and are never hot-reloaded into
> old pods, so TLS was never the poisoning hazard — and keying on it would rename
> every existing TLS proxy's ConfigMap on upgrade (fleet-wide rollout). With a
> file-only key at the time, 1C had no observable behaviour until file mounts
> existed, so
> its mechanism (layout-keyed `configMapName` defaulting to `<proxy>-config` when
> there are no file projections or policy documents, + orphan prune) is
> implemented **inside Task 1D**,
> where it is testable end-to-end. This standalone 1C section is retained for the
> design rationale only; there is no separate 1C PR.

**Current contract (2A-3 supersedes historical naming compatibility):** every
layout, including an empty one, has a deterministic hash suffix. The key also
includes explicit workload identity and canonical token declarations. No
pre-release hash/name compatibility is required. Validation-only `RequiredKeys`
are excluded for all layouts. The historical sequencing rationale below does
not require the old unsuffixed naming mode to be reintroduced.

Behaviour-preserving refactor that lands **before** any file mount. Filter config
hot-reloads in place today (`computeStartupRevision` excludes `FilterChains`;
`TestReconcileProxy_RolloutTriggers` asserts "filter configuration reloads without
a rollout"). That is safe only because today's hot-reloadable config references no
pod-local mount. File references (1D/1E) break that, so the config ConfigMap name
must be keyed on the **mount layout**: mount-compatible edits keep the name →
in-place hot reload; mount-changing edits get a fresh ConfigMap + rollout with the
old ConfigMap untouched.

**Files:**
- Modify: `pkg/controller/praxis/proxy_controller.go` (`configMapName` → incorporates a mount-layout hash; `reconcileConfigMap`; `reconcileDeployment`/`buildPodTemplate` reference the layout-keyed name; prune orphaned controller-owned config ConfigMaps)
- Modify: `pkg/controller/praxis/filerefs.go` (`mountLayoutKey` — stable hash of file projections and generated Policy document names, independent of document content)
- Test: `proxy_controller_test.go`, `proxy_hot_reload_test.go`

**Interfaces — Consumes:** `sourceProjection` (1B, empty in this task — fed by 1D/1E). **Produces:**
```go
// mountLayoutKey hashes file projections and sorted policy document names, independent
// of document content. TLS layout is covered by computeStartupRevision.
func mountLayoutKey(projections []sourceProjection, policyDocumentNames []string, identity string, tokens []serviceAccountTokenPlan) (string, error)
// configMapName uses the layout hash even when there are no additional mounts.
func configMapName(proxy *praxisv1alpha1.Proxy, layoutRev string) string
```

- [x] **Step 1 — Write failing tests:**
  - a config-only edit (filter config change, same mounts) does **not** change the ConfigMap name and does **not** roll pods (preserves `TestReconcileProxy_RolloutTriggers`).
  - a mount-layout change (adding a file ref) produces a **new** ConfigMap name, a rollout, and prunes the previous controller-owned config ConfigMap once the rollout converges.
  - a Proxy with no file refs or policy documents has stable names across
    unchanged reconciles; it need not retain a pre-release ConfigMap name.

  **DONE** (1D-b commit 1) — `TestMountLayoutKey`, `TestConfigMapName`, `TestDeploymentRolledOut`, `TestReconcileProxy_ConfigMapNaming`, `TestReconcileProxy_OrphanConfigMapPrune`.

- [x] **Step 2 — Run, verify fail.**

- [x] **Step 3 — Implement** the layout key + layout-keyed ConfigMap name + orphan prune. `mountLayoutKey` hashes mounted file fields and generated Policy document names (both sorted, excluding document contents), plus identity/token inputs added in 2A-3. Empty inputs also produce a hash. `pruneOrphanConfigMaps` is gated on `deploymentRolledOut` so an old ConfigMap is retained until rollout convergence; requeues otherwise.

- [x] **Step 4 — Run unit/integration, verify pass.** Existing hot-reload tests still green; `go vet` + `make lint` clean.

- [x] **Step 5 — Commit:** folded into the committed 1D-b work (no separate 1C PR).

---

## Task 1D — Inline-filter steel thread + config revision isolation (end-to-end)

> **Includes the folded-in 1C mechanism.** `configMapName` becomes keyed on the
> **file-mount layout and policy volume presence**: no file projections or policy
> documents → `<proxy>-config`; either present → `<proxy>-config-<layoutHash>`.
> A file-ref edit that changes
> mounts yields a new ConfigMap name + rollout with the old ConfigMap left intact
> (old pods stay consistent); a mount-compatible filter edit keeps the name and
> hot-reloads as today. Orphaned controller-owned config ConfigMaps are pruned.
> Likely split into two PRs given LOC: (1D-a) render rewrite + projection
> recording, (1D-b) volumes + layout-keyed naming + orphan prune + status + e2e.

**Progress:**
- **1D-a** (render rewrite + projection recording): DONE, committed (`38e5678`, rebased onto merged #126).
- **1D-b commit 1** (layout-keyed `configMapName` + `mountLayoutKey` + `deploymentRolledOut` + `pruneOrphanConfigMaps`): DONE, committed. Covers the folded 1C mechanism (Task 1C steps 1–4) and the isolation half of Step 4 below.
- **1D-b commit 2** (`buildVolumes` projection volumes/mounts + `resolveReferences` file-ref status + e2e spec): DONE, committed in the file-mounting work merged in #137. Resolution gates publication (missing source/key → `ResolvedRefs=false` + requeue, nothing published). Task 1H supplies the runtime lifecycle and consumption evidence.

**Files:**
- Modify: `pkg/controller/praxis/proxy_config.go` (`renderFilterEntry` signature gains `chain string`; resolve inline `Files`, rewrite URI values in decoded config; append to `rendered.Projections`)
- Modify: `pkg/controller/praxis/proxy_controller.go` (`buildVolumes`, `buildPodTemplate`, `reconcileDeployment` thread the projection plan into volumes **and** the 1C mount-layout key; `resolveReferences` reports inline file refs)
- Modify: `pkg/controller/praxis/proxy_config.go` (`renderedConfig.Projections []sourceProjection`)
- Test: `pkg/controller/praxis/proxy_config_test.go`, `proxy_controller_test.go`, `test/e2e/...`

**Interfaces — Consumes:** 1B functions/types, 1C `mountLayoutKey`/`configMapName`. **Produces:**
```go
// on renderedConfig:
Projections []sourceProjection
// rewrite a complete string value equal to a praxis://files URI, in place,
// walking maps/slices; non-URI strings untouched.
func rewriteFileURIs(config map[string]any, chain string, resolve func(name string) (string, error)) error
// buildVolumes now also emits per-projection volumes/mounts.
func buildVolumes(proxy *Proxy, projections []sourceProjection) ([]corev1.Volume, []corev1.VolumeMount)
```

- [x] **Step 1 — Write failing unit tests:**
  - `rewriteFileURIs` replaces `overlay_file: praxis://files/routing-overlay` with the resolved ConfigMap path; leaves a non-URI string and a `praxis://files` root value handled per rule (root → filesRoot). *(1D-a)*
  - `renderFilterEntry` with an inline filter + `files` (secretRef, key) produces config whose value is the resolved path and records one `sourceProjection`. *(1D-a)*
  - `buildVolumes` emits a read-only mount at the per-chain source dir; keyed ref uses volume `items`; whole-source mounts the directory (`TestBuildVolumes_Projections`). *(1D-b commit 2)*
  - deterministic, DNS-1123 volume names ≤63 chars, stable across reconciles (`projectionVolumeName`). *(1D-b commit 2)*

- [x] **Step 2 — Run, verify fail.**

- [x] **Step 3 — Implement** render rewrite *(1D-a)* + projection recording *(1D-a)* + volume building *(1D-b commit 2)*. `projections` threaded through `reconcileDeployment → buildPodTemplate → buildVolumes`; explicit API-server defaults preserved.

- [x] **Step 4 — `resolveReferences` + isolation:** proxy with inline `files` → `ResolvedRefs=false` with distinct "not found" vs "lacks key"; resolves once the Secret/ConfigMap exists with the key (fake-client tests in `TestResolveReferences`). Adding a file ref → new layout-keyed ConfigMap + rollout, old ConfigMap pruned after rollout (`TestReconcileProxy_OrphanConfigMapPrune`, commit 1). Resolution gates publication. *(Harness uses the controller-runtime fake client, not real envtest.)*

- [x] **Step 5 — Run unit + integration, verify pass.** `go test`, `go vet`, `make lint` clean.

- [x] **Step 6 — Write e2e** (`test/e2e/proxy_files_test.go`): Secret + Proxy whose inline filter references it; asserts the resolved path is in the mounted config and the file is readable in the Praxis container.

- [x] **Step 7 — Run e2e, verify pass:** `make test-e2e` (kind).

- [x] **Step 8 — Commit:** (1D-a) render rewrite + projection and (1D-b)
  layout-keyed naming + prune + volumes + status + e2e are committed.

---

## Task 1E-i — Publish and mount rendered Policy documents

Closes the earlier gap where `PolicyDocuments` were rendered then discarded,
leaving the policy filter's `config_path` file absent from the container.

**Design decision:** a single per-proxy documents ConfigMap
(`<proxy>-policies-<layoutKey>`), whole-mounted (no `Items` or `subPath`)
read-only at `/etc/praxis/policies`. The config and documents ConfigMaps share
the key computed by `mountLayoutKey` (extended with identity/token inputs in 2A-3). Sorted
generated document names participate even for file-less Policies: adding,
removing or renaming any document changes the key and rolls the Deployment.
Projection changes also roll onto a fresh ConfigMap pair, retaining old objects
unchanged until rollout convergence. Document content edits with the same names
keep the key and Pod template, permitting hot reload; controller integration
tests verify publication, not runtime reload. The paired revision avoids new
configuration referencing a document before its separate volume updates, or old
configuration losing a document while it is still in use.

For all layouts, hash only each projection's mounted fields:
`Chain`, `Kind`, `Namespace`, `Source`, `Keys`, `WholeSource` and `Path`.
Exclude validation-only `RequiredKeys` without changing reference validation.
Changing required keys in a whole-source mount must not roll the Deployment;
changing selected `Keys` still must. No pre-release file-only or policy-only
hash compatibility is required.

ConfigMap keys cannot contain `/`, so mounted filenames and `config_path` are
flat: `<ns>_<name>.yaml` for file-less Policies, shared across chains, and
`<chain>_<ns>_<name>.yaml` for Policies with files (1E-ii). Names exceeding 253
bytes receive a deterministic SHA-256 suffix. Retain one documents ConfigMap
with an aggregate rendered-data limit of 1,048,576 bytes (1 MiB). The native
configuration has the same independent limit. Validate both outputs before
publishing either ConfigMap; equality is allowed, and counts use value bytes,
not rune counts or the sum of two independent ConfigMaps. An oversized output
sets Proxy `Programmed=False` / `ConfigMapSizeLimitExceeded`, with output size
and limit in the message, while retaining the last published resources and
revision. Policy changes can recover publication after returning below the
limit. Test aggregate overflow from individually valid Policies, exact
boundaries, retained resources and recovery through the Policy watch. Sharding
is deferred.

**Files:**
- Modify: `pkg/controller/praxis/proxy_config.go` (`policyConfigPath` → flat `policyMountPath/<ns>_<name>.yaml`; a `policyDocumentKey(ns, name)` helper for the valid ConfigMap key; `PolicyDocuments` continues to key by the rendered `config_path`)
- Modify: `pkg/controller/praxis/proxy_controller.go` (reconcile the layout-keyed policies ConfigMap from `rendered.PolicyDocuments`, owned via `ensureControlledBy` + `CreateOrUpdate` + managed-by label; add a read-only whole-mount policy volume when documents exist; prune obsolete owned ConfigMaps after rollout convergence)
- Test: `proxy_config_test.go`, `proxy_controller_test.go`, `test/e2e/...`

**Interfaces — Consumes:** `renderedConfig.PolicyDocuments` (keyed by `config_path`). Its generated path keys supply `policyDocumentNames` to `mountLayoutKey`; document contents are excluded.

- [x] **Step 1 — Write failing tests:**
  - `policyConfigPath` returns the flat path; `policyDocumentKey` is a valid ConfigMap key (no `/`); the same Policy in two chains yields one key/one file.
  - reconcile publishes `<proxy>-policies-<layoutKey>` containing each rendered document at its flat key and whole-mounts it read-only at `policyMountPath` so the `config_path` file exists.
  - a policy **document edit** keeps the same ConfigMap name and does **not** roll the Deployment; removing all policies removes the volume, changes the config ConfigMap name, and prunes the old pair after rollout convergence.

- [x] **Step 2 — Run, verify fail.**

- [x] **Step 3 — Implement** publication + mount. Reuse the `ensureControlledBy` + `CreateOrUpdate` pattern; proxy-owned; whole-mount (no `Items`).

- [x] **Step 4 — Write e2e** (`test/e2e/proxy_policy_test.go`): a Proxy referencing a Policy renders a readable policy file at `config_path` and serves a real request. Verified under kind in 1H.

- [x] **Step 5 — Run unit/integration/e2e, verify pass.** Unit, integration, vet and lint pass; the Policy-document E2E passes under kind in 1H.

- [x] **Step 6 — Commit:** Policy-document publication is committed in #140
  (`35abd4e`); runtime verification is recorded separately in 1H.

---

## Task 1E-ii — `Policy.spec.files` + document rewrite

**Files:**
- Modify: `pkg/controller/praxis/proxy_config.go` (parse `policy.Spec.Document` YAML, rewrite `praxis://files/<name>` against `policy.Spec.Files`, record projections; same-ns guard)
- Test: `proxy_config_test.go`, envtest, `test/e2e/...`

**Interfaces — Consumes:** `rewriteFileURIs` (1D), `planProjections` (1B), 1E-i publication.

**Design alternatives:** see [Alternatives considered](../design/core-file-dependencies.md#alternatives-considered)
for literal mount paths versus `praxis://` references and the decision to retain
URI resolution.

### Policy rendering invariants

The controller treats the Policy document as opaque configuration except for
file-reference string values. Always parse and validate it; only modify and
emit YAML when a reference value needs replacement. When emitting, preserve
meaning outside those replacements; matching formatting or comments is not
required. Data-plane changes are outside this task.

- **Complete string values only:** resolve a string whose entire decoded value
  is a valid `praxis://files/<name>` or `praxis://files` reference. Apply this
  through nested mappings and sequences, including quoted/escaped strings.
  Leave embedded URI text and mapping keys unchanged. Malformed references and
  undeclared names are errors, including when `spec.files` is empty.
- **No replacement, no re-emission:** after validation, inspect decoded YAML
  values for file references. If none require replacement, return the original
  document byte-for-byte, preserving comments, whitespace, quotes and document
  markers, even if `spec.files` declares unused sources. Skip scalar
  preparation and YAML emission on that path. Do not use a raw substring check
  to bypass parsing: escaped YAML strings can encode a reference without
  containing literal `praxis://` text. Declaration presence alone must not
  bypass validation of malformed or undeclared references.
- **Preserve unrelated values:** retain scalar types and values, numeric
  precision, multiline content and trailing-newline semantics. Preserve the
  meaning of supported aliases and merge keys; rewriting a value must not
  change a mapping key that shares an anchor. Custom tags must either retain
  their meaning unchanged or produce an explicit error when safe handling is
  unsupported; they must not silently become ordinary strings.
- **One unambiguous document:** reject additional YAML documents, malformed
  trailing YAML and duplicate mapping keys. Never publish only the first
  document or silently choose between duplicate keys. Mapping keys must be
  scalars (including scalar aliases); reject collection-valued keys explicitly
  rather than rewriting a container shared between a key and a value. Standard
  merge keys remain supported, including explicit overrides of merged fields.
- **Immutable source and chain isolation:** never mutate the stored
  `spec.document`. File-less Policies are published verbatim after validation.
  A Policy with files renders separately for each consuming chain; repeated
  references within that chain share its rendered copy and projections.
- **One snapshot per Policy per render:** resolve each namespace/name once and
  reuse its document, filter options and declared files across all consuming
  chains. Keep this source snapshot cache separate from the per-chain document
  cache so paths still resolve under each chain's root. `RenderedPolicies` must
  record the generation and UID of that same snapshot. A later render resolves
  afresh; do not retain snapshots across renders or merge distinct namespaces.
- **Fuzz preservation:** seeded fuzz tests exercise accepted and rejected YAML,
  assert no panics and no source mutation, and compare successful output with
  an expected semantic tree where only resolved URI string values differ.
  Include scalar types, block strings, quoting/escaping, aliases, merge keys,
  duplicate keys, tags and document boundaries in the seed corpus.

Unit tests enforce these controller-side invariants. Integration tests verify
publication and mounting. Parsing output with the same Go YAML library does
not establish equivalent interpretation by Praxis. Task 1H replaces the
original skipped plugin fixture with `global.attribute_files` and verifies
allow/deny decisions against the pinned runtime image.

**Verification follow-up (2026-12-07):** tests in
`pkg/controller/praxis/policy_document_test.go` cover the following contracts:

- [x] Document-boundary, trailing-content and duplicate-key rejection, both
  with and without declared files (`TestPolicyDocumentRejectsAmbiguousYAML`).
  Tests exposed silent document truncation and duplicate-key acceptance before
  the decoder and retained-node validation fixes.
- [x] Multiline content, trailing newlines and quoted/escaped URI values
  (`TestPolicyDocumentPreservesYAMLSemantics`). Fuzzing also exposed implicit
  nulls in flow mappings being emitted as empty strings; empty null scalars
  now receive explicit YAML null tags before emission. Regression fixtures
  and the saved fuzz corpus check both null type and scalar text.
- [x] Container aliases, scalar key aliases, merge keys with overrides, custom
  tags and explicit rejection of collection-valued mapping keys (both table
  tests above). Unrelated tag, scalar value and structure assertions compare
  retained YAML nodes without converting numbers through Go values.
- [x] Seeded fuzzing (`FuzzPolicyDocumentRendering`) compares accepted output
  against independently specified replacement paths, checks source immutability
  and exercises arbitrary YAML. A generated valid document must also succeed
  for every fuzz input, preventing blanket rejection from satisfying the test.
- [x] Skip scalar preparation and emission when no reference values require
  replacement (`TestPolicyDocumentWithoutURIValuesIsVerbatim`): exact original
  bytes are checked both directly and in collected documents, with and without
  declared files. URI text in comments, keys, embedded text and opaque custom
  tags does not trigger emission. `TestPolicyDocumentRejectsInvalidURIValues`
  retains rejection of malformed and undeclared references, including escaped
  and aliased values. Fuzzing includes a required-success document without
  references and checks byte equality whenever no replacements are expected.

Run the unit suite, race detector and a bounded fuzz session when changing the
renderer. Keep runtime verification tracked separately in Step 5.

- [x] **Step 1 — Write failing tests:**
  - document with `path: praxis://files/api-keys` is rewritten to the resolved per-chain path in the rendered copy; the **stored** `spec.document` is unchanged. *(`TestRenderProxyConfig_PolicyFiles`)*
  - the Policy's Secret/ConfigMap sources are added to the chain projection.
  - **a cross-namespace Policy that declares `spec.files` is unresolved in M1** (its files need M3 copies → `ResolvedRefs=false` with a clear message naming the Policy ns/name). *(render-level `UnresolvedRefs`; controller-level `TestReconcileProxy_PolicyFiles`)*
  - **a cross-namespace Policy WITHOUT `spec.files` still renders as today** — `TestRenderProxyConfig_PolicyRef` stays green; M1 must not regress existing cross-ns Policy references (`resolvePolicy` resolves by `refNamespace`).
  - **`ResolvedRefs` for Policy files:** a missing Policy `spec.files` source and a missing selected key each report `ResolvedRefs=false` (parity with inline 1D). *(`TestReconcileProxy_PolicyFiles`)*
  - repeated use of the same Policy within a chain shares one rendered copy.

- [x] **Step 2 — Run, verify fail.**

- [x] **Step 3 — Implement** document parse+rewrite; gate only on *files-declaring* cross-ns Policies (leave no-files cross-ns resolution untouched); Policy `spec.files` sources flow into the chain projections `resolveReferences` already validates. *Implemented as `renderPolicy`/`rewritePolicyDocument` (self-contained in `renderFilterEntry`, with a per-render dedupe cache for the shared rendered copy); render-time cross-ns unresolved refs merge into the reconcile `ResolvedRefs=false` message.*
  - **Review fixes (post-implementation):**
    - *Finding 1 — shared sources:* a chain's inline **and** same-namespace policy files are now merged into one `planProjections` call per chain (`renderPolicy` accumulates into `chainPolicyFiles`; `planChainProjections` runs after the filter loop and merges), so a source shared by an inline filter and a policy yields one projection — no duplicate Deployment volumes — and cross-boundary Secret/ConfigMap collisions are caught.
    - *Finding 2 — revision isolation:* the policy-documents ConfigMap is layout-keyed (`policiesConfigMapName(proxy, layoutKey)`): a policy whose file source identity changes rolls onto a fresh name (old pods keep the document matching their mounts); a pure document edit keeps the name for in-place updates. `pruneOrphanConfigMaps` reclaims stale `<proxy>-policies-*` after rollout convergence. File-less policies also have a non-empty key because `hasPolicyDocs` participates, preserving content updates without a rollout while isolating policy-volume additions/removals.
    - *Finding 3 — chain context:* ~~subsumed by the per-chain projection merge; the shared document points at the owning chain's paths and mounts are container-global.~~ **Superseded — this was wrong** (see second review round below): a policy shared by two chains got one document carrying the *first* chain's paths.
  - **Review fixes (second round):**
    - *Finding 2b — empty-files validation:* `renderPolicy` now validates the document's file URIs even when `spec.files` is empty (`validatePolicyDocumentFileURIs`). Removing all declarations while a `praxis://files` URI remains in the document is a render error, not a silent publication of the unresolved URI with `ResolvedRefs=True`. A file-less document with no URIs is still published verbatim.
    - *Finding 3b — per-chain documents:* the policy render cache is keyed by `(policy, chain)` and a file-referencing policy's document is keyed/pathed per chain (`<chain>_<ns>_<name>.yaml` via `policyConfigPathForChain`). A policy shared by two chains now publishes one document per chain, each resolving to its own chain's file root, and projects its sources into each consuming chain. File-less policies keep the flat `<ns>_<name>.yaml` key (document is chain-independent), preserving 1E-i.

  - **Review correction (2026-12-07) — document-set isolation:** supersedes the
    presence-only policy dimension described above. Whole-mounting documents
    does not make their updates atomic with the separate native-config volume.
    Hash sorted generated document names into the shared layout key, excluding
    contents. Adding, removing or renaming documents publishes a new ConfigMap
    pair and rolls the Deployment; the old pair must remain untouched until
    rollout convergence. Content-only edits keep updating in place. Existing
    Policy-using Proxies roll once when adopting this key. The later 2A-3
    simplification also permits file-only hashes/names to change.
    `TestMountLayoutKey_PolicyDocumentNames` covers name-set changes
    and ordering; `TestReconcileProxy_PolicyReplacementKeepsPublishedPairUntilRollout`
    verifies the matching new pair, unchanged old data and pruning after rollout.

- [x] **Step 4 — Write failing e2e:** Policy with `spec.files` consumed via a Proxy; policy-referenced file mounted and readable, document path resolved. The replacement attribute-file fixture in `test/e2e/proxy_policy_test.go` passes under kind in 1H.

- [x] **Step 5 — Run unit/integration/e2e, verify pass.** Unit, integration, vet and lint pass; real file-backed Policy decisions and removal/cleanup pass under kind in 1H.

- [x] **Step 6 — Commit:** Policy file resolution is committed in #140
  (`35abd4e`); runtime coverage is completed separately in Task 1H.

---

## Task 1F — Metadata watches + late-source retry

**Delivery (2026-12-11):** Ship 1F-i and 1F-ii together in one PR. Keep the
subsections below as implementation and verification stages: establish cache
safety first, then source-event routing and its real-watch coverage.

**Verification (2026-12-11):** Unit and integration race suites, lint, build,
`make verify` (including generated-output and Core consumer checks), and
`go mod tidy -diff` passed. The isolated-manager test omits `ClientOptions()`
and exercises both ConfigMap publishers, owned metadata events, source
lifecycles, namespace isolation, annotation stripping and metadata edits without
Deployment/source writes. Mutations that conflated source kinds, used cached
publication reads or filtered Secret updates by generation failed the expected
tests. Envtest does not establish RBAC enforcement, kubelet projection or runtime
file consumption; those remain in the M1 runtime closeout.

- [x] **Implementation and test files committed:** complete through `7d61218`.

Replace the earlier automatic source-labelling proposal. Watch Secret/ConfigMap
metadata in supported namespaces and read contents through APIReader. No
user-owned source labels or discovery writes are needed.

Same-namespace references constrain event lookup, not automatically the informer
scope. A manager serving the whole cluster watches metadata cluster-wide. A
namespaced lister or indexed query does not shrink the underlying cache.
Metadata-only caching reduces retained contents, not API authority: standard
Secret list/watch permissions also authorise fetching complete Secret objects.

### 1F-i — Metadata cache and importer safety

Consolidates former 1F-i-a and the remaining verification from 1F-i-b. The
Secret foundation is already merged in #146 (`e3ef03f`); do not implement it
again. The merged code contains `WatchesMetadata`, `IndexTLSSecretRef`,
`stripSecretMetadata` (generalised to `stripSourceMetadata` in 1F), the real-cache
annotation test and updated Secret access guidance in `docs/PRAXIS_CORE_IMPORT.md`.
TLS-specific coverage does not complete
general file-source or Policy routing.

**Dependencies:** implemented M1 publication and merged #146.
**Implementation/test files:** `pkg/controller/praxis/manager_options.go`,
`manager_options_test.go`, `configmap_client.go`, `configmap_cache_test.go`,
`proxy_controller.go` and the isolated-manager coverage shared with 1F-ii in
`test/integration/proxy_file_source_watches_test.go`. Update the public access contract
in `docs/PRAXIS_CORE_IMPORT.md` in the same change.

- [x] Write failing wiring tests, then convert ConfigMap `Owns` to
  `builder.OnlyMetadata`. Remove its managed-by cache selector; retain
  Deployment/Service selectors and owner-based mapping. Strip annotations and
  managed fields from cached ConfigMap metadata so last-applied annotations
  cannot retain source contents. Keep labels, owner references, identity and
  resourceVersion needed for event mapping. General source-event mapping is
  owned by 1F-ii; do not add a placeholder handler here.
- [x] Keep all ConfigMap content reads uncached, including both native and
  Policy-document `CreateOrUpdate` GETs, even when an importer omits
  `ClientOptions()` and supplies a cache-backed manager client. Retain direct
  source reads and `DisableFor`; preserve foreign-owner protection, labels,
  configuration contents and idempotent publication. Never mutate source
  ConfigMaps or expand their existing RBAC.
- [x] Add an isolated-manager envtest using `AddToManager` without
  `ClientOptions()`. Exercise creation/update of both owned ConfigMap kinds,
  ownership-event recovery and unlabelled-source reads. Prove the informer
  retains metadata only and that publication starts no typed ConfigMap informer;
  the observation itself must not request/create one. Verify annotation
  stripping. Update the import guide's ConfigMap access description in the same
  change, preserving its now-implemented Secret access contract.
- [x] Retain one metadata-only Secret informer, TLS event mapping and regression
  tests, get/list/watch-only Secret RBAC, direct `APIReader` content reads and
  `DisableFor`. Verify annotations/managed fields cannot retain Secret content;
  reuse or generalise the existing transform and real-cache regression.
  Do not count TLS-only indexing as file-reference or Policy event coverage.
- [x] Check `docs/PRAXIS_CORE_IMPORT.md`, manager comments, operator RBAC/upgrade
  guidance and the canonical repository skill against the merged code. Preserve
  the documented Secret get/list/watch permissions, metadata-only informer,
  importer-independent `APIReader` reads and importer cache-transform contract;
  correct stale get-only/no-Secret-watch statements in the repository skill.

**Verify:** `go test -race -count=1 ./pkg/controller/praxis`; `make test-unit`;
`make test-integration`; `make manifests`; `make lint`; `make tidy`;
`go mod tidy -diff`.

### 1F-ii — Source-event routing and integration coverage

Consolidates former 1F-ii and 1F-iii. Routing and its real-watch proof are one
handoff; all former integration acceptance checks remain required.

**Dependencies:** 1F-i. **Files:** new
`pkg/controller/praxis/file_source_watches.go`, `file_source_watches_test.go`,
`policy_controller.go`, `proxy_controller.go`,
`test/integration/proxy_file_source_watches_test.go` and the existing
`test/integration/proxy_cache_scoping_test.go` where extension is needed.

- [x] Index inline Proxy files and Policy.spec.files by kind and namespace/name,
  even when the source is absent or rendering fails. Install indexes through
  existing layer setup; do not duplicate registration at call sites.
- [x] Map source create/update/delete to same-namespace inline consumers and
  Policies, then use the Policy reference index to enqueue consuming Proxies.
  Deduplicate; unchanged events and unrelated sources enqueue no consumers.
  Preserve status-only Proxy/Policy update filtering. Extend the existing
  Secret-watch routing from #146 to include these consumers while retaining
  TLS consumers; share the ConfigMap metadata informer established in 1F-i.
- [x] Handle PartialObjectMetadata without concrete Secret/ConfigMap casts.
  Data-only updates change resourceVersion and must pass the predicate;
  generation-only filtering misses them. Retain unresolved-source retry as
  fallback; no label discovery loop is required.

- [x] Later-created sources resolve without Proxy/Policy edits. Data updates,
  key removal, deletion and recreation refresh affected status. Cover inline
  and Policy consumers, shared sources and equal names in different namespaces.
- [x] Verify real metadata events, direct content reads, no source label writes,
  get/list/watch Secret permissions and generated ConfigMap ownership events.
  Unrelated sources and status-only updates do not fan out to unrelated Proxies.
- [x] Add an envtest with a manager built without `ClientOptions()`, registered
  through `AddToManager`. Exercise creation and update of both native-config
  and Policy-document ConfigMaps with the manager's cache-backed client supplied
  to the reconciler, covering the GET performed by `CreateOrUpdate`.
  Assert that publication succeeds and no typed/full-object ConfigMap informer
  is started, while the metadata-only ConfigMap ownership watch still delivers
  events. Observe informer creation without requesting a typed informer from
  the test itself. Reuse the 1F-i regression rather than duplicate its fixture;
  extend it here only for the additional source/Policy event paths.
- [x] Label-only and annotation-only source edits reach reconciliation but leave
  desired/startup/layout identities and the Pod template unchanged. Prove the
  real watch delivered the event so a missing watch cannot make the test pass;
  assert no unnecessary Deployment updates at the client boundary where
  instrumented. Runtime no-rollout checks also retain Pod UIDs. Assert no Secret
  contents in generated configuration/status/events/logs. These tests do not
  establish runtime file reload; retain the existing M1 runtime checks.

**Verify:** `go test -race ./pkg/controller/praxis`; `make test-unit`;
`make test-integration`; `make lint`; `make tidy`; `go mod tidy -diff`.

Reference: [controller-runtime v0.25.3 metadata watches](https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.3/pkg/builder#TypedBuilder.WatchesMetadata).

---

## Task 1G — Operator usage documentation

Document how an operator declares and references files, so the shipped M1
feature is usable without reading the source. Covers inline filters and Policy
references.

**Files:**
- Existing: `docs/guides/file-dependencies.md` (published in #140, `35abd4e`).
- Direct links: `docs/README.md` and root `README.md`.

**Current status:** complete. The existing guide includes the full inline
Secret and Proxy example, Policy example, paths, status and source rules. The
root README links it. Policy consumption and image-specific verification are
recorded in 1H.

**Interfaces — Consumes:** the `files` field (1A), `praxis://files/<name>` and bare `praxis://files` URIs (1B), the `ResolvedRefs` condition (1D), Policy `spec.files` (1E-ii).

- [x] **Step 1 — Complete the existing guide:**
  - the `files` field: `name`, `secretRef`/`configMapRef`, optional `key`.
  - `praxis://files/<name>` (single source) and bare `praxis://files` (chain root) URI forms, where each resolves on disk (`/var/run/praxis/filter-chains/<chain>/files/<ns>/<source>[/<key>]`). The bare root requires a Secret/ConfigMap declaration in that inline filter's or Policy's own files list; another filter's declarations or token-only references do not satisfy it.
  - **same-namespace rule** for M1 (Policy cross-namespace copy is M3, out of scope); for Policy refs, note the file lives in the Policy's namespace.
  - reading `ResolvedRefs` to confirm resolution; what a `false` condition means (missing source/key).
  - a complete worked example: Secret + Proxy with an inline filter referencing it; and a Policy `spec.files` example.
- [x] **Step 2 — Link from `README.md`.**
- [x] **Step 3 — Verify** examples against actual field names/CEL and the URI grammar (`parseFileURI`); no invented fields. Both full Proxy examples and the Policy were admitted by envtest using generated CRDs; focused URI, path and rendering tests passed. Native router and TLS fields were checked against current upstream documentation, not against the pinned image. Policy runtime consumption is verified in 1H.
- [x] **Step 4 — Initial guide committed:** #140 (`35abd4e`). At that point,
  guide coverage, validation and the root link still needed completion.

---

## Task 1H — E2E lifecycle and runtime closeout

The file-reference specs (`proxy_files_test.go`, `proxy_policy_test.go`) cover
inline creation, content/layout updates, source recovery, reference removal and
revision cleanup. The Policy fixture uses `global.attribute_files`, replacing
the skipped audit/logger fixture with a consumer that opens the mounted file.

Pod identity and resource checks establish rollout behaviour. They do not
establish file consumption: require an observable request outcome that depends
on mounted file contents. Follow the selected consumer's verified reload rules;
an explicit test/operator restart must not be attributed to the controller.

**Files:**
- Modify: `test/e2e/proxy_files_test.go`
- Modify: `test/e2e/proxy_policy_test.go`

- [x] **Step 1 — Lifecycle spec (flows 1→2/3→4):** create (keyed ref) → rotate
  Secret content + edit a non-mount filter field → assert in-place republish,
  same config ConfigMap name, **no rollout** (pod UID set unchanged, via
  `Consistently`) → switch keyed→whole-source → assert **rollout** (new config
  ConfigMap name, fresh pod UID, whole-source volume). Added
  `staticResponseFileConfig` and `proxyPodUIDs` helpers. Gates green (vet,
  gofmt, golangci-lint); runtime execution evidence is tracked separately in Step 2.
- [x] **Step 2 — Run under kind** (`make test-e2e`) with a verified image.
  - Inline-filter file-ref specs (`proxy_files_test.go`) and the file-less
    Policy spec (`proxy_policy_test.go`) pass against the pinned PPE image.
  - The active **Policy file-ref** spec ("uses a Policy file and removes its
    projection after a rollout") also passes. All four focused specs are green.
    The full race-enabled E2E run passes: 15 passed, zero failed, one expected
    IPv6-primary skip on this IPv4 cluster. No file-reference spec is skipped.
- [x] **Step 3 — Verify actual file consumption:** the pinned image reads
  `global.attribute_files` from a projected ConfigMap. The unchanged Policy
  allows HTTP 200 with `allow_requests: true`; changing the file to `false`
  produces HTTP 403 with the Policy's denial message after an explicit test
  restart. The test waits for the updated projected file before replacing the
  Pod, and verifies the stored Policy document retains its original URI.
  No custom filter or Praxis image is needed.
- [x] **Step 4 — Remove a reference and its use (flow 5):** inline and Policy
  removal checks prove mount removal, fresh Pod identity and a working response.
  The Policy test pauses the Deployment, verifies both old ConfigMaps survive,
  then resumes rollout and waits for both to be pruned. Sources retain their
  UID, contents and lack of owner references.
- [x] **Step 5 — Delete and recreate a source (flow 6):** the Secret lifecycle
  test observes current-generation `ResolvedRefs=False/UnresolvedRefs`, then
  `True/ResolvedRefs` after recreation, without editing the Proxy. The last
  published revision survives the failure. Each transition has a 25-second
  budget; integration tests separately verify the indexed event mapping.

**Runtime evidence (2026-12-11):** the four focused file-reference and Policy
specs pass with the deployed manager and generated RBAC on local kind
(Kubernetes v1.37.0), using the unchanged production image:
`ghcr.io/praxis-proxy/praxis@sha256:02a5e7f8b7999516e5311cb80deb40b43dd30ef98e0a1a8c92d6d6fdd15ace2b`.
Full-suite regression validation is recorded in Step 2.

`make test-unit`, `make test-integration` (201 Ginkgo specs plus isolated
watch tests), `make lint`, `make build`, generated-manifest/deepcopy checks and
the Praxis Core importer check pass. `go mod tidy -diff` is clean. The new
client-go exec helper requires only the transitive module versions already
selected by client-go; controller code and generated API/RBAC output are
unchanged.

An additional source-only ConfigMap smoke check observed the Policy consumer
continue returning HTTP 200 immediately after source deletion while dependency
status became unresolved. Recreating only the ConfigMap restored resolution
at the same Proxy generation. This consumer caches startup attributes; the
observation is not a file-disappearance or credential-revocation guarantee.
Runtime consumption proof covers ConfigMap-backed Policy attributes. Secret
coverage proves projection and lifecycle; inline TLS examples and token
consumers are not runtime-verified by this scenario.

**Historical fixture finding (2026-12-04):** the existing Policy spec carries a
URI in `audit/logger.config.source`, a label rather than an opened file. Its
plugin could not boot in the tested image (`no factory registered for plugin
kind`); api-key/audit plugins were reported as "not in the examples yet".
This explained the former `Skip`; it did not establish that every
file-consuming Policy feature was unavailable. The replacement attribute-file
fixture above now supplies the runtime evidence.

---

## Self-review notes

- **Coverage:** 1A types/validation; 1B resolution; 1C config revision isolation; 1D inline mount+status+e2e; 1E-i policy publication (gap close); 1E-ii policy files; 1F watch/retry; 1G operator usage docs. All M1 spec sections map to a task.
- **Type consistency:** `sourceProjection`, `parseFileURI`, `planProjections(chain, namespace, refs)`, `rewriteFileURIs` and `mountLayoutKey(projections, policyDocumentNames, identity, tokens)` connect 1B→1C→1D→1E and M2 2A-3.
- **Deferred (not M1):** cross-namespace copies and runtime reload acknowledgement. Layout-keyed revision reuse, reference-removal rollout and post-rollout ConfigMap pruning are implemented in M1.
- **LOC watch:** 1D (inline mount) is the largest; split plan noted at its commit step.

## Policy publication implementation contract

The following precise publication rules accompany Tasks 1C and 1E. They were
moved from the design so that document can focus on user-facing behaviour.
The dated review records above preserve the decision history; the current
2A-3 naming contract supersedes earlier hash/name compatibility requirements.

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
Policies without files, plus explicit identity and canonical token declarations
from 2A-3. Document contents are excluded. Empty layouts also produce a hash
suffix. Content-only edits keep the layout key and update the
current ConfigMap in place. Adding, removing or renaming a document, or changing
file projections, changes the key and rolls the Deployment. Previous ConfigMaps
are retained unchanged until the rollout converges, then pruned if owned by the
Proxy.

For all layouts, each file projection contributes `Chain`,
`Kind`, `Namespace`, `Source`, `Keys`, `WholeSource` and `Path` to the key.
`RequiredKeys` is validation-only and is excluded: changing which keys must
exist in an already whole-mounted source does not change its mount identity.
Missing required keys still prevent publication. Selected-key projections
remain distinguished by `Keys`. The current 2A-3 contract also includes
identity/token inputs and requires no pre-release hash compatibility.

The document set participates because native configuration and Policy documents
arrive through separate volumes. Updating them in place could expose a new
`config_path` before its document arrives, or remove a document while the old
configuration still references it. A fresh ConfigMap pair preserves the old
paths for existing Pods while new Pods start with the matching pair. Adopting
document-set keying changes existing Policy-using Proxies' ConfigMap names and
causes a rollout. Pre-release hash/name preservation is no longer required.
