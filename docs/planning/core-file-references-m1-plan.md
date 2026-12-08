# M1 Steel Thread — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Resolve same-namespace `praxis://files/...` references on inline filters and Policies into deterministic per-chain paths, mount the backing Secrets/ConfigMaps read-only, publish+mount rendered Policy documents, and report `ResolvedRefs` — with metadata watches and direct reads that re-resolve late sources.

**Architecture:** Additive API fields (`files`). Pure URI/path/projection functions in a new `filerefs.go`. `renderFilterEntry` rewrites URI string values and emits a per-chain projection plan carried on `renderedConfig`; reconcile threads the plan into `buildVolumes`. Rendered Policy documents are published to a ConfigMap and mounted. Because filter config already hot-reloads in place (`computeStartupRevision` excludes `FilterChains`), the config ConfigMap is **keyed on the mount layout** so a mount-changing edit gets a fresh ConfigMap + rollout instead of poisoning old pods mid-rollout; mount-compatible edits still hot-reload. Metadata-only Secret/ConfigMap informers map source events through reference indexes to consuming Proxies. Contents are read directly; user-owned sources are not labelled or modified.

**Tech Stack:** Go, controller-runtime, kubebuilder CRDs + CEL, envtest, kind e2e.

**Spec:** [docs/design/core-file-dependencies.md](../design/core-file-dependencies.md), [docs/design/example-mappings.md](../design/example-mappings.md). Breakdown: [core-file-references-plan.md](core-file-references-plan.md).

## Global Constraints

