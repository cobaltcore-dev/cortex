<!--
# SPDX-FileCopyrightText: Copyright SAP SE or an SAP affiliate company and cobaltcore-dev contributors
#
# SPDX-License-Identifier: Apache-2.0
-->

# Flavor-group capacity reporting to Limes

Cortex tells Limes how much capacity each flavor group has, per availability zone, through the LIQUID
`report-capacity` endpoint. The number is not computed on demand — it is served from `FlavorGroupCapacity`
CRDs that the capacity controller pre-computes on an interval, and read back by `CalculateCapacity`. For every
flavor group Cortex reports three resources: `_instances`, `_ram`, and `_cores`.

This page describes what that value really is today, why it breaks once flavor groups start **sharing hosts**,
and the model we are moving to: a single disjoint split of *installed capacity minus failover*.

## The value reported today is `total − failover`

Although the code has two visibly different paths, both collapse to the same thing:

- **Fixed-ratio groups** (e.g. HANA, where every flavor shares one memory-to-core ratio) report the smallest
  flavor's empty-datacenter slots, and installed cores, each minus the failover carve-out.
- **Variable-ratio groups** (e.g. general-purpose, where flavors mix ratios) report raw installed memory and
  cores minus failover for `_ram`/`_cores`, and a `running + free + committed` sum for `_instances`.

Strip the bookkeeping and every reported number is **installed capacity minus failover**. It is correct today
only because flavor groups have had **disjoint host sets** — each group is computed as if it owned its whole
eligible pool, which is fine as long as no two groups draw on the same host.

A lot of the surrounding computation never reaches the report. The round-robin split that used to exist is, in
practice, unconsumed by the reported numbers; `FreeCapacity`, running counts, committed sums, and the
per-flavor placeability probes feed Prometheus and `kubectl` columns only. They are observability, not report
inputs.

## Why it breaks: overlapping flavor groups

The disjoint-pool assumption no longer holds. When two groups share hosts — for example a smaller and a larger
HANA group that both fit on the same hardware — each group's "owns the whole pool" computation counts the
shared hosts in full, so the same hardware is reported **twice**. Limes then believes more capacity exists than
physically does.

The requirement is therefore: overlapping groups must be reported **exclusively and disjointly** — no host's
capacity attributed to more than one group — while the shared hosts are divided **as fairly as possible**.

## The model: one disjoint split of `available(h)`

For every host we start from

```
available(h) = total(h) − failover(h)
```

and split `available(h)` across the groups eligible to run on `h`. Only **failover** is subtracted.
Committed-resource reservations are *not* subtracted — committed capacity is installed hardware held for a
customer and is still capacity; it is attributed to its group by the split. Running VMs are *not* subtracted
either — those are usage, which Limes derives from the separate report-usage endpoint.

Two edge cases anchor the model:

- A host eligible for exactly **one** group receives that host's full `available(h)`, which reduces to
  *empty-datacenter − failover* — the behaviour that is already correct today for non-shared groups.
- A **shared** host has its `available(h)` divided into whole slots across the competing groups, with any
  sub-slot remainder left stranded (a safe, conservative under-count).

### The round-robin split

The split assigns whole, flavor-sized slots to groups so that each chunk of a host is claimed by exactly one
group. Per group the input is the group's **smallest** flavor as the slot footprint `{memory, cores}` and its
set of empty-datacenter-eligible candidate hosts; per host the input is `available(h)`.

1. **Initialise.** For each group keep the candidate hosts that currently fit its footprint, sorted by name.
2. **Rounds** — repeat until no group can place another slot:
   1. **Order the groups** by priority:
      1. fewest remaining candidate hosts first (scarcity — the least flexible group chooses first),
      2. then larger flavor memory first,
      3. then larger flavor cores first,
      4. then group name (stable tiebreak).
   2. **Each group, in that order, places one slot** on its *best host*: the host with the least memory waste
      (`remaining_mem mod flavor_mem`), then least remaining memory, then least remaining cores, then host
      name. The chosen host's remaining capacity is decremented by the footprint, the slot is recorded for the
      group, and the host is dropped from any group that can no longer fit it.
3. **Output,** per group: a slot count and the hosts it drew from. Attributed capacity is `slots × footprint`,
   disjoint by construction.

