# Gateway authentication implementation

**First live milestone: Tenant + Secret + AIGateway yields an authenticated MCP
`tools/list` response from a small static catalog. Missing, invalid and expired
keys cannot retrieve it.**
[Plan](../plan.md) · [Design](../../../design/gateway-auth/gateway-authentication.md).

Policy generation is an intermediate checkpoint. Reuse the existing generated
Proxy and core `Policy.spec.files` source validation, URI rewriting and mounts.
S10, S13 and S15 are active; their IDs are retained. The first demo needs no
upstream MCP server, tool execution, model routing or public catalog API.

Checked items below retain historical work and verification on implementation
branches, not this design branch. Their older path/reference assumptions are
superseded by the unchecked alignment tasks. Do not treat recorded test results
as evidence for the new live milestone. Keep authored slices around 3–5 files;
split before coding where needed, including generated output with its source.

## S00 — Prove authentication before MCP discovery responds

- [ ] Use the existing MCP static-catalog example and a core Policy + Proxy fixture
  with a verifier Secret. Verify and pin an image containing both MCP and Policy
  filters; establish its protocol profile and minimum configuration without a
  live backend. Do not invent image tags, CLI flags or MCP version settings.
- [ ] Prove missing, invalid and expired keys cannot retrieve the catalog, while a
  valid key completes the required exchange and receives the expected tools and
  schemas. Repeat unauthorized probes after warming the catalog; test initialize
  where required, repeat requests and any direct/catalog-cache response path.
- [ ] Record verified filter placement and options, fail-closed error behavior,
  and a deny-all gate usable for Tenant withdrawal. Check observable identity
  mapping and credential stripping with a suitable runtime fixture. A YAML
  declaration or tool-invocation-only rule is not sufficient evidence.

**Verification:** real runtime traffic in an isolated smoke fixture. Missing
plugins, unenforced early responses or incompatible protocol handling fail the
checkpoint; do not skip. This proves the runtime combination, not AIGateway
integration. **Dependencies:** none. **Likely areas:** focused runtime fixture,
e2e smoke case and pinned-image settings. **Size:** medium; split image setup
from traffic assertions if more than five authored files are needed.

## S01 — Confirm the integration baseline and package contract

- [x] Locate the Tenant/AIGateway input and reconciliation baseline and the core
  Policy API/controller. Record the Policy generation integration points; core
  workload creation and filter-chain wiring are not prerequisites for this milestone.
- [x] Define package Secret-reference declarations, the trusted resolved-path
  context and structured policy contribution. Select and verify the pinned Helm
  Go rendering API, with schema validation enabled and no external CLI assumption.
- [x] Confirm API-key defaults and record the targeted PPE contract revision.
- [x] Define exact, case-sensitive Tenant grants within the single-instance scope.
- [x] Assign cluster admission ownership to platform administrators; keep
  controller checks limited to Tenant grants, Helm validation and references.

Source/API integration points and the rendering contract are recorded in
[the package contract](../package-contract.md). These are new APIs; no migration
or backward-compatibility work is required. The controller does not manage or
check readiness of admission resources. S07 provides the default VAP; S08 removes
the earlier catalog admission requirement.

**Verification:** inspect source and official library/runtime contracts; review a
worked flat entry, reference declaration, resolved context and resulting policy.
**Dependencies:** none. **Likely areas:** [the plan](../plan.md) and a short package author
contract alongside the design. **Size:** small investigation/documentation slice.

## S02 — Add the flat auth envelope in the AI Gateway layer

- [x] Preserve the flat `name`/`authType` envelope and arbitrary nested JSON
  through serialization, CRD storage and read-back. Instance names are unique;
  auth types remain open rather than an enum of built-ins.
- [x] Resolve Tenant authorization by exact type ID. Keep upstream credential
  grants separate.
- [x] Generate the CRD/deepcopy output and use API-server validation for structural
  constraints. Reject more than one configured auth instance before publication
  using a runtime capability check, while keeping the CRD list extensible.