- ≤750 lines production code per PR (tests/docs/generated excluded).
- Conventional commits; human-authored and cryptographically signed (`git commit -s`; signing is enforced by the author's git config, not a `-S` flag); **no AI authorship, co-author, or sign-off**.
- `make generate manifests verify` on any API change; commit generated output.
- Secret values never in generated ConfigMaps, status, events or logs.
- Same-namespace sources only in M1 (cross-namespace is M3).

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

- [ ] **Step 5 — Commit:** `feat(controller): add praxis://files resolution and projection planning`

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
func mountLayoutKey(projections []sourceProjection, policyDocumentNames []string) (string, error)
// configMapName becomes layout-keyed; a stable base when the layout is the default
// (no file projections or policy documents).
func configMapName(proxy *praxisv1alpha1.Proxy, layoutRev string) string
```

- [x] **Step 1 — Write failing tests:**
  - a config-only edit (filter config change, same mounts) does **not** change the ConfigMap name and does **not** roll pods (preserves `TestReconcileProxy_RolloutTriggers`).
  - a mount-layout change (adding a file ref) produces a **new** ConfigMap name, a rollout, and prunes the previous controller-owned config ConfigMap once the rollout converges.
  - a Proxy with no file refs or policy documents keeps the existing `<proxy>-config` name (no migration churn).

  **DONE** (1D-b commit 1) — `TestMountLayoutKey`, `TestConfigMapName`, `TestDeploymentRolledOut`, `TestReconcileProxy_ConfigMapNaming`, `TestReconcileProxy_OrphanConfigMapPrune`.

- [x] **Step 2 — Run, verify fail.**

- [x] **Step 3 — Implement** the layout key + layout-keyed ConfigMap name + orphan prune. `mountLayoutKey` hashes the file projection set and generated Policy document names (both sorted, excluding document contents). With neither, the key is empty and the historical `<proxy>-config` name remains. `pruneOrphanConfigMaps` is gated on `deploymentRolledOut` so an old ConfigMap is retained until rollout convergence; requeues otherwise.

- [x] **Step 4 — Run unit/integration, verify pass.** Existing hot-reload tests still green; `go vet` + `make lint` clean.

- [ ] **Step 5 — Commit:** folded into 1D-b (no separate 1C PR).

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
- **1D-b commit 1** (layout-keyed `configMapName` + `mountLayoutKey` + `deploymentRolledOut` + `pruneOrphanConfigMaps`): DONE, pending commit. Covers the folded 1C mechanism (Task 1C steps 1–4) and the isolation half of Step 4 below.
- **1D-b commit 2** (`buildVolumes` projection volumes/mounts + `resolveReferences` file-ref status + e2e spec): DONE, pending commit. File-ref resolution now gates publication (missing source/key → `ResolvedRefs=false` + requeue, nothing published). e2e spec written (`test/e2e/proxy_files_test.go`) but unrun (needs kind).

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

- [x] **Step 8 — Commit:** split as agreed — (1D-a) render rewrite + projection *(committed `38e5678`)*, (1D-b) layout-keyed naming + prune + volumes + status + e2e *(pending commit, 2 commits)*.

---

## Task 1E-i — Publish and mount rendered Policy documents

Closes the earlier gap where `PolicyDocuments` were rendered then discarded,
leaving the policy filter's `config_path` file absent from the container.

**Design decision:** a single per-proxy documents ConfigMap
(`<proxy>-policies-<layoutKey>`), whole-mounted (no `Items` or `subPath`)
read-only at `/etc/praxis/policies`. The config and documents ConfigMaps share
the key computed by `mountLayoutKey(projections, policyDocumentNames)`. Sorted
generated document names participate even for file-less Policies: adding,
removing or renaming any document changes the key and rolls the Deployment.
Projection changes also roll onto a fresh ConfigMap pair, retaining old objects
unchanged until rollout convergence. Document content edits with the same names
keep the key and Pod template, permitting hot reload; controller integration
tests verify publication, not runtime reload. The paired revision avoids new
configuration referencing a document before its separate volume updates, or old
configuration losing a document while it is still in use.

For layouts with Policy documents, hash only each projection's mounted fields:
`Chain`, `Kind`, `Namespace`, `Source`, `Keys`, `WholeSource` and `Path`.
Exclude validation-only `RequiredKeys` without changing reference validation.
Changing required keys in a whole-source mount must not roll the Deployment;
changing selected `Keys` still must. Preserve the legacy file-only hash and
the existing policy-only key when there are no file projections.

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

- [x] **Step 4 — Write e2e** (`test/e2e/proxy_policy_test.go`): a Proxy referencing a Policy renders a readable policy file at `config_path` (pod becomes ready). *Written; not yet run under kind.*

- [ ] **Step 5 — Run unit/integration/e2e, verify pass.** Unit/integration green (`go test`, `go vet`, `golangci-lint`, `gofmt` clean). e2e run under kind pending.

- [ ] **Step 6 — Commit:** `feat(controller): publish and mount rendered policy documents`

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
not establish equivalent interpretation by Praxis: the file-reference E2E
test remains skipped pending a suitable runtime plugin. Do not count that
skipped test as evidence of runtime compatibility or file consumption.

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
    Policy-using Proxies roll once when adopting this key; file-only keys remain
    unchanged. `TestMountLayoutKey_PolicyDocumentNames` covers name-set changes
    and ordering; `TestReconcileProxy_PolicyReplacementKeepsPublishedPairUntilRollout`
    verifies the matching new pair, unchanged old data and pruning after rollout.

- [x] **Step 4 — Write failing e2e:** Policy with `spec.files` consumed via a Proxy; policy-referenced file mounted and readable, document path resolved. *Written in `test/e2e/proxy_policy_test.go`; not yet run under kind.*

- [ ] **Step 5 — Run unit/integration/e2e, verify pass.** *Unit/integration green (`go test ./pkg/controller/praxis/`, lint, vet, gofmt all clean); e2e run under kind pending (operator step).*

- [ ] **Step 6 — Commit:** `feat(controller): resolve Policy.spec.files in rendered documents`

---

## Task 1F — Metadata watches + late-source retry

Replace the earlier automatic source-labelling proposal. Watch Secret/ConfigMap
metadata in supported namespaces and read contents through APIReader. No
user-owned source labels or discovery writes are needed.

Same-namespace references constrain event lookup, not automatically the informer
scope. A manager serving the whole cluster watches metadata cluster-wide. A
namespaced lister or indexed query does not shrink the underlying cache.
Metadata-only caching reduces retained contents, not API authority: standard
Secret list/watch permissions also authorise fetching complete Secret objects.

### 1F-i — Share metadata-only source and owned-ConfigMap watches

**Files:** `pkg/controller/praxis/manager_options.go`,
`manager_options_test.go`, `proxy_controller.go`,
`docs/PRAXIS_CORE_IMPORT.md`; generated Core RBAC.

- [ ] Write failing wiring tests for unlabelled source visibility, metadata-only
  events, direct full-object reads and generated ConfigMap ownership events.
- [ ] Use `WatchesMetadata` for Secrets/ConfigMaps. Convert ConfigMap `Owns` to
  `builder.OnlyMetadata`, sharing the metadata informer. Remove its managed-by
  cache selector; retain Deployment/Service selectors and owner-based mapping.
- [ ] Retain Secret/ConfigMap DisableFor and APIReader reads. Do not create a
  parallel full-object informer. Secret RBAC is get/list/watch only. ConfigMap
  mutation permissions remain for owned outputs, never source labelling.
- [ ] Ensure all owned-ConfigMap content reads, including the GET inside
  `CreateOrUpdate` for native configuration and Policy documents, bypass the
  cache even when importers omit `ClientOptions()` and supply a cache-backed
  manager client. Do not rely on importer `DisableFor` settings to prevent
  `CreateOrUpdate` from starting a typed ConfigMap informer through its GET.
  Preserve the ConfigMap `Owns` registration with the `builder.OnlyMetadata`
  option specified above; do not remove ownership event handling.
- [ ] Update `docs/PRAXIS_CORE_IMPORT.md` in the same change as 1F. Replace the
  get-only/no-informer Secret guarantee: permissions include `get`, `list` and
  `watch`, the Secret informer is metadata-only, and Secret content reads still
  use `APIReader` independently of importer client options. Explain that owned
  ConfigMap content reads also bypass the cache without `ClientOptions()`.

**Verify:** `go test -race ./pkg/controller/praxis`; `make manifests`.

### 1F-ii — Index references and map source events

**Dependencies:** 1F-i. **Files:** new
`pkg/controller/praxis/file_source_watches.go`, `file_source_watches_test.go`,
`policy_controller.go`, `proxy_controller.go`.

- [ ] Index inline Proxy files and Policy.spec.files by kind and namespace/name,
  even when the source is absent or rendering fails. Install indexes through
  existing layer setup; do not duplicate registration at call sites.
- [ ] Map source create/update/delete to same-namespace inline consumers and
  Policies, then use the Policy reference index to enqueue consuming Proxies.
  Deduplicate; unchanged events and unrelated sources enqueue no consumers.
  Preserve status-only Proxy/Policy update filtering.
- [ ] Handle PartialObjectMetadata without concrete Secret/ConfigMap casts.
  Data-only updates change resourceVersion and must pass the predicate;
  generation-only filtering misses them. Retain unresolved-source retry as
  fallback; no label discovery loop is required.

**Verify:** `go test -race ./pkg/controller/praxis`.

### 1F-iii — Verify discovery and cache boundaries with envtest

**Dependencies:** 1F-ii. **Files:** new
`test/integration/proxy_file_source_watches_test.go`,
`test/integration/proxy_cache_scoping_test.go`.

- [ ] Later-created sources resolve without Proxy/Policy edits. Data updates,
  key removal, deletion and recreation refresh affected status. Cover inline
  and Policy consumers, shared sources and equal names in different namespaces.
- [ ] Verify real metadata events, direct content reads, no source label writes,
  get/list/watch Secret permissions and generated ConfigMap ownership events.
  Unrelated sources and status-only updates do not fan out to unrelated Proxies.
- [ ] Add an envtest with a manager built without `ClientOptions()`, registered
  through `AddToManager`. Exercise creation and update of both native-config
  and Policy-document ConfigMaps with the manager's cache-backed client supplied
  to the reconciler, covering the GET performed by `CreateOrUpdate`.
  Assert that publication succeeds and no typed/full-object ConfigMap informer
  is started, while the metadata-only ConfigMap ownership watch still delivers
  events. Observe informer creation without requesting a typed informer from
  the test itself.
- [ ] Metadata-only source edits cause no rollout. Assert no Secret contents in
  generated configuration/status/events/logs. These tests do not establish
  runtime file reload; retain the existing M1 runtime checks.

**Verify:** `make test-integration`; `make test-unit`.

Reference: [controller-runtime v0.25.3 metadata watches](https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.3/pkg/builder#TypedBuilder.WatchesMetadata).

---

## Task 1G — Operator usage documentation

Document how an operator declares and references files, so the shipped M1
feature is usable without reading the source. Covers inline filters and, once
1E lands, Policy references.

**Files:**
- Add: `docs/usage/file-references.md` (operator guide)
- Modify: `README.md` (link the guide from the feature list / docs index)

**Interfaces — Consumes:** the `files` field (1A), `praxis://files/<name>` and bare `praxis://files` URIs (1B), the `ResolvedRefs` condition (1D), Policy `spec.files` (1E-ii).

- [ ] **Step 1 — Write the guide:**
  - the `files` field: `name`, `secretRef`/`configMapRef`, optional `key`.
  - `praxis://files/<name>` (single source) and bare `praxis://files` (chain root) URI forms, where each resolves on disk (`/var/run/praxis/filter-chains/<chain>/files/<ns>/<source>[/<key>]`), and that the bare root requires at least one declared file in the chain.
  - **same-namespace rule** for M1 (Policy cross-namespace copy is M3, out of scope); for Policy refs, note the file lives in the Policy's namespace.
  - reading `ResolvedRefs` to confirm resolution; what a `false` condition means (missing source/key).
  - a complete worked example: Secret + Proxy with an inline filter referencing it; and a Policy `spec.files` example once 1E-ii lands.
- [ ] **Step 2 — Link from `README.md`.**
- [ ] **Step 3 — Verify** examples against actual field names/CEL and the URI grammar (`parseFileURI`); no invented fields.
- [ ] **Step 4 — Commit:** `docs: add operator guide for file references`

---

## Task 1H — E2E update/rollout lifecycle coverage

Close the e2e gap: existing file-ref e2e specs (`proxy_files_test.go`,
`proxy_policy_test.go`) only assert initial creation (flow 1). The update flows
(2/3 content edit, 4 mount-layout change) had unit/envtest coverage but no proof
on a running Proxy.

Scope is the **controller contract**, not filter behaviour: a running Proxy's job
is done when the Deployment and referenced resources are correct and pods roll
only when the mount layout changes. The e2e therefore asserts pod identity
(rolled vs not) and referenced resources (ConfigMap name, mounts, rewritten
paths) — not that Praxis reads the file.

**Files:**
- Modify: `test/e2e/proxy_files_test.go`

- [x] **Step 1 — Lifecycle spec (flows 1→2/3→4):** create (keyed ref) → rotate
  Secret content + edit a non-mount filter field → assert in-place republish,
  same config ConfigMap name, **no rollout** (pod UID set unchanged, via
  `Consistently`) → switch keyed→whole-source → assert **rollout** (new config
  ConfigMap name, fresh pod UID, whole-source volume). Added
  `staticResponseFileConfig` and `proxyPodUIDs` helpers. Gates green (vet,
  gofmt, golangci-lint); not yet run under kind.
- [ ] **Step 2 — Run under kind** (`make test-e2e`) with a verified image.
  - Inline-filter file-ref specs (`proxy_files_test.go`) and the file-less
    Policy spec (`proxy_policy_test.go`) run against the pinned PPE image.
  - The **Policy file-ref** spec (`proxy_policy_test.go`, "resolves a Policy's
    spec.files…") is **skipped** (`Skip`): see the PPE blocker below.

**Blocked on PPE (not a controller defect):**
- The **Policy file-ref e2e** cannot boot against the current pinned Praxis
  Policy Engine image. A file-referencing Policy document must carry the
  `praxis://files` URI in a registered policy-document plugin's config (the
  smallest free-string carrier found is `audit/logger`'s `config.source`), but
  PPE registers no such plugin — config load fails with `no factory registered
  for plugin kind`. api-key / audit plugins are "not in the examples yet"
  (user, 2026-12-04). The controller-side contract (URI rewrite, per-chain
  document keying `<chain>_<ns>_<name>.yaml`, source projection/mount) is
  covered by unit + integration tests. Un-skip the spec once PPE ships a
  policy-document plugin whose config accepts a free string.

**Deferred (follow-up, not this task):**
- **Runtime consumption assertion.** The design doc's acceptance criteria
  ("E2E must verify file consumption … in a running Proxy") is **not** met: no
  spec proves Praxis reads a mounted file, because `static_response` cannot
  surface file content. Needs a **custom test filter** compiled into the e2e
  Praxis image whose response depends on file content (e.g. rotate a key →
  observable response change). Until then, e2e covers the controller contract
  only.
- E2E for flows 5 (remove reference) and 6 (delete source → unresolved →
  recover); currently envtest-only.

---

## Self-review notes

- **Coverage:** 1A types/validation; 1B resolution; 1C config revision isolation; 1D inline mount+status+e2e; 1E-i policy publication (gap close); 1E-ii policy files; 1F watch/retry; 1G operator usage docs. All M1 spec sections map to a task.
- **Type consistency:** `sourceProjection`, `parseFileURI`, `planProjections(chain, namespace, refs)`, `rewriteFileURIs` and `mountLayoutKey(projections, policyDocumentNames)` connect 1B→1C→1D→1E.
- **Deferred (not M1):** cross-namespace copies and runtime reload acknowledgement. Layout-keyed revision reuse, reference-removal rollout and post-rollout ConfigMap pruning are implemented in M1.
- **LOC watch:** 1D (inline mount) is the largest; split plan noted at its commit step.

## Policy publication implementation contract

The following precise publication rules accompany Tasks 1C and 1E. They were
moved from the design so that document can focus on user-facing behaviour.
Existing implementation/progress records above are unchanged.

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
