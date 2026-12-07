# Core API File References — Milestone Overview

Let Core API users declare file dependencies on inline filters and Policies,
resolve them to deterministic paths, and mount the backing Secrets and
ConfigMaps read-only without manual Deployment edits.

Tracking issue: [#93](https://github.com/praxis-proxy/gateway-controller/issues/93).
Design: [core file dependencies](../design/core-file-dependencies.md) and
[filter mappings](../design/example-mappings.md).

This document defines milestone scope. Implementation tasks, progress,
validation requirements and known blockers belong in the detailed milestone
plans.

## M1 — Same-namespace file references

Support inline-filter and Policy file references, URI resolution, read-only
mounts, rendered Policy-document publication, resolution status, and source
watches with late-source retry. Include operator documentation and runtime
verification.

Mount-layout isolation is part of M1: mount-changing edits need a new config
revision and rollout so existing pods retain config compatible with their
mounts. Cross-namespace Policies without file dependencies remain supported;
cross-namespace file delivery belongs to M2.

See the [detailed M1 plan](core-file-references-m1-plan.md) for tasks, progress,
acceptance checks and remaining limitations.

## M2 — Cross-namespace delivery

Deliver file dependencies across namespaces through controller-managed copies.
Cover copy ownership, synchronization and cleanup, cross-namespace Policy file
consumption, and source discovery across namespaces.

## M3 — Revision lifecycle and reload refinements

Build on M1 mount-layout isolation with broader revision reuse and garbage
collection, compatible-edit reload guarantees, and interactions between
revisions and cross-namespace copies.