**Verification:** unit serialization tests and `make test-integration` prove
unknown fields survive create/get/update and invalid envelopes/grants are handled
as specified. **Dependencies:** S01's input contract and the AI Gateway API baseline.
**Likely areas:** Tenant/AIGateway types, focused API tests and generated files.
**Size:** medium; split Tenant grant handling from envelope work if required.

Implemented with generated schemas/deepcopies and matching samples. Verified
with `make test-unit` (race), all 76 envtest specs, `make lint`, `go build ./...`
and gopls. Tests cover Kubernetes conversion, DeepCopy isolation, create/get/update,
status patches, exact grants and the single-instance limit. Removing the reserved
field guard makes its collision tests fail.

## S03 — Discover auth packages generically

- [x] Build a startup catalog from default and extension roots under
  `aigateway/governance/auth/<authType>/`, keyed by directory name.
- [x] Validate metadata, schema and reference declarations; reject duplicate IDs
  and incomplete packages without overriding defaults.
- [x] Exercise a second package fixture with different input/reference fields to
  prove discovery needs no auth-specific switch, enum or registry file.

**Verification:** hermetic filesystem tests include projected-volume layouts,
missing artifacts, malformed metadata and collisions. **Dependencies:** the
discovery contract from S01; Tenant grants and cluster admission are outside
the filesystem loader.
**Likely areas:** catalog module, tests and package fixtures. **Size:** medium.

Implemented in `internal/auth`. Verified with the API/controller race suite,
`make lint`, `go build ./...`, `go vet ./internal/auth` and `gopls check`.
Tests include real projected-volume symlinks, independent file snapshots,
alternate reference fields and rejection of malformed/duplicate packages.
Review also verified that removing duplicate detection makes its test fail.
Startup wiring remains S09; schema compilation and rendering remain S06.

## Checkpoint C1 — Historical inputs and generic discovery

- [x] S01–S03 checks pass on the AI Gateway baseline; the core Policy is the
  agreed output and no workload implementation is required to generate it.

## S04 — Create the API-key chart and schema

- [x] Add the rendering assets under `templates/aigateway/governance/auth/apiKey/`:
  chart metadata, flat input schema, reference declaration and contribution template.
- [x] Configure the selected header, optional prefix, controller-supplied file
  path, refresh/staleness and `user`/`groups` identity mapping. The chart neither
  chooses mount paths nor creates the complete policy document.
- [x] Enforce required Secret name/key, field types, unknown-field rejection and
  interval constraints with the agreed defaults. The package does not require
  admission artifacts; S07 adds independent cluster admission validation.

Carry forward the former fixed-CRD cases: refresh `0`, staleness `-1`, Secret key
`keys/api`, an empty Secret key and the 5/30-second defaults. These belong to
the package schema and S07 admission parity, rather than the generic auth envelope.

**Verification:** focused schema/template cases cover defaults and overrides,
malformed fields and changed supplied paths. **Dependencies:** S01.
**Likely areas:** default chart rendering assets and focused cases. **Size:** medium;
separate schema and template tests if the authoring surface exceeds five files.

S04 introduces the pinned Helm Go SDK for chart tests. S06 adds the production
renderer.

Verified with real Helm rendering through YAML and JSON-number inputs, the full
unit race suite, all 76 envtest specs, lint, build and gopls. Tests cover defaults,
explicit nulls, unknown fields, exact prefix/path quoting and integer intervals
through `2^53 - 1`. Removing the staleness guard makes six cases fail. No Secret
contents or workload bindings enter the contribution.

## S05 — Resolve verifier Secrets (historical; superseded by S05a)

- [x] Resolve package-declared references in the gateway namespace, check Tenant
  access and selected key existence, and return a typed plan without Secret bytes
  in rendering context, diagnostics, status or policy data.
- [x] Resolve generic JSON pointers without hardcoded `keySource` traversal.
  Restrict references to `secretRef`; reject namespace overrides and malformed
  references before reading Secrets.
- [x] Cover current Tenant grants, missing Secrets/keys and safe read errors;
  return no partial result when a dependency cannot be resolved.

