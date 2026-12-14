---
status: provisional
stage: alpha
latest-milestone: "v0.x"
---

# Connecting a network to a tailnet

- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-goals](#non-goals)
- [Proposal](#proposal)
  - [What the customer writes](#what-the-customer-writes)
  - [What the customer sets up in their tailnet](#what-the-customer-sets-up-in-their-tailnet)
  - [What the customer reads back](#what-the-customer-reads-back)
- [Design details](#design-details)
  - [How a connection reaches the cell](#how-a-connection-reaches-the-cell)
  - [Mapping to ExternalTailnet](#mapping-to-externaltailnet)
  - [Advertised prefixes](#advertised-prefixes)
  - [Access rules](#access-rules)
  - [Validation](#validation)
  - [One location, one connection](#one-location-one-connection)
  - [Interaction with internet egress](#interaction-with-internet-egress)
  - [Deletion](#deletion)
  - [Platform integration](#platform-integration)
- [Dependencies](#dependencies)
- [Rollout plan](#rollout-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Resolved questions](#resolved-questions)
- [References](#references)

## Summary

A customer who already runs a tailnet on Tailscale's service links it to a Datum network
with one object, a `TailnetConnection`. Tailnet devices reach the network's workloads by
their network IPv6 addresses, and workloads in the connection's location reach tailnet
devices by their tailnet IPv6 addresses. Workloads in the network's other locations
cannot. The customer's tailnet ACL and the connection's access rules both apply.

NSO turns the connection into a Galactic `ExternalTailnet` in the cell serving the
connection's location, along with the `TrafficPolicy` objects that carry its access rules.
Galactic already implements the data plane (external-mode `tailnet-provider`). This design
adds the customer-facing API, its validation and its status, and nothing in Galactic.

**Audience:** engineers working on NSO, Galactic and infra. This document assumes you know
networks, network contexts and Galactic's
[external tailnet](https://github.com/datum-cloud/galactic/blob/main/docs/edge/external-tailnet.md)
design.

## Motivation

Galactic can join a customer's tailnet as a subnet router for a gVPC, but only the platform
can ask it to. `ExternalTailnet` names a cell-local VPC by name and UID, lives in a cell
namespace, and takes a Secret the customer cannot write there. A customer has no way to
request the link, to read whether it works, or to rotate its key.

The Galactic epic that delivered external tailnets lists a tenant-facing API as a
follow-up. This document is that API.

### Goals

- One object links a network to a tailnet in one location, and is written in the
  customer's project like every other NSO resource.
- The customer never names a Galactic object, a cell, a VPC or a provider namespace.
- Status tells the customer the next action on their side, such as a rejected key or
  unapproved routes, in their terms. It never names nodes, cells or Datum-internal objects.
- Access is bounded on Datum's side as well as by the tailnet ACL.
- Rotating the auth key is a Secret update.

### Non-goals

- **More than one location per connection, or more than one connection per network.** See
  [One location, one connection](#one-location-one-connection).
- **Overlapping tailnets** (Galactic's `Translated` mode). A follow-up; see
  [Alternatives](#alternatives).
- **Hosted tailnets**, where Datum runs the control server (Galactic `Tailnet`). A separate
  API. This design keeps the name `Tailnet` free for it.
- **Other control servers, OAuth client credentials, IPv4, DNS** (split DNS for network
  names, names for mapped addresses), exit nodes, and carrying the tailnet's other subnet
  routes into the network. Galactic leaves all of these out too.

## Proposal

### What the customer writes

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: corp-tailnet-key
stringData:
  authkey: <reusable, pre-approved auth key tagged tag:datum>
---
apiVersion: networking.datumapis.com/v1alpha
kind: TailnetConnection
metadata:
  name: corp
spec:
  networkRef:
    name: default                # immutable
  locations:                     # exactly 1 in this version; immutable
    - name: location-a
      advertise:
        from: Location           # default; or Prefixes, with `prefixes`
  tailscale:
    authKeySecretRef:
      name: corp-tailnet-key
      key: authkey
    tags: [tag:datum]            # 1 to 16; the key must carry them
  access:
    fromTailnet:                 # connections tailnet devices open to workloads
      mode: Allow                # Allow or Deny; default Allow
      rules:                     # optional; when set, only matching traffic passes
        - protocol: TCP
          destinationPorts: [{start: 5432, end: 5432}]
    toTailnet:                   # connections workloads open to tailnet devices
      mode: Allow
```

### What the customer sets up in their tailnet

The user guide documents these. NSO cannot check them.

- `tagOwners` for the tags, and an auth key that is reusable, pre-approved and tagged.
- `autoApprovers.routes` for the advertised prefixes, owned by the tag, or a one-time
  manual approval. Until the routes are approved the connection reports
  `RoutesApproved=False`.
- ACL grants between their devices and the advertised prefixes, in each direction they
  want.
- Network flow logs off. Datum's routers do not upload logs, and a tailnet that requires
  them refuses the router (see Galactic's
  [subnet routing findings](https://github.com/datum-cloud/galactic/blob/main/docs/edge/external-tailnet-routing.md)).

### What the customer reads back

```yaml
status:
  observedGeneration: 3
  tailnetPrefix: fd7a:115c:a1e0::/48
  locations:
    - name: location-a
      advertisedPrefixes: ["2001:db8:7:1::/65"]   # what to put in autoApprovers
      routers:                                     # nodes in the customer's own tailnet
        - hostname: datum-default-location-a-0
          primary: true
        - hostname: datum-default-location-a-1
  conditions: [...]
```

| Condition        | Status and reason                 | Customer action                                     |
| ---------------- | --------------------------------- | --------------------------------------------------- |
| `Accepted`       | `False` `NetworkNotFound`         | Fix `networkRef`                                    |
|                  | `False` `LocationNotAvailable`    | Make the location available to the project          |
|                  | `False` `AuthKeyNotFound`         | Create the Secret and key                           |
|                  | `False` `NetworkAlreadyConnected` | Only one connection per network is allowed          |
|                  | `False` `AddressOverlap`          | The network's range is inside the tailnet's `/48`   |
|                  | `False` `PrefixOutsideLocation`   | An explicit prefix is outside the network there     |
| `Registered`     | `False` `CredentialsRejected`     | Replace a key that expired, was revoked or lacks the tags |
| `RoutesApproved` | `False` `NotApproved`             | Approve the routes, or add `autoApprovers`          |
| `Ready`          | `True` `Ready`                    | None                                                |
|                  | `False` `NotReady` or `NoPrimary` | Usually transient; the message says which           |
|                  | `False` `LocationNotSupported`    | The location does not offer tailnet connections yet; recreate the connection in one that does |
|                  | `False` `PlatformError`           | None; operators are alerted                         |
|                  | `Unknown` `Pending`               | The location has not reported yet                   |

`Registered`, `RoutesApproved` and `Ready` mirror the `ExternalTailnet` conditions, with
messages rewritten for customers. Reasons only an operator can act on (`ServiceNameTaken`,
`NoClientPool`, `NoTranslatedPrefix`, `VPCNotFound`) read as `Ready=False`
`PlatformError` with a generic message.

Only workloads in the connection's location reach the tailnet. The tailnet's route reaches
every location of the network ([One location, one connection](#one-location-one-connection)),
so a workload in another location sends tailnet traffic that Datum drops. When the
network is present in other locations, the `Ready` message names them and says their
workloads cannot reach the tailnet. The user guide says the same, so a customer whose
network spans locations does not have to debug silent drops.

`status.locations[].routers` lists the routers by the hostnames the customer sees in their admin
console, which they need when approving routes. These are nodes of the customer's own
tailnet, not Datum's data-plane nodes, so publishing them does not conflict with the
convention that NSO statuses hide Datum's nodes.

## Design details

### How a connection reaches the cell

| Step | Object                                       | Written by          | Read by             |
| ---- | -------------------------------------------- | ------------------- | ------------------- |
| 1    | `TailnetConnection`, auth key `Secret`       | customer            | NSO control plane   |
| 2    | `NetworkBinding`, consumer the connection    | NSO control plane   | presence controller |
| 3    | `TailnetConnectionCellIntent` on the hub     | NSO control plane   | NSO cell controller |
| 4    | auth key `Secret`, labelled for sync         | NSO control plane   | replicator          |
| 5    | `ExternalTailnet`, two `TrafficPolicy`s      | NSO cell controller | Galactic            |
| 6    | `ExternalTailnet.status`                     | Galactic            | NSO cell controller |
| 7    | `TailnetConnection.status`                   | NSO control plane   | customer            |

1. Admission validates the spec ([Validation](#validation)) and refuses a second
   connection on the same network.
2. The control-plane controller creates a `NetworkBinding` for the (network, location)
   pair, with the connection as consumer and owner. The network is then present in the
   location whether or not a workload runs there. The controller waits on the binding's
   `Ready`.
3. It writes a `TailnetConnectionCellIntent` on the hub, which propagates only to the cells
   serving the location. This follows the network load balancer's cell intent: it carries
   only what the cell needs (network name, tags, advertise selection, compiled access
   rules, Secret name), all in `spec`. One intent per (connection, location) pair means
   multi-location later is a matter of writing more intents.
4. The referenced Secret is labelled for sync, mirrored to the hub and propagated with the
   intent, the mechanism `SecurityPolicy` Secrets already use. Several connections, on
   different networks, can reference one Secret, so the label is reference-counted
   ([Deletion](#deletion)). Connections use their own sync label, not the gateway's,
   because the `SecurityPolicy` reconciler strips its label from any Secret no policy
   references.
5. The cell controller resolves the `NetworkContext`'s VPC name and UID, computes the
   advertised prefixes, and writes the two `TrafficPolicy`s and then the
   `ExternalTailnet`, all owned by the intent.
6. Galactic reconciles the link and reports on `ExternalTailnet.status`.
7. The cell's view returns to the project through the cell-to-hub acknowledgment that the
   network load balancer also needs ([Dependencies](#dependencies)).

### Mapping to ExternalTailnet

| `ExternalTailnet` field | Source                                                           |
| ----------------------- | ---------------------------------------------------------------- |
| `vpcRef`                | the VPC the cell controller wrote for the `NetworkContext`       |
| `controlURL`            | omitted; Galactic defaults it to Tailscale's and accepts no other |
| `authKeySecretRef`      | the propagated Secret                                            |
| `tags`                  | `spec.tailscale.tags`                                            |
| `advertisedPrefixes`    | [Advertised prefixes](#advertised-prefixes)                      |
| `addressMode`           | `Routed`, always, in this version                                |
| `trafficPolicy`         | `ingressPolicyRef` from `toTailnet`, `egressPolicyRef` from `fromTailnet` |

The customer API names each direction by who starts the traffic. Galactic names them from
the tailnet's side, which reads backwards to a customer.

### Advertised prefixes

Galactic requires every advertised prefix to sit inside the cell's gVPC, which holds only
the location's `/64`. It also needs a free `/120` near the top of that `/64` for the
link's client pool. Neither the network's `/48` nor the whole location `/64` can be
advertised.

- `from: Location`, the default. NSO advertises the lower half of the location's `/64`,
  one `/65`.
- `from: Prefixes`. The customer lists 1 to 16 prefixes. Each must be inside the network's
  allocation in that location, or the connection reports `PrefixOutsideLocation`.

The lower `/65` works because interface addresses fill the location's `/64` from the
bottom. NSO requests them from IPAM with no allocation strategy, and IPAM's default is
first fit. The `/65` therefore covers every interface address the location will hand
out, and the upper half stays free for Galactic's client pool. The prefix never changes,
so the tailnet approves it once and a new workload never waits on route approval.

That reasoning holds only while interface allocation stays first fit. NSO should request
`FirstFit` explicitly on interface address claims rather than rely on IPAM's default.

The chosen set is published as `status.locations[].advertisedPrefixes`.

### Access rules

NSO always writes both policies, because Galactic denies a direction whose policy is
omitted. Customer rules use the fields Galactic's `TrafficRuleMatch` supports: protocol,
source and destination CIDRs, and port ranges, using NSO's `PortRange`. Named ports are
not supported.

Galactic traffic policy does not track connections and generates no reverse rules. A
packet from a workload to a tailnet device is checked against the gVPC-to-tailnet policy
whether it opens a connection or answers one. So `fromTailnet` and `toTailnet` name who
opens the connection, and NSO writes the replies for each direction into the other
policy:

| Customer setting                     | Policy in the same direction       | Reply rule in the other policy              |
| ------------------------------------ | ---------------------------------- | ------------------------------------------- |
| `mode: Allow`, no rules              | unconditional `Allow`              | unconditional `Allow`                       |
| `mode: Allow`, rule (proto, dst port, dst CIDR) | `Allow` matching the rule | `Allow` proto, that source port, from that CIDR |
| `mode: Deny`                         | nothing                            | nothing                                     |

Each policy then ends with a final `Deny`. Because Galactic cannot tell a reply from a new
connection, a reply rule also admits a connection opened from that port. With
`fromTailnet` allowing TCP port 5432, a workload can open a connection to a tailnet device
if it sends from source port 5432. The [internet egress](internet-egress.md) design
accepts the same tradeoff.

A reply rule is only as narrow as the rule it answers. `mode: Allow` with no rules writes
an unconditional reply rule, and a rule without destination ports writes a reply rule
without source ports. Either one admits every connection of that protocol in the other
direction, whatever that direction's `mode` says. So `mode: Deny` in one direction denies
anything only when every rule in the other direction names destination ports. Admission
refuses `mode: Deny` opposite an `Allow` that has no rules, or has a rule without
destination ports, rather than accept a setting that denies nothing. A rule for a protocol
without ports, such as ICMPv6, therefore rules out `Deny` in the other direction in this
version.

The default is `Allow` with no rules in both directions. A one-way `Deny` needs port rules
on the other side, so a default of `Deny` in either direction would be refused. The
customer's tailnet ACL also gates both directions, and the rules narrow access further on
Datum's side.

### Validation

- `networkRef` and `locations` are immutable. `locations` holds exactly one entry
  (`minItems: 1`, `maxItems: 1`).
- `tags` match `tag:<name>`, 1 to 16 of them. `prefixes` are masked, canonical IPv6 CIDRs
  that do not overlap `fd7a:115c:a1e0::/48`. These repeat Galactic's own rules, so a bad
  spec fails at admission rather than in a cell.
- At most one `TailnetConnection` per network.
- `mode: Deny` in one direction requires the other direction to be `Deny`, or `Allow` with
  rules that all name destination ports ([Access rules](#access-rules)).
- The network's IPv6 range must not overlap `fd7a:115c:a1e0::/48`. Networks from the
  tenant pool (`fd20::/20`) never do; a custom `ipam.ipv6Range` might.
- The requester must be allowed to `get` the referenced Secret, checked with a
  SubjectAccessReview on create and on every update that changes `authKeySecretRef`.
  Permission to create or update connections alone therefore cannot borrow, or repoint a
  connection at, another team's tailnet key.

### One location, one connection

This version serves one location per connection and one connection per network. Two facts
about Galactic force it:

1. A cell's gVPC holds only its location's prefixes, so a connection advertises only one
   location's workloads, and only those workloads can reach the tailnet.
2. Galactic publishes each accepted edge route as a BGP advertisement carrying the VRF's
   export route target. Every location of a network shares one fabric identity, so the
   route reaches every location, and nothing keeps it local. In `Routed` mode every cell
   holding a connection would announce `fd7a:115c:a1e0::/48` into the network's one VRF.
   A workload in location B could leave through location A's router, which drops the
   packet as `source_not_advertised` because it advertises only A's prefixes.

A second connection on the network is therefore refused rather than left half working.

Multi-location needs a Galactic change, either of these:

- a way to keep a tailnet route local to the location that holds it; or
- letting every location's routers advertise the prefixes of every location of the
  network, which `PrefixOutsideVPC` refuses today.

The API already has the per-location shape, so lifting the limit is not a breaking change.
`spec.locations` is a list whose entries carry their own `advertise`, since explicit
prefixes must sit inside one location's allocation. `status.locations` holds each
location's advertised prefixes and routers. This version caps the list at one entry.
Multi-location raises `maxItems`, makes the list mutable, and writes one cell intent per
location.

### Interaction with internet egress

Tailnet traffic leaves a workload toward an `EdgeRoute` in the network's VRF. Galactic's
datapath classifies a packet as `PublicNAT` only when its route, or its outer source, is a
NAT shard's SID, or the route is an egress shard group. Every other route is `Private`.
An edge route's SID is the provider node's, never a NAT shard's, so tailnet traffic is
`Private`. A network with internet access `Disabled`
([Internet access for a network](internet-egress.md)) keeps its tailnet.

### Deletion

Deleting the connection deletes its cell intent, which garbage-collects the
`ExternalTailnet` and both policies in the cell. Galactic then logs the routers out, so
they leave the tailnet at once. The `NetworkBinding` goes next.

The sync label comes off the Secret only when no remaining connection in the project
references it. NSO does not remove the label for the connection being deleted. It
recomputes the set of Secrets referenced by connections that are not being deleted,
labels those, and removes the label from every other Secret it labelled itself, marked by
an annotation, as `SecurityPolicy` Secrets are handled today. A key shared by another
network's connection therefore keeps reaching its cell, and a label the customer set by
hand is left alone. NSO never deletes the customer's Secret; the guide tells them to
revoke the key in Tailscale once no connection uses it.

### Platform integration

- **IAM.** `tailnetconnections` permissions in `networking.datumapis.com`, in the IAM
  config. A role that creates connections also needs `get` on Secrets
  ([Validation](#validation)).
- **Quota.** A `tailnetconnections` per-project quota. In this version it is one per network
  in practice.
- **Activity.** An activity policy for create, delete and `Ready` transitions.
- **CLI and MCP.** `datumctl network tailnet connect`, `status` and `disconnect`, and the
  network MCP tools read the connection's status.
- **Telemetry.** Galactic already counts dropped packets per reason. NSO adds
  per-connection attribution if Galactic labels the counters by link.

## Dependencies

1. **Galactic external mode in each serving cell.** Packaging and docs are the last open
   task of the Galactic epic. A cell without it reports `PlatformError`, and operators are
   alerted.
2. **Cell-to-hub acknowledgment**, shared with network load balancers. Until it exists,
   `Registered`, `RoutesApproved` and `Ready` stay `Unknown` in the project, so the feature
   ships only to staging.
3. **Secret propagation to cells.** Sync-labelled Secrets must reach the cell namespaces that
   serve networks, not only the edge gateways.
4. **First-fit interface allocation.** NSO requests `FirstFit` on interface address claims
   ([Advertised prefixes](#advertised-prefixes)).

Multi-location also depends on a Galactic change
([One location, one connection](#one-location-one-connection)). This version does not.

## Rollout plan

1. Ship the CRD, webhook and control-plane controller behind a feature flag. Cells opt in
   with `tailnet.enabled` in cell controller config. An intent for a cell without it
   reports `Ready=False` `LocationNotSupported`.
2. Enable it in the staging lab once Galactic external mode is packaged. Check against a
   real test tailnet: reach in both directions, ACL denial, route approval, key rotation,
   router failover and deletion.
3. Turn on status return once the acknowledgment lands. Then enable production cells one at
   a time.

Testing: envtest covers admission, rule compilation, prefix computation and the rendered
`ExternalTailnet`. The e2e environment asserts the rendered cell objects but cannot reach
Tailscale. Real-tailnet behaviour stays covered by Galactic's in-process control server
tests and the staging check.

## Drawbacks

- One location per connection is a real limit for customers whose workloads span
  locations.
- Auth keys expire after at most 90 days, and a router that restarts after expiry cannot
  rejoin. Rotation is the customer's job until OAuth clients are supported, and NSO cannot
  see the expiry to warn ahead of it.
- The customer's tailnet must have network flow logs off.
- A customer credential reaches a Datum cell. It goes only to the cell serving the
  location, and Galactic copies it into a namespace only the provider reads.

## Alternatives

- **Expose `ExternalTailnet` directly.** It needs cell-local names and UIDs and a Secret in a
  cell namespace, and it exposes Galactic's policy model. Other NSO APIs hide all three.
- **A field on `Network`**, such as `spec.tailnets`. An external dependency with its own
  credential and failure modes would crowd the network's status, and RBAC could not
  separate managing networks from connecting a corporate tailnet.
- **Naming it `Tailnet` or `ExternalTailnet`.** `Tailnet` is the natural name for a future
  hosted-tailnet API. "Connection" says what the customer is doing.
- **Supporting `Translated` now.** Galactic allocates its `/96` from the cell's gVPC, so a
  peer would get a different network address in each location. It fits better once NSO
  IPAM allocates one network-wide `/96` and Galactic accepts it, which also lifts the
  one-connection limit.
- **Propagating `TailnetConnection` to cells unchanged**, as `Connector` and `HTTPProxy`
  are. That works for one location but has no per-location shape. A cell intent matches the
  network load balancer and extends to several locations.

## Resolved questions

Answered from Galactic, NSO and IPAM source. Each answer is folded into the section it
affects.

1. **Is tailnet traffic `Private` under interface traffic policy?** Yes. See
   [Interaction with internet egress](#interaction-with-internet-egress).
2. **Can a tailnet route stay local to its location?** Not today. Edge routes are published
   network-wide, which confirms the one-connection limit and makes multi-location a
   Galactic change. See [One location, one connection](#one-location-one-connection).
3. **Is there a stable prefix to advertise that leaves Galactic's client pool free?** Yes,
   the lower `/65` of the location's `/64`, given first-fit interface allocation. See
   [Advertised prefixes](#advertised-prefixes).
4. **Should `toTailnet` default to `Deny`?** No. Traffic policy is stateless, so the
   default `fromTailnet` (`Allow`, no rules) writes an unconditional reply rule into the
   workload-to-tailnet policy, and a `toTailnet: Deny` beside it would deny nothing.
   Admission refuses that combination; a one-way `Deny` needs port rules on the other side.
   See [Access rules](#access-rules).
5. **Should `status.locations[].routers` publish router hostnames?** Yes. They are nodes of the
   customer's own tailnet. See [What the customer reads back](#what-the-customer-reads-back).

## References

- Galactic: [external tailnet](https://github.com/datum-cloud/galactic/blob/main/docs/edge/external-tailnet.md),
  [subnet routing findings](https://github.com/datum-cloud/galactic/blob/main/docs/edge/external-tailnet-routing.md)
  and [operations](https://github.com/datum-cloud/galactic/blob/main/docs/edge/external-tailnet-operations.md)
- [Galactic #1628](https://github.com/datum-cloud/galactic/issues/1628): external tailnet
  access to gVPCs
- [A network in every location it is used](network-in-every-location.md): bindings and
  network contexts
- [Internet access for a network](internet-egress.md): the interface traffic policy this
  design must not break
- [Network load balancer cell contract](../plans/network-load-balancer-cell-contract.md):
  the cell intent and the missing acknowledgment
