# Changelog

## cortex 0.9.6

**Release PR:** [#1590](https://github.com/cobaltcore-dev/cortex/pull/1590)

### Features

- **Validate owner-refs in multicluster config** ([#1581](https://github.com/cobaltcore-dev/cortex/pull/1581))
  The multicluster client config gains an `ownerHierarchies` block declaring cross-resource ownership contracts. On startup the client validates every entry against the resolved apiservers routing, failing loudly if a dependent and its owners would not route to the same clusters, instead of silently breaking garbage collection later.

- **Ignore failover-host reservations in KVM capacity calculations** ([#1588](https://github.com/cobaltcore-dev/cortex/pull/1588))
  Failover-host reservations are now excluded from KVM capacity calculations so they no longer distort available capacity.

- **Stop capacity filter from blocking failover-host reservations** ([#1587](https://github.com/cobaltcore-dev/cortex/pull/1587))
  The capacity filter no longer blocks placements onto failover hosts for failover-host reservations.

- **Include instance UUID in trace log arguments for scheduling requests** ([#1586](https://github.com/cobaltcore-dev/cortex/pull/1586))
  Scheduling request trace logs now carry the instance UUID, improving traceability of placement decisions.

- **Resolve region and AZ on scheduling requests up front** ([#1584](https://github.com/cobaltcore-dev/cortex/pull/1584))
  Region and AZ are now resolved on the scheduling request up front rather than inferred from the first host candidate, enabling failing placements to be surfaced on the VM CRD even when no host is available.

- **Split KVM and VMware alerts into different files** ([#1582](https://github.com/cobaltcore-dev/cortex/pull/1582))
  KVM and VMware alert rules are now maintained in separate files for clearer ownership and maintenance.

### Maintenance

- **Adapt to upstream VM CRD refactoring** ([#1544](https://github.com/cobaltcore-dev/cortex/pull/1544))
- **Relocate cross-package integration tests** ([#1583](https://github.com/cobaltcore-dev/cortex/pull/1583))
  Cross-package integration tests are separated from colocated unit tests, failoverhost coverage is restored, and dedicated test targets are added while preserving full test execution.

### Helm Chart Versions

| Chart | Version |
|---|---|
| cortex | 0.9.6 |
| cortex-postgres | 0.6.37 |
| cortex-shim | 0.1.44 |
| bundles | 0.0.120 |
| cortex-placement-shim | 0.1.44 |

## cortex 0.9.5

**Release PR:** [#1579](https://github.com/cobaltcore-dev/cortex/pull/1579)

### Features

- **Add pipeline result log** ([#1578](https://github.com/cobaltcore-dev/cortex/pull/1578))
  Scheduling pipeline steps now emit a structured result log entry, improving decision observability.

- **GC CR reservation slots on hosts no longer in flavor group allowed set** ([#1568](https://github.com/cobaltcore-dev/cortex/pull/1568))
  A new garbage-collection pass removes stale committed-resource reservation slots for hosts that have been evicted from a flavor group's allowed set.

- **Add allocation improvement reconcile pass to compensate for high VM churn** ([#1569](https://github.com/cobaltcore-dev/cortex/pull/1569))
  A new reconcile pass detects and corrects allocation drift caused by high VM migration rates.

- **Add `capacityMode` config field for RAM commitment capacity checking** ([#1566](https://github.com/cobaltcore-dev/cortex/pull/1566))
  New optional `capacityMode` field in `values.yaml` controls how RAM capacity headroom is evaluated when validating committed-resource commitments.

### Bug Fixes

- **Detect broken flavor groups due to broken flavor configurations** ([#1573](https://github.com/cobaltcore-dev/cortex/pull/1573))
  Alert rules now correctly identify and report flavor groups that become non-functional due to invalid individual flavor configurations.

- **Boost committed-resource reservation weigher** ([#1567](https://github.com/cobaltcore-dev/cortex/pull/1567))
  Adjusted default weigher scores for committed-resource reservations to improve placement quality under CR-heavy workloads.

### Dependency Updates

- Updated PostgreSQL to v18.7
- Dependency bumps: `go-bits`, `go.xyrillian.de/gg`, `kube-prometheus-stack`, `k8s.io/*`

### Helm Chart Versions

| Chart | Version |
|---|---|
| cortex | 0.9.5 |
| cortex-postgres | 0.6.37 |
| cortex-shim | 0.1.43 |
| bundles | 0.0.119 |
| cortex-placement-shim | 0.1.43 |

## cortex 0.9.4

### Bug Fixes

- **Fix false host oversubscription alerts after capacity refactoring** ([#1543](https://github.com/cobaltcore-dev/cortex/pull/1543), @mblos)
  After the unified capacity calculation refactoring (#1504), every host with committed-resource reservations **and** running VMs was incorrectly reported as oversubscribed. This patch corrects the false-positive alerting logic in the host oversubscription controller.

### Helm Chart Versions

| Chart | Version |
|---|---|
| cortex | 0.9.4 |
| cortex-postgres | 0.6.36 |
| cortex-shim | 0.1.42 |
| bundles | 0.0.118 |
| cortex-placement-shim | 0.1.42 |

## Changelog — cortex 0.9.3

**Release PR:** [#1545](https://github.com/cobaltcore-dev/cortex/pull/1545)
**Date:** 2026-11-17
**App Version:** `sha-67c88600`

### Bumped Versions

| Package | Previous | New |
|---|---|---|
| cortex | 0.9.2 | 0.9.3 |
| cortex-postgres | 0.6.34 | 0.6.35 |
| cortex-shim | 0.1.40 | 0.1.41 |
| bundles | 0.0.116 | 0.0.117 |
| cortex-placement-shim | 0.1.40 | 0.1.41 |

### Bug Fixes

- **Fixed false host oversubscription alerts after capacity refactoring** ([#1543](https://github.com/cobaltcore-dev/cortex/pull/1543)) — After the unified capacity calculation refactoring (#1504), the `computeViolations` function in `HostOversubscriptionController` incorrectly counted `FailoverHost` reservations at full `Spec.Resources` (i.e., entire host capacity). This caused every host with committed-resource reservations **and** running VMs to be falsely reported as oversubscribed. The fix rewrites the violation computation to explicitly select only reservation types that represent real demand on a host's capacity (`CommittedResource`, `Failover`, `InFlight`), excluding `FailoverHost` reservations which block full host capacity for evacuation and are already policed by a dedicated filter. Violations are now computed as `Used + Reserved − Total` per resource, only flagging positive excess. A regression test was added to verify that a failover host reservation with running VMs does not trigger false oversubscription.

## cortex 0.9.2

### Fixes

- **More stable E2E tests** ([#1538](https://github.com/cobaltcore-dev/cortex/pull/1538)): E2E subcommands now get a default zap logger initialized early in `main()`, preventing log output from being silently discarded before the flag-configured logger is set up. Flavor-group extraction now logs skip counters (`skippedParseErr`, `skippedNoHWVersion`, `skippedInvalidGroup`) and a summary line at extraction completion for easier diagnosis of data-quality issues in CI. Key success-path log lines in commitment E2E checks have been promoted from `V(1)` (debug) to `Info` level so they appear in standard CI output. A new panic on internal dry-run errors (`"internal error processing dry-run request"`) catches controller timeouts and misconfigurations immediately instead of falling through to the generic rejection handler.

### Documentation

- **Add missing plugin entries & fix stale option reference** ([#1533](https://github.com/cobaltcore-dev/cortex/pull/1533)): Added 3 missing plugin entries to nova smart-scheduling docs (`filter_failover_host`, `weigher_failover_host`, `kvm_cr_migration_slot`) and updated the filter count from "seventeen" to "nineteen". Fixed stale reference to `ignoredReservationTypes` → `AssumeEmptyHosts: true` in failover host reservations docs.

### Dependency Updates

| Dependency | Old | New | Note |
|---|---|---|---|
| `kube-prometheus-stack` | `v93.3.0` | `v93.3.1` | Helm chart |

## cortex-postgres 0.6.34

- Bump to align with cortex 0.9.2 release.

## cortex-shim 0.1.40

- Bump to align with cortex 0.9.2 release.

## bundles 0.0.116

- Bump to align with cortex 0.9.2 release.

## cortex-placement-shim 0.1.40

- Bump to align with cortex 0.9.2 release.

## Release PR [#1540](https://github.com/cobaltcore-dev/cortex/pull/1540) — 2026-11-17

### Bumped Versions

| Package | Previous | New |
|---|---|---|
| cortex | 0.9.1 | 0.9.2 |
| cortex-postgres | 0.6.33 | 0.6.34 |
| cortex-shim | 0.1.39 | 0.1.40 |
| bundles | 0.0.115 | 0.0.116 |
| cortex-placement-shim | 0.1.39 | 0.1.40 |

### Bug Fixes

- **More stable E2E tests** — Default zap logger for E2E subcommands prevents silently discarded log output. Flavor-group extraction now logs skip counters and a summary line. Commitment E2E check success-path logs promoted to `Info` level. New panic on internal dry-run errors catches controller timeouts immediately.

### Documentation

- **Missing plugin entries & stale option reference** — Added `filter_failover_host`, `weigher_failover_host`, `kvm_cr_migration_slot` to nova smart-scheduling docs (filter count "seventeen" → "nineteen"). Fixed `ignoredReservationTypes` → `AssumeEmptyHosts: true` in failover host reservations docs.

### Chores

- **Bump app version** — `sha-bac55e3a` → `sha-cdb4dfaa` in `helm/library/cortex/Chart.yaml`.

### Dependency Updates

| Dependency | Old | New | Note |
|---|---|---|---|
| `kube-prometheus-stack` | `v93.3.0` | `v93.3.1` | Helm chart |

### ⚠️ Operational Notes

1. **No schema or RBAC changes:** Rolling upgrade is sufficient.
2. **Dry-run panic:** E2E tests will now panic immediately on internal dry-run errors that were previously silently swallowed. If CI failures surface from this path, investigate controller timeouts or misconfigurations rather than reverting.

**Contributors:** @mblos, @cortex-ai-agents[bot], @renovate[bot], @SoWieMarkus

**PR:** [#1540](https://github.com/cobaltcore-dev/cortex/pull/1540) | **Commits:** 4 | **Files changed:** 7 | **+35 / −12**

## cortex 0.9.1

### Refactoring

- **CR & Reservation controller decomposition** ([#1535](https://github.com/cobaltcore-dev/cortex/pull/1535)): The monolithic `Reconcile()` methods in both `CommittedResourceController` and `CommitmentReservationController` have been split into focused sub-functions (`handleRejectedGeneration()`, `reconcileEvicted()`, `reconcilePlaced()`, `reconcileUnplaced()`) for improved readability, testability, and maintainability. The echo-nudge mechanism (`isAlreadyReserving()` helper and `cortex.cloud/echo-nudge` annotation) has been removed — the controller now relies on the Reservation watch plus a 3 s fallback requeue. Spec-change re-placement now clears `Spec.TargetHost` to force re-placement through the eviction → unplaced flow instead of silently stamping a new `ObservedGeneration`. Roadmap TODOs (`#778`, `#781`, `#783`, `#785`–`#790`) are documented inline.

### Fixes

- **Flavor sort order: prefer fewest CPUs on memory tie** ([#1535](https://github.com/cobaltcore-dev/cortex/pull/1535)): The secondary sort for flavors within a group has been changed from VCPUs descending to VCPUs ascending when memory is equal. This minimizes CPU blocking on hosts when multiple flavors share the same memory tier. New test `TestSelectFlavor_SameMemory_PrefersFewestCPU` validates the tiebreak.

### Housekeeping

- **Tiltfile: stale Helm chart cleanup** ([#1535](https://github.com/cobaltcore-dev/cortex/pull/1535)): Added a `find … -delete` step that removes stale packaged Helm chart `.tgz` files before copying the new package, preventing version collisions during local development.

### Dependency Updates

| Dependency | Change | Note |
|---|---|---|
| PostgreSQL 18 | `18.6-1.pgdg13+2` → `18.7-1.pgdg13+2` | Dockerfile bump |
| `go.opentelemetry.io/otel/trace` | → `v1.47.0` | ⚠️ Security |
| `go.opentelemetry.io/otel/sdk` | → `v1.47.0` | ⚠️ Security |
| `github.com/sapcc/go-bits` | `13886743d3a7` → `2726a2c437f4` | |
| `kube-prometheus-stack` | `v93.2.2` → `v93.3.0` | Helm chart |
| `github.com/gophercloud/gophercloud/v2` | `v2.15.0` → `v2.16.0` | |
| `sigs.k8s.io/controller-runtime` | `v0.25.2` → `v0.25.3` | |

### Rollout Notes

- **Echo-nudge removal:** Stale reservations may take up to 3 s (requeue interval) to recover instead of being poked immediately via annotation patch. The Reservation watch plus fallback requeue covers this path; the nudge was a secondary mechanism.
- **Spec-change re-placement:** Clearing `TargetHost` on generation mismatch now triggers a two-cycle eviction → re-place flow. This reuses the existing eviction codepath and is covered by integration tests.
- **Flavor sort reversal:** Only affects *new* reservations; existing placements are unaffected.
- **Security dependencies — prioritize rollout:** OpenTelemetry `v1.47.0` patches security vulnerabilities.

## cortex-postgres 0.6.33

- PostgreSQL `18.6-1.pgdg13+2` → `18.7-1.pgdg13+2`.
- Bump to align with cortex 0.9.1 release.

## cortex-shim 0.1.39

- Bump to align with cortex 0.9.1 release.

## bundles 0.0.115

- Bump to align with cortex 0.9.1 release.

## cortex-placement-shim 0.1.39

- Bump to align with cortex 0.9.1 release.

## Release PR [#1535](https://github.com/cobaltcore-dev/cortex/pull/1535) — 2026-11-16

### Bumped Versions

| Package | Previous | New |
|---|---|---|
| cortex | 0.9.0 | 0.9.1 |
| cortex-postgres | 0.6.32 | 0.6.33 |
| cortex-shim | 0.1.38 | 0.1.39 |
| bundles | 0.0.114 | 0.0.115 |
| cortex-placement-shim | 0.1.38 | 0.1.39 |

### Refactoring

- **CR & Reservation controller decomposition** — The monolithic `Reconcile()` methods in `CommittedResourceController` and `CommitmentReservationController` have been split into focused sub-functions (`handleRejectedGeneration()`, `reconcileEvicted()`, `reconcilePlaced()`, `reconcileUnplaced()`). The echo-nudge mechanism (`isAlreadyReserving()` + `cortex.cloud/echo-nudge` annotation) has been removed in favor of Reservation watch + 3 s fallback requeue. Spec-change re-placement now clears `Spec.TargetHost` to force eviction → re-place instead of in-place `ObservedGeneration` stamping.

### Bug Fixes

- **Flavor sort order: prefer fewest CPUs on memory tie** — The secondary sort for flavors within a group changed from VCPUs descending to VCPUs ascending when memory is equal, minimizing CPU blocking on hosts. New test `TestSelectFlavor_SameMemory_PrefersFewestCPU` validates the behavior.

### Chores

- **Tiltfile: stale Helm chart cleanup** — Added `find … -delete` to remove stale `.tgz` chart files before copying the new package.

### Dependency Updates

| Dependency | Old | New | Note |
|---|---|---|---|
| PostgreSQL 18 | `18.6-1.pgdg13+2` | `18.7-1.pgdg13+2` | Dockerfile |
| `go.opentelemetry.io/otel/trace` | — | `v1.47.0` | ⚠️ Security |
| `go.opentelemetry.io/otel/sdk` | — | `v1.47.0` | ⚠️ Security |
| `github.com/sapcc/go-bits` | digest `13886743d3a7` | digest `2726a2c437f4` | |
| `kube-prometheus-stack` | `v93.2.2` | `v93.3.0` | Helm chart |
| `github.com/gophercloud/gophercloud/v2` | `v2.15.0` | `v2.16.0` | |
| `sigs.k8s.io/controller-runtime` | `v0.25.2` | `v0.25.3` | |

### ⚠️ Operational Notes

1. **No schema or RBAC changes:** This is a purely internal restructuring with zero new CRDs or API surface changes. A rolling upgrade is sufficient.
2. **Echo-nudge removal:** Stale reservations may take up to 3 s (requeue interval) to recover instead of the immediate annotation poke. The Reservation watch + fallback requeue covers the path.
3. **Spec-change re-placement:** When a placed reservation's `ObservedGeneration` falls behind `res.Generation`, `Spec.TargetHost` is now cleared to force re-placement through the eviction → unplaced flow. This matches the existing eviction codepath and is covered by integration tests.
4. **Flavor sort reversal:** The scheduler now prefers the flavor with fewest CPU cores when memory ties. Only affects new reservations; existing placements are unaffected.
5. **Security dependencies — prioritize rollout:** OpenTelemetry trace/SDK `v1.47.0` patches security vulnerabilities.

**Contributors:** @mblos, @renovate[bot]

**PR:** [#1535](https://github.com/cobaltcore-dev/cortex/pull/1535) | **Commits:** 7 | **Files changed:** 18 | **+314 / −308**

## cortex 0.9.0

### Features

- **New Special IaaS Pinning** ([#1515](https://github.com/cobaltcore-dev/cortex/pull/1515)): Introduces `filter_external_customer` and `filter_domain_pinning` filter steps to the `kvm-general-purpose-load-balancing` and `kvm-hana-bin-packing` pipelines. Hosts with the `CUSTOM_EXTERNAL_CUSTOMER_EXCLUSIVE` trait are now reserved exclusively for allowed `iaas-*` domains, and specific `iaas-*` domains can be pinned to dedicated hypervisors for deterministic host placement. Failover slots respect the same pinning and exclusivity rules. Configurable via Helm values (`filterExternalCustomer`, `filterDomainPinning`) or live-editable via `kubectl edit pipeline`.
- **Inflight Controller Update** ([#1471](https://github.com/cobaltcore-dev/cortex/pull/1471)): Reworks the in-flight reservation controller with updated logic and metrics.
- **Generic Quantity Map for Request Spec** ([#1498](https://github.com/cobaltcore-dev/cortex/pull/1498)): Refactors the flavor spec in the scheduling request into a generic quantity map, making the pipeline request spec extensible beyond flavor-based capacity.
- **Unified Available Capacity Calculation** ([#1504](https://github.com/cobaltcore-dev/cortex/pull/1504)): Moves available capacity calculation into a shared `pkg/capacity` package, providing a single reusable implementation across scheduling plugins.

### Fixes

- **Cache overlay tuning** ([#1509](https://github.com/cobaltcore-dev/cortex/pull/1509)): Increased `cacheOverlayMaxEntries` and reduced `defaultTTL` for the overlay cache to improve cache hit rates and reduce stale data.

### Housekeeping

- **Remove unused scheduling pipelines** ([#1510](https://github.com/cobaltcore-dev/cortex/pull/1510)): Deletes four dead Pipeline CRs (`kvm-new-failover-reservation`, `kvm-valid-host-reuse-failover-reservation`, `kvm-acknowledge-failover-reservation`, `kvm-report-capacity`) superseded by the unified pipeline and `SchedulingIntent` field approach.
- **Inline `HypervisorDiffHandler`** ([#1516](https://github.com/cobaltcore-dev/cortex/pull/1516)): Removes a standalone typed-event handler used only in the quota controller's `SetupHVWatcher`, inlining it as a simple `handler.TypedFuncs`. No behavior change.

### Dependency Updates

| Dependency | Change |
|---|---|
| `kube-prometheus-stack` | `92.22.0` → `93.2.0` |
| `peter-evans/create-pull-request` | `v8.1.2` → `v8.1.3` |
| Other external Go dependencies | Updated |

### Rollout Notes

- **IaaS Pinning is fail-closed.** Deploying with an empty `allowedDomainNames` list will immediately block all `iaas-*` domain placements. Ensure the allow-list is populated before rollout.
- Existing failover slots may churn — slots violating the new pinning/exclusivity rules will be removed by the periodic check and recreated on valid hosts.
- Pinned hypervisors must also carry the `CUSTOM_EXTERNAL_CUSTOMER_EXCLUSIVE` trait, and pinned domains must also be on the allow-list.
- At least 2 hypervisors are needed per pool for failover slots to be created.

## cortex-shim 0.1.38

- Bump to align with cortex 0.9.0 release.

## cortex-cinder 0.0.114

- Bump to align with cortex 0.9.0 release.

## cortex-crds 0.0.114

- Bump to align with cortex 0.9.0 release.

## cortex-ironcore 0.0.114

- Bump to align with cortex 0.9.0 release.

## cortex-manila 0.0.114

- Bump to align with cortex 0.9.0 release.

## cortex-nova 0.0.114

- Bump to align with cortex 0.9.0 release.

## cortex-pods 0.0.114

- Bump to align with cortex 0.9.0 release.

## cortex-placement-shim 0.1.38

- Bump to align with cortex 0.9.0 release.

## Release PR [#1501](https://github.com/cobaltcore-dev/cortex/pull/1501) — 2026-11-09

### Bumped Versions

| Package | Previous | New |
|---|---|---|
| cortex | 0.8.1 | 0.8.2 |
| bundles | 0.0.112 | 0.0.113 |

### Bug Fixes

- **Fix wrong pipeline name in failover host pathfinding** ([#1500](https://github.com/cobaltcore-dev/cortex/pull/1500)) — Corrected the scheduling pipeline name used for HANA-type flavors during evacuation seed candidate fetching from `kvm-hana-load-balancing` to `kvm-hana-bin-packing`. HANA workloads require the bin-packing placement strategy when computing failover evacuation paths; the incorrect pipeline name would have caused HANA failover placements to use the wrong scheduling algorithm, potentially leading to suboptimal or failed VM evacuations.

### Operational Notes

1. **No schema or RBAC changes:** This is a single-line configuration fix with no CRD, Helm, or RBAC changes. A rolling upgrade is sufficient.

**Contributors:** @PhilippMatthes

**PR:** [#1501](https://github.com/cobaltcore-dev/cortex/pull/1501) | **Commits:** 1 | **Files changed:** 1 | **+1 / −1**

## Release PR [#1495](https://github.com/cobaltcore-dev/cortex/pull/1495) — 2026-11-09

### Bumped Versions

| Package | Previous | New |
|---|---|---|
| cortex | 0.8.0 | 0.8.1 |
| cortex-postgres | 0.6.31 | 0.6.32 |
| cortex-shim | 0.1.36 | 0.1.37 |
| bundles | 0.0.111 | 0.0.112 |
| cortex-placement-shim | 0.1.36 | 0.1.37 |

### Features

- **Rescheduling CRD & controller** ([#1467](https://github.com/cobaltcore-dev/cortex/pull/1467)) — Introduces the `Rescheduling` Custom Resource and a new rescheduler controller for declarative host-drain operations. The cluster-scoped CRD (`cortex.cloud_reschedulings.yaml`) defines a full state machine (`Pending → Acknowledged → Processing → Accepted → Succeeded/Failed/Rejected`) enforced via CEL validation rules. The first supported action (`drain`) allows requesting that entities be moved off specified hosts, with optional capacity reservation and `all`/`bestEffort` constraint modes. Includes an in-memory FIFO scheduling queue (modelled after kube-scheduler), a noop scheduler skeleton that reconciles objects through the state machine, and a `ReschedulingResourceRouter` for multicluster routing by availability zone. The `rescheduler-controller` is enabled in `cortex-nova`; `Rescheduling`/`ReschedulingList` GVKs are registered across all bundles (nova, cinder, manila, ironcore, pods) with RBAC rules updated. Tests cover CEL validation transition rules, immutability, the FIFO queue, and the scheduler reconcile loop.

- **Failover host reservation matching in Nova pipeline** ([#1462](https://github.com/cobaltcore-dev/cortex/pull/1462)) — Wires failover host reservations into the Nova scheduling pipeline so reserved hosts are actually honored during placement and evacuation. Adds a `filter_failover_host` filter (removes reserved hosts for ordinary requests; for evacuations removes all but the deterministically-selected target), a `weigher_failover_host` weigher (gives the selected failover target a dominating weight), and a post-pipeline matcher that runs under the controller's exclusive write lock to mark the selected reservation `InUse` only when it is the pipeline's top candidate. Deterministic selection prefers an already-In Use reservation for the source, never one used by another source, otherwise the first Active one by name. Includes a new Prometheus alert for frequent failover-match misses. The redundant `FailoverHostDesignated` status condition is dropped. Comprehensive unit tests for the filter (265 lines), weigher (204 lines), and matcher (372 lines), plus updated generation and pathfinding tests.

### Improvements

- **Degrade admission webhook to warnings** ([#1490](https://github.com/cobaltcore-dev/cortex/pull/1490)) — The Pipeline admission webhook now issues warnings instead of hard rejections for structural errors, improving the operator experience. Structural validation is moved to CRD-level CEL `x-kubernetes-validations` rules (e.g. "filter-weigher pipelines must not set detectors"), so the API server itself enforces correctness. Includes a step-by-step `kind`-based reproduction script for verifying the CEL rules.

### Security

- **Rebuild Postgres image to resolve CVEs** ([#1494](https://github.com/cobaltcore-dev/cortex/pull/1494)) — The daily CVE scan detected fixable vulnerabilities in the published `cortex-postgres` image. This triggers a rebuild with `apt-get upgrade` to pick up security patches.

### Dependency Updates

| Dependency | Old | New | PR |
|---|---|---|---|
| `github.com/sapcc/go-bits` | digest `0cf0269` | digest `1388674` | [#1488](https://github.com/cobaltcore-dev/cortex/pull/1488) |
| `github.com/mattn/go-sqlite3` | v1.14.52 | v1.14.53 | [#1489](https://github.com/cobaltcore-dev/cortex/pull/1489) |
| `kube-prometheus-stack` (Helm) | 92.18.0 | 92.22.0 | [#1489](https://github.com/cobaltcore-dev/cortex/pull/1489), [#1492](https://github.com/cobaltcore-dev/cortex/pull/1492) |
| `k8s.io/apiextensions-apiserver`, `k8s.io/apiserver`, `k8s.io/component-base` | v0.37.0 | v0.37.2 | [#1467](https://github.com/cobaltcore-dev/cortex/pull/1467) |

### App Version Bump

- `cortex`: `sha-06024c69` → `sha-9179b000`
- `cortex-shim`: `sha-821050ce` → `sha-977d35d3`
- `cortex-postgres`: `sha-e2e2980d` → `sha-9179b000`

### Operational Notes

1. **New CRD — `cortex.cloud_reschedulings`:** The new `Rescheduling` CRD must be installed before upgrading the manager. Helm handles this via the `crds/` folder, but verify ordering in CI/CD pipelines that apply CRDs separately.
2. **RBAC changes:** The manager's cluster roles now include `reschedulings` permissions across all bundles. Ensure RBAC manifests are applied before the new rescheduler controller starts.
3. **New controller — `rescheduler-controller`:** Enabled by default in `cortex-nova`. The controller is a noop skeleton in this release — real scheduling logic will follow in a later milestone.
4. **Pipeline CRD updated:** New CEL validation rules have been added to the Pipeline CRD. Existing Pipeline resources that violate the new rules (e.g. filter-weigher pipelines with detectors set) will be rejected on update. Review existing Pipeline resources before upgrading.
5. **Admission webhook behavior change:** The Pipeline admission webhook now returns warnings instead of rejections. Operators relying on hard rejections for structural validation should note that enforcement has moved to CRD-level CEL rules.
6. **Failover host pipeline integration:** The failover host reservation system is now fully wired into the Nova scheduling pipeline. The `FailoverHostDesignated` status condition has been removed — draining is inferred from the absence of `FailoverHostActive`. Update any tooling or dashboards referencing this condition.
7. **New Prometheus alert:** A new alert fires on frequent failover-match misses (no suitable failover reservation found). Review routing and thresholds.

**Contributors:** @umswmayj, @PhilippMatthes, @SoWieMarkus, @renovate[bot], @github-actions[bot]

**PR:** [#1495](https://github.com/cobaltcore-dev/cortex/pull/1495) | **Commits:** 8 | **Files changed:** 45 | **+3,900 / −800**

## Release PR [#1485](https://github.com/cobaltcore-dev/cortex/pull/1485) — 2026-11-05

### Bumped Versions

| Package | Previous | New |
|---|---|---|
| cortex | 0.7.3 | 0.8.0 |
| cortex-postgres | 0.6.30 | 0.6.31 |
| cortex-shim | 0.1.35 | 0.1.36 |
| bundles | 0.0.110 | 0.0.111 |
| cortex-placement-shim | 0.1.35 | 0.1.36 |

### ⚠️ Breaking Changes

- **`Decision` CRD removed:** The `cortex.cloud_decisions` custom resource definition has been fully deleted (type file, CRD YAML, all controller references). Any tooling using `kubectl get decisions` or importing the Decision type must be removed. Decision state KPI metrics for Cinder, Manila, and Nova are no longer emitted.
- **`CommittedResource` CRD schema change** ([#1438](https://github.com/cobaltcore-dev/cortex/pull/1438)) — Allocation tracking has moved from `Spec.CommittedResourceReservation.Allocations` to `Status.CommittedResourceReservation.Allocation`. Billing fields have been consolidated into a new `Status.Billing` sub-struct (`AssignedInstances`, `UsedResources`, `LastReconcileAt`, `ObservedGeneration`). The flat billing fields on `CommittedResourceStatus` (`AssignedInstances`, `UsedResources`, `LastUsageReconcileAt`, `UsageObservedGeneration`) are retained but deprecated. Generation tracking has been migrated from `ParentGeneration`/`ObservedParentGeneration` to standard Kubernetes conditions with `ObservedGeneration` signaling.
- **`Reservation` CRD schema expanded** ([#1438](https://github.com/cobaltcore-dev/cortex/pull/1438)) — New `Status.CommittedResourceReservation.Allocation` field replaces spec-level allocations. `PrimaryResource` field added to `CommittedResourceReservationSpec`. `CreationTimestamp` on `CommittedResourceAllocation` is deprecated. Resource keys are normalised to canonical `hv1.ResourceName` constants.
- **Pipeline CRD trimmed** — Several `spec` fields have been removed from the Pipeline CRD.
- **Helm values** — New required key `kvm.crStateFilter` in `cortex-nova/values.yaml` (defaults to `["confirmed"]`). Removed KPI alert templates for Cinder/Manila/Nova decision-state metrics.

### Bug Fixes

- **Quota: unify CR state filter to confirmed-only default** ([#1461](https://github.com/cobaltcore-dev/cortex/pull/1461)) — Aligned `FilterQuotaEnforcement` and the quota controller to count only `confirmed` CRs toward capacity, dropping `guaranteed` from the default filter. This prepares for the future removal of the guaranteed state.

- **Move CR reservation allocations from spec to status** ([#1438](https://github.com/cobaltcore-dev/cortex/pull/1438)) — Major CRD refactor: allocation tracking moved to `Status.Allocation`, allocation accounting rewritten for multi-slot spanning, grace period replaced with live `VMSource.GetVM()` lookup, and billing fields grouped into `Status.Billing`.

- **Fix location of flavor group client** ([#1481](https://github.com/cobaltcore-dev/cortex/pull/1481)) — Corrected the import path for the flavor group client after the Nova API directory reorganisation.

- **Polish failover host controller & fix probe reservation handling** ([#1484](https://github.com/cobaltcore-dev/cortex/pull/1484)) — The path finder now ignores *all* reservation types during capacity probes (not just failover), so capacity is no longer understated when probing. Alert window bumped to 60 minutes; partition descriptions now show the full flavor list; progress logging added for long passes.

- **Don't enforce image properties when unset in compute pipeline** ([#1483](https://github.com/cobaltcore-dev/cortex/pull/1483)) — Boot-from-volume VMs no longer cause spurious image property alignment errors. Image property checks are now only applied when an image is actually specified, simplifying failover scheduling calls.

### Chores & Refactoring

- **Clean up scheduling pipeline** ([#1464](https://github.com/cobaltcore-dev/cortex/pull/1464)) — General scheduling pipeline code clean-up: the `Decision` type is fully removed, test helpers are deduplicated, and pipeline controller signatures are simplified to use the new `compute.Request`/`compute.Placement` types.

- **Drive CR state filter from a single Helm value** ([#1472](https://github.com/cobaltcore-dev/cortex/pull/1472)) — Eliminated duplicated Go-level defaults for the CR state filter. `kvm.crStateFilter` is now the single source of truth, wired into both the quota controller and the enforcement filter via a YAML anchor.

- **Remove deprecated failover package** ([#1479](https://github.com/cobaltcore-dev/cortex/pull/1479)) — Removed the deprecated failover package as a dependency from the failover host controller; reuses shared message-parsing code for pipeline name inference.

- **Move Nova-specific types into `api/external/nova/`** ([#1480](https://github.com/cobaltcore-dev/cortex/pull/1480)) — Introduced `placement_types.go` (typed `FlavorSpec`, `Capability`, `HypervisorFamily`, `RequestedDestination`, `InstanceGroupSpec`, and trait/capability parsing helpers) and `messages.go` (Nova wire types, intent constants, request/response structs) with full test coverage. This separates Nova wire-format types from the internal scheduling API.

### Dependency Updates

| Dependency | Old | New |
|---|---|---|
| `kube-prometheus-stack` | — | **v92.17.1** |
| `github.com/sapcc/go-bits` | — | digest `0cf0269` |
| `github.com/cobaltcore-dev/openstack-hypervisor-operator` | — | **v1.4.0** |
| External dependencies | — | batch update |
| `debian:trixie-slim` | — | digest `a72b443` |

### ⚠️ Operational Notes

1. **CRD migration — `cortex.cloud_decisions` deleted:** The Decision CRD YAML has been removed from the Helm CRDs folder. Ensure any existing Decision resources are cleaned up before or during upgrade. If your CI/CD pipeline applies CRDs separately, remove the old `cortex.cloud_decisions` CRD manifest.
2. **CRD migration — `cortex.cloud_committedresources`:** The new `Status.Allocation` and `Status.Billing` fields will be empty after upgrade until the controllers reconcile. The deprecated flat billing fields are still populated during a transition period — migrate consumers to `Status.Billing` before the next major release.
3. **CRD migration — `cortex.cloud_reservations`:** Spec-level `Allocations` are deprecated; the controller now writes to `Status.CommittedResourceReservation.Allocation`. Existing spec-level allocations will be migrated automatically.
4. **Helm values — `kvm.crStateFilter`:** A new required key. The default is `["confirmed"]`, which changes behavior if your deployment previously counted `guaranteed` CRs toward quota. Review quota behavior in staging before rollout.
5. **Dashboard/alert updates:** KPI templates for Cinder, Manila, and Nova decision-state metrics have been removed. Remove any dashboards or alert rules referencing these metrics.
6. **Major version bump (0.7.x → 0.8.0):** This release carries a minor version bump reflecting the breaking CRD schema changes and Decision type removal.

**Contributors:** @SoWieMarkus, @PhilippMatthes, @mblos, @renovate[bot], @cortex-ai-agents[bot]

**PR:** [#1485](https://github.com/cobaltcore-dev/cortex/pull/1485) | **Commits:** 14 | **Files changed:** 100 | **+3,728 / −7,181**

## Release PR [#1458](https://github.com/cobaltcore-dev/cortex/pull/1458) — 2026-11-02

### Bumped Versions

| Package | Previous | New |
|---|---|---|
| cortex | 0.7.2 | 0.7.3 |
| cortex-postgres | 0.6.29 | 0.6.30 |
| cortex-shim | 0.1.34 | 0.1.35 |
| bundles | 0.0.109 | 0.0.110 |
| cortex-placement-shim | 0.1.34 | 0.1.35 |

### ⚠️ Deprecation

- **Slot-based failover reservations deprecated:** The older slot-based failover reservation controller is now deprecated in favor of the new whole-host failover reservation controller (see Features below). The slot-based controller is retained only for migration. New deployments should enable the failover host reservations controller.

### Features

- **Failover host controller** ([#1417](https://github.com/cobaltcore-dev/cortex/pull/1417)) — A brand-new failover host controller replaces the slot-based failover system with whole-host reservations. Instead of reserving scattered capacity slots, Cortex now keeps a fraction of entire hosts empty so that when a host dies its full workload can be gang-evacuated onto a single reserved host in one move. Hosts are automatically grouped into **failover partitions** — sets of interchangeable hosts discovered from the scheduler's own placement decisions (per flavor), so partitions always reflect live filters, weights, and constraints without manual configuration. Includes a new `failover_partition_graph` KPI plugin with full test coverage, and extensive documentation (`docs/03-reservations-and-inventory/04-failover-host-reservations.md`). Six new alerts added: `CortexNovaFailoverHostCalculationStalled`, `CortexNovaFailoverHostCalculationAborting`, `CortexNovaFailoverHostReconcileErrors`, `CortexNovaFailoverHostSchedulerErrors`, and supporting metrics (`cortex_failover_host_calculation_runs_total`, `cortex_failover_host_calculation_aborts_total`, `cortex_failover_host_reservations_errors_total`, `cortex_failover_host_scheduler_requests_total`).

- **`CommittedResourceChange` CRD & reconciler** ([#1432](https://github.com/cobaltcore-dev/cortex/pull/1432), [#1446](https://github.com/cobaltcore-dev/cortex/pull/1446)) — Introduces the `CommittedResourceChange` (CRC) custom resource definition and a reconciler happy path, enabling a transactional architecture for committed-resource lifecycle management. The API handler or Limes syncer creates a CRC; the CRC reconciler drives its FSM, writes `CommittedResource` specs, and rolls back on failure — no controller writes its own spec (spec flows down, status flows up). Includes new CRD types (`committed_resource_change_types.go`), a Helm CRD manifest (`cortex.cloud_committedresourcechanges.yaml`), RBAC cluster-role updates for `committedresourcechanges`, and architecture documentation (`03-b-committed-resource-transaction-architecture.md`).

- **`index_zz` self-registration pattern** ([#1450](https://github.com/cobaltcore-dev/cortex/pull/1450)) — Replaces hand-maintained plugin registration maps with a self-registering `zz_index.go` pattern across all cortex plugin families (datasources, extractors, KPIs). The old `supported_syncers.go`, `supported_extractors.go`, and `supported_kpis.go` files have been removed. Adding a new plugin no longer requires editing a central index file.

- **Reservations monitoring moved to KPI layer** ([#1445](https://github.com/cobaltcore-dev/cortex/pull/1445)) — Reservation state monitoring has been lifted out of the quota-enforcement scheduling filter and into the KPI subsystem (`reservation_state.go`), decoupling observability from the scheduling hot path. The old `filter_quota_enforcement_metrics.go` (111 lines) was removed.

- **Pipeline monitor refactor** — Replaced the singleton pipeline monitor with an event-based reporting mechanism, improving observability and reducing coupling.

### Bug Fixes

- **Log metrics now include info level** ([#1433](https://github.com/cobaltcore-dev/cortex/pull/1433)) — Ensures informational log entries are captured in metrics; previously only warn/error levels were counted.

- **Avoid race conditions between agent workflows** ([#1449](https://github.com/cobaltcore-dev/cortex/pull/1449)) — Serialized the review workflow to prevent concurrent agent runs from colliding.

### Chores & Refactoring

- **Enhanced `make` command-line output** ([#1447](https://github.com/cobaltcore-dev/cortex/pull/1447)) — Cleaner, more readable build output.
- **Removed redundant lint phase from `make` target** ([#1451](https://github.com/cobaltcore-dev/cortex/pull/1451)) — Streamlines the build by eliminating a duplicate lint step.
- **Enforce safe context in Tiltfile** ([#1448](https://github.com/cobaltcore-dev/cortex/pull/1448)) — Guards local development against accidentally running against the wrong cluster. Configure allowed contexts via the `TILT_SAFE_CONTEXTS` environment variable.

### Documentation

- Updated documentation for make targets, phase runner, tool versions ([#1453](https://github.com/cobaltcore-dev/cortex/pull/1453)), Tiltfile safe-context guard, and the new plugin self-registration pattern.

### Dependency Updates

| Dependency | Old | New | Notes |
|---|---|---|---|
| `kube-prometheus-stack` | v92.14.0 | **v92.17.0** | via v92.14.1, v92.16.0, v92.16.1 |
| `golang.org/x/net` | — | **v0.62.0** | 🔒 **Security patch** |
| `debian:trixie-slim` | — | Latest digest | 2 digest updates |
| `github.com/sapcc/go-bits` | — | Latest digest | 2 digest updates |
| External dependencies | — | **v0.37.2** | |

### ⚠️ Operational Notes

1. **CRD installation ordering:** The new `CommittedResourceChange` CRD must be installed before the manager is upgraded. Helm handles this via the `crds/` folder, but verify ordering in CI/CD pipelines.
2. **RBAC changes:** The manager's cluster role now includes `committedresourcechanges`. Ensure RBAC manifests are applied before the new controller starts.
3. **Security dependency — prioritize rollout:** `golang.org/x/net v0.62.0` patches a security vulnerability. This release should be prioritized accordingly.
4. **Metrics relocation — update dashboards/alerts:** Reservation state metrics have moved from the scheduling filter (`filter_quota_enforcement_metrics`) to the KPI subsystem (`reservation_state`). Dashboards or alerts referencing the old metric names must be updated. New alert rules have been added in `helm/bundles/cortex-nova/templates/alerts.yaml`.
5. **Failover host alerts:** Six new Prometheus alert rules have been added for the failover host controller. Review thresholds and routing before rollout.

**Contributors:** @umswmayj, @PhilippMatthes, @SoWieMarkus, @mblos, @renovate[bot], @cortex-ai-agents[bot]

**PR:** [#1458](https://github.com/cobaltcore-dev/cortex/pull/1458) | **Commits:** 27 | **Files changed:** 100 | **+2,827 / −464**

## Release PR [#1427](https://github.com/cobaltcore-dev/cortex/pull/1427) — 2026-10-26

### Bumped Versions

| Package | Previous | New |
|---|---|---|
| cortex | 0.7.1 | 0.7.2 |
| cortex-postgres | 0.6.28 | 0.6.29 |
| cortex-shim | 0.1.33 | 0.1.34 |
| bundles | 0.0.108 | 0.0.109 |
| cortex-placement-shim | 0.1.33 | 0.1.34 |

### ⚠️ Deprecation

- **`FailoverReservation` CRD deprecated:** The existing `FailoverReservation` type is now deprecated in favor of the new `FailoverHostReservation` subtype. Migrate any tooling referencing `FailoverReservation` to `FailoverHostReservation`.

### Features

- **Failover Host Reservation CRD subtype** ([#1408](https://github.com/cobaltcore-dev/cortex/pull/1408)) — A new `FailoverHostReservation` reservation type supports reserving entire hosts for failover, enabling gang-scheduling of all VMs onto a designated host during evacuation events. Includes a full lifecycle model (Designated → Active → In Use → Used/Revoked/Failed), new spec (`FailoverHostReservationSpec`) with `sourceHosts` field, new status (`FailoverHostReservationStatus`) with `sourceHost` field, three new condition types (`FailoverHostDesignated`, `FailoverHostActive`, `FailoverHostInUse`), and CRD enum validation and kubebuilder print columns updated.

- **New KVM Overview Perses dashboard** — Added `cortex-compute-kvm-overview.json` with rich visualizations for KVM compute infrastructure.

### Bug Fixes

- **Filter out overloaded hosts** ([#1416](https://github.com/cobaltcore-dev/cortex/pull/1416)) — The capacity filter now correctly excludes hosts with negative free CPU or memory (allocation > effective capacity), which were previously silently passed through.

- **Owner ref for CR reservations** ([#1403](https://github.com/cobaltcore-dev/cortex/pull/1403)) — Fixed setting owner references on committed-resource reservations.

- **Confirm CR reservation allocations immediately** ([#1424](https://github.com/cobaltcore-dev/cortex/pull/1424)) — When a VM is already on the target hypervisor, reservation allocations are now confirmed immediately rather than waiting for a subsequent reconciliation cycle.

- **Consistent error log level for overloaded hosts** ([#1421](https://github.com/cobaltcore-dev/cortex/pull/1421)) — Aligned CPU overload log to `traceLog.Error` to match memory overload log (was inconsistently using `traceLog.Info`).

- **VM CRD added to Tilt** ([#1426](https://github.com/cobaltcore-dev/cortex/pull/1426)) — Added the `cobaltcore.cloud_virtualmachines` CRD to the Tiltfile for local development.

### Chores & Refactoring

- **Logging unification — slog → controller-runtime/logr** ([#1400](https://github.com/cobaltcore-dev/cortex/pull/1400), [#1401](https://github.com/cobaltcore-dev/cortex/pull/1401), [#1404](https://github.com/cobaltcore-dev/cortex/pull/1404), [#1407](https://github.com/cobaltcore-dev/cortex/pull/1407)) — Completely removed `log/slog` from the codebase, unifying all logging under controller-runtime's logr (zap-backed). Translation rules: `slog.Info/Warn` → `log.Info`, `slog.Debug` → `log.V(1).Info`, `slog.Error(msg, "error", err)` → `log.Error(err, msg)`. Key interface changes: `Run` now takes `logr.Logger` instead of `*slog.Logger`; `GetTraceLogArgs()` returns `[]any` instead of `[]slog.Attr`; `APIMonitor.Respond` takes `logr.Logger`. The dead `LOG_LEVEL` env var was removed from the Helm template and a **forbidigo lint rule** banning `slog.*` prevents re-introduction.

- **Logging level reduction** ([#1409](https://github.com/cobaltcore-dev/cortex/pull/1409), [#1410](https://github.com/cobaltcore-dev/cortex/pull/1410), [#1412](https://github.com/cobaltcore-dev/cortex/pull/1412), [#1413](https://github.com/cobaltcore-dev/cortex/pull/1413)) — Reduced verbosity across commitments, failover reservations, knowledge, and scheduling modules by downgrading non-essential log lines.

- **Dashboard reorganization** ([#1399](https://github.com/cobaltcore-dev/cortex/pull/1399)) — Perses dashboards moved to a top-level `dashboards/` directory. The KVM details dashboard was renamed and updated with new color overrides, instant queries, an OS version pie chart, and a "Ready" column in the host table.

### Documentation

- **Fix stale dashboard paths** ([#1422](https://github.com/cobaltcore-dev/cortex/pull/1422)) — Updated three docs files to reference `dashboards/` instead of the old `tools/perses/dashboards/` path; listed all 10 current dashboard filenames.

### Dependency Updates

| Dependency | Old | New | PR |
|---|---|---|---|
| `debian:trixie-slim` | `a29215f` | `62bd423` (digest) | [#1398](https://github.com/cobaltcore-dev/cortex/pull/1398) |
| `vm-operator` | v0.2.9 | v0.2.10 | [#1397](https://github.com/cobaltcore-dev/cortex/pull/1397) |
| `kube-prometheus-stack` | 92.10.1 | 92.13.1 | [#1397](https://github.com/cobaltcore-dev/cortex/pull/1397), [#1420](https://github.com/cobaltcore-dev/cortex/pull/1420) |
| `openstack-hypervisor-operator` | v1.2.3 | v1.3.0 | [#1414](https://github.com/cobaltcore-dev/cortex/pull/1414) |
| `actions/setup-python` | v7.0.0 | v7.1.0 | [#1414](https://github.com/cobaltcore-dev/cortex/pull/1414) |
| `sapcc/go-bits` | `416f3ad` | `568ad9d` (2 digest bumps) | [#1418](https://github.com/cobaltcore-dev/cortex/pull/1418), [#1419](https://github.com/cobaltcore-dev/cortex/pull/1419) |

### ⚠️ Notes

- **`openstack-hypervisor-operator` v1.3.0** brings parallel VM migrations during drains, safe eviction completion (incoming migrations must settle), hardened offboarding with `AgentPodsEvicted` gating, and node termination detection via `deletionTimestamp`. Review drain behavior in staging before rollout.
- **slog removal:** Any out-of-tree code importing cortex packages that used `*slog.Logger` in `Run` or `GetTraceLogArgs` signatures must update to `logr.Logger` / `[]any`.

**Contributors:** @PhilippMatthes, @SoWieMarkus, @mblos, @renovate[bot], @cortex-ai-agents[bot], Claude Opus 4.7

**PR:** [#1427](https://github.com/cobaltcore-dev/cortex/pull/1427) | **Commits:** 22 | **Files changed:** 95

## Release PR [#1393](https://github.com/cobaltcore-dev/cortex/pull/1393)

### Versions
- cortex 0.7.1
- cortex-postgres 0.6.28
- cortex-shim 0.1.33
- bundles 0.0.108
- cortex-placement-shim 0.1.33

### Bug Fixes

- **fix: update Perses dashboard URL for metrics in alerts** ([#1391](https://github.com/cobaltcore-dev/cortex/pull/1391)) — @SoWieMarkus
  - Corrected stale `/cortex-status-dashboard` links in alert definitions to point to the correct Perses dashboard paths (`/cortex-status` for Cinder, `/cortex_status?var-service=...` for Manila and Nova).

- **fix: correct memory unit conversion in capacity filter** ([#1392](https://github.com/cobaltcore-dev/cortex/pull/1392)) — @mblos
  - Fixed memory conversion to use mebibytes (MiB, 1,048,576 bytes) instead of megabytes (MB, 1,000,000 bytes) in Nova scheduling plugins. The previous decimal conversion caused a ~4.86% undercount of memory capacity, potentially leading to incorrect host filtering and bin-packing scores. Affected components: `filter_has_enough_capacity`, `kvm_binpack`, and `vmware_binpack`.

### Automation

- **bump app version [skip ci]** ([#1389](https://github.com/cobaltcore-dev/cortex/pull/1389)) — github-actions (bot)
  - App version updated from `sha-b4cf3be3` to `sha-3e478f14`.

## cortex v0.7.0 (2026-10-19)

### ⚠️ Breaking Changes

- **History CRD removed:** The `cortex.cloud_histories` CRD and all associated controllers/tasks have been deleted. Any tooling relying on `kubectl get histories` or the history client library must migrate to `spec.cortex.explanation` on the `VirtualMachine` CRD.
- **CRD schema changes:** `Decision` and `VirtualMachine` CRDs updated with new `explanation` and `intent` fields.

### Features

- **Improve virtual machine creation logging** — Replaced the opaque boolean `createVM` gate with a `switch` that logs a specific skip reason (including `instanceUUID`) for each unmet precondition, plus logs successful VM create/update events for end-to-end traceability.
- **Populate cortex intent and explanation on VM spec** ([#1373](https://github.com/cobaltcore-dev/cortex/pull/1373)) — Bumped `vm-operator` to v0.2.8 and writes the new `Explanation` and `Intent` fields into the `VirtualMachine` CRD spec during scheduling, replacing the now-removed `History` CRD as the explanation surface.
- **Prune aged committed-resource reservations** ([#1382](https://github.com/cobaltcore-dev/cortex/pull/1382)) — The syncer now detects and deletes stale CR-backed Reservations that exceed a configurable max age (capped per run), so the reconciler can rebuild fresh slots rather than accumulating stale ones.

### Bug Fixes

- **Fix broken feature gate configuration in nova bundle** — Feature gate keys (`committedResourceTracking`, `virtualMachineCreation`, `virtualMachineCreationMandatory`) were incorrectly nested under a `featureGates:` block; moved to the correct nesting level.
- **CRs confirm superseded/expired CRs correctly within CR transactions** ([#1372](https://github.com/cobaltcore-dev/cortex/pull/1372)) — Superseded/expired CR transitions are no longer added to the poll-watch list, eliminating `CortexNovaCommittedResourceTimeoutsTooHigh` alerts. Also adds a generation-advance hang guard and wraps reservation deletes in `IgnoreNotFound`.
- **Fix scheduling intent set to Unknown always** ([#1374](https://github.com/cobaltcore-dev/cortex/pull/1374)) — Fixed a bug that caused VM resources to never be generated because intent was always `Unknown`.
- **Default scheduling intent to Create for Nova API** ([#1376](https://github.com/cobaltcore-dev/cortex/pull/1376)) — When intent cannot be determined, it now defaults to `CreateIntent` instead of `Unknown`; removes redundant intent derivation that overrode the fallback.
- **Fix VM status condition being wiped on create path** — Snapshots conditions before `Create` and restores them before the status sub-resource update so the `Scheduled` condition is preserved.
- **Use decision intent in VM handler instead of re-deriving from request** ([#1379](https://github.com/cobaltcore-dev/cortex/pull/1379)) — Reads intent from `decision.Spec.Intent` (which already incorporates the API's fallback logic) rather than re-calling `GetIntent()` on the request, fixing initial VM create failures.
- **Change execution order** ([#1384](https://github.com/cobaltcore-dev/cortex/pull/1384)) — Corrected execution ordering in the reservations path.

### Chores & Refactoring

- **Remove History CRD** ([#1375](https://github.com/cobaltcore-dev/cortex/pull/1375)) — Deleted the `History` custom resource definition, the history client, and all history cleanup tasks across Nova, Cinder, and Manila schedulers. Explanation data is now embedded directly on the `VirtualMachine` CRD.
- **Add edge cases to explanation** ([#1383](https://github.com/cobaltcore-dev/cortex/pull/1383)) — Hardened the plain-text explanation generator with additional edge-case handling.

### Documentation

- **Correct Decision CRD section** ([#1381](https://github.com/cobaltcore-dev/cortex/pull/1381)) — Clarified that `Decision` is a transient in-memory CRD (not persisted to etcd); replaced the misleading `kubectl get decisions` example with `kubectl get virtualmachines` showing `spec.cortex.*` fields.

### Dependency Updates

| Dependency | Old | New |
|---|---|---|
| `vm-operator` | v0.1.2-pre | v0.2.9 |
| `kube-prometheus-stack` | 92.7.0 | 92.10.1 |
| `controller-tools` | v0.22.0 | v0.23.0 |
| `golangci-lint` | v2.14.0 | v2.15.0 |

### Package Versions

| Package | Version |
|---|---|
| cortex | 0.7.0 |
| cortex-postgres | 0.6.28 |
| cortex-shim | 0.1.33 |
| bundles | 0.0.107 |
| cortex-placement-shim | 0.1.33 |

### Operational Notes

- **Alert resolution:** This release fixes the `CortexNovaCommittedResourceTimeoutsTooHigh` alert by no longer polling superseded/expired CR transitions.
- **Stale reservation pruning:** CR-backed Reservations are now automatically pruned past a configurable max age — verify the default threshold is appropriate for your deployment.

**Contributors:** @PhilippMatthes, @mblos, @SoWieMarkus, @cortex-ai-agents[bot], @renovate[bot], @github-actions[bot]

**PR:** [#1385](https://github.com/cobaltcore-dev/cortex/pull/1385) | **Commits:** 19 | **Files changed:** 79 | **Test coverage:** 71.4%

## Release 2026-10-15 — PR [#1367](https://github.com/cobaltcore-dev/cortex/pull/1367)

### Bumped Versions

| Package | Version |
|---|---|
| cortex | 0.6.7 → 0.6.8 |
| cortex-postgres | 0.6.26 → 0.6.27 |
| cortex-shim | 0.1.31 → 0.1.32 |
| bundles | 0.0.105 → 0.0.106 |
| cortex-placement-shim | 0.1.31 → 0.1.32 |

### Security Fixes

- **github.com/google/cel-go** upgraded from v0.29.2 to v0.30.0 — fixes [GHSA-gcjh-h69q-9w9g](https://github.com/advisories/GHSA-gcjh-h69q-9w9g) (JSON private fields exposed via NativeTypes / ParseStructTag).
- **github.com/moby/sys/user** upgraded from v0.4.0 to v0.4.1 — fixes [CVE-2026-61801](https://nvd.nist.gov/vuln/detail/CVE-2026-61801), a medium-severity (CVSS 5.5) DoS via unbounded parsing of user/group database files.

### Features

- **CR VM live-migration slot weigher** ([#981](https://github.com/cobaltcore-dev/cortex/pull/981)) — New `kvm_cr_migration_slot` weigher that steers Capacity Reservation VM live migrations toward hosts that can accommodate the reservation slot (either an existing compatible slot or enough free capacity for the reconciler to move it). Includes a new `cortex_nova_weigh_cr_migration_slot_requests_total` metric and is wired into all 4 KVM pipelines. *(Julius Clausnitzer & Marcel)*
- **VM resource handler in nova pipeline** ([#1362](https://github.com/cobaltcore-dev/cortex/pull/1362)) — Adds a `VirtualMachineHandler` to the nova pipeline controller that creates or merge-updates a virtual machine resource after each scheduling request. *(Philipp Matthes)*
- **VCenter field on VMwareHostDetails** ([#1356](https://github.com/cobaltcore-dev/cortex/pull/1356)) — Adds a `VCenter` field to `VMwareHostDetails` and updates VMware infrastructure metrics accordingly. *(Markus Wieland)*

### Chores & Fixes

- **Migrate from Plutono to Perses** ([#1363](https://github.com/cobaltcore-dev/cortex/pull/1363)) — Replaces the Plutono dashboarding stack with Perses, removing all Plutono assets and adding new Perses JSON dashboards. *(Markus Wieland)*
- **Remove large runner from workflows** ([#1360](https://github.com/cobaltcore-dev/cortex/pull/1360)) — Fixes CI workflows by removing references to a large runner. *(Markus Wieland)*
- **Avoid review comments on outdated language features** ([#1361](https://github.com/cobaltcore-dev/cortex/pull/1361)) — Updates the AI review agent prompt to stop flagging valid modern Go syntax (e.g. `new()`) as uncompilable. *(Philipp Matthes)*

### Dependency Updates

- **github.com/sapcc/go-bits** — digest update c011033 → 416f3ad ([#1358](https://github.com/cobaltcore-dev/cortex/pull/1358))
- **kube-prometheus-stack** — 92.3.0 → 92.7.0 ([#1359](https://github.com/cobaltcore-dev/cortex/pull/1359), [#1364](https://github.com/cobaltcore-dev/cortex/pull/1364), [#1365](https://github.com/cobaltcore-dev/cortex/pull/1365))

## Release PR [#1350](https://github.com/cobaltcore-dev/cortex/pull/1350)

### Bumped Versions

| Chart | Previous | New |
|---|---|---|
| cortex | 0.6.6 | 0.6.7 |
| cortex-shim | 0.1.30 | 0.1.31 |
| cortex-prometheus-operator | 0.2.4 | 0.2.5 |
| cortex-nova | 0.0.104 | 0.0.105 |
| cortex-cinder | 0.0.104 | 0.0.105 |
| cortex-manila | 0.0.104 | 0.0.105 |
| cortex-crds | 0.0.104 | 0.0.105 |
| cortex-ironcore | 0.0.104 | 0.0.105 |
| cortex-pods | 0.0.104 | 0.0.105 |
| cortex-placement-shim | 0.1.30 | 0.1.31 |

### Bug Fixes

- Fixed wrong HTTP status when a flavor group rejects a commitment — now correctly returns **400 Bad Request** instead of masking it as an internal error ([#1344](https://github.com/cobaltcore-dev/cortex/pull/1344)) — @mblos
- Fixed a race condition where a new CommittedResource generation could arrive while a reconcile was in-flight, causing the controller to miss the update and get stuck. Mitigated via an echo-nudge annotation on stale Reservation slots and a post-accept generation check that requeues immediately if the generation advanced during processing ([#1344](https://github.com/cobaltcore-dev/cortex/pull/1344)) — @mblos
- Replaced hard-coded memory (6000 MiB) and CPU (0.5) alert thresholds for CortexNova, CortexCinder, and CortexMalila with dynamic per-pod thresholds at 80% of actual container limits, joined against `kube_pod_container_resource_limits` via kube-state-metrics ([#1298](https://github.com/cobaltcore-dev/cortex/pull/1298)) — @markus-wieland

### Features

- KVM host infrastructure metrics now expose a `ready` boolean label derived from the Hypervisor's `ConditionTypeReady` status, enabling filtering and grouping hosts by readiness in dashboards and alerting ([#1348](https://github.com/cobaltcore-dev/cortex/pull/1348)) — @markus-wieland
- For HANA and other fixed-ratio flavor groups where `cores.hasQuota: false`, the LIQUID `/v1/info` endpoint now signals liquid-nova to set unlimited quota for unmanaged cores resources, eliminating redundant finite cores quota that could block VM scheduling ([#1349](https://github.com/cobaltcore-dev/cortex/pull/1349)) — @juliusclausnitzer
- Added `allowed_bots` configuration option for the agents hub, enabling specific bots (e.g., Renovate) to trigger cortex-agent workflows on an opt-in per-workflow basis ([#1325](https://github.com/cobaltcore-dev/cortex/pull/1325)) — @Varsius

### Dependency Updates

- Updated `ghcr.io/credativ/plutono` from v7.5.51 to v7.5.52 ([#1338](https://github.com/cobaltcore-dev/cortex/pull/1338))
- Updated `github.com/prometheus/client_golang` from v1.24.1 to v1.25.0 ([#1338](https://github.com/cobaltcore-dev/cortex/pull/1338))
- Updated `golang.org/x/sync` from v0.23.0 to v0.24.0 ([#1338](https://github.com/cobaltcore-dev/cortex/pull/1338))
- Updated `golang.org/x/term` from v0.46.0 to v0.47.0 ([#1338](https://github.com/cobaltcore-dev/cortex/pull/1338))
- Updated `helm/chart-testing-action` from v2.8.0 to v2.9.0 ([#1338](https://github.com/cobaltcore-dev/cortex/pull/1338))
- Updated `kube-prometheus-stack` from 92.1.1 to 92.3.0 ([#1338](https://github.com/cobaltcore-dev/cortex/pull/1338))
- Updated `github.com/sapcc/go-bits` digest from 62a588a to c011033 ([#1337](https://github.com/cobaltcore-dev/cortex/pull/1337))

### Rollout Notes

- **Alert threshold change (Cinder/Manila/Nova):** Existing static alerts are replaced with dynamic join queries. Ensure `kube-state-metrics` is exposing `kube_pod_container_resource_limits` in all target clusters, or alerts will not fire.
- **Unlimited cores quota:** No behavior change until per-group secrets config flips `cores.hasQuota` to `false`. Coordinate with the liquid-nova team for rollout.
- **prometheus/client_golang v1.25.0:** Contains breaking API changes in `api/prometheus/v1` — only relevant if cortex consumes that sub-package directly.

## Release PR [#1340](https://github.com/cobaltcore-dev/cortex/pull/1340) — 2026-10-09

### Bumped Versions

| Chart | Previous | New |
|---|---|---|
| cortex | 0.6.5 | 0.6.6 |
| cortex-postgres | 0.6.25 | 0.6.26 |
| cortex-shim | 0.1.29 | 0.1.30 |
| bundles | 0.0.103 | 0.0.104 |
| cortex-placement-shim | 0.1.29 | 0.1.30 |

### Changes

- **Fixed `cortex-postgres` dependency version alignment in Helm bundles** (`0.6.24` → `0.6.25`): The previous release (0.6.5) bumped the `cortex-postgres` library chart to `0.6.25` but left the dependency pins in three bundle charts (`cortex-nova`, `cortex-cinder`, `cortex-manila`) pointing at `0.6.24` — a version that was never published to the OCI registry. This broke `push-charts` workflow runs on the `release` branch. ([#1336](https://github.com/cobaltcore-dev/cortex/pull/1336))
- **Bumped app version** for the `cortex` library chart from `sha-dbe244dd` to `sha-8618cf0f` ([#1339](https://github.com/cobaltcore-dev/cortex/pull/1339))

### ⚠️ Notes

- **Root-cause not yet addressed:** The `release-bump-planner` tool bumps the library chart `version:` field without emitting matching bundle dependency updates, and `push-charts.yaml` has no guard against this mismatch. A separate fix is recommended to prevent recurrence.

## Release PR [#1331](https://github.com/cobaltcore-dev/cortex/pull/1331) — 2026-10-08

### Bumped Versions

| Chart | Previous | New |
|---|---|---|
| cortex | 0.6.4 | 0.6.5 |
| cortex-shim | 0.1.28 | 0.1.29 |
| cortex-prometheus-operator | 0.2.3 | 0.2.4 |
| cortex-nova | 0.0.102 | 0.0.103 |
| cortex-cinder | 0.0.102 | 0.0.103 |
| cortex-manila | 0.0.102 | 0.0.103 |
| cortex-ironcore | 0.0.102 | 0.0.103 |
| cortex-pods | 0.0.102 | 0.0.103 |
| cortex-crds | 0.0.102 | 0.0.103 |
| cortex-placement-shim | 0.1.28 | 0.1.29 |

### Changes

- **Updated external dependency `go.xyrillian.de/gg`** from v1.17.0 to v1.19.0 ([#1292](https://github.com/cobaltcore-dev/cortex/pull/1292))
- **Updated Helm dependency `kube-prometheus-stack`** from 92.0.0 to 92.1.1, which includes Grafana image updates to v13.3.1 ([#1292](https://github.com/cobaltcore-dev/cortex/pull/1292))
- **Bumped app version** for cortex and cortex-shim from `sha-eea9257e` to `sha-61485fb3` ([#1330](https://github.com/cobaltcore-dev/cortex/pull/1330))

## Changelog — Release 0.6.4 (2026-10-08)

### Release PR: [#1328](https://github.com/cobaltcore-dev/cortex/pull/1328)

### Version Bumps

| Package | Previous Version | New Version |
|---|---|---|
| cortex | 0.6.3 | 0.6.4 |
| cortex-postgres | 0.6.23 | 0.6.24 |
| cortex-shim | 0.1.27 | 0.1.28 |
| bundles | 0.0.101 | 0.0.102 |
| cortex-placement-shim | 0.1.27 | 0.1.28 |

### Changes

#### Observability — Debug Logging for Scheduling Reconciliation Pipeline

- **committed_resource_controller.go**: Added V(1) debug logging on reconcile entry with `ResourceVersion` and `Generation`; added per-slot logging in `checkChildReservationStatus` including `ResourceVersion`, `crGeneration`, `observedParentGeneration`, and generation-match status for diagnosing stale-watch or missed-update scenarios ([#1327](https://github.com/cobaltcore-dev/cortex/pull/1327))
- **reservation_controller.go**: Added V(1) debug logging on reconcile entry with `ResourceVersion`, `specGeneration`, `parentGeneration`, and `observedParentGeneration`; added logging when `echoParentGeneration` fires capturing parent vs. observed generation mismatch ([#1327](https://github.com/cobaltcore-dev/cortex/pull/1327))
- **pkg/cache/client.go**: Added V(1) debug logging for overlay cache upsert operations (kind, key, new RV), `evictIfSeen` decisions (observed RV, threshold RV, eviction outcome), and `statusWriter.Update`/`statusWriter.Patch` upsert calls for full write-path visibility ([#1327](https://github.com/cobaltcore-dev/cortex/pull/1327))

### Included Pull Requests

| PR | Title |
|---|---|
| [#1327](https://github.com/cobaltcore-dev/cortex/pull/1327) | fix: adding debug logging to overlay cache and CR/Reservation controllers |
| [#1324](https://github.com/cobaltcore-dev/cortex/pull/1324) | bump app version `[skip ci]` |

### Risk Assessment

**Low risk.** All changes are debug-level log statements gated behind V(1) verbosity — invisible at default log levels with no impact on control flow, data mutation, or API behavior.

## Changelog — Release 0.6.3 (2026-10-07)

### Bumped Versions
- cortex 0.6.2 → 0.6.3
- cortex-postgres 0.6.22 → 0.6.23
- cortex-shim 0.1.26 → 0.1.27
- bundles 0.0.100 → 0.0.101
- cortex-placement-shim 0.1.26 → 0.1.27

### Bug Fixes
- **Requeue CR after 1s when child reservations not yet ready ([#1319](https://github.com/cobaltcore-dev/cortex/pull/1319)):** When a `CommittedResource` was updated, the controller previously relied solely on a watch event to re-enqueue reconciliation while waiting for child reservations to become ready. If timing was unlucky, this path could hang indefinitely. Both `reconcilePending` and `reconcileCommitted` now return a `ctrl.Result{RequeueAfter: 1s}` fallback requeue instead of relying only on the watch event, ensuring the controller re-checks within 1 second even if the watch event is missed.

### Dependency Updates
- Update `github.com/sapcc/go-bits` digest `e86369b` → `62a588a` and `go.xyrillian.de/gg` `v1.16.0` → `v1.17.0` ([#1304](https://github.com/cobaltcore-dev/cortex/pull/1304))
- Update `kube-prometheus-stack` to v92.0.0 ([#1318](https://github.com/cobaltcore-dev/cortex/pull/1318))

### App Version Bumps
- cortex appVersion → `sha-6c8dab71` ([#1317](https://github.com/cobaltcore-dev/cortex/pull/1317), [#1320](https://github.com/cobaltcore-dev/cortex/pull/1320))
- cortex-shim appVersion → `sha-f08b84c5` ([#1320](https://github.com/cobaltcore-dev/cortex/pull/1320))

### ⚠️ Notes
- **kube-prometheus-stack v92** is a **major** version bump. Key change: Linux-only workloads now default to `kubernetes.io/os: linux` node selector. Verify this does not affect mixed-OS clusters.

**Contributors:** Marcel (@mblos), renovate[bot]

**Full diff:** [PR #1321](https://github.com/cobaltcore-dev/cortex/pull/1321) — 5 commits · 6 files changed · +21 / −11 lines

## Changelog — Release 0.6.2 (2026-10-06)

### Bumped Versions
- cortex 0.6.1 → 0.6.2
- cortex-postgres 0.6.21 → 0.6.22
- cortex-shim 0.1.25 → 0.1.26
- bundles 0.0.99 → 0.0.100
- cortex-placement-shim 0.1.25 → 0.1.26

### Bug Fixes
- **Commitment marketplace transfers now handled as in-place CRD updates ([#1313](https://github.com/cobaltcore-dev/cortex/pull/1313)):** Previously, marketplace transfers — where the same commitment UUID is moved between projects in a single Limes request — caused timeouts due to a race condition on the same CommittedResource name. The delete-then-create path has been replaced with an atomic in-place update of the CR's `ProjectID`. A new `transferredCommitmentUUIDs()` function detects UUIDs that appear as both a deletion and a creation within the same request, and `processCommitmentChanges` now skips the deletion for these UUIDs while the create side updates the `ProjectID` via `CreateOrUpdate`. Reservation slots whose `ProjectID` no longer matches are replaced during Phase 3 of `ApplyCommitmentState`.
- **Syncer: stale `AllowRejection` no longer preserved ([#1313](https://github.com/cobaltcore-dev/cortex/pull/1313)):** The syncer now explicitly sets `AllowRejection = false` on the sync path instead of preserving the existing value. This prevents a stale `true` from a prior API request from causing an unintended rejection of synced commitments.
- **E2E stale-generation guard ([#1313](https://github.com/cobaltcore-dev/cortex/pull/1313)):** `e2eIsTerminalCR` now verifies that the `Ready` condition's `ObservedGeneration` matches the CR's current `Generation` before considering it terminal. This ensures a CR whose generation was bumped (e.g. by a transfer) is properly re-reconciled rather than being prematurely treated as ready.

### E2E / Test Improvements
- **New E2E check: `CheckCommitmentsMarketplaceTransfer` ([#1313](https://github.com/cobaltcore-dev/cortex/pull/1313)):** Added a full create → transfer (A→B) → verify usage → delete lifecycle check for every `(AZ, resource)` pair that handles commitments. Configurable via `transferProjectID` in `E2EChecksConfig`.
- **Rejection-reason string updated ([#1313](https://github.com/cobaltcore-dev/cortex/pull/1313)):** Several e2e checks updated from `"insufficient capacity"` to `"not sufficient capacity"` to match current rejection wording.
- **Unit tests:** Two new cases covering transfer accepted (ProjectID updated to target project) and transfer rejected (ProjectID rolled back to source project).
- **E2E test:** Full lifecycle test (`marketplace transfer A→B then delete`) covering initial create, in-place transfer, reservation slot verification, and final cleanup.

### ⚠️ Notes
- **Behavioral change in syncer:** `AllowRejection` is now forcibly set to `false` on every sync-path upsert rather than being preserved. Synced commitments must not be rejected, but callers relying on the previous preserve-on-sync semantics should be aware of this change.
- **Atomicity assumption:** The transfer path assumes both the "delete" and "create" entries for the same UUID always appear in the same request. If they are split across separate requests, the skip-deletion logic will not trigger and the old delete-then-create path applies.

## 2026-10-06 — [#1308](https://github.com/cobaltcore-dev/cortex/pull/1308)

### cortex 0.6.1

#### 🚀 Features

- **Stale CommittedResource CRD cleanup** (#1303, @mblos): The CR syncer now detects, logs, and optionally deletes CommittedResource CRDs that exist locally but are no longer present in Limes. A configurable grace period (`staleCRDeletionGracePeriod`, default 10 min) prevents race conditions where recently-created CRDs haven't propagated to the global fetch yet. New Helm values: `deleteStaleCRs` and `staleCRDeletionGracePeriod`.

#### 🐛 Bug Fixes

- **Cache: clear stale metadata on tombstone NotFound** (#1299, @mblos): When a tombstone existed but the informer hadn't caught up, `Overlay.Get` left the old `ResourceVersion` on the caller's object before returning `NotFound`. This caused `controllerutil.CreateOrUpdate` to attempt a Create with a non-empty `ResourceVersion`, which the API server rejects. The fix now clears stale metadata properly.
- **Cache tombstone Get mutates object** (#1306, @SoWieMarkus): Follow-up fix ensuring that a cache tombstone `Get` does not inadvertently mutate the caller's object during create operations.
- **Route internal CR acceptance errors to HTTP 500** (#1302, @mblos): Internal errors during CR acceptance are now correctly surfaced as HTTP 500 responses instead of being swallowed, with improved error logging for observability.

#### 📦 Dependency Updates

- Update `debian:trixie-slim` Docker digest from `a99cfc5` to `a29215f` (#1305).
- Helm chart version bumps: `cortex-shim` appVersion → `sha-d3780339`, `cortex` appVersion → `sha-a49ab67e`.

### cortex-shim 0.1.25, cortex-placement-shim 0.1.25

- Bumped in lockstep with cortex 0.6.1; no shim-specific changes.

### cortex-nova 0.0.99, cortex-cinder 0.0.99, cortex-manila 0.0.99, cortex-crds 0.0.99, cortex-ironcore 0.0.99, cortex-pods 0.0.99

- Helm chart version bumps; no plugin-specific changes.

| Package | From | To |
|---|---|---|
| cortex | 0.6.0 | 0.6.1 |
| cortex-postgres | 0.6.20 | 0.6.21 |
| cortex-shim | 0.1.24 | 0.1.25 |
| bundles | 0.0.98 | 0.0.99 |
| cortex-placement-shim | 0.1.24 | 0.1.25 |

**Contributors:** Marcel (@mblos), Markus Wieland (@SoWieMarkus), renovate[bot]

**Full diff:** [PR #1308](https://github.com/cobaltcore-dev/cortex/pull/1308) — 8 commits · 14 files changed · +507 / −57 lines

## 2026-10-05 — [#1295](https://github.com/cobaltcore-dev/cortex/pull/1295)

### cortex 0.6.0

#### 🚀 Features

- **KVM host status label** — Added a status label to KVM hosts and updated tests for condition reasons. (#1277 — @SoWieMarkus)
- **Failover capacity alert** — Added a missing alert for failover capacity. (#1283 — @umswmayj)

#### 🐛 Bug Fixes

- **Change-commitments error responses & alert classification** — Internal error details (K8s errors, cluster selectors, scheduler internals) no longer leak to callers via `RejectionReason`; full detail stays in logs only. Bad AZ (`NoClusterMatchedError`) now returns HTTP 400 with a clear message. New `result="bad_request"` metric label separates caller mistakes from capacity rejections and internal errors; alert rules updated accordingly. (#1284 — @mblos)
- **AllowedProjects filter respects tenant pinning for failover intents** — Failover intents (`reserve_for_failover`, `reuse_failover_reservation`) no longer bypass the `AllowedProjects` check. Only `capacity_probe` intents skip tenant pinning, preventing dead-weight reservations. (#1244 — @cortex-ai-agents[bot] & Claude)
- **CR API status code fix** — Corrected status code handling in the committed-resource API. (#1289 — @mblos)

#### 📖 Documentation

- **Full documentation rewrite** — Comprehensive rewrite of Cortex documentation covering architecture, scheduling, reservations, knowledge database, hypervisor lifecycle, and the Cortex library. New textbook-style structure across 6 sections with clear getting-started, API, and contribution guides. (#1221 — @PhilippMatthes)
- **VRAM note correction** — Fixed an inaccurate `[!NOTE]` block in committed-resource reservations docs that incorrectly stated VRAM is never subtracted in sizing/placement. (#1294 — @cortex-ai-agents[bot] & Claude)
- **README & SECURITY.md updates** — Reworked Cortex description in README, added missing `SECURITY.md`, and resized key figures. (@auhlig)

#### ⚙️ CI / Infrastructure

- **Cortex Agents: fix release gating, review noise, and release-start comment** — Release-gate switched to `pull_request_target`, review agent prompt rewritten to only flag critical issues, and new PR comment signals when the release workflow starts. (#1280 — @PhilippMatthes)

#### 📦 Dependency Updates

- `sigs.k8s.io/controller-runtime` `v0.25.1` → `v0.25.2` (#1279)
- `github.com/sapcc/go-bits` digest `e0aa5c6` → `e86369b` (#1278)

### cortex-shim 0.1.24, cortex-placement-shim 0.1.24

- Bumped in lockstep with cortex 0.6.0; no shim-specific changes.

### cortex-nova 0.0.98, cortex-cinder 0.0.98, cortex-manila 0.0.98, cortex-crds 0.0.98, cortex-ironcore 0.0.98, cortex-pods 0.0.98

- Helm chart app version bumps (#1276, #1286, #1291); no plugin-specific changes.

**Full diff:** [PR #1295](https://github.com/cobaltcore-dev/cortex/pull/1295) — 20 commits · 91 files changed · +6,063 / −1,975 lines

## 2026-10-01 — [#1273](https://github.com/cobaltcore-dev/cortex/pull/1273)

### cortex v0.5.1 (sha-7a1440e9)

Non-breaking changes:
- Automated app version bump — image SHA advanced from `sha-e1dafe4f` to `sha-7a1440e9` after the 0.5.0 release ([#1272](https://github.com/cobaltcore-dev/cortex/pull/1272))

### cortex-shim v0.1.23

Non-breaking changes:
- Shared binary rebuild with updated dependencies

### cortex-postgres v0.6.20

Non-breaking changes:
- Chart version bump with no functional changes

### cortex-placement-shim v0.1.23

Includes updated chart cortex-shim v0.1.23.

### cortex-nova v0.0.97

Includes updated charts cortex v0.5.1 and cortex-postgres v0.6.20.

### cortex-cinder v0.0.97

Includes updated charts cortex v0.5.1 and cortex-postgres v0.6.20.

### cortex-manila v0.0.97

Includes updated charts cortex v0.5.1 and cortex-postgres v0.6.20.

### cortex-crds v0.0.97

Includes updated chart cortex v0.5.1.

### cortex-ironcore v0.0.97

Includes updated chart cortex v0.5.1.

### cortex-pods v0.0.97

Includes updated chart cortex v0.5.1.

## 2026-10-01 — [#1263](https://github.com/cobaltcore-dev/cortex/pull/1263)

### cortex v0.5.0

Bug fixes:
- Fix inflight controller cross-type reconciliation corruption — the inflight reservation controller's hypervisor watch was inadvertently reconciling `CommittedResourceReservations`, corrupting their status; a `ReservationTypeInFLight` filter now prevents cross-type reconciliation ([#1255](https://github.com/cobaltcore-dev/cortex/pull/1255))
- Fix spurious-rejection recovery, NoHostsFound re-placement and VRAM slot sizing — committed reservations stuck in `Rejected` while all slots are `Ready=True` now auto-recover to `Accepted`; slots stuck in `NoHostsFound` beyond a configurable TTL (default 20 min) are deleted to re-trigger PAYG remapping; slot sizing now accounts for nominal flavor memory (usable + VRAM) ([#1257](https://github.com/cobaltcore-dev/cortex/pull/1257))
- Split reservations by type to exclude failover from capacity — reservations are now split into `Committed` vs `Failover` in the `FlavorGroupCapacity` API so Limes correctly reports capacity including committed reservations but excluding failover; also fixes slot-quantization of oversized VMs for `RunningSlots` counting in heterogeneous groups ([#1259](https://github.com/cobaltcore-dev/cortex/pull/1259))
- Remove usage reporting from capacity endpoint — Limes does not consume usage data from this endpoint; removed to avoid discrepancies ([#1258](https://github.com/cobaltcore-dev/cortex/pull/1258))
- Fix missing AZ on CR rollback deletion ([#1226](https://github.com/cobaltcore-dev/cortex/pull/1226))
- Fix underreporting of fully packed general purpose hosts ([#1266](https://github.com/cobaltcore-dev/cortex/pull/1266))
- Fix fixed-ratio groups to use empty datacenter slots minus failover ([#1270](https://github.com/cobaltcore-dev/cortex/pull/1270))
- Fix redundant call ([#1265](https://github.com/cobaltcore-dev/cortex/pull/1265))

Non-breaking changes:
- Export all multicluster router interface methods — all methods on the multicluster router interface are now capitalized/exported, enabling external consumers ([#1256](https://github.com/cobaltcore-dev/cortex/pull/1256))
- Update `kube-prometheus-stack` to v91.8.2 ([#1242](https://github.com/cobaltcore-dev/cortex/pull/1242))

CRD changes:
- `FlavorGroupCapacity` `.status.exclusivelyReservedCapacity` removed — replaced by `.status.exclusivelyCommittedReservedCapacity` + `.status.exclusivelyFailoverReservedCapacity`
- `FlavorGroupCapacity` `.status.exclusivelyReservedSlots` removed — replaced by `.status.exclusivelyCommittedReservedSlots` + `.status.exclusivelyFailoverReservedSlots`
- `FlavorGroupCapacity` `.status.runningSlots` added (int64, optional) — smallest-flavor VM slots occupied by running VMs, scaling with VM size for accurate heterogeneous group reporting

### cortex-shim v0.1.22

Non-breaking changes:
- Shared binary rebuild with updated dependencies

### cortex-postgres v0.6.19

Security:
- Rebuild image to resolve CVEs flagged by daily scan ([#1268](https://github.com/cobaltcore-dev/cortex/pull/1268))

### cortex-placement-shim v0.1.22

Includes updated chart cortex-shim v0.1.22.

### cortex-nova v0.0.96

Includes updated charts cortex v0.5.0 and cortex-postgres v0.6.19.

### cortex-cinder v0.0.96

Includes updated charts cortex v0.5.0 and cortex-postgres v0.6.19.

### cortex-manila v0.0.96

Includes updated charts cortex v0.5.0 and cortex-postgres v0.6.19.

### cortex-crds v0.0.96

Includes updated chart cortex v0.5.0.

### cortex-ironcore v0.0.96

Includes updated chart cortex v0.5.0.

### cortex-pods v0.0.96

Includes updated chart cortex v0.5.0.

## 2026-09-29 — cortex v0.4.6

### cortex v0.4.6 (sha-48602477)

Bug fixes:
- Fix failover and reservation capacity underreporting — reserved-but-empty capacity (failover reservations and unfilled committed-resource slots) was subtracted from the placeable probe and the round-robin split but never added back to the report, so it counted as neither used nor free and dropped out of reported capacity. Reserved capacity is now attributed per-reservation via each reservation's own `ResourceGroup`, so the three host slices (running, free, reserved) sum back to installed hardware ([#1247](https://github.com/cobaltcore-dev/cortex/pull/1247))

CRD changes:
- `FlavorGroupCapacity` `.status.exclusivelyReservedCapacity` added (map, optional) — reservation-blocked memory and CPU attributed per group
- `FlavorGroupCapacity` `.status.exclusivelyReservedSlots` added (int64, optional) — smallest-flavor VM slots represented by `exclusivelyReservedCapacity`

### cortex-shim v0.1.21 (sha-48602477)

Non-breaking changes:
- Shared binary rebuild with updated dependencies

### cortex-placement-shim v0.1.21

Includes updated chart cortex-shim v0.1.21.

### cortex-nova v0.0.95

Includes updated charts cortex v0.4.6 and cortex-postgres v0.6.18.

### cortex-cinder v0.0.95

Includes updated charts cortex v0.4.6 and cortex-postgres v0.6.18.

### cortex-manila v0.0.95

Includes updated charts cortex v0.4.6 and cortex-postgres v0.6.18.

### cortex-crds v0.0.95

Includes updated chart cortex v0.4.6.

### cortex-ironcore v0.0.95

Includes updated chart cortex v0.4.6.

### cortex-pods v0.0.95

Includes updated chart cortex v0.4.6.

## 2026-09-24 — [#1231](https://github.com/cobaltcore-dev/cortex/pull/1231)

### cortex v0.4.5 (sha-d4309076)

Bug fixes:
- Aggregate filter must consider failover requests — the `FilterAggregateMetadata` scheduling filter now enforces tenant-pinning checks for failover intents (`reserve_for_failover`, `reuse_failover_reservation`); only capacity-probe requests bypass the filter ([#1229](https://github.com/cobaltcore-dev/cortex/pull/1229))
- Report capacity without CPU as the binding factor for flavor groups with varying cpu/mem ratios — introduces `ExclusivelyRawCapacity` on `FlavorGroupCapacity` status, providing unquantized memory/CPU totals from exclusively-assigned hosts for accurate Limes/LIQUID capacity reporting ([#1227](https://github.com/cobaltcore-dev/cortex/pull/1227))
- Fix overlay cache config — moved the `cache` configuration block into the correct `cortex` config scope in Helm values and added `CommittedResource` to cached GVKs ([#1228](https://github.com/cobaltcore-dev/cortex/pull/1228))

Non-breaking changes:
- Update `k8s.io/api`, `k8s.io/apimachinery`, `k8s.io/client-go` to v0.37.1 ([#1225](https://github.com/cobaltcore-dev/cortex/pull/1225))

New metrics:
- `cortex_committed_resource_exclusively_raw_capacity_gib` — raw unquantized memory in GiB across hosts exclusively assigned to a flavor group

CRD changes:
- `FlavorGroupCapacity` `.status.exclusivelyRawCapacity` added (map, optional)

### cortex-postgres v0.6.18 (sha-f3d9a8b4)

Non-breaking changes:
- Shared rebuild with updated dependencies

### cortex-shim v0.1.20 (sha-d4309076)

Non-breaking changes:
- Shared binary rebuild with updated dependencies

### cortex-placement-shim v0.1.20

Includes updated chart cortex-shim v0.1.20.

### cortex-nova v0.0.94

Includes updated charts cortex v0.4.5 and cortex-postgres v0.6.18.

### cortex-cinder v0.0.94

Includes updated charts cortex v0.4.5 and cortex-postgres v0.6.18.

### cortex-manila v0.0.94

Includes updated charts cortex v0.4.5 and cortex-postgres v0.6.18.

### cortex-crds v0.0.94

Includes updated chart cortex v0.4.5.

### cortex-ironcore v0.0.94

Includes updated chart cortex v0.4.5.

### cortex-pods v0.0.94

Includes updated chart cortex v0.4.5.

## 2026-09-21 — [#1222](https://github.com/cobaltcore-dev/cortex/pull/1222)

### cortex v0.4.4 (sha-d4309076)

Non-breaking changes:
- Update `github.com/gophercloud/gophercloud/v2` to v2.15.0 ([#1218](https://github.com/cobaltcore-dev/cortex/pull/1218))
- Update `github.com/ironcore-dev/ironcore` to v0.7.0 ([#1218](https://github.com/cobaltcore-dev/cortex/pull/1218))
- Update `go.xyrillian.de/gg` to v1.16.0 ([#1215](https://github.com/cobaltcore-dev/cortex/pull/1215))
- Update `github.com/sapcc/go-bits` ([#1214](https://github.com/cobaltcore-dev/cortex/pull/1214))
- Update `github.com/sapcc/go-api-declarations` to v1.25.1 ([#1207](https://github.com/cobaltcore-dev/cortex/pull/1207))
- Update `sigs.k8s.io/controller-runtime` to v0.25.1 ([#1201](https://github.com/cobaltcore-dev/cortex/pull/1201))
- Bump Go module dependencies ([#1216](https://github.com/cobaltcore-dev/cortex/pull/1216))

### cortex-postgres v0.6.17 (sha-f3d9a8b4)

Non-breaking changes:
- Rebuild image with updated `debian:trixie-slim` base ([#1220](https://github.com/cobaltcore-dev/cortex/pull/1220))

### cortex-shim v0.1.19 (sha-d4309076)

Non-breaking changes:
- Refine placement API shim alerts — removed duplicate `CortexPlacementShimUpstreamUnreachable` alert and renamed `CortexPlacementShimUpstreamHttp5xxTooHigh` to `CortexPlacementShimUpstreamHttp500sTooHigh` for consistency ([#1211](https://github.com/cobaltcore-dev/cortex/pull/1211))
- Add playbook link for shim multicluster alerts ([#1212](https://github.com/cobaltcore-dev/cortex/pull/1212))
- Shared binary rebuild with updated Go dependencies

### cortex-placement-shim v0.1.19

Includes updated chart cortex-shim v0.1.19.

### cortex-nova v0.0.93

Includes updated charts cortex v0.4.4 and cortex-postgres v0.6.17.

### cortex-cinder v0.0.93

Includes updated charts cortex v0.4.4 and cortex-postgres v0.6.17.

### cortex-manila v0.0.93

Includes updated charts cortex v0.4.4 and cortex-postgres v0.6.17.

### cortex-crds v0.0.93

Includes updated chart cortex v0.4.4.

### cortex-ironcore v0.0.93

Includes updated chart cortex v0.4.4.

### cortex-pods v0.0.93

Includes updated chart cortex v0.4.4.

## 2026-09-15 — [#1208](https://github.com/cobaltcore-dev/cortex/pull/1208)

### cortex v0.4.3 (sha-83e5f5ec)

Non-breaking changes:
- Shared binary rebuild with updated base image ([#1203](https://github.com/cobaltcore-dev/cortex/pull/1203))

### cortex-postgres v0.6.16 (sha-83e5f5ec)

Non-breaking changes:
- Rebuild image to resolve CVEs ([#1203](https://github.com/cobaltcore-dev/cortex/pull/1203))

### cortex-nova v0.0.92

Includes updated charts cortex v0.4.3 and cortex-postgres v0.6.16.

### cortex-cinder v0.0.92

Includes updated charts cortex v0.4.3 and cortex-postgres v0.6.16.

### cortex-manila v0.0.92

Includes updated charts cortex v0.4.3 and cortex-postgres v0.6.16.

### cortex-crds v0.0.92

Includes updated chart cortex v0.4.3.

### cortex-ironcore v0.0.92

Includes updated chart cortex v0.4.3.

### cortex-pods v0.0.92

Includes updated chart cortex v0.4.3.

## 2026-09-14 — [#1204](https://github.com/cobaltcore-dev/cortex/pull/1204)

### cortex v0.4.2 (sha-306a1ea2)

Bug fixes:
- Fix nil-instead-of-empty-array in scheduler API responses — the external scheduler API endpoints (Nova, Cinder, Manila) could return `"hosts": null` instead of `"hosts": []` when the pipeline filtered out all hosts; added nil-guards in all three service API handlers ([#1198](https://github.com/cobaltcore-dev/cortex/pull/1198))
- `sortHostsByWeights` now returns `[]` on empty input — `slices.Collect(maps.Keys(...))` returns `nil` for an empty map; replaced with explicit `make([]string, 0, …)` allocation to guarantee a non-nil empty slice ([#1199](https://github.com/cobaltcore-dev/cortex/pull/1199))

New features:
- Template `filter_external_customer` options as Helm values — the `domainNamePrefixes` parameter (previously hardcoded to `["iaas-"]`) and a new `ignoredDomainNames` parameter for the `filter_external_customer` pipeline step are now configurable via Helm values (`kvm.filterExternalCustomer.*`) ([#1200](https://github.com/cobaltcore-dev/cortex/pull/1200))

Non-breaking changes:
- Remove stale `ACTIVE_DEPLOYMENTS` pinning from multicluster guide ([#1194](https://github.com/cobaltcore-dev/cortex/pull/1194))
- Update `github.com/sapcc/go-bits` ([#1197](https://github.com/cobaltcore-dev/cortex/pull/1197))
- Update `kube-prometheus-stack` to v90 ([#1193](https://github.com/cobaltcore-dev/cortex/pull/1193))
- Update Go dependencies: `github.com/mattn/go-sqlite3` v1.14.52, `golang.org/x/sync` v0.23.0, `golang.org/x/term` v0.46.0 ([#1192](https://github.com/cobaltcore-dev/cortex/pull/1192))

### cortex-shim v0.1.18 (sha-fa2a5caa)

Non-breaking changes:
- Shared binary rebuild with updated Go dependencies ([#1192](https://github.com/cobaltcore-dev/cortex/pull/1192), [#1197](https://github.com/cobaltcore-dev/cortex/pull/1197))

### cortex-placement-shim v0.1.18

Includes updated chart cortex-shim v0.1.18.

### cortex-nova v0.0.91

Includes updated chart cortex v0.4.2.

### cortex-cinder v0.0.91

Includes updated chart cortex v0.4.2.

### cortex-manila v0.0.91

Includes updated chart cortex v0.4.2.

### cortex-crds v0.0.91

Includes updated chart cortex v0.4.2.

### cortex-ironcore v0.0.91

Includes updated chart cortex v0.4.2.

### cortex-pods v0.0.91

Includes updated chart cortex v0.4.2.

## 2026-09-07 — [#1195](https://github.com/cobaltcore-dev/cortex/pull/1195)

### cortex-shim v0.1.17 (sha-cd38777a)

New features:
- Remote apiserver liveness probe — adds a per-remote reachability probe (`GET /readyz`) that detects when a remote apiserver becomes unreachable after its informer cache has synced; after a configurable failure threshold (default 3 × 10s), the probe cancels the manager cycle context so the existing self-healing supervisor rebuilds the manager with current config ([#1190](https://github.com/cobaltcore-dev/cortex/pull/1190))
- `cortex_multicluster_remote_apiserver_reachable{host}` gauge — exposes per-remote apiserver reachability on the process-lifetime monitor, surviving manager rebuilds ([#1190](https://github.com/cobaltcore-dev/cortex/pull/1190))
- `CortexPlacementShimRemoteApiserverUnreachable` alert — fires when a remote apiserver is unreachable ([#1190](https://github.com/cobaltcore-dev/cortex/pull/1190))

Non-breaking changes:
- Fix multicluster recorder for controller-runtime v0.25.0 `EventRecorder` interface change — adds `AnnotatedEventf` method to `MultiClusterRecorder` to satisfy the wider `recorder.EventRecorder` interface ([#1191](https://github.com/cobaltcore-dev/cortex/pull/1191))
- Update `sigs.k8s.io/controller-runtime` to v0.25.0 ([#1188](https://github.com/cobaltcore-dev/cortex/pull/1188))
- Update `sigs.k8s.io/controller-tools` to v0.22.0 (CRD annotation bump) ([#1186](https://github.com/cobaltcore-dev/cortex/pull/1186))
- Update `github.com/sapcc/go-bits` ([#1187](https://github.com/cobaltcore-dev/cortex/pull/1187))
- Update `kube-prometheus-stack` to v89 ([#1189](https://github.com/cobaltcore-dev/cortex/pull/1189))

### cortex v0.4.1 (sha-cd38777a)

Non-breaking changes:
- Fix multicluster recorder for controller-runtime v0.25.0 `EventRecorder` interface change ([#1191](https://github.com/cobaltcore-dev/cortex/pull/1191))
- CRDs regenerated with controller-tools v0.22.0 ([#1186](https://github.com/cobaltcore-dev/cortex/pull/1186))
- Update `sigs.k8s.io/controller-runtime` to v0.25.0 ([#1188](https://github.com/cobaltcore-dev/cortex/pull/1188))
- Update `github.com/sapcc/go-bits` ([#1187](https://github.com/cobaltcore-dev/cortex/pull/1187))

### cortex-placement-shim v0.1.17

Includes updated chart cortex-shim v0.1.17.

### cortex-nova v0.0.90

Includes updated chart cortex v0.4.1.

### cortex-cinder v0.0.90

Includes updated chart cortex v0.4.1.

### cortex-manila v0.0.90

Includes updated chart cortex v0.4.1.

### cortex-crds v0.0.90

Includes updated chart cortex v0.4.1.

### cortex-ironcore v0.0.90

Includes updated chart cortex v0.4.1.

### cortex-pods v0.0.90

Includes updated chart cortex v0.4.1.

## 2026-09-02 — [#1184](https://github.com/cobaltcore-dev/cortex/pull/1184)

### cortex-shim v0.1.16 (sha-b577e306)

New features:
- Self-healing supervisor — new `pkg/shim/supervisor` package decouples the shim's HTTP surface (REST API, liveness probe, metrics) from the controller-runtime manager's lifecycle; the supervisor binds outer servers once and runs a capped, jittered-backoff loop that rebuilds the manager whenever it exits, so an apiserver connectivity blip no longer crashes the pod ([#1182](https://github.com/cobaltcore-dev/cortex/pull/1182))
- `cortex_placement_shim_manager_up` gauge — exposes whether the controller-manager's informer cache is synced and healthy; the new `CortexPlacementShimManagerLooping` alert fires when the average over 15 minutes drops below 0.9 ([#1182](https://github.com/cobaltcore-dev/cortex/pull/1182))
- Ingress template guard — the Ingress resource is now only rendered when both `ingress.enabled` is true and `ingress.rules` is non-empty, preventing invalid empty Ingress objects in local/dev setups ([#1182](https://github.com/cobaltcore-dev/cortex/pull/1182))

Breaking changes:
- Feature toggle type changed from string enum (`passthrough`/`hybrid`/`crd`) to boolean — all feature toggles in `values.yaml` are now `true`/`false` instead of the previous string modes; `versioning`, `traits.configMapName`, and `resourceClasses.configMapName` values removed ([#1179](https://github.com/cobaltcore-dev/cortex/pull/1179), [#1182](https://github.com/cobaltcore-dev/cortex/pull/1182))
- ConfigMap/Lease RBAC removed — the shim no longer requires permissions on ConfigMaps or Leases; the syncer subsystem (`syncer.go`, `syncer_resource_classes.go`, `syncer_traits.go`) has been deleted ([#1179](https://github.com/cobaltcore-dev/cortex/pull/1179), [#1182](https://github.com/cobaltcore-dev/cortex/pull/1182))

Non-breaking changes:
- Consolidated and simplified placement shim handler logic — removed the `FeatureMode` enum, `featureModeFromConfOrHeader` dispatch, per-request feature-mode overrides, and `dispatchPassthroughOnly`; handlers now use a simple boolean toggle to decide between passthrough and KVM-backend behavior ([#1179](https://github.com/cobaltcore-dev/cortex/pull/1179))
- Extensive test suite cleanup — removed redundant e2e scaffolding and test helpers for the deleted syncer and multi-mode dispatch logic ([#1179](https://github.com/cobaltcore-dev/cortex/pull/1179), [#1182](https://github.com/cobaltcore-dev/cortex/pull/1182))
- Update `kube-prometheus-stack` to v88.6.2 ([#1172](https://github.com/cobaltcore-dev/cortex/pull/1172), [#1181](https://github.com/cobaltcore-dev/cortex/pull/1181))

### cortex-placement-shim v0.1.16

Includes updated chart cortex-shim v0.1.16.

## 2026-08-31 — [#1177](https://github.com/cobaltcore-dev/cortex/pull/1177)

### cortex v0.4.0 (sha-23f975db)

New features:
- Pending cache overlay — a transparent, in-process write-through cache on `client.Client` that eliminates informer lag for configurable GVKs; after a successful write the overlay keeps the object in memory so subsequent reads return the fresh version immediately instead of the stale informer snapshot; includes per-object keyed mutex, tombstone tracking, field selector support, and fallback TTL expiry ([#1042](https://github.com/cobaltcore-dev/cortex/pull/1042))
- Cache monitoring — new `cortex_cache_overlay_entries` (current count) and `cortex_cache_overlay_entries_max` (high-watermark) Prometheus gauge metrics per GVK/host ([#1160](https://github.com/cobaltcore-dev/cortex/pull/1160))
- Forced destination behavior in Nova external scheduler — replicates Nova's native `force_hosts`/`force_nodes` behavior; when a scheduling request specifies forced destinations and no `_nova_check_type` hint is set, Cortex skips the entire filter/weigher pipeline and returns only the forced hosts directly; configurable via `forcedDestinationEnabled` ([#1163](https://github.com/cobaltcore-dev/cortex/pull/1163))
- Forced destination evaluated before `canRunScheduler` — critical because Nova may not send weights for forced requests ([#1176](https://github.com/cobaltcore-dev/cortex/pull/1176))
- Physical host size label — adds a `physical_host_size` label derived from memory inventory (e.g. `"4TiB"`, `"512GiB"`) to VMware host capacity metrics ([#1165](https://github.com/cobaltcore-dev/cortex/pull/1165))

Breaking changes:
- Knowledge resource renamed from `host-details` to `vmware-host-details` — existing Knowledge CRDs with the old name will be orphaned and must be deleted manually; extractor renamed from `sap_host_details_extractor` to `vmware_host_details_extractor`; SQL rewritten to filter at the query level, eliminating Go-side hypervisor type/family filtering ([#1166](https://github.com/cobaltcore-dev/cortex/pull/1166))

Non-breaking changes:
- Document forced destination behavior in Nova external scheduler ([#1174](https://github.com/cobaltcore-dev/cortex/pull/1174))
- Document pending cache overlay architecture ([#1175](https://github.com/cobaltcore-dev/cortex/pull/1175))
- Document host oversubscription detection and remediation ([#1153](https://github.com/cobaltcore-dev/cortex/pull/1153))
- Update Go version to 1.27, remove Go version constraint from Renovate ([#1170](https://github.com/cobaltcore-dev/cortex/pull/1170))
- Update `k8s.io/api`, `k8s.io/apimachinery`, `k8s.io/client-go` to v0.37.0 ([#1169](https://github.com/cobaltcore-dev/cortex/pull/1169))
- Update `github.com/sapcc/go-bits` ([#1168](https://github.com/cobaltcore-dev/cortex/pull/1168), [#1171](https://github.com/cobaltcore-dev/cortex/pull/1171))
- Update `kube-prometheus-stack` to v88.6.0 ([#1152](https://github.com/cobaltcore-dev/cortex/pull/1152))

### cortex-shim v0.1.15 (sha-23f975db)

New features:
- Ingress resource template — new `ingress.yaml` template with configurable className, annotations, rules, and TLS support ([#1158](https://github.com/cobaltcore-dev/cortex/pull/1158))

Includes updated dependencies (Go 1.27, k8s.io v0.37.0).

### cortex-postgres v0.6.15 (sha-23f975db)

- Rebuild image to resolve CVEs ([#1164](https://github.com/cobaltcore-dev/cortex/pull/1164))
- Update `debian:trixie-slim` base image digest ([#1159](https://github.com/cobaltcore-dev/cortex/pull/1159))

### cortex-nova v0.0.89

- New alert `CortexNovaCacheOverlayNotDraining` (5m window, warning severity)
- New values: `cache.enabled` (true), `cache.gvks`, `forcedDestinationEnabled` (true)
- Knowledge renamed: `host-details` → `vmware-host-details`

Includes updated charts cortex v0.4.0 and cortex-postgres v0.6.15.

### cortex-cinder v0.0.89

Includes updated charts cortex v0.4.0 and cortex-postgres v0.6.15.

### cortex-manila v0.0.89

Includes updated charts cortex v0.4.0 and cortex-postgres v0.6.15.

### cortex-crds v0.0.89

Includes updated chart cortex v0.4.0.

### cortex-ironcore v0.0.89

Includes updated chart cortex v0.4.0.

### cortex-pods v0.0.89

Includes updated chart cortex v0.4.0.

### cortex-placement-shim v0.1.15

Includes updated chart cortex-shim v0.1.15.

## 2026-08-24 — [#1154](https://github.com/cobaltcore-dev/cortex/pull/1154)

### cortex v0.3.8 (sha-1742e3ee)

New features:
- Apply jitter to failover revalidation requeue interval — adds a randomized jitter within [base/2, 3*base/2] to the failover reservation controller's revalidation interval, preventing thundering-herd effects when many reservations revalidate simultaneously ([#1147](https://github.com/cobaltcore-dev/cortex/pull/1147))

Bug fixes:
- Include response body in scheduler client error on non-200 status — the SchedulerClient now reads and includes the response body (capped at 1024 bytes) in error messages when the external scheduler returns a non-200 status code, improving debuggability of failover scheduling failures ([#1113](https://github.com/cobaltcore-dev/cortex/pull/1113))
- Fix quota hardware version key in extraSpecs — corrects the key used to look up the hardware version in flavor extra specs for quota enforcement and capacity filtering ([#1149](https://github.com/cobaltcore-dev/cortex/pull/1149))

Non-breaking changes:
- Fix issues introduced with new linter version ([#1150](https://github.com/cobaltcore-dev/cortex/pull/1150))
- Fix inaccurate live migration bullet in CR reservations docs ([#1138](https://github.com/cobaltcore-dev/cortex/pull/1138))
- Fix renovate PG_VERSION matching to use debian deb datasource ([#1144](https://github.com/cobaltcore-dev/cortex/pull/1144))
- Update `github.com/gophercloud/gophercloud/v2` to v2.14.0 ([#1151](https://github.com/cobaltcore-dev/cortex/pull/1151))
- Update `k8s.io/api`, `k8s.io/apimachinery`, `k8s.io/client-go` to v0.36.4 ([#1151](https://github.com/cobaltcore-dev/cortex/pull/1151))
- Update `github.com/sapcc` dependencies ([#1146](https://github.com/cobaltcore-dev/cortex/pull/1146))
- Update `github.com/mattn/go-sqlite3` to v1.14.50 ([#1143](https://github.com/cobaltcore-dev/cortex/pull/1143))
- Update `golangci-lint` to v2.13.1 ([#1148](https://github.com/cobaltcore-dev/cortex/pull/1148), [#1151](https://github.com/cobaltcore-dev/cortex/pull/1151))
- Update `kube-prometheus-stack` to v88.5.2 ([#1145](https://github.com/cobaltcore-dev/cortex/pull/1145), [#1151](https://github.com/cobaltcore-dev/cortex/pull/1151))

### cortex-shim v0.1.14 (sha-1742e3ee)

Includes updated dependencies (k8s.io v0.36.4, gophercloud v2.14.0).

### cortex-postgres v0.6.14

Includes updated renovate configuration for PG_VERSION matching.

### cortex-nova v0.0.88

Includes updated charts cortex v0.3.8 and cortex-postgres v0.6.14.

### cortex-cinder v0.0.88

Includes updated charts cortex v0.3.8 and cortex-postgres v0.6.14.

### cortex-manila v0.0.88

Includes updated charts cortex v0.3.8 and cortex-postgres v0.6.14.

### cortex-crds v0.0.88

Includes updated chart cortex v0.3.8.

### cortex-ironcore v0.0.88

Includes updated chart cortex v0.3.8.

### cortex-pods v0.0.88

Includes updated chart cortex v0.3.8.

### cortex-placement-shim v0.1.14

Includes updated chart cortex-shim v0.1.14.

## 2026-08-17 — [#1139](https://github.com/cobaltcore-dev/cortex/pull/1139)

### cortex v0.3.7 (sha-67daed47)

New features:
- Host oversubscription detection and remediation — adds a new controller that automatically detects when a host has more committed reservation blocks than its capacity allows and evicts excess reservation slots to restore headroom, with a configurable grace period and detection-only mode ([#1125](https://github.com/cobaltcore-dev/cortex/pull/1125))

Non-breaking changes:
- Remove `go-bits/easypg` — replaces `go-bits/easypg` usage with the equivalent API from `gg/pgruntime`, as part of the upstream deprecation of easypg ([#1123](https://github.com/cobaltcore-dev/cortex/pull/1123))
- Fix: remove unused volumes and volumeMounts for perses-plugins ([#1133](https://github.com/cobaltcore-dev/cortex/pull/1133))
- Update `github.com/sapcc/go-bits` ([#1126](https://github.com/cobaltcore-dev/cortex/pull/1126), [#1136](https://github.com/cobaltcore-dev/cortex/pull/1136))
- Update `kube-prometheus-stack` to v88.3.0 ([#1127](https://github.com/cobaltcore-dev/cortex/pull/1127), [#1132](https://github.com/cobaltcore-dev/cortex/pull/1132))
- Update postgres Docker tag to v18.6 ([#1137](https://github.com/cobaltcore-dev/cortex/pull/1137), [#1141](https://github.com/cobaltcore-dev/cortex/pull/1141))

### cortex-shim v0.1.13 (sha-67daed47)

Includes updated image sha-67daed47 with dependency updates.

### cortex-postgres v0.6.13 (sha-67daed47)

Includes updated PostgreSQL base image (v18.6).

### cortex-nova v0.0.87

Includes updated charts cortex v0.3.7 and cortex-postgres v0.6.13.

### cortex-cinder v0.0.87

Includes updated charts cortex v0.3.7 and cortex-postgres v0.6.13.

### cortex-manila v0.0.87

Includes updated charts cortex v0.3.7 and cortex-postgres v0.6.13.

### cortex-crds v0.0.87

Includes updated chart cortex v0.3.7.

### cortex-ironcore v0.0.87

Includes updated chart cortex v0.3.7.

### cortex-pods v0.0.87

Includes updated chart cortex v0.3.7.

### cortex-placement-shim v0.1.13

Includes updated chart cortex-shim v0.1.13.

## 2026-08-10 — [#1129](https://github.com/cobaltcore-dev/cortex/pull/1129)

### cortex v0.3.6 (sha-85d9d0cf)

New features:
- Implement in-flight reservations controller — adds a new controller that tracks reservations currently being fulfilled by monitoring VM creation state via Nova API, transitioning reservations through their lifecycle stages and cleaning up stale in-flight reservations ([#957](https://github.com/cobaltcore-dev/cortex/pull/957))
- Add KPI that tracks CR count per configured cluster — introduces the `MulticlusterObjectCountKPI` plugin which counts custom resource objects (e.g. Hypervisors, Reservations) per cluster and exposes them as Prometheus metrics for deployment monitoring ([#1054](https://github.com/cobaltcore-dev/cortex/pull/1054))
- Follow VM live migration in CR reservation reconciler — the committed resource reservation controller now detects when a VM has been live-migrated to a different host and updates the reservation's target host accordingly, preventing stale capacity accounting ([#1048](https://github.com/cobaltcore-dev/cortex/pull/1048))

Bug fixes:
- Subtract reservation CPU blocks when counting placeable slots — the capacity accounting now correctly deducts reserved CPU blocks from available capacity before calculating how many new instances can be placed, preventing over-commitment ([#1118](https://github.com/cobaltcore-dev/cortex/pull/1118))

Non-breaking changes:
- Skip non-candidate hypervisors in nova filters and weighers — filters and weighers now skip hypervisors that are not in the candidate set, improving performance and avoiding unnecessary processing ([#1117](https://github.com/cobaltcore-dev/cortex/pull/1117))
- Add dynamic labels to pipeline step event metrics — scheduling pipeline step monitors can now emit events with dynamic label key-value pairs, enabling richer per-step observability ([#1108](https://github.com/cobaltcore-dev/cortex/pull/1108))
- Update `go.xyrillian.de/gg` to v1.13.2 ([#1111](https://github.com/cobaltcore-dev/cortex/pull/1111), [#1122](https://github.com/cobaltcore-dev/cortex/pull/1122))
- Update `github.com/sapcc/go-bits` ([#1124](https://github.com/cobaltcore-dev/cortex/pull/1124))
- Update `kube-prometheus-stack` to v88.1.5 ([#1112](https://github.com/cobaltcore-dev/cortex/pull/1112), [#1119](https://github.com/cobaltcore-dev/cortex/pull/1119), [#1121](https://github.com/cobaltcore-dev/cortex/pull/1121))
- Update `debian:trixie-slim` Docker digest ([#1120](https://github.com/cobaltcore-dev/cortex/pull/1120))

### cortex-shim v0.1.12 (sha-85d9d0cf)

Includes updated image sha-85d9d0cf with dependency updates.

### cortex-postgres v0.6.12 (sha-85d9d0cf)

Includes updated base image (debian:trixie-slim digest update).

### cortex-nova v0.0.86

Includes updated chart cortex v0.3.6.

### cortex-cinder v0.0.86

Includes updated chart cortex v0.3.6.

### cortex-manila v0.0.86

Includes updated chart cortex v0.3.6.

### cortex-crds v0.0.86

Includes updated chart cortex v0.3.6.

### cortex-ironcore v0.0.86

Includes updated chart cortex v0.3.6.

### cortex-pods v0.0.86

Includes updated chart cortex v0.3.6.

### cortex-placement-shim v0.1.12

Includes updated chart cortex-shim v0.1.12.

## 2026-08-03 — [#1114](https://github.com/cobaltcore-dev/cortex/pull/1114)

### cortex v0.3.5 (sha-684e0b07)

Non-breaking changes:
- Support comma-separated and prefixed tenant ids in aggregate filter — the `filter_aggregate_metadata` filter now splits `filter_tenant_id` values on commas and matches any metadata key with the `filter_tenant_id` prefix (e.g. `filter_tenant_id1`, `filter_tenant_id2`), unioning all values into the allowed project set ([#1103](https://github.com/cobaltcore-dev/cortex/pull/1103))
- Return more information on 500 in external scheduler call — improves error reporting when external scheduler API calls fail with HTTP 500, now including the response body in the error message ([#1104](https://github.com/cobaltcore-dev/cortex/pull/1104))
- Send image type in failover requests — failover reservation scheduling now includes the image type in scheduling requests ([#1105](https://github.com/cobaltcore-dev/cortex/pull/1105))
- Add az to failover reservation CRD name — failover reservation names now include the availability zone for uniqueness ([#1106](https://github.com/cobaltcore-dev/cortex/pull/1106))
- Guard multicluster Create against cross-cluster name collisions — `Create` now performs a best-effort cross-cluster existence check before writing and returns a duplicate error instead of creating a colliding object. Adds a `cortex_multicluster_cross_cluster_name_conflicts_total` Prometheus counter and corresponding alerts ([#1097](https://github.com/cobaltcore-dev/cortex/pull/1097))
- Fix incorrect pipeline names and default interval in failover doc ([#1064](https://github.com/cobaltcore-dev/cortex/pull/1064))
- Update `github.com/sapcc/go-bits` ([#1101](https://github.com/cobaltcore-dev/cortex/pull/1101), [#1107](https://github.com/cobaltcore-dev/cortex/pull/1107))
- Update `github.com/mattn/go-sqlite3` to v1.14.49 ([#1102](https://github.com/cobaltcore-dev/cortex/pull/1102))
- Update `kube-prometheus-stack` to v87.21.0 ([#1096](https://github.com/cobaltcore-dev/cortex/pull/1096), [#1099](https://github.com/cobaltcore-dev/cortex/pull/1099))
- Update `actions/stale` to v11 ([#1100](https://github.com/cobaltcore-dev/cortex/pull/1100))

### cortex-shim v0.1.11 (sha-c325b29e)

Includes updated image sha-c325b29e with dependency updates.

### cortex-nova v0.0.85

Includes updated chart cortex v0.3.5.

### cortex-cinder v0.0.85

Includes updated chart cortex v0.3.5.

### cortex-manila v0.0.85

Includes updated chart cortex v0.3.5.

### cortex-crds v0.0.85

Includes updated chart cortex v0.3.5.

### cortex-ironcore v0.0.85

Includes updated chart cortex v0.3.5.

### cortex-pods v0.0.85

Includes updated chart cortex v0.3.5.

### cortex-placement-shim v0.1.11

Includes updated chart cortex-shim v0.1.11.

## 2026-07-27 — [#1093](https://github.com/cobaltcore-dev/cortex/pull/1093)

### cortex v0.3.4 (sha-4f44f3b7)

Bug fixes:
- Deep-copy capacity map to prevent informer cache corruption — the capacity filter assigned hypervisor Status.Capacity map references directly into a local working map, then mutated those maps during free-resource calculations. Since the maps are shared with the controller-runtime informer cache, each scheduling pass permanently decremented cached capacity values, progressively starving scheduling until all hosts appeared full ([#1065](https://github.com/cobaltcore-dev/cortex/pull/1065))
- Reset gauge metrics in reservation monitor to prevent stale values — adds `Reset()` calls on `numberOfReservations` and `reservedResources` GaugeVecs before repopulating in `Collect`, preventing stale label combinations from persisting when reservations are deleted or change status ([#1092](https://github.com/cobaltcore-dev/cortex/pull/1092))
- Stop committed resource controller reconcile storm — `setAccepted` unconditionally wrote a new AcceptedAt timestamp and a time-varying StatusSummary on every call, causing a non-empty status patch even when the CR was already accepted. Adds an early-return guard that skips the patch when Ready=True/Accepted is already set for the current generation ([#1089](https://github.com/cobaltcore-dev/cortex/pull/1089))

Non-breaking changes:
- Add History CRD documentation and multicluster guide link ([#1091](https://github.com/cobaltcore-dev/cortex/pull/1091))
- Update `github.com/prometheus/client_golang` to v1.24.1 ([#1090](https://github.com/cobaltcore-dev/cortex/pull/1090))
- Update `k8s.io/api`, `k8s.io/apimachinery`, `k8s.io/client-go` to v0.36.3 ([#1086](https://github.com/cobaltcore-dev/cortex/pull/1086))
- Update `github.com/sapcc/go-bits` ([#1085](https://github.com/cobaltcore-dev/cortex/pull/1085))
- Update `kube-prometheus-stack` to 87.19.2 ([#1090](https://github.com/cobaltcore-dev/cortex/pull/1090))

### cortex-shim v0.1.10 (sha-51c773d9)

Includes updated image sha-51c773d9 with dependency updates.

### cortex-nova v0.0.84

Includes updated chart cortex v0.3.4.

### cortex-cinder v0.0.84

Includes updated chart cortex v0.3.4.

### cortex-manila v0.0.84

Includes updated chart cortex v0.3.4.

### cortex-crds v0.0.84

Includes updated chart cortex v0.3.4.

### cortex-ironcore v0.0.84

Includes updated chart cortex v0.3.4.

### cortex-pods v0.0.84

Includes updated chart cortex v0.3.4.

### cortex-placement-shim v0.1.10

Includes updated chart cortex-shim v0.1.10.

## 2026-07-23 — [#1080](https://github.com/cobaltcore-dev/cortex/pull/1080)

### cortex v0.3.3 (sha-4eba8400)

Non-breaking changes:
- Skip image property filtering for internal scheduling intents — the FilterImageProperties Nova scheduling filter now skips image-property-based filtering for Cortex-internal intents (reserve_for_failover, reuse_failover_reservation, reserve_for_committed_resource, capacity_probe) which schedule based on flavor metadata independent of the image ([#1078](https://github.com/cobaltcore-dev/cortex/pull/1078))
- Bump `google.golang.org/grpc` from 1.82.0 to 1.82.1 — security patch addressing HTTP/2 flood protection and xds/rbac fixes ([#1079](https://github.com/cobaltcore-dev/cortex/pull/1079))

### cortex-shim v0.1.9 (sha-378ee2f5)

Includes updated image sha-378ee2f5.

### cortex-postgres v0.6.11 (sha-e06153f8)

Includes updated image sha-e06153f8.

### cortex-nova v0.0.83

Includes updated charts cortex v0.3.3, cortex-postgres v0.6.11.

### cortex-cinder v0.0.83

Includes updated charts cortex v0.3.3, cortex-postgres v0.6.11.

### cortex-manila v0.0.83

Includes updated charts cortex v0.3.3, cortex-postgres v0.6.11.

### cortex-crds v0.0.83

Includes updated chart cortex v0.3.3.

### cortex-ironcore v0.0.83

Includes updated chart cortex v0.3.3.

### cortex-pods v0.0.83

Includes updated chart cortex v0.3.3.

### cortex-placement-shim v0.1.9

Includes updated chart cortex-shim v0.1.9.

## 2026-07-22 — [#1068](https://github.com/cobaltcore-dev/cortex/pull/1068)

### cortex v0.3.2 (sha-378ee2f5)

Non-breaking changes:
- Filter KVM hypervisors for non-KVM images — adds a new Nova scheduler filter that removes KVM hypervisors from scheduling candidates when the image declares a non-KVM hypervisor type ([#1067](https://github.com/cobaltcore-dev/cortex/pull/1067))
- Improve FlavorGroupCapacity CRD observability with better metrics and status reporting ([#942](https://github.com/cobaltcore-dev/cortex/pull/942))
- Protect pipeline maps with RWMutex to prevent concurrent map read/write data race ([#1066](https://github.com/cobaltcore-dev/cortex/pull/1066))
- Fix broken relative links in quickstart and develop docs ([#1063](https://github.com/cobaltcore-dev/cortex/pull/1063))
- Update `actions/setup-go` to v7 ([#1049](https://github.com/cobaltcore-dev/cortex/pull/1049))
- Update `actions/setup-python` to v7 ([#1062](https://github.com/cobaltcore-dev/cortex/pull/1062))
- Update `github.com/sapcc/go-bits` ([#1059](https://github.com/cobaltcore-dev/cortex/pull/1059), [#1071](https://github.com/cobaltcore-dev/cortex/pull/1071), [#1074](https://github.com/cobaltcore-dev/cortex/pull/1074))
- Update external dependencies: `actions/checkout` v7.0.1, `go-logr/logr` v1.4.4, `prometheus/client_golang` v1.24.0 ([#1072](https://github.com/cobaltcore-dev/cortex/pull/1072))

### cortex-shim v0.1.8 (sha-378ee2f5)

Includes updated image sha-378ee2f5.

### cortex-postgres v0.6.10 (sha-e06153f8)

Includes updated image sha-e06153f8.

### cortex-nova v0.0.82

Includes updated charts cortex v0.3.2, cortex-postgres v0.6.10.

- Add alert for missing hypervisor properties and KVM pipeline registration ([#1067](https://github.com/cobaltcore-dev/cortex/pull/1067))
- Update `kube-prometheus-stack` to v87.19.0 ([#1061](https://github.com/cobaltcore-dev/cortex/pull/1061), [#1075](https://github.com/cobaltcore-dev/cortex/pull/1075))

### cortex-cinder v0.0.82

Includes updated charts cortex v0.3.2, cortex-postgres v0.6.10.

### cortex-manila v0.0.82

Includes updated charts cortex v0.3.2, cortex-postgres v0.6.10.

### cortex-crds v0.0.82

Includes updated chart cortex v0.3.2.

### cortex-ironcore v0.0.82

Includes updated chart cortex v0.3.2.

### cortex-pods v0.0.82

Includes updated chart cortex v0.3.2.

### cortex-placement-shim v0.1.8

Includes updated chart cortex-shim v0.1.8.

## 2026-07-16 — [#1051](https://github.com/cobaltcore-dev/cortex/pull/1051)

### cortex v0.3.1 (sha-fc47858e)

Non-breaking changes:
- Add configurable HTTP User-Agent for service identity in SSO/HTTP client layer ([#1045](https://github.com/cobaltcore-dev/cortex/pull/1045))
- Enhance multicluster client 'no cluster matched' error log messages with richer diagnostic context ([#1043](https://github.com/cobaltcore-dev/cortex/pull/1043))
- Account for CPU & memory as a binding constraint in slot counting ([#1044](https://github.com/cobaltcore-dev/cortex/pull/1044))
- Persist pipeline results before history upsert to prevent data loss on error ([#1047](https://github.com/cobaltcore-dev/cortex/pull/1047))
- Fix broken CI workflows with large GitHub runner configuration ([#1050](https://github.com/cobaltcore-dev/cortex/pull/1050))
- Add missing `SkipCommittedResourceTracking` to Options table and failover docs ([#1034](https://github.com/cobaltcore-dev/cortex/pull/1034))
- Update external dependencies ([#1040](https://github.com/cobaltcore-dev/cortex/pull/1040), [#1032](https://github.com/cobaltcore-dev/cortex/pull/1032))

### cortex-shim v0.1.7 (sha-7e36a65c)

Includes updated image sha-7e36a65c.

### cortex-postgres v0.6.9 (sha-e06153f8)

Non-breaking changes:
- Rebuild image to resolve CVEs ([#1033](https://github.com/cobaltcore-dev/cortex/pull/1033))

### cortex-nova v0.0.81

Includes updated charts cortex v0.3.1, cortex-postgres v0.6.9.

### cortex-cinder v0.0.81

Includes updated charts cortex v0.3.1, cortex-postgres v0.6.9.

### cortex-manila v0.0.81

Includes updated charts cortex v0.3.1, cortex-postgres v0.6.9.

### cortex-crds v0.0.81

Includes updated chart cortex v0.3.1.

### cortex-ironcore v0.0.81

Includes updated chart cortex v0.3.1.

### cortex-pods v0.0.81

Includes updated chart cortex v0.3.1.

### cortex-placement-shim v0.1.7

Includes updated chart cortex-shim v0.1.7.

## 2026-07-13 — [#1036](https://github.com/cobaltcore-dev/cortex/pull/1036)

### cortex v0.3.0 (sha-ee9cd485)

Breaking changes:
- `NumberOfObjects` field in `DatasourceStatus` changed from `int64` to `*int64` so `omitempty` no longer strips zero values ([#1024](https://github.com/cobaltcore-dev/cortex/pull/1024))

Non-breaking changes:
- Migrate CR and failover calls to options-based pipeline selection — eliminates dedicated CR and failover pipelines by encoding behavioral differences as call-time scheduling options ([#950](https://github.com/cobaltcore-dev/cortex/pull/950))
- Convert capacity controller from timer-based to controller-runtime reconciler with reactive watches and coalesced reconcile keys ([#1025](https://github.com/cobaltcore-dev/cortex/pull/1025))
- Split quota enforcement `accept_skipped` decision into sub-buckets for granular observability ([#1022](https://github.com/cobaltcore-dev/cortex/pull/1022))
- Fix alert wording: 'LackingBehind' → 'LaggingBehind' ([#1031](https://github.com/cobaltcore-dev/cortex/pull/1031))
- Increase datasource lagging behind alert time frame to 30 min ([#1035](https://github.com/cobaltcore-dev/cortex/pull/1035))
- Add logger context for remote cluster communication ([#1023](https://github.com/cobaltcore-dev/cortex/pull/1023))
- Update `golang.org/x/sync` v0.21.0→v0.22.0, `golang.org/x/term` v0.44.0→v0.45.0 ([#1026](https://github.com/cobaltcore-dev/cortex/pull/1026))
- Update `ironcore` v0.4.2→v0.4.3 ([#1029](https://github.com/cobaltcore-dev/cortex/pull/1029))
- Update `github.com/sapcc/go-bits` ([#1030](https://github.com/cobaltcore-dev/cortex/pull/1030))

### cortex-shim v0.1.6 (sha-ee9cd485)

Includes updated image sha-ee9cd485.

### cortex-nova v0.0.80

Includes updated charts cortex v0.3.0, cortex-postgres v0.6.8.

- Scope `SyncObjectsDroppedToZero` alert to only fire when previously non-zero ([#1024](https://github.com/cobaltcore-dev/cortex/pull/1024))
- Add `capacityMinReconcileInterval` config key for capacity controller ([#1025](https://github.com/cobaltcore-dev/cortex/pull/1025))

### cortex-cinder v0.0.80

Includes updated charts cortex v0.3.0, cortex-postgres v0.6.8.

- Scope `SyncObjectsDroppedToZero` alert to only fire when previously non-zero ([#1024](https://github.com/cobaltcore-dev/cortex/pull/1024))

### cortex-manila v0.0.80

Includes updated charts cortex v0.3.0, cortex-postgres v0.6.8.

- Scope `SyncObjectsDroppedToZero` alert to only fire when previously non-zero ([#1024](https://github.com/cobaltcore-dev/cortex/pull/1024))

### cortex-crds v0.0.80

Includes updated chart cortex v0.3.0.

### cortex-ironcore v0.0.80

Includes updated chart cortex v0.3.0.

### cortex-pods v0.0.80

Includes updated chart cortex v0.3.0.

### cortex-placement-shim v0.1.6

Includes updated chart cortex-shim v0.1.6.

## 2026-07-06 — [#1009](https://github.com/cobaltcore-dev/cortex/pull/1009)

### cortex v0.2.2 (sha-8d888397)

Breaking changes:
- Remove Nova image datasource — the `images` NovaDatasourceType is no longer available ([#1006](https://github.com/cobaltcore-dev/cortex/pull/1006))

Non-breaking changes:
- Fix stale RunningInstances/RunningResources fields that never zero out when all VMs in a flavor group are removed ([#1017](https://github.com/cobaltcore-dev/cortex/pull/1017))
- Include host information in error logs when multicluster connection fails ([#997](https://github.com/cobaltcore-dev/cortex/pull/997))
- Fix Perses config for local development ([#1007](https://github.com/cobaltcore-dev/cortex/pull/1007))
- Update `github.com/sapcc/go-bits` ([#1005](https://github.com/cobaltcore-dev/cortex/pull/1005), [#1013](https://github.com/cobaltcore-dev/cortex/pull/1013))
- Update kube-prometheus-stack Docker tag to v87.6.0 ([#998](https://github.com/cobaltcore-dev/cortex/pull/998), [#1014](https://github.com/cobaltcore-dev/cortex/pull/1014))

### cortex-shim v0.1.5 (sha-c8295850)

Includes updated image sha-c8295850.

### cortex-nova v0.0.79

Includes updated charts cortex v0.2.2, cortex-postgres v0.6.8.

### cortex-cinder v0.0.79

Includes updated charts cortex v0.2.2, cortex-postgres v0.6.8.

### cortex-manila v0.0.79

Includes updated charts cortex v0.2.2, cortex-postgres v0.6.8.

### cortex-crds v0.0.79

Includes updated chart cortex v0.2.2.

### cortex-ironcore v0.0.79

Includes updated chart cortex v0.2.2.

### cortex-pods v0.0.79

Includes updated chart cortex v0.2.2.

### cortex-placement-shim v0.1.5

Includes updated chart cortex-shim v0.1.5.

## 2026-07-01 — [#1001](https://github.com/cobaltcore-dev/cortex/pull/1001)

### cortex v0.2.1 (sha-44b8aab7)

Non-breaking changes:
- Include PAYG slots in MaxSlots guard — the reservation manager now counts existing + PAYG-created slots before allocating blind-scheduler slots, preventing total slot counts from exceeding `MaxSlotsPerCommitment` ([#987](https://github.com/cobaltcore-dev/cortex/pull/987))
- Use public Limes endpoint in knowledge datasource — fixes HTTP 400 errors after Limes enforced domain name matching on `Host` headers ([#999](https://github.com/cobaltcore-dev/cortex/pull/999))

### cortex-shim v0.1.4 (sha-44b8aab7)

Includes updated image sha-44b8aab7.

### cortex-nova v0.0.78

Includes updated charts cortex v0.2.1, cortex-postgres v0.6.7.

### cortex-cinder v0.0.78

Includes updated charts cortex v0.2.1, cortex-postgres v0.6.7.

### cortex-manila v0.0.78

Includes updated charts cortex v0.2.1, cortex-postgres v0.6.7.

### cortex-crds v0.0.78

Includes updated chart cortex v0.2.1.

### cortex-ironcore v0.0.78

Includes updated chart cortex v0.2.1.

### cortex-pods v0.0.78

Includes updated chart cortex v0.2.1.

### cortex-placement-shim v0.1.4

Includes updated chart cortex-shim v0.1.4.

## 2026-06-29 — [#990](https://github.com/cobaltcore-dev/cortex/pull/990)

### cortex v0.2.0 (sha-124ec226)

Breaking changes:
- FlavorGroupCapacity CRD status: removed `TotalInstances` field and replaced with `RunningInstances`, `RunningResources`, `FreeCapacity`, `ExclusivelyFreeCapacity`, `ExclusivelyFreeSlots`, `CommittedCapacityBytes`, and `SmallestFlavorName` ([#983](https://github.com/cobaltcore-dev/cortex/pull/983))
- Committed resource capacity metric renamed from `cortex_committed_resource_reported_capacity_gib` to `cortex_committed_resource_reported_capacity` with added `unit_size` label ([#983](https://github.com/cobaltcore-dev/cortex/pull/983))

Non-breaking changes:
- VM usage and fair capacity split for overlapping flavor groups — capacity is now split fairly across flavor groups sharing the same hypervisors via a deterministic round-robin algorithm ([#983](https://github.com/cobaltcore-dev/cortex/pull/983))
- Allow KVM-enabled deployments to opt out of critical-severity alerting via `kvm.criticalAlerts` value ([#988](https://github.com/cobaltcore-dev/cortex/pull/988))
- Update External dependencies ([#977](https://github.com/cobaltcore-dev/cortex/pull/977), [#982](https://github.com/cobaltcore-dev/cortex/pull/982))
- Update `github.com/sapcc` ([#960](https://github.com/cobaltcore-dev/cortex/pull/960), [#976](https://github.com/cobaltcore-dev/cortex/pull/976))
- Update `github.com/sapcc/go-bits` ([#984](https://github.com/cobaltcore-dev/cortex/pull/984))
- Bump `github.com/opencontainers/runc` from 1.3.3 to 1.3.6 ([#973](https://github.com/cobaltcore-dev/cortex/pull/973))
- Update kube-prometheus-stack Docker tag to v87 ([#965](https://github.com/cobaltcore-dev/cortex/pull/965))
- Update postgres Dockerfile base image ([#978](https://github.com/cobaltcore-dev/cortex/pull/978), [#979](https://github.com/cobaltcore-dev/cortex/pull/979))
- Update actions/checkout action to v7 ([#961](https://github.com/cobaltcore-dev/cortex/pull/961))

### cortex-nova v0.0.77

Includes updated chart cortex v0.2.0.

- Add `kvm.criticalAlerts` config key to opt out of critical-severity alerting for KVM regions ([#988](https://github.com/cobaltcore-dev/cortex/pull/988))

### cortex-crds v0.0.77

Includes updated chart cortex v0.2.0.

### cortex-cinder v0.0.77

Includes updated chart cortex v0.2.0.

### cortex-pods v0.0.77

Includes updated chart cortex v0.2.0.

### cortex-ironcore v0.0.77

Includes updated chart cortex v0.2.0.

### cortex-manila v0.0.77

Includes updated chart cortex v0.2.0.

### General

- Update hypervisor CRD for local development ([#980](https://github.com/cobaltcore-dev/cortex/pull/980))
- Document InFlightReservation, domain hints, and CRS metrics ([#963](https://github.com/cobaltcore-dev/cortex/pull/963))
- Fix stale file paths, grace period behavior, and dead cross-reference in docs ([#962](https://github.com/cobaltcore-dev/cortex/pull/962))

## 2026-06-23 — [#966](https://github.com/cobaltcore-dev/cortex/pull/966)

### cortex v0.1.2 (sha-6daa5050)

Non-breaking changes:
- Pre-allocate PAYG VMs into CR reservation slots on CR creation/modification ([#951](https://github.com/cobaltcore-dev/cortex/pull/951))
- Keep failover allocation if VM missing from postgres but present on hypervisor ([#909](https://github.com/cobaltcore-dev/cortex/pull/909))
- All datasources are synced on restart ([#956](https://github.com/cobaltcore-dev/cortex/pull/956))
- Honor domain restrictions for CR reservation scheduling ([#955](https://github.com/cobaltcore-dev/cortex/pull/955))
- Create InFlightReservation as part of Reservation CRD ([#954](https://github.com/cobaltcore-dev/cortex/pull/954))
- Move committed resource status summary business logic to internal ([#953](https://github.com/cobaltcore-dev/cortex/pull/953))
- Bypass grace period for confirmed VM departure ([#925](https://github.com/cobaltcore-dev/cortex/pull/925))
- Track VM placements in reservations and classify no-host-found ([#847](https://github.com/cobaltcore-dev/cortex/pull/847))
- Refactor reservations: move VMSource to shared package, unify VM data layer ([#930](https://github.com/cobaltcore-dev/cortex/pull/930))
- Add suffix gX to postgresql ([#939](https://github.com/cobaltcore-dev/cortex/pull/939))
- Update External dependencies to v1.9.1 ([#952](https://github.com/cobaltcore-dev/cortex/pull/952)), v1.14.46 ([#959](https://github.com/cobaltcore-dev/cortex/pull/959))
- Update `github.com/sapcc` ([#938](https://github.com/cobaltcore-dev/cortex/pull/938))

### cortex-nova v0.0.76

Includes updated chart cortex v0.1.2.

- Add `keystoneSecretRef` and `ssoSecretRef` config keys for domain resolution in committed resource reservation scheduling ([#955](https://github.com/cobaltcore-dev/cortex/pull/955))

### cortex-crds v0.0.76

Includes updated chart cortex v0.1.2.

### cortex-cinder v0.0.76

Includes updated chart cortex v0.1.2.

### cortex-pods v0.0.76

Includes updated chart cortex v0.1.2.

### cortex-ironcore v0.0.76

Includes updated chart cortex v0.1.2.

### cortex-manila v0.0.76

Includes updated chart cortex v0.1.2.

## 2026-06-08 — [#919](https://github.com/cobaltcore-dev/cortex/pull/919)

### cortex v0.1.0 (sha-a0373875)

Breaking changes:
- `Client.AddRemote()` signature changed — added `insecureSkipTLSVerify bool` parameter between `caCert` and `labels`. Any external caller of `pkg/multicluster.Client.AddRemote` must update their call site. ([#911](https://github.com/cobaltcore-dev/cortex/pull/911))

Non-breaking changes:
- Cleanup candidate reservations when confirming VM ([#871](https://github.com/cobaltcore-dev/cortex/pull/871))
- Add `InsecureSkipTLSVerify` option to multicluster `RemoteConfig` ([#911](https://github.com/cobaltcore-dev/cortex/pull/911))
- Add KVM HANA stacking KPI ([#905](https://github.com/cobaltcore-dev/cortex/pull/905))
- Preserve input weight ordering when no weighers are configured ([#918](https://github.com/cobaltcore-dev/cortex/pull/918))
- Make nova alerts region- and value-aware ([#902](https://github.com/cobaltcore-dev/cortex/pull/902))
- Update cpu steal time query ([#904](https://github.com/cobaltcore-dev/cortex/pull/904))
- Bump datasource parallel reconciles to 3 to reduce queue lag ([#907](https://github.com/cobaltcore-dev/cortex/pull/907))
- Move `prometheusDatasourceControllerParallelReconciles` value from secrets to bundle ([#912](https://github.com/cobaltcore-dev/cortex/pull/912))
- Update `github.com/sapcc/go-bits` ([#903](https://github.com/cobaltcore-dev/cortex/pull/903), [#913](https://github.com/cobaltcore-dev/cortex/pull/913), [#915](https://github.com/cobaltcore-dev/cortex/pull/915))
- Update External dependencies ([#908](https://github.com/cobaltcore-dev/cortex/pull/908), [#910](https://github.com/cobaltcore-dev/cortex/pull/910), [#914](https://github.com/cobaltcore-dev/cortex/pull/914))
- Update kube-prometheus-stack Docker tag to v86 ([#895](https://github.com/cobaltcore-dev/cortex/pull/895))

### cortex-crds v0.0.74

Includes updated chart cortex v0.1.0.

### cortex-nova v0.0.74

Includes updated chart cortex v0.1.0.

### cortex-cinder v0.0.74

Includes updated chart cortex v0.1.0.

### cortex-pods v0.0.74

Includes updated chart cortex v0.1.0.

### cortex-ironcore v0.0.74

Includes updated chart cortex v0.1.0.

### cortex-manila v0.0.74

Includes updated chart cortex v0.1.0.

## 2026-06-01 — [#901](https://github.com/cobaltcore-dev/cortex/pull/901)

### cortex v0.0.60 (sha-12c6f24d)

Non-breaking changes:
- Fix quota filter to use Knowledge CRD flavor groups for Limes summary RAM conversion ([#898](https://github.com/cobaltcore-dev/cortex/pull/898))
- Refactor reservations: extract shared `ResourcesToBlock` to replace duplicated reservation blocking logic ([#896](https://github.com/cobaltcore-dev/cortex/pull/896))
- Update `github.com/sapcc/go-bits` ([#894](https://github.com/cobaltcore-dev/cortex/pull/894), [#897](https://github.com/cobaltcore-dev/cortex/pull/897), [#899](https://github.com/cobaltcore-dev/cortex/pull/899))
- Update `github.com/cobaltcore-dev/openstack-hypervisor-operator` to v1.2.3 ([#900](https://github.com/cobaltcore-dev/cortex/pull/900))

### cortex-nova v0.0.73 (sha-12c6f24d)

Includes updated chart cortex v0.0.60.

## 2026-05-27 — [#893](https://github.com/cobaltcore-dev/cortex/pull/893)

### cortex v0.0.59 (sha-6bc914a6)

Non-breaking changes:
- Probe `os_type` for KVM servers during server sync ([#886](https://github.com/cobaltcore-dev/cortex/pull/886))
- Fix: subtract VM allocations when counting placeable slots ([#891](https://github.com/cobaltcore-dev/cortex/pull/891))
- Fix: kvm-report-capacity to ignore VM allocations ([#885](https://github.com/cobaltcore-dev/cortex/pull/885))
- Add CR safeguards, throttle CRD creation, adding limit ([#884](https://github.com/cobaltcore-dev/cortex/pull/884))
- Fix postgres: rebuild image to resolve CVEs ([#888](https://github.com/cobaltcore-dev/cortex/pull/888))
- Update `github.com/sapcc/go-bits` ([#889](https://github.com/cobaltcore-dev/cortex/pull/889))
- Update `peter-evans/create-pull-request` action to v8 ([#890](https://github.com/cobaltcore-dev/cortex/pull/890))

### cortex-postgres v0.6.4 (sha-8cc792c5)

Non-breaking changes:
- Rebuild image to resolve CVEs ([#888](https://github.com/cobaltcore-dev/cortex/pull/888))

### cortex-nova v0.0.72 (sha-6bc914a6)

Includes updated charts cortex v0.0.59 and cortex-postgres v0.6.4.

## 2026-05-22 — [#883](https://github.com/cobaltcore-dev/cortex/pull/883)

### cortex v0.0.58 (sha-97506e29)

Non-breaking changes:
- Fix: pipeline validating webhook prevented updates ([#882](https://github.com/cobaltcore-dev/cortex/pull/882))
- Fix: use pipelines for CR scheduling requests that don't write history ([#881](https://github.com/cobaltcore-dev/cortex/pull/881))
- Fix: capacity filter considers also reservations that are placed but waiting for 2nd reconcile cycle for status update ([#880](https://github.com/cobaltcore-dev/cortex/pull/880))
- Add shadow mode and decision metric to quota filter ([#876](https://github.com/cobaltcore-dev/cortex/pull/876))

### cortex-nova v0.0.71 (sha-97506e29)

Includes updated charts cortex v0.0.58 and cortex-postgres v0.6.3.

## 2026-05-22 — [#877](https://github.com/cobaltcore-dev/cortex/pull/877)

### cortex v0.0.57 (sha-110712de)

Non-breaking changes:
- Fix: CR alerts fixed ([#870](https://github.com/cobaltcore-dev/cortex/pull/870))
- Enrich CommittedResource kubectl wide view with status summary ([#868](https://github.com/cobaltcore-dev/cortex/pull/868))
- Fix: update for flavors with memory amount without vram ([#869](https://github.com/cobaltcore-dev/cortex/pull/869))
- Add `kvm_committed_resource_reservation` weigher ([#854](https://github.com/cobaltcore-dev/cortex/pull/854))
- Fix(scheduling): skip weigher validation when no hosts to weigh ([#865](https://github.com/cobaltcore-dev/cortex/pull/865))
- Add greq logger context and cycle status log to capacity controller ([#864](https://github.com/cobaltcore-dev/cortex/pull/864))
- Fix: update KVM host OS version retrieval to use status field ([#872](https://github.com/cobaltcore-dev/cortex/pull/872))
- Update `github.com/sapcc/go-bits` ([#878](https://github.com/cobaltcore-dev/cortex/pull/878))

### cortex-postgres v0.6.2 (sha-b012ae82)

Non-breaking changes:
- Bump to PostgreSQL 18.4 and apply base image security upgrades ([#863](https://github.com/cobaltcore-dev/cortex/pull/863))

### cortex-nova v0.0.70 (sha-110712de)

Includes updated charts cortex v0.0.57 and cortex-postgres v0.6.2.

## 2026-05-20 — [#866](https://github.com/cobaltcore-dev/cortex/pull/866)

### cortex v0.0.56 (sha-83b608ea)

Non-breaking changes:
- Simplify dry run logic for committed resources ([#862](https://github.com/cobaltcore-dev/cortex/pull/862))

### cortex-nova v0.0.69 (sha-83b608ea)

Includes updated chart cortex v0.0.56.

## 2026-05-18 — [#861](https://github.com/cobaltcore-dev/cortex/pull/861)

### cortex v0.0.55 (sha-3ec99921)

Non-breaking changes:
- Quota: improve status completeness and observability ([#858](https://github.com/cobaltcore-dev/cortex/pull/858))
- Fix: CR syncer uses units correctly ([#859](https://github.com/cobaltcore-dev/cortex/pull/859))
- Make RAM unit per flavor group operator-configurable ([#860](https://github.com/cobaltcore-dev/cortex/pull/860))

### cortex-nova v0.0.68 (sha-3ec99921)

Includes updated chart cortex v0.0.55.

## 2026-05-18 — [#857](https://github.com/cobaltcore-dev/cortex/pull/857)

### cortex v0.0.54 (sha-3981e731)

Non-breaking changes:
- Add quota enforcement filter ([#855](https://github.com/cobaltcore-dev/cortex/pull/855))
- Quota endpoint handles AZ without lighthouse cluster ([#856](https://github.com/cobaltcore-dev/cortex/pull/856))
- Update external dependencies ([#852](https://github.com/cobaltcore-dev/cortex/pull/852))
- Update `github.com/sapcc/go-bits` ([#851](https://github.com/cobaltcore-dev/cortex/pull/851))

### cortex-nova v0.0.67 (sha-3981e731)

Includes updated chart cortex v0.0.54.

## 2026-05-18 — [#850](https://github.com/cobaltcore-dev/cortex/pull/850)

### cortex v0.0.53 (sha-aa518eb5)

Non-breaking changes:
- LIQUID info: set `QuotaUpdateNeedsProjectMetadata` to true ([#849](https://github.com/cobaltcore-dev/cortex/pull/849))

### General

Non-breaking changes:
- Remove non-docker tests from CI ([#834](https://github.com/cobaltcore-dev/cortex/pull/834))

### cortex-nova v0.0.66 (sha-aa518eb5)

Includes updated chart cortex v0.0.53.

## 2026-05-13 — [#848](https://github.com/cobaltcore-dev/cortex/pull/848)

### cortex v0.0.52 (sha-8dd7100b)

Non-breaking changes:
- Fix: tolerate unreachable remote clusters during field index setup ([#844](https://github.com/cobaltcore-dev/cortex/pull/844))
- Fix: CR API responses matching Limes validations ([#843](https://github.com/cobaltcore-dev/cortex/pull/843))
- Fix: start API server only after cache sync to prevent startup race ([#836](https://github.com/cobaltcore-dev/cortex/pull/836))
- Add Prometheus metrics and alerting for the committed resource ([#840](https://github.com/cobaltcore-dev/cortex/pull/840))

### cortex-nova v0.0.65 (sha-8dd7100b)

Includes updated chart cortex v0.0.52.

## 2026-05-12 — [#845](https://github.com/cobaltcore-dev/cortex/pull/845)

### cortex v0.0.51 (sha-98597910)

Non-breaking changes:
- Fix: CR API responses matching Limes validations ([#843](https://github.com/cobaltcore-dev/cortex/pull/843))
- Fix: start API server only after cache sync to prevent startup race ([#836](https://github.com/cobaltcore-dev/cortex/pull/836))
- Add Prometheus metrics and alerting for the committed resource ([#840](https://github.com/cobaltcore-dev/cortex/pull/840))

### cortex-nova v0.0.64 (sha-98597910)

Includes updated chart cortex v0.0.51.

## 2026-05-12 — [#842](https://github.com/cobaltcore-dev/cortex/pull/842)

### cortex v0.0.50 (sha-c8663afb)

Non-breaking changes:
- Fix(CR): align the RAM resource unit exposed to Limes for CR/quota based on fixed/varying ram/core ratio ([#841](https://github.com/cobaltcore-dev/cortex/pull/841))

### cortex-nova v0.0.63 (sha-c8663afb)

Includes updated chart cortex v0.0.50.

## 2026-05-11 — [#839](https://github.com/cobaltcore-dev/cortex/pull/839)

### cortex v0.0.49 (sha-b570ae10)

Non-breaking changes:
- Track instance count (VM count) per project/AZ in quota ([#837](https://github.com/cobaltcore-dev/cortex/pull/837))
- Fix: LIQUID API info and capacity endpoint bugs ([#838](https://github.com/cobaltcore-dev/cortex/pull/838))
- Register ProjectQuota multicluster router in main ([#831](https://github.com/cobaltcore-dev/cortex/pull/831))

### cortex-nova v0.0.62 (sha-b570ae10)

Includes updated chart cortex v0.0.49.

## 2026-05-11 — [#830](https://github.com/cobaltcore-dev/cortex/pull/830)

### cortex v0.0.48 (sha-86af7a6e)

Non-breaking changes:
- Add CPU core committed resources — cores commitments use arithmetic headroom checks against `FlavorGroupCapacity.Status.TotalCapacity` instead of creating Reservation CRDs ([#826](https://github.com/cobaltcore-dev/cortex/pull/826))
- Split `ProjectQuota` CRD into per-AZ CRDs (one CRD per project+AZ), add `AvailabilityZone` field to spec, and flatten status fields to per-AZ `map[string]int64` ([#827](https://github.com/cobaltcore-dev/cortex/pull/827))
- Add `ProjectQuotaResourceRouter` for multicluster routing of `ProjectQuota` CRDs by availability zone ([#827](https://github.com/cobaltcore-dev/cortex/pull/827))
- Add `FlavorGroupCapacityResourceRouter` for multicluster routing of `FlavorGroupCapacity` CRDs by availability zone ([#824](https://github.com/cobaltcore-dev/cortex/pull/824))
- Register `FlavorGroupCapacity` router in manager's multicluster client ([#828](https://github.com/cobaltcore-dev/cortex/pull/828))
- Add `TotalCapacity` field to `FlavorGroupCapacityStatus` for tracking total capacity of eligible hosts in an empty-datacenter scenario ([#826](https://github.com/cobaltcore-dev/cortex/pull/826))
- Report capacity per resource type (RAM, cores, instances) in `report-capacity` endpoint instead of flat slot count ([#826](https://github.com/cobaltcore-dev/cortex/pull/826))
- Switch LIQUID API commitment unit from multiples of the smallest flavor's RAM to a fixed 1 GiB per unit ([#822](https://github.com/cobaltcore-dev/cortex/pull/822))
- Rename resource types in project capacity metrics: `vcpu` → `cpu`, `memory` → `ram` to align with host capacity metrics ([#823](https://github.com/cobaltcore-dev/cortex/pull/823))
- Rename metrics for unused VMware commitments to clarify they represent the unused portion, not total ([#820](https://github.com/cobaltcore-dev/cortex/pull/820))
- Disable weighers in `vmware-hana-bin-packing` pipeline (filters-only mode) ([#816](https://github.com/cobaltcore-dev/cortex/pull/816))
- Fix concurrency issue in CommittedResource CRD updates ([#825](https://github.com/cobaltcore-dev/cortex/pull/825))
- Update `go.xyrillian.de/gg` v1.7.0 (renamed from `github.com/majewsky/gg`), `sapcc/go-api-declarations` v1.22.0, `sapcc/go-bits`, `openstack-hypervisor-operator` v1.2.2 ([#817](https://github.com/cobaltcore-dev/cortex/pull/817), [#818](https://github.com/cobaltcore-dev/cortex/pull/818))
- Update `controller-gen` to v0.21.0 (CRD annotation bump)
- Update `actions/create-github-app-token` to v3 ([#819](https://github.com/cobaltcore-dev/cortex/pull/819))
- Use beefy runner for CodeQL workflow

### cortex-nova v0.0.61 (sha-86af7a6e)

Includes updated chart cortex v0.0.48.

Non-breaking changes:
- Remove all weighers from `vmware-hana-bin-packing` pipeline template ([#816](https://github.com/cobaltcore-dev/cortex/pull/816))

## 2026-05-07 — [#814](https://github.com/cobaltcore-dev/cortex/pull/814)

### cortex v0.0.47 (sha-b8cecd0c)

Non-breaking changes:
- Add `ProjectQuota` CRD with per-resource, per-AZ quota breakdown and PAYG (pay-as-you-go) calculation support ([#796](https://github.com/cobaltcore-dev/cortex/pull/796))
- Add `FlavorGroupCapacity` CRD and background capacity controller that pre-computes per-flavor VM slot capacity for each (flavor group × AZ) pair on a configurable interval ([#728](https://github.com/cobaltcore-dev/cortex/pull/728))
- Report capacity from `FlavorGroupCapacity` CRDs in `POST /commitments/v1/report-capacity` — replaces placeholder zeros with real values; stale CRDs report last-known capacity
- Move CommittedResource usage computation from the API handler into a dedicated reconciler that persists results in CRD status, making usage data available to both the LIQUID API and quota controller ([#800](https://github.com/cobaltcore-dev/cortex/pull/800))
- Add KVM OS version as a label to KVM host capacity metrics ([#810](https://github.com/cobaltcore-dev/cortex/pull/810))
- Add KVM project usage metrics (running VMs and resource usage per project/flavor) ([#803](https://github.com/cobaltcore-dev/cortex/pull/803))
- Add `domain_id` and name to vmware project capacity metrics ([#802](https://github.com/cobaltcore-dev/cortex/pull/802))
- Include `domain_id` in vmware project commitment KPI ([#806](https://github.com/cobaltcore-dev/cortex/pull/806))
- Add weighing explainer for scheduling decisions, surfacing per-host scoring rationale ([#808](https://github.com/cobaltcore-dev/cortex/pull/808))
- Move KVM host capacity metric into infrastructure plugins package ([#809](https://github.com/cobaltcore-dev/cortex/pull/809))
- Remove deprecated per-compute infrastructure KPIs (`flavor_running_vms`, `host_running_vms`, `resource_capacity_kvm`) ([#807](https://github.com/cobaltcore-dev/cortex/pull/807))
- Rename hypervisor `ClusterRoleBinding` objects to avoid `roleRef` conflicts on redeploy ([#804](https://github.com/cobaltcore-dev/cortex/pull/804))
- Move bundle-specific RBAC templates from the library chart into individual bundle charts (`cortex-ironcore`, `cortex-pods`) ([#797](https://github.com/cobaltcore-dev/cortex/pull/797))
- Move webhook templates from library chart back into `cortex-nova` bundle (reverts earlier move) ([#805](https://github.com/cobaltcore-dev/cortex/pull/805))
- Fix: add `identity-domains` as a KPI dependency
- Fix: remove `ignoreAllocations` from kvm-report-capacity pipeline to unblock deployment against older admission webhook ([#812](https://github.com/cobaltcore-dev/cortex/pull/812))
- Fix: suppress nova scheduling alerts on transient `no such host` DNS errors
- Replace `testlib.Ptr` helper with native `new()` across test files ([#801](https://github.com/cobaltcore-dev/cortex/pull/801))

### cortex-nova v0.0.60 (sha-b8cecd0c)

Includes updated chart cortex v0.0.47.

Non-breaking changes:
- Add Prometheus datasource for KVM project usage metrics
- Add KVM project usage KPI CRD templates
- Add KVM project utilization KPI CRD templates
- Update `cortex-nova` RBAC to grant permissions for `FlavorGroupCapacity` and `ProjectQuota` CRDs

## 2026-05-04 — [#793](https://github.com/cobaltcore-dev/cortex/pull/793)

### cortex v0.0.46 (sha-ab6eb45d)

Non-breaking changes:
- Fix capacity filter to correctly account for multi-VM CommittedResource reservation slots — confirmed VMs are now summed (not just the last one), blocks are clamped to zero when confirmed exceeds slot size, and spec-only VMs larger than remaining slot are fully covered
- Expose `prometheusDatasourceControllerParallelReconciles` config option to allow parallel reconciles in the Prometheus datasource controller, reducing initial sync latency
- Remove `Conf` field from PrometheusDatasourceReconciler — config is now loaded internally via `conf.GetConfig` during `SetupWithManager`
- Add operator-controlled per-resource-type config (`flavorGroupResourceConfig`) for committed resources, replacing runtime derivation from flavor group metadata; supports wildcard (`*`) catch-all for unknown groups
- Propagate `AnnotationCreatorRequestID` from the change-commitments API to the CommittedResource CRD and through the reservation controller for end-to-end request tracing

### cortex-nova v0.0.59 (sha-ab6eb45d)

Includes updated chart cortex v0.0.46.

Non-breaking changes:
- Remove all committed resource related Prometheus alerts (info API, change API, usage API, capacity API, and syncer alerts)
- Add `flavorGroupResourceConfig` to cortex-nova values.yaml with a wildcard default that sets `hasCapacity: true` for ram, cores, and instances

## 2026-05-04 — [#779](https://github.com/cobaltcore-dev/cortex/pull/779)

### cortex v0.0.45 (sha-1fb35660)

Non-breaking changes:
- Add CommittedResource CRD definition and controller that watches CommittedResource objects and manages child Reservation CRUD
- Add `AllowRejection` field to CommittedResourceSpec for controlling placement failure behavior
- Add vmware project utilization KPI tracking instances per project/flavor and capacity per host
- Move vmware resource commitments KPI to new infrastructure plugins package with shared utilities
- Move vmware host capacity KPI to infrastructure plugins package
- Add basic support for flavor groups for failover reservation with consolidation weigher
- Add `useFlavorGroupResources` values.yaml key for cortex-nova (default: false)
- Update external dependencies (controller-runtime v0.24.0, go-sqlite3 v1.14.44, zap v1.28.0)
- Alert only on new vm faults (avoid re-alerting on historical faults)

### cortex-shim v0.1.0 (sha-d8bb12ef)

Breaking changes:
- Remove `traits.static` values.yaml key and Helm-managed static traits ConfigMap template — traits are now fully managed by the shim at runtime via a single ConfigMap

Non-breaking changes:
- Add per-request feature mode override via `X-Cortex-Feature-Mode` header
- Refactor /traits API to single-ConfigMap model with reusable Syncer interface pattern
- Implement feature-gated /resource_classes API with ConfigMap storage (passthrough, hybrid, crd modes)
- Add ResourceClassSyncer for periodic upstream sync into local ConfigMap
- Add `resourceClasses.configMapName` values.yaml key for configuring the resource classes ConfigMap name
- Support traits and aggregates endpoints per resource provider with three feature modes (passthrough, hybrid, crd)
- Exercise all three feature modes in placement shim e2e tests
- Fix nil pointer panic in feature mode override guard

### cortex-postgres v0.6.0 (sha-88f03a41)

Breaking changes:
- Upgrade PostgreSQL from 17.9 to 18.3 — resource names now include a `-v{major}` suffix for zero-downtime upgrades (e.g., `cortex-nova-postgresql-v18`). After deploy, operators must remove old StatefulSets and PVCs manually.

Non-breaking changes:
- Add versioned resource naming with `cortex-postgres.versionedFullname` helper for zero-downtime PG major upgrades
- Add `major` values.yaml key (default: "18") to control version suffix
- Set PGDATA to subdirectory to avoid lost+found conflict

### cortex-nova v0.0.58 (sha-1fb35660)

Includes updated charts cortex v0.0.45 and cortex-postgres v0.6.0.

Non-breaking changes:
- Reorganize KPI CRD templates for infrastructure dashboard metrics
- Add `useFlavorGroupResources` values.yaml key for failover reservations (default: false)
- Restructure committedResource config keys into nested objects (`committedResourceReservationController`, `committedResourceController`, `committedResourceAPI`)
- Add `committedResourceSyncInterval` config key for syncer reconciliation interval

### cortex-placement-shim v0.1.0 (sha-d8bb12ef)

Includes updated chart cortex-shim v0.1.0.

Breaking changes:
- Remove `traits.static` values.yaml key (inherited from cortex-shim breaking change)

Non-breaking changes:
- Add `resourceClasses.configMapName` values.yaml key

### General

Non-breaking changes:
- Fix bump-artifact workflow to handle concurrent changes on main with concurrency groups and freshness checks
- Add reusable `bump-chart.sh` script for CI chart version bumps
- Add pull-request-creator Claude agent
- Add changelog update command and workflow for release PRs
- Add linting workflow for scaffold completeness checks
- Make /release claude command idempotent
- Don't run helm-lint workflow when release PR is in draft
- Update actions/setup-python action to v6
- Fix stale documentation: traits model, pipeline name, and API path