**Verification:** resolver unit tests plus API-server reference tests; assert
authorization, metadata-only results and explicit errors before rendering.
**Dependencies:** S01; gateway reference integration also needs S02.
**Likely areas:** reference resolver, authorization helper and focused tests.
**Size:** medium.

Verified on the API-key implementation branch with the full unit race suite,
all 79 envtest specs, lint, build and gopls. Its earlier allocator uses per-instance
hashed directories; S05a remains required before completing the rendering contract.

## S02a — Align implementation branches with the current controllers

- [ ] Integrate the flat envelope, grants, catalog and chart into the current
  `api/aigateway` and `pkg/controller/aigateway` layout. Preserve the existing
  owned-Proxy reconciliation and current-generation readiness checks.
- [ ] Revalidate historical S01–S04 criteria against this combined baseline,
  including generated schemas, exact type IDs and single-instance rejection.
  Keep auth code in the AI layer; the praxis layer must not import it.

**Verification:** serialization/unit tests and real API-server read-back;
`make test-unit` and `make test-integration`. **Dependencies:** S01–S04 historical
components. **Likely areas:** API/controller integration and generated output.
**Size:** split API/schema alignment from controller integration into medium slices.

## S05a — Map package references into the core logical-file contract

- [ ] Replace physical path allocation and AI-layer Secret reads with deterministic,
  collision-checked Policy-local aliases and `praxis://files/<alias>` URIs. Retain
  generic JSON pointers, namespace confinement and no Secret bytes in metadata.
- [ ] Change chart/schema inputs to `context.files.<slot>.uri`; keep the PPE
  provider field named `path`. Update the renderer and fixtures together. Core
  owns source existence checks, physical paths and selected-key projection.
- [ ] Cover shared sources/keys, distinct slots/instances, reordered references
  and collisions. Logical bindings remain stable across Secret content changes
  and same-name replacement. Do not promise identical physical paths across chains.

**Verification:** focused mapping/schema/template tests and API-server fixtures;
assert no Kubernetes reads in the mapper/renderer and no Secret bytes in output.
**Dependencies:** S02a, S05 historical reference declarations. **Likely areas:**
reference mapper, chart/schema, renderer and fixtures. **Size:** split contract
alignment from fixture migration into medium slices if required.

## S06 — Render and validate contributions through Helm

- [ ] Render authorized flat entries with trusted logical URI context and Helm
  schema/template validation. Reject external schema access, additional output,
  workload bindings, global-policy replacement and trusted-context overrides.
- [ ] Exercise the real API-key chart and a differently shaped package through
  the same renderer. Keep contribution data separate from logical file metadata;
  the assembler creates core file declarations. No auth-specific dispatch exists.

**Verification:** renderer tests cover supplied URI changes, schema rejection,
malformed contributions and safe errors. Reuse existing implementation work,
then run `make test-unit`. **Dependencies:** S03, S04, S05a.
**Likely areas:** renderer/contribution modules and focused tests. **Size:** medium.

## Checkpoint C2 — Packages render valid logical contributions

- [ ] S05a–S06 pass: Helm uses supplied logical URIs and emits neither Secret bytes
  nor physical mount bindings. Core file references can be constructed from the
  separate metadata. Historical completion checks have been revalidated by S02a.

## S07 — Provide the shared default AIGateway VAP

- [ ] Supply a shared AIGateway ValidatingAdmissionPolicy and enforcing binding
  for `apiKey` entries, covering required references, field types, unknown fields,
  prefix/header rules and refresh/staleness defaults, bounds and relationships.
- [ ] Keep unrelated types and status writes unaffected. Verify parity with Helm
  using shared cases, including omitted/null and whole-number values, and document
  administrator installation/extension. The controller does not own admission.

**Verification:** integration tests install the manifests and observe actual
admission denial; Helm cases agree. **Dependencies:** S02a, S04, S05a.
**Likely areas:** admission manifests, shared fixtures and operator docs.
**Size:** medium; split manifests/parity from docs if needed. Required for full
completion C6; not a prerequisite for the first live demo C5.

