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
- [Open questions](#open-questions)
- [References](#references)

## Summary

A customer who already runs a tailnet on Tailscale's service links it to a Datum network
with one object, a `TailnetConnection`. Tailnet devices reach the network's workloads by
their network IPv6 addresses, and workloads reach tailnet devices by their tailnet IPv6
addresses. The customer's tailnet ACL and the connection's access rules both apply.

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
  location:
    name: location-a             # immutable
  tailscale:
    authKeySecretRef:
      name: corp-tailnet-key
      key: authkey
    tags: [tag:datum]            # 1 to 16; the key must carry them
  advertise:
    from: Interfaces             # default; or Prefixes, with `prefixes`
  access:
    fromTailnet:                 # tailnet devices to workloads
      mode: Allow                # Allow or Deny; default Allow
      rules:                     # optional; when set, only matching traffic passes
        - protocol: TCP
          destinationPorts: [{start: 5432, end: 5432}]
    toTailnet:                   # workloads to tailnet devices
      mode: Allow
```

### What the customer sets up in their tailnet

The user guide documents these. NSO cannot check them.

- `tagOwners` for the tags, and an auth key that is reusable, pre-approved and tagged.
- `autoApprovers.routes` for the advertised prefixes, owned by the tag. Without it every
  change to the advertised prefixes waits on a manual approval (`RoutesApproved=False`).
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
  advertisedPrefixes: ["2001:db8:7:1::/80"]   # what to put in autoApprovers
  routers:                                     # as the tailnet's admin console shows them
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
|                  | `False` `PlatformError`           | None; operators are alerted                         |
|                  | `Unknown` `Pending`               | The location has not reported yet                   |

`Registered`, `RoutesApproved` and `Ready` mirror the `ExternalTailnet` conditions, with
messages rewritten for customers. Reasons only an operator can act on (`ServiceNameTaken`,
`NoClientPool`, `NoTranslatedPrefix`, `VPCNotFound`) read as `Ready=False`
`PlatformError` with a generic message.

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
   intent, the mechanism `SecurityPolicy` Secrets already use.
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

- `from: Interfaces`, the default. NSO advertises the smallest set of at most 16 prefixes
  that covers the network's interface subnets in the location, and keeps it current as
  subnets come and go. Each change needs route approval in the tailnet, which is why the
  setup guide asks for `autoApprovers`.
- `from: Prefixes`. The customer lists 1 to 16 prefixes. Each must be inside the network's
  allocation in that location, or the connection reports `PrefixOutsideLocation`.

The chosen set is published as `status.advertisedPrefixes`.

### Access rules

NSO always writes both policies, because Galactic denies a direction whose policy is
omitted. Each direction compiles to ordered rules. Every customer rule becomes one
`Allow`, or a single unconditional `Allow` when `rules` is empty, followed by a final
`Deny`. `mode: Deny` writes only the `Deny`.

Rules use the fields Galactic's `TrafficRuleMatch` supports: protocol, source and
destination CIDRs, and port ranges, using NSO's `PortRange`. Named ports are not
supported.

The default is `Allow` in both directions, because the customer's tailnet ACL already
gates both. The rules narrow it on Datum's side.

### Validation

- `networkRef` and `location` are immutable.
- `tags` match `tag:<name>`, 1 to 16 of them. `prefixes` are masked, canonical IPv6 CIDRs
  that do not overlap `fd7a:115c:a1e0::/48`. These repeat Galactic's own rules, so a bad
  spec fails at admission rather than in a cell.
- At most one `TailnetConnection` per network.
- The network's IPv6 range must not overlap `fd7a:115c:a1e0::/48`. Networks from the
  tenant pool (`fd20::/20`) never do; a custom `ipam.ipv6Range` might.
- The requester must be allowed to `get` the referenced Secret, checked with a
  SubjectAccessReview, so permission to create connections alone cannot borrow another
  team's tailnet key.

### One location, one connection

This version serves one location per connection and one connection per network. Two facts
about Galactic force it:

1. A cell's gVPC holds only its location's prefixes, so a connection advertises only one
   location's workloads, and only those workloads can reach the tailnet.
2. In `Routed` mode every cell holding a connection would route `fd7a:115c:a1e0::/48` into
   the network's one fabric VRF. A workload in location B could leave through location A's
   router, which drops the packet as `source_not_advertised`, and the reply would return
   through B's router. Until Galactic says how a tailnet route stays local to its location,
   or every router can advertise every location's prefixes, a second connection is refused
   rather than left half working.

`location` is a single field. Multi-location would add `locations` and write one cell
intent per location.

### Interaction with internet egress

Tailnet traffic leaves a workload toward an `EdgeRoute` in the network's VRF. Interface
traffic policy has to classify it as `Private`, not `PublicNAT`, or a network with
internet access `Disabled` would also lose its tailnet
([Internet access for a network](internet-egress.md)). Galactic has to confirm this (open
question 1).

### Deletion

Deleting the connection deletes its cell intent, which garbage-collects the
`ExternalTailnet` and both policies in the cell. Galactic then logs the routers out, so
they leave the tailnet at once. The `NetworkBinding` goes next, and the sync label comes
off the Secret. NSO never deletes the customer's Secret; the guide tells them to revoke the
key in Tailscale.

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
4. **Galactic confirming that tailnet traffic is `Private`** under interface traffic policy.

## Rollout plan

1. Ship the CRD, webhook and control-plane controller behind a feature flag. Cells opt in
   with `tailnet.enabled` in cell controller config. An intent for a cell without it
   reports `LocationNotSupported`.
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

## Open questions

1. **Galactic.** Is tailnet traffic `Private` under interface traffic policy, so that
   internet access `Disabled` leaves it alone?
2. **Galactic.** How can a tailnet route stay local to its location, or can every
   location's routers advertise every location's prefixes? This blocks multi-location.
3. **NSO IPAM.** Do interface subnets in a location leave the top `/120` free, and is there a
   stable covering prefix to advertise, so `from: Interfaces` rarely changes?
4. Should `toTailnet` default to `Deny`? Workloads reaching into a corporate tailnet is the
   direction customers worry about, though the tailnet ACL already gates it.
5. Should `status.routers` publish router hostnames? They help a customer approve routes in
   the admin console, but other NSO statuses hide data-plane nodes.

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
