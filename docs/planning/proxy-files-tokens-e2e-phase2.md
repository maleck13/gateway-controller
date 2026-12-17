# Proxy files and tokens e2e — Phase 2

## Objective and scope

Extend the existing single stateful scenario in
`test/e2e/proxy_files_tokens_test.go` after its passing Phase 1. Update multiple
source objects together and prove that content-only changes preserve the
controller's published configuration and running workload.

Implement only Phase 2. Do not change file reference declarations, source/key
names, filter configuration, token declarations, the Proxy spec, or the selected
ServiceAccount. Valid layout updates, bad updates and recovery remain later
phases. Preserve the first filter's `/first` request condition in each chain:
without that condition the runtime rejects the fallback filter as unreachable.

Use the existing namespace, four filters, two chains, two source ConfigMaps,
two source Secrets and two token projections. No runtime file reads, Pod exec,
token inspection, HTTP requests, or waiting for Kubernetes projected bytes.
Source writes are separate API requests; this phase does not claim transaction
semantics or a particular reconcile count.

## Baseline

After all initial assertions succeed and before the first source write, capture
independent read-back snapshots of:

- Proxy generation, desired/published revision, and the existing successful
  current-generation conditions.
- Deployment UID, generation and a deep copy of its Pod template. Capture the
  generated ConfigMap name from its config volume, not from a hash algorithm.
- Generated main ConfigMap UID and complete Data/BinaryData.
- Pod UIDs with per-container restart counts, using the existing
  `proxyPodRestarts` helper. Require exactly one Pod with populated container
  status before accepting the baseline; an empty map must not pass vacuously.

Do not compare resourceVersion as a general no-change assertion: status writes
can legitimately change resourceVersion. Do not compare entire Proxy/Pod status
objects, timestamps, or issued token contents.

## Batched content edits

Read and update all four existing sources back-to-back, with no convergence
waits between writes. Preserve every key. Change the actual referenced values
in both ConfigMaps and both Secrets to distinct synthetic v2 values. In
particular, change settings.routes and settings.limits, both selected credential
keys, signing.key, and at least two entries in whole-mounted templates. Sentinel
keys may stay unchanged. No source should be deleted or recreated.

Keep expected old and new values independent of client objects and of each
other. Do not accidentally mutate the baseline through shared maps/byte slices.
Avoid printing Secret values in assertion failures: use the existing boolean
comparison/no-leak style for Secret payloads.

## Assertions

Use explicit `By` steps for baseline capture, the batch edit and stability
verification. Keep one `It`, and rename its description so it describes both
initial publication and preserving workload/configuration after content edits.

First verify every source read-back has its exact expected v2 Data (and expected
empty ConfigMap BinaryData), original UID and no controller owner references.
The accepted writes must include actual changed referenced content, so merely
editing metadata or asserting the controller does nothing is insufficient.

Then use bounded Consistently with the existing polling interval and a named
30-second observation window scoped to this scenario. The first sample must
check the same invariants as later samples. On every sample require:

- Proxy generation, desired revision and published revision equal the baseline.
  Conditions remain True with their original reasons and current generation:
  Accepted/Valid, ResolvedRefs/ResolvedRefs, Programmed/ConfigPublished,
  Ready/DeploymentReady. Reuse a small local assertion helper if needed instead
  of copying the existing conditions loop verbatim.
- The Deployment UID, generation and Pod template equal the captured baseline.
  Its generated ConfigMap reference has not changed. Existing readiness checks
  still pass. An unchanged template covers file mounts, token plans and account.
- The generated main ConfigMap UID, Data and BinaryData equal the baseline.
  Generated content and Proxy status contain neither old nor new source Secret
  values. Never call production render/hash helpers to compute expectations.
- The same Pod UIDs and per-container restart counts remain present. Check
  readiness; a Running phase alone does not establish readiness. Source data
  remains at the expected v2 content with its original identity/ownership.

The window proves preservation over a bounded interval. Because these source
edits intentionally produce no changed controller output, this phase alone
does not prove source-watch delivery or a completed reconcile for each write.
Record that limitation in a concise test comment; existing source-watch
integration tests cover event delivery. Do not add a Proxy edit or negative
dependency transition as an artificial reconcile barrier.

## Implementation and verification

Keep changes confined to this scenario and this phase's spec. No production,
API, generated, dependency or CI changes; no speculative helpers for later
phases. Reuse existing helpers where appropriate and keep the code readable.
Keep Phase 1's existing exact path, mount and token checks.

The user authorised proceeding to Phase 2, including implementation and review.
No git commands, commits, pushes, public GitHub content or further agents. Load
the mandatory gateway-controller-craft skill and relevant available Go guidance.
If old skill paths are missing, do not invent their content or stop an otherwise
authorised implementation on optional guidance.

The Terra implementer should format, compile (`go test ./test/e2e -run '^$'`)
and run focused lint (`bin/golangci-lint run ./test/e2e/...`). Parent reviews and
runs the focused cluster scenario plus required `make test-unit` and
`make test-integration`, recording generated-file hashes before generation.
Use the established test environment. Do not provision or redeploy a cluster.
Report exact validation results and stop after Phase 2.
