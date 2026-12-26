# Federation

The Datum edge runs across many clusters in many regions. Customers, though,
work against a single control plane: they create a Gateway, a route, or a
firewall policy in one place. **Federation is what carries that intent out to
the edge clusters that actually serve traffic.**

This directory holds the federation configuration the test environment applies,
mirrored from production so the test edge fans configuration out the same way
the real one does.

## Why it's tested as its own concern

For most of this system's history, the test environment copied configuration
between clusters with a simple direct mechanism — nothing like production. But
several real incidents lived specifically in the federation layer: some
information (a backend's online/offline status) is intentionally *not* carried
to the edge, and the timing of cross-cluster delivery created races. None of
that is visible unless the test edge federates the way production does.

So the production-fidelity environment stands up real federation and proves the
thing customers depend on: **configuration created in the control plane actually
arrives at the edge.** The test confirms a change made centrally shows up on a
downstream cluster within seconds.

## What's here

- A propagation policy describing *which* resources travel to the edge.
- Interpreter rules describing *how* each resource type is carried — including
  the deliberate choice to propagate configuration but not live status, which is
  the behavior that caused real "false offline" incidents and is now exercised
  directly.

The interpreter rules also decide what a federated resource's status means on
the hub. A condition such as `Programmed` is `True` only when every cluster the
hub has dispatched the resource to reports it `True`. A cluster the scheduler
has chosen but not yet dispatched to is not counted until its copy exists. If
any placed cluster reports `False`, the hub reports `False` with that cluster's
reason and names the cluster in the message. Otherwise the hub reports
`Unknown` with reason `Pending` and names every cluster it is still waiting
on.

A cluster that joins does not take that readiness away. A condition that was
already `True` stays `True` while at least as many clusters report it `True` as
before, and its message names the clusters that have yet to report, for example
`Programmed on 3 of 4 clusters, waiting on edge-d`. If a cluster that used to
report goes silent the count drops, and the condition reads `Unknown`. A
resource created while a placed cluster is silent has no earlier `True` to keep,
so it waits for that cluster. Label a cluster only once it can report.

The set of placed clusters is the
set the propagation policy selects with `infra.datum.net/gateways=enabled`, so
no cluster name appears in a script. To drain a cluster, remove that label
from its hub `Cluster` object. `task test-federation-interpreters` runs every
script against fixtures in Karmada's own Lua VM.

`interpreters/aggregate.lua` holds the status helpers shared by all six blocks.
`interpreters/keyed.lua` holds the parent and ancestor helpers shared by four
blocks. The files in `interpreters/blocks/` define the resource-specific Lua.
Run `task generate-federation-interpreters` after a change to any source.
The test task checks the committed YAML before it runs the Lua fixtures.

Not here: the per-location policies that deliver a cell its own identity. Every
resource in the policy above goes to *every* labelled edge cluster, and a
location must reach exactly the one cell that serves it. Karmada has no
primitive joining a resource label to a cluster label, so that needs one policy
per location, selecting one `ServingLocation` by name and targeting
`topology.datum.net/location` on the cluster. The locations service
(`milo-os/locations`) generates those policies; do not add them here. Adding a
location selector to the policy above does not work either: that policy has a
single placement, so anything in it lands on every cluster.

## Implementation

Federation is implemented with [Karmada](https://karmada.io/). The directory is
named for the responsibility — fanning configuration out to the edge — rather
than the tool, so the intent stays clear even if the underlying mechanism
changes. The environment that applies these artifacts is described in
[`Taskfile.test-infra.yml`](../../Taskfile.test-infra.yml) (`task
test-infra:karmada-up`).