## S08 — Remove controller ownership of cluster admission

- [x] Remove mandatory per-package admission manifests and admission validation
  from catalog discovery. No controller admission RBAC, watches or readiness
  checks are introduced.
- [x] Prove packages can be discovered and rendered without admission resources;
  keep Helm validation and Tenant authorization independent of cluster admission.

**Verification:** catalog and real-chart tests pass without per-package VAPs;
admission-only artifacts cannot block discovery. **Dependencies:** S03, S04.
**Likely areas:** catalog and focused tests. **Size:** small.

Removed the admission parser and manifest requirement. Catalog tests cover
missing/unrelated admission files and successful discovery of the default chart.

## S09 — Ship packages and configure the verified runtime

- [ ] Bundle the complete default package and load the startup catalog for the AI
  Gateway controller. Define/test any startup settings before using them; retain
  separate default/extension roots and non-root/read-only operation.
- [ ] Pass the catalog into current layered reconciliation, surface startup
  failures, and use S00's verified runtime image. Keep the MCP catalog fixture
  separate from auth packages and require rollout for package changes.

**Verification:** configuration tests and image/startup smoke checks find the
bundled chart without a Helm CLI or admission-resource access. Run unit/integration,
build and lint checks. **Dependencies:** S00, S02a, S06, S08.
**Likely areas:** manager wiring, packaging and tests. **Size:** separate image
packaging from startup integration if more than five authored files are needed.

## S10 — Translate logical metadata into Policy file declarations

- [ ] Build typed `Policy.spec.files` entries from renderer metadata, selecting
  only same-namespace Secret names/keys. Preserve alias-to-URI correspondence and
  reject conflicting bindings without adding a mount API or copying Secret bytes.
- [ ] Reuse core source validation, URI rewriting and per-chain projection/merging.
  Verify selected-key unions, repeated references and removal while another
  consumer still needs a key. Do not duplicate core path allocation in the AI layer.

**Verification:** focused builder tests and envtest read-back, then consume the
Policy through a core Proxy and inspect rewritten documents/read-only mounts.
**Dependencies:** S05a, S06. **Likely areas:** AI-layer file declaration builder
and focused tests. **Size:** medium. Existing core behavior is reused, not marked
as newly implemented by this task.

## Checkpoint C3 — Packages and core file handoff are ready

- [ ] S09–S10 pass: startup discovery works and generated declarations persist
  through the core API. S07 admission assets remain a separate full-delivery gate.

## S11 — Assemble one gateway authentication document

- [ ] Combine the identity contribution, authentication activation, global
  authenticated-caller requirement and credential stripping into one complete
  document with deterministic names. Preserve independent route/PDP composition
  through a fixture, without production model authorization or general OR support.
- [ ] Use S00's verified runtime admission contract for initialization and list
  methods. The policy must not rely solely on tool-invocation authorization.

**Verification:** assembly tests assert expected plugins, header, URI, identity
mapping, intervals, fail-closed settings and enforcement declarations; no Secret
bytes or partial documents. Runtime enforcement remains S15a's proof.
**Dependencies:** S00, S06. **Likely areas:** assembler and focused fixtures/tests.
**Size:** medium.

## S12 — Reconcile the gateway-owned Policy

- [ ] Resolve the current ready Tenant and exact auth-type grant, require an
  available package and supported single instance, then assemble document and
  typed file declarations before creating/updating one owned core Policy.
- [ ] Refuse foreign-object adoption and partial/authentication-free output.
  Report generation/render errors through current gateway conditions. A generated
  or core-accepted Policy alone must not establish serving readiness.

**Verification:** envtest runs both controller layers, reads the owned Policy,
observes actual core acceptance and checks repeat/update, references, denied
permission and ownership conflicts. This is an intermediate proof, not the demo.
**Dependencies:** S02a, S09–S11. **Likely areas:** gateway Policy reconciliation,
RBAC/ownership wiring and focused tests. **Size:** medium; split RBAC/output wiring
from lifecycle scenarios if needed.