The algorithm is **deterministic** — every ordering has a total tiebreak and the inputs are sorted, so the same
snapshot always yields the same slot counts. The accepted trade-off is that it equalises slot *turns*, so a
larger flavor consumes proportionally more hardware per turn than a smaller one. The known residual risk is the
usual greedy one: a small input change can, in principle, cascade into a larger reshuffle. In practice this is
held in check by the input being stable (see [Stability](#stability-dont-churn-the-report)); if the reported
value is ever observed to jump on a single-host change, the split can be swapped for a max-min / water-filling
variant whose output moves more smoothly, without disturbing the surrounding structure.

### Rendering: slots versus raw

The split is computed once; a thin per-resource rendering step, keyed on whether the group has a fixed
ratio, turns it into the reported numbers:

| Resource     | Fixed-ratio group            | Variable-ratio group                |
| ------------ | ---------------------------- | ----------------------------------- |
| `_instances` | `⌊raw / flavor⌋` (slots)     | `⌊raw / smallest-flavor⌋` (slots)   |
| `_ram`       | **slots** (floored)          | **raw memory / RAM unit** (un-floored) |
| `_cores`     | slots × cores-per-slot       | raw cores                           |

The distinction is real, not cosmetic. A fixed-ratio host cannot hold a fractional instance, so its sub-slot
memory remainder is not capacity and is floored away. A variable-ratio group can fill that remainder with its
smaller flavors, so it reports the raw amount.

Crucially, for a variable-ratio group `_ram` and `_cores` are each summed from raw installed capacity **per
dimension** — never derived as `slots × the smallest flavor's footprint`. The smallest flavor's memory-to-core
ratio is usually skewed, so multiplying a (binding-resource) slot count by it would heavily under-report
whichever dimension is *not* binding — e.g. for a core-heavy smallest flavor on RAM-rich hosts, cores bind and
a `slots × flavor_ram` figure would discard all the surplus RAM. Only `_instances` is slot-quantized, taking
the binding resource `min(ram / flavor_ram, cores / flavor_cores)`.

This is also the structural reason variable-ratio groups are kept **out** of the slot-based round-robin split:
they are host-disjoint from other groups in the current topology, so their raw figure is simply the sum of
`available(h)` over their eligible hosts, and the whole-slot split is needed only for the sharing fixed-ratio
groups. Pushing a variable-ratio group through the split would attribute `slots × footprint` and reintroduce
exactly this skew. So the rule is: the slot split is fixed-ratio-only; variable-ratio reports raw per
dimension. If a future topology shares hosts across ratio types, the split must be extended to attribute
sub-host raw shares per dimension — noted, not built now.

## Failover: excluded, slots now, hosts later

Failover capacity is **excluded** from the report — it is hardware deliberately held out of service to absorb
an evacuation, so it must not be offered to Limes. That is the `− failover(h)` term.

Today failover is modelled as **slots**: the (deprecated) flavor-group failover reservations carry an explicit
slice of reserved capacity, and those are what `available(h)` subtracts. The newer **failover-host**
reservations — which hold whole hosts empty — are **ignored** by capacity reporting for now, during the
transition from the slot model to the host model.

> Note: failover-host reservations must be *actively* excluded. The shared
> `ReservationEffectivelyBlockedCapacity` helper reports the full host capacity for a failover-host reservation,
> and the reporting path would otherwise subtract it. The exclusion belongs only to the reporting path; the
> scheduler's own capacity accounting and the oversubscription controller rely on the shared helper's
> behaviour and must not be changed.

To make the eventual switch cheap, the carve-out is written as a single, swappable function driven by the set
of reservation types that count as failover for reporting:

```
failoverBlockedCapacity(h) = Σ over reservations on h whose type ∈ FailoverCountedTypes
                               of ReservationEffectivelyBlockedCapacity(res)
```

Today `FailoverCountedTypes = {Failover}`. When the failover model finishes moving to whole hosts, the set flips
to `{FailoverHost}` (or carries both during migration) and a failover-host host makes `available(h) = 0` — with
no other structural change to capacity reporting.

## Stability: don't churn the report

Limes *pulls* the capacity report, so Cortex never pushes to it; the cost to watch for is instead churn on the
`FlavorGroupCapacity` CRDs and a reported value that oscillates between polls. Two things keep it quiet:

- **Stable input.** `total − failover` changes only when hardware or failover changes — not every time a VM
  starts or stops, unlike the old `running + free` decomposition. This is the single biggest stabiliser, and it
  comes for free with the model above.
- **No-op writes.** The capacity controller must patch a `FlavorGroupCapacity` status only when a
  capacity-relevant field actually changed, comparing on a semantic diff and keeping a bare "last reconciled"
  timestamp out of that comparison, so an unchanged AZ does not rewrite its CRD every interval.

## What this removes

Adopting the single split lets the two legacy report paths and their scaffolding go: the fixed-ratio
installed-totals path, the variable-ratio `running + free + committed` path, the raw-capacity host-sum that
double-counted shared hosts, the separate committed-reserved addition (now inherent in `total − failover`), and
the per-flavor placeability probing on the report path (kept only where it still feeds metrics). Fields that
exist purely for Prometheus or `kubectl` columns stay until confirmed unused.

## Next

[Prev: The Placement API shim](06-placement-api-shim.md) · [Next: Chapter 4 — The knowledge database »](../04-knowledge-database/readme.md)
