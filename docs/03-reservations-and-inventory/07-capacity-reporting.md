<!--
# SPDX-FileCopyrightText: Copyright SAP SE or an SAP affiliate company and cobaltcore-dev contributors
#
# SPDX-License-Identifier: Apache-2.0
-->

# Flavor-group capacity reporting to Limes

Cortex tells Limes how much capacity each flavor group has, per availability zone, through the LIQUID
`report-capacity` endpoint. The number is not computed on demand — it is served from `FlavorGroupCapacity`
CRDs that the capacity controller pre-computes on an interval. For every flavor group Cortex reports three
resources: `_instances`, `_ram`, and `_cores`.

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

`total(h)` is the host's installed (empty-datacenter) capacity; `failover(h)` is the capacity held out of
service for evacuation (see [Failover](#failover-excluded-slots-now-hosts-later)). `available(h)` is then
divided across the groups eligible to run on `h`. Failover is the only thing removed from the pool outright —
running workload and committed reservations stay *in* the capacity, but, as the invariant below requires, they
are **pinned** to the group they belong to rather than left freely contestable.

This pinning is a **reporting-time attribution only** — it decides how installed capacity is *credited* to each
group in the report. It is not a scheduling constraint: the placement pipeline does not reserve or partition
hosts along these lines; the report simply reads back wherever workload actually landed.

### Invariant: reported capacity ≥ usage

Limes requires, per group and AZ, that reported capacity never fall below the group's **usage**. Here *usage*
means the group's PAYG running workload plus the capacity **committed** (reserved) to it — whether that
commitment is currently filled by a VM or sitting idle; a VM that fills a committed slot is counted once, under
committed, not twice. If reported capacity drops below this, utilisation exceeds 100 % and quota accounting
breaks. A split that divided `available(h)` blindly could violate it: tilted far enough, it could hand one
group's *occupied* or *only-it-can-use* capacity to a sibling, dropping that group below what it is
demonstrably running or holds committed.

So only genuinely free capacity is contested. Everything is computed **per host** — mixing a host's capacity
with per-group AZ totals would overcount across host boundaries and eligibility:

```
occupied(g, h) = running(g, h) + committedUnused(g, h)
free(h)        = available(h) − Σ_g occupied(g, h)
reported(g)    = Σ_h [ occupied(g, h) + roundRobinShare(g, free(h)) ]
```

`committedUnused(g, h)` is the group's committed reservation capacity on `h` **minus the part already filled by
its running VMs** — counting the whole reservation on top of `running` would double-count the VMs occupying it.
`occupied(g, h)` is pinned to `g`; only `free(h)` is handed to the round-robin split. Summed over hosts,
`occupied(g)` is exactly the group's **usage** as defined above — PAYG running plus committed, each counted
once — so the floor the split must respect *is* the Limes usage figure.

Implications:

- **The invariant holds by construction:** `reported(g) ≥ Σ_h occupied(g, h) = usage(g)` (PAYG + committed).
  No fairness tilt can breach it, because fairness only ever redistributes `free(h)`.
- **The AZ total is unchanged:** `Σ_g occupied + Σ free = Σ available = total − failover`. Pinning changes the
  division, never the sum.
- **A group's own idle capacity stays its own:** round-robin only draws a group from hosts it is eligible for,
  so free capacity on a group's *exclusive* hosts has no competitor and falls to it; only free capacity on
  *shared* hosts is genuinely contested. A host eligible for exactly one group therefore yields that group its
  full `available(h)` — reducing to *empty-datacenter − failover*, the behaviour already correct today for
  non-shared groups.
- **Stability cost is bounded:** pinning reintroduces a dependence on running workload, but it only *bites*
  when fairness would otherwise cut a group below its usage; otherwise the floor is slack and the result equals
  the plain `available(h)` split.

The whole-slot division therefore only matters where groups contend for the same host — in today's topology,
the fixed-ratio groups (e.g. the HANA sizes). A group that shares no hosts, which includes every variable-ratio
group today, simply takes its hosts' full `available(h)` per dimension; how that becomes `_instances`, `_ram`,
and `_cores` is the subject of [Rendering](#rendering-slots-versus-raw). So the slot split is applied to the
sharing (fixed-ratio) groups; the rest is a direct per-dimension sum.

### The round-robin split

The split assigns whole, flavor-sized slots to groups so that each chunk of a host is claimed by exactly one
group. Per group the input is the group's **smallest** flavor as the slot footprint `{memory, cores}` and its
set of empty-datacenter-eligible candidate hosts; per host the input is `free(h)` — the contestable capacity
left after each group's `occupied(g, h)` is pinned (see the invariant above).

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
   disjoint by construction; any sub-slot remainder on a contested host is left stranded (a safe under-count).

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

Failover-host reservations must be *actively* excluded from the reported number — a reserved host otherwise
registers as blocked capacity and would be subtracted. This exclusion is specific to capacity reporting; the
scheduler keeping workload off those hosts is a separate concern and is unaffected.

The carve-out is defined by **which reservation types count as failover for reporting**, so that moving from the
slot model to the host model is a single, localized change. Today that is the failover slots; once failover is
fully host-based, a reserved failover host contributes its whole capacity to the carve-out, making
`available(h) = 0` for that host. The target already assumes this switch will happen — the only thing that
changes is the set of counted types.

## Stability: don't churn the report

Limes *pulls* the capacity report, so Cortex never pushes to it; the cost to watch for is instead churn on the
`FlavorGroupCapacity` CRDs and a reported value that oscillates between polls. Two things keep it quiet:

- **Stable input.** `total − failover` changes only when hardware or failover changes — not every time a VM
  starts or stops, unlike the old `running + free` decomposition. This is the single biggest stabiliser, and it
  comes for free with the model above.
- **No-op writes.** The capacity controller must patch a `FlavorGroupCapacity` status only when a
  capacity-relevant field actually changed, comparing on a semantic diff and keeping a bare "last reconciled"
  timestamp out of that comparison, so an unchanged AZ does not rewrite its CRD every interval.

## Consequences

A single disjoint split is the whole model: it replaces the two divergent per-ratio computations and removes
the need for a separate committed-reserved addition, since committed capacity is accounted per host — pinned to
its group, its unused part counted without double-counting running VMs — within `total − failover`.
Breakdowns that do not feed the report — per-flavor placeability, running-versus-free splits — are orthogonal
observability and can remain as metrics.

## Next

[Prev: The Placement API shim](06-placement-api-shim.md) · [Next: Chapter 4 — The knowledge database »](../04-knowledge-database/readme.md)