## Checkpoint C4 — Authorized input produces a valid core Policy

- [ ] S11–S12 pass: exactly one owned Policy contains the expected document and
  file declarations. Its acceptance does not substitute for runtime enforcement.

## S13a — Render a fixed MCP discovery fixture

- [ ] Replace the selected MCP capability's `501` placeholder with the runtime's
  MCP filter and a small static catalog in an isolated renderer. Use S00's
  verified minimum configuration and protocol profile; require no live backend.
- [ ] Keep the catalog controller-supplied and explicitly demo-only. Add no public
  catalog fields, upstream discovery API or claim of successful tool execution.
  Preserve inference placeholders and deterministic/idempotent Proxy rendering.

**Verification:** renderer tests assert the exact named tools/schemas and the
runtime-supported configuration. **Dependencies:** S00, S02a.
**Likely areas:** MCP rendering helper, Proxy renderer and tests. **Size:** medium.

## S13 — Attach gateway authentication before capability handlers

- [ ] Reference the owned Policy from the generated Proxy using S00's proven
  placement/options. Authentication must finish before MCP can directly answer
  initialize, tools/list or a cached catalog request. Cover every enabled path,
  including inference placeholders; no gateway path bypasses configured auth.
- [ ] Coordinate Policy and Proxy publication so a fresh listener cannot expose
  the catalog without auth and valid file dependencies. Retain last valid
  protected configuration on transient failures, never an unprotected fallback.
- [ ] Preserve current-generation backing Proxy readiness checks and include
  auth generation/reference failures in the gateway verdict. A previous Ready
  condition or a published document alone cannot make the gateway ready.

**Verification:** renderer/unit tests assert ordering and fail-closed behavior;
envtest inspects owner refs, attached Policy, mounts, publication failure/recovery
and status reasons. Real early-response enforcement is S15a.
**Dependencies:** S00, S10, S12, S13a. **Likely areas:** Proxy rendering and gateway
reconciliation tests. **Size:** separate ordering from publication/readiness into
medium slices if needed.

## S15a — Demonstrate authenticated MCP discovery

- [ ] Through the deployed controller, apply Tenant + verifier Secret + AIGateway.
  With a valid key, perform the required MCP exchange and assert a parsed
  `tools/list` result containing the expected tool names and schemas.
- [ ] Deny missing, invalid and expired keys without catalog disclosure, including
  initialization where required. Repeat after a successful request warms the
  catalog; cover protocol-header handling and other enabled gateway paths.
- [ ] Use the generated Policy/Proxy and actual mounted Secret; no manual edits
  supply missing wiring. Pin the runtime image, run in an isolated cluster and
  clean up. Include reproducible demo inputs and requests. Missing plugins or
  prerequisites fail rather than skip the scenario.

**Verification:** `make kind-up` and `make test-e2e` with bounded eventual waits
and functional response assertions. HTTP 200, Policy acceptance or Ready alone
cannot pass. No live upstream MCP or model server is needed.
**Dependencies:** S00, S13. **Likely areas:** focused MCP auth e2e, fixture data and
existing runtime-image/test setup. **Size:** medium; split successful discovery
from negative/cache-path cases if needed.

## Checkpoint C5 — First live milestone: authenticated tool listing

- [ ] Tenant + Secret + AIGateway alone yields the expected MCP catalog for a valid
  key and denies missing/invalid/expired keys before any catalog response.
- [ ] Image/plugin compatibility, protocol handling, real Secret projection and
  auth-before-MCP behavior are demonstrated. Remaining lifecycle work is explicit.

## S14 — Reconcile dependency changes and withdraw Tenant permission

- [ ] Audit Tenant, owned Policy and backing Proxy event mappings plus core source
  loss/recovery. Reuse core Secret reads/status instead of adding an AI-layer
  Secret-data informer. Add indexed mapping or bounded polling for missed events;
  do not assume readiness or a source update always guarantees another reconcile.
