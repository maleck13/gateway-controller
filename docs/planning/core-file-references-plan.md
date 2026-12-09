# Core API File References — Milestone Overview

Let Core API users declare file dependencies on inline filters and Policies,
resolve them to deterministic paths, and mount the backing Secrets and
ConfigMaps read-only without manual Deployment edits. Extend this mechanism
with Proxy-owned service-account token projections for integration consumers.

Tracking issue: [#93](https://github.com/praxis-proxy/gateway-controller/issues/93).
Design: [core file dependencies](../design/core-file-dependencies.md) and
[filter mappings](../design/example-mappings.md).

This document defines milestone scope. Implementation tasks, progress,
validation requirements and known blockers belong in the detailed milestone
plans.

## M1 — Same-namespace file references

Support inline-filter and Policy file references, URI resolution, read-only
mounts, rendered Policy-document publication, resolution status, and source
watches with late-source retry. Source watches retain metadata only, use direct
content reads and index consumers without labelling user-owned sources. Include
operator documentation and runtime verification.

Mount-layout isolation is part of M1: mount-changing edits need a new config
revision and rollout so existing pods retain config compatible with their
mounts. Cross-namespace Policies without file dependencies remain supported;
cross-namespace Secret/ConfigMap delivery belongs to M3.

See the [detailed M1 plan](core-file-references-m1-plan.md) for tasks, progress,
acceptance checks and remaining limitations.

## M2 — Proxy-owned service-account token projections

Prioritise projected tokens for integration before cross-namespace source
delivery. Build on M1 reference resolution, mounting and mount-layout isolation.

The Proxy administrator selects an existing same-namespace ServiceAccount and
declares the named token projections available to filters. Inline filters and
Policies reference those declarations through `serviceAccountTokenRef`; they
cannot create projections or override identity, audience or lifetime. Core does
not manage ServiceAccounts or receiver-specific RBAC bindings.

Cover declaration validation, automatic token mount behaviour, missing-account
and missing-declaration status/recovery, deterministic paths, additions,
audience/lifetime and identity changes, and withdrawal while references remain.
Include runtime verification of token identity, audience, rotation and mount
removal, plus operator examples. Withdrawal behaviour is required in M2 and
must not be deferred to the broader revision lifecycle milestone.

Removing a declaration updates the Deployment and initiates a rollout even
when dependent references remain unresolved. Preserve the filter entries and
their expected paths, allowing runtime failures; last-known-good preservation
must not retain the removed projection. Report the affected chain/filter and
Policy uses on each consuming Proxy, plus rollout progress or failure. Updating
the Deployment does not imply that old Pods have terminated or issued tokens
are immediately invalidated. Use normal Deployment rolling behaviour, including
when replacement stalls. The controller reports the stall and continues
reconciliation; forced Pod termination is the administrator's decision.

Dependencies: M1 machinery; cross-namespace Secret/ConfigMap copying is not
required. Cross-namespace Policy reference handling must distinguish a token
declaration on the consuming Proxy from a source in the Policy's namespace.

The [detailed M2 plan](core-file-references-m2-plan.md) contains the finalised
contract and 18 ordered tasks with acceptance checks and verification commands.
It defines defaults/bounds, Proxy-scoped token paths, revision rules, status and
ServiceAccount metadata watches/direct reads. Pod automatic mounting is left to
Kubernetes and the selected ServiceAccount, including with an empty inventory.
Named projections are additional mounts; withdrawal does not remove Kubernetes'
default token mount. Tasks 2A-1 through 2A-3 are implemented and reviewed;
2A-3 is committed as `af8dd75`. Before 2A-4, complete the M1 metadata-watch
foundation. The next independent slice is 1F-i-a (ConfigMap metadata caching
and direct owned-output reads); 1F-i-b incorporates the Secret foundation
overlapping PR #146. Later M2 tasks and milestone checkpoints remain open.
The dedicated revocation-documentation task must explain administrator action
when a stalled rollout leaves old Pods using and renewing withdrawn tokens.

## M3 — Cross-namespace delivery

Deliver file dependencies across namespaces through controller-managed copies.
Cover copy ownership, synchronization and cleanup, cross-namespace Policy file
consumption, and source discovery across namespaces.

## M4 — Revision lifecycle and reload refinements

Build on M1 mount-layout isolation with broader revision reuse and garbage
collection, compatible-edit reload guarantees, and interactions between
revisions and cross-namespace copies.
