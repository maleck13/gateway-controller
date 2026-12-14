# Implementation plan: authenticated MCP discovery through an AIGateway

Source design: [Gateway authentication](../../design/gateway-auth/gateway-authentication.md).
Task checklist: [Gateway-authentication tasks](tasks/todo.md#gateway-authentication-implementation).
Package contract: [Discovery and rendering](package-contract.md).
Follow-up example: [MaaS HTTP validation](../../design/gateway-auth/mass-auth-example.md).

## Goal and scope

**Given a Tenant-authorized AIGateway with one `apiKey` instance and a verifier
Secret, a valid caller receives an MCP `tools/list` response from a small static
catalog. Missing, invalid and expired keys cannot retrieve that catalog.**

The first live checkpoint is authenticated MCP discovery. The controller creates
one gateway-owned core Policy, attaches it to the gateway's existing Proxy and
replaces the MCP `501` placeholder with the runtime's MCP filter. A generated
Policy or a Ready condition alone is not proof of authentication: real requests
must establish the boundary.

The static catalog is a temporary, controller-supplied demo fixture in an isolated
MCP renderer. It is separate from authentication packages and introduces no public
catalog fields, Model/ModelProvider resources or upstream MCP discovery API.
Use the existing runtime example as the starting point, then verify the minimum
configuration; no live upstream or successful `tools/call` is required. Inference
handlers can retain their current placeholders, but must not bypass configured
gateway authentication.

Keep one configured auth instance per gateway; its Secret can contain multiple
verifier records. Reject multiple instances before publication. Preserve generic
package discovery/rendering and a second package fixture. OIDC, general OR
selection, MaaS validation and model/tool authorization remain follow-up work.

## Existing baseline and integration boundary

- The AI layer already resolves a ready Tenant, checks permitted identity types,
  creates and owns a Proxy, and follows its readiness. Its renderer deliberately
  ignores governance and returns `501` for selected capabilities today:
  [controller](../../../pkg/controller/aigateway/aigateway_controller.go),
  [renderer](../../../pkg/controller/aigateway/proxy_render.go).
- Core already accepts `Policy.spec.document`, `spec.filter` and `spec.files`.
  It rewrites `praxis://files/<alias>` in documents, validates sources and keys,
  and projects the selected files read-only. Reuse
  [PolicySpec](../../../api/praxis/v1alpha1/policy_types.go),
  [file planning](../../../pkg/controller/praxis/filerefs.go) and
  [document rewriting](../../../pkg/controller/praxis/policy_document.go).
- Authentication implementation work exists separately from this design branch.
  Its flat envelope, catalog, chart and Helm renderer must be integrated with the
  current layered controllers. Checked historical tasks do not establish that
  these components are deployed or that this new milestone passes.
- The runtime MCP filter has a
  [static-catalog example](https://github.com/praxis-proxy/ai/blob/main/examples/configs/payload-processing/mcp-static-catalog.yaml)
  that directly answers `initialize` and `tools/list`. Its early response is an authentication bypass
  unless the auth gate completes first. Package names or configuration ordering
  alone are insufficient evidence; S00 proves the combined runtime behavior.

The [existing Policy-file e2e case](../../../test/e2e/proxy_policy_test.go) is
skipped because its pinned image lacked a suitable plugin. Do not infer current
runtime compatibility from core unit/integration coverage or that historical skip.

Core Policy acceptance checks YAML, not the complete PPE runtime contract. Keep
structural output assertions and actual enforcement tests as independent proofs.

## Delivery sequence and checkpoints

1. **S00 — Prove the runtime combination first.** Run a core Policy + Proxy smoke
   fixture with the MCP static catalog and Secret-backed API-key authentication.
   Pin a verified image containing both filters; establish a compatible protocol
   exchange, authentication ordering and rejection before MCP short-circuits.
2. **S01–S06 — Reuse and align authentication components.** Revalidate the
   integration baseline, port the extensible input/catalog/chart components and
   use logical file URIs throughout reference mapping and Helm rendering.
3. **S09–S12 — Publish the owned Policy.** Bundle/load packages, assemble the
   complete document and translate logical references into `Policy.spec.files`.
   Core owns source reads, physical paths and mounts; no parallel mount API.
4. **S13a, S13, S15a — Deliver the first live checkpoint.** Render the fixed MCP
   catalog, attach the auth gate before all gateway handlers, and prove real
   authenticated discovery from Tenant + Secret + AIGateway inputs. No manual
   edits to generated Proxy/Deployment resources are allowed.
5. **S07, S14, S15b, S16 — Complete validation and lifecycle coverage.** Supply
   administrator-installed admission assets; prove dependency loss/recovery,
   rotation/staleness, Tenant grant withdrawal and cleanup; document the workflow.

S08's removal of controller-owned admission remains in force. S07 is required for
full delivery, but is not a prerequisite for the first live checkpoint: Tenant
authorization, Helm validation and core reference resolution must enforce their
own boundaries without an installed VAP. S10, S13 and S15 are now active work.

## File-reference and package contract

Packages declare Secret-reference fields through `references.yaml`. The AI layer
validates reference structure and same-namespace scope, allocates Policy-local
aliases, and supplies `context.files.<slot>.uri` to Helm:

```text
package slot -> praxis://files/<controller-allocated-alias>
             -> Policy.spec.files alias + secretRef(name, key)
             -> core-owned path and read-only mount
```

The provider's PPE `path` field contains that logical URI in the stored Policy.
Core substitutes the physical path in the published document. Packages and the AI
layer neither choose mount directories nor copy Secret contents into Helm values,
Policies, status or logs. The previous `/var/run/praxis/auth/secrets/...` convention
is superseded. Repeated references use core's per-chain source/key merging;
there is no promise of one physical path or mount shared across different chains.
Content changes and same-name source replacement do not change logical bindings.

Core checks source/key existence and reports unresolved references. The gateway
must follow those failures through its backing Proxy's current conditions. Keep
Tenant permission to use an auth type distinct from upstream credential grants.
The first package supports Secret references only; core's ConfigMap capability
already exists but does not expand the public auth contract in this milestone.

Retain flat `name`/`authType` entries with arbitrary package fields, exact
case-sensitive Tenant grants, startup snapshots from additive default/extension
roots, duplicate rejection, and Helm schema/template validation. Templates cannot
replace trusted context or supply workload bindings or global policy. The shared
assembler owns authentication activation, `require(authenticated)` and credential
stripping; a declaration alone does not prove enforcement for MCP list methods.

The API-key package keeps `X-API-Key`, a 5-second refresh and 30-second staleness
ceiling, with staleness at least refresh. It emits `identity/api-key`, a file
provider, `on_error: fail` and `user`/`groups` identity mapping. Retain the pinned
Helm APIs and PPE source checks in the [package contract](package-contract.md).

## Runtime gate, publication and lifecycle

S00 must determine the verified auth placement and filter options for the chosen
runtime. An MCP handler can answer before later filters execute. Test the full
protocol exchange, including `initialize` where required, `tools/list`, repeat
requests and any catalog/cache response path. An auth failure must prevent catalog
disclosure. Do not substitute a tool-invocation-only authorization rule. If the
runtime cannot enforce this ordering, record and fix that blocker before S13.

Use one complete owned Policy and the existing owned Proxy. Refuse foreign-object
adoption. Publish no partially assembled output or authentication-free fallback.
Resolve invalid input before exposing a new listener. For an existing protected
listener, retain the last valid protected configuration during transient failures;
a deliberate Tenant grant withdrawal must eventually deny access, not merely set
Ready=False. S00 verifies a deny-all gate; S14 uses it on withdrawal and documents
bounded convergence. Policy deletion alone is not evidence of access withdrawal.

Ready remains tied to the backing Proxy's current ResolvedRefs and Ready conditions
and the configuration actually applied. Authentication generation failure prevents
a fresh Ready claim even if an older runtime remains available. Keep condition
reasons actionable and observedGeneration current. Runtime traffic tests prove
enforcement separately from these control-plane signals.

No Secret watch carrying Secret data is added to the AI layer. Reuse core's source
validation/recovery mechanisms and Proxy events. S14 audits the events required
for Tenant grants, owned Policy changes and source loss/recovery, adding indexed
mapping or bounded polling where an event cannot reach the queue. Verify these
mechanisms rather than assuming a Secret update always triggers reconciliation.

## Verification and acceptance

**Unit:** JSON preservation, exact grants, package discovery, offline schema
validation, logical reference mapping, contribution validation, document assembly,
MCP fixture rendering and auth-before-handler structure. Assert reasons as well
as condition statuses, ownership safeguards and unchanged-reconcile stability.

**Integration (envtest):** real API storage/defaulting, installed VAP rejection and
Helm parity, owned Policy + Proxy output, `spec.files` persistence, core reference
resolution, generated mounts/documents, dependency failures/recovery and current
readiness. Run the actual controllers; do not fabricate Policy acceptance.
Envtest cannot establish protocol responses, PPE enforcement or garbage collection.

**E2E (kind):** deploy the controller with the verified image, apply Tenant + Secret
+ AIGateway, and run real MCP requests. The first live checkpoint requires:

- Valid key: successful MCP exchange and a parsed `tools/list` result containing
  the expected named tools and schemas. An empty response or HTTP 200 alone fails.
- Missing, incorrect and expired keys: rejected, with no catalog content returned.
  Repeat these probes after warming the catalog with an authenticated request.
- Where the selected protocol requires initialization, both it and subsequent
  requests obey the auth boundary. Other enabled gateway paths cannot bypass it.
- The controller generates the Policy, file bindings and Proxy; no manual patch
  supplies missing wiring. No running upstream MCP or model server is needed.

Full completion additionally proves rotation/removal and malformed-file staleness
behavior with bounded eventual assertions, denied access after Tenant withdrawal,
recovery without an AIGateway spec edit, and owned-resource cleanup. Check mapped
identity and credential stripping through runtime-observable evidence in the
smoke/lifecycle fixture; list success alone cannot prove either. Keep verifier
bytes out of generated configuration and diagnostics.

Run the repository's `make test-unit`, `make test-integration`, `make lint`,
`make lint-extra` and `make build` for implementation; regenerate API output with
`make generate` and `make manifests` when required. Use `make kind-up` and
`make test-e2e` for the live milestone. Missing plugins or an unavailable runtime
must fail verification rather than skip it. `make verify` and `make test` invoke
Git and require permission under the repository instructions.

No scale limit is established by this demo. The demonstrated scope is one Tenant,
one gateway, one auth instance and a small fixed catalog; assess broader fan-out,
resource sizes and performance separately.

## Deferred follow-up work

- Upstream MCP discovery, tool execution/routing and a production MCP catalog API.
- Model/ModelProvider integration, inference delivery and model/tool authorization.
- Multiple auth instances, OR selection, credential precedence and mixed failures.
- Deployed mounted-extension proof, MaaS HTTP validation, OIDC and TokenReview.
- Auth-package ConfigMap inputs and live package-catalog reload.

## Plan changes

- 2026-12-14: make authenticated MCP discovery the first live checkpoint; reuse
  core `Policy.spec.files` and logical URIs, activate listener wiring and e2e work,
  and preserve later lifecycle checks. The former Policy-only milestone could
  not demonstrate gateway authentication despite existing core/runtime support.


---

# Completed work: Proxy basic end-to-end coverage

## Scope

Exercise a real Proxy through the deployed controller and Praxis runtime in a dedicated kind cluster. Existing controller changes are committed; do not modify unrelated local experiments.

## Acceptance criteria

1. Create a fresh namespace and an inline static-response Proxy. Assert its ConfigMap, Deployment, Service and Ready status, then read its response through the Kubernetes Service proxy.
2. Edit the inline response. Wait for actual traffic to change while Deployment pod template, pod UIDs and container restart counts stay unchanged.
3. Change the listener port. Wait for a new pod set and successful response on the updated Service port.

## Decisions

- Use existing Ginkgo/client-go dependencies. Kubernetes Service proxy avoids an extra curl image; it tests Service backend selection and the running runtime, not ClusterIP routing through kube-proxy.
- Define and document an explicit test image setting; pin the CI runtime by verified digest and allow a deliberate local override.
- ConfigMap projection is asynchronous: use bounded eventual checks with sufficient propagation time.
- No skip on missing prerequisites, no silent image fallback. Clean up test namespaces and isolate kubeconfig from existing clusters.

## Verification

Compile the e2e suite; run it on a dedicated cluster; lint with the repository-pinned linter; run unit tests and vet/build. Review assertions against transient reload and rollout observations.

## Results

- Dedicated kind cluster gateway-controller-dev on Kubernetes1.37.0; isolated kubeconfig /tmp/gateway-controller-pr82-e2e.kubeconfig. Original default context remains kind-kserve-integration.
- Full race-enabled e2e suite: 4/4 specs passed, no skips. New Proxy scenario completed in101seconds, including asynchronous projection and rollout.
- Runtime image: Praxis0.5.6 pinned to verified Linux/amd64 manifest digest in Makefile; execution worked under local ARM emulation.
- Repository-pinned golangci-lint2.15.0: zero issues. Compile, gopls and go vet for e2e passed.
- Namespace cleanup succeeded; dedicated controller cluster remains available. No Git commands, commits, pushes or public posts made for this task.