- [ ] On deliberate Tenant grant withdrawal, publish S00's verified deny-all gate
  ahead of the handler and prove eventual denial. Transient failures retain the
  last protected configuration. Ready=False or Policy deletion alone does not
  revoke access. Recovery requires current permission and valid desired output.
- [ ] Handle reference changes, owned Policy deletion and input loss/recovery
  idempotently. Preserve user-owned resources and consumers still using a shared
  key. Content-only Secret edits must not embed bytes or churn unchanged Policies.

**Verification:** unit event tests and envtest exercise publication, status,
ownership and recovery without AIGateway spec edits. Runtime withdrawal is S15b.
**Dependencies:** S00, S13. **Likely areas:** event/lifecycle handling and tests.
**Size:** split dependency/event mapping from withdrawal publication into medium slices.

## S15b — Prove rotation, withdrawal and recovery

- [ ] Rotate/remove verifier records and test malformed-file reload and the
  staleness ceiling with bounded waits accounting for Kubernetes projection and
  PPE refresh. Secret deletion alone does not prove an old mounted file vanished.
- [ ] Revoke the Tenant grant after a successful tool list and prove subsequent
  requests are denied after convergence; restore it and prove recovery without a
  gateway spec edit. Cover dependency loss, safe retention and later recovery.
- [ ] Verify mapped identity and credential stripping through observable runtime
  evidence beyond list success, and prove owned-resource cleanup. Report elapsed
  convergence rather than claim instantaneous revocation or a measured scale limit.

**Verification:** `make test-e2e` against the actual runtime and cluster; envtest
cannot prove these behaviors. **Dependencies:** S14, S15a.
**Likely areas:** lifecycle e2e and focused runtime fixtures. **Size:** split
rotation/staleness from grant withdrawal/recovery and cleanup if needed.

## S16 — Document the authenticated-discovery workflow

- [ ] Supply the Tenant, verifier Secret and AIGateway example and full MCP
  exchange for the verified runtime/profile, showing positive and negative tool
  list responses. Document the static catalog as a temporary demo implementation.
- [ ] Explain logical core file references, package defaults, identity mapping,
  credential stripping, VAP installation and failure/status feedback. State the
  tested image, convergence limits and deferred routing/authorization capabilities.
- [ ] Run the documented workflow plus relevant build/lint/unit/integration/e2e
  checks, including generated artifacts when API or RBAC changes require them.

**Verification:** execute the guide on the deployed controller without manual
patches to owned resources. Obtain permission for Git-backed checks.
**Dependencies:** S07, S15a, S15b. **Likely areas:** package README, guide and samples.
**Size:** medium.

## Checkpoint C6 — Delivery is complete

- [ ] C5's live discovery proof, S07 admission parity, S14/S15b lifecycle cases,
  documented workflow and relevant checks pass. Generation and readiness signals
  remain distinct from observed traffic enforcement.

## Deferred follow-up work

- [ ] Replace the static fixture with upstream MCP discovery, tool execution and
  a production MCP catalog API.
- [ ] Implement model/provider routing and production model/tool authorization.
- [ ] Prove multiple-instance OR selection, credential precedence, conflicting
  identities and mixed provider failures.
- [ ] Demonstrate a deployed mounted extension without rebuilding, including the
  [MaaS HTTP validator](../../../design/gateway-auth/mass-auth-example.md).
- [ ] Add OIDC, Kubernetes TokenReview, auth-package ConfigMap inputs and, if
  required, live package-catalog reload.

## Task changes

- 2026-12-14: retain historical completion notes, add S00/S02a for runtime proof
  and baseline alignment, replace fixed paths in S05a/S10 with core logical files,
  activate S13, and split S15 into live discovery and lifecycle proofs. C5 is now
  the first live demo; C6 retains admission, lifecycle and documentation completion.

---

## Completed work: Proxy e2e tasks

- [x] Implement basic create/traffic, hot reload and listener rollout scenario.
- [x] Supply verified runtime image, isolated cluster and reproducible CI/local setup.
- [x] Execute the live e2e and resolve any observed failures.
- [x] Run required checks and review changes.
