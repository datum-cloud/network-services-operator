---
status: provisional
stage: alpha
latest-milestone: "v0.x"
---

# Choose the addresses your internet traffic leaves from

- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-goals](#non-goals)
- [Proposal](#proposal)
  - [User stories](#user-stories)
  - [Overview](#overview)
  - [Address pools](#address-pools)
  - [NAT gateways](#nat-gateways)
  - [Pick a gateway for a network or an interface](#pick-a-gateway-for-a-network-or-an-interface)
  - [Pick an exit address for each connection](#pick-an-exit-address-for-each-connection)
  - [Send some destinations through other addresses](#send-some-destinations-through-other-addresses)
  - [What you see in status](#what-you-see-in-status)
- [Tenancy](#tenancy)
  - [Customers work only in their own project](#customers-work-only-in-their-own-project)
  - [Gateway classes](#gateway-classes)
  - [Where a pool's addresses come from](#where-a-pools-addresses-come-from)
  - [Share a pool with your other projects](#share-a-pool-with-your-other-projects)
  - [Platform pools shared with other customers](#platform-pools-shared-with-other-customers)
- [Architecture](#architecture)
  - [One connection, end to end](#one-connection-end-to-end)
  - [How a translator picks the exit address](#how-a-translator-picks-the-exit-address)
  - [From the API to the data plane](#from-the-api-to-the-data-plane)
- [APIs this feature depends on](#apis-this-feature-depends-on)
  - [Summary of every API](#summary-of-every-api)
  - [New Galactic APIs](#new-galactic-apis)
  - [Existing Galactic APIs](#existing-galactic-apis)
  - [Network Services APIs](#network-services-apis)
  - [IPAM APIs](#ipam-apis)
  - [Compute APIs](#compute-apis)
  - [Quota, IAM, and location APIs](#quota-iam-and-location-apis)
- [Design details](#design-details)
  - [IPv4 and IPv6](#ipv4-and-ipv6)
  - [Traffic policy and NAT gateways do different jobs](#traffic-policy-and-nat-gateways-do-different-jobs)
  - [Sources that don't name a pool address](#sources-that-dont-name-a-pool-address)
  - [Interfaces fail closed](#interfaces-fail-closed)
  - [Changes to running workloads](#changes-to-running-workloads)
  - [Source checks](#source-checks)
  - [Capacity and fairness](#capacity-and-fairness)
  - [Attribution](#attribution)
  - [Route announcements](#route-announcements)
  - [Quota and access control](#quota-and-access-control)
- [Rollout plan](#rollout-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Open questions](#open-questions)
- [References](#references)

## Summary

Today, every instance that reaches the internet leaves from an address that all customers in a location share. Customers can't choose that address, keep it, or give it to a partner to allowlist.

This design lets a customer choose. It adds two resources that work like the network address translation (NAT) gateways and static addresses on other clouds:

- An **`IPAddressPool`** reserves public addresses in a location for your project.
- A **`NATGateway`** sends a network's internet traffic out through one or more pools.

A network names a gateway as its default, and an instance's network interface can name a different one. A workload that needs to choose the exit address for each connection, such as a forward proxy, does so by choosing which private source address it sends from. The workload doesn't need an agent or a platform SDK.

The same two resources cover three cases:

- Addresses dedicated to one project.
- Addresses one project shares with the customer's other projects.
- Platform addresses shared with other customers.

If you never create a gateway, your traffic keeps leaving from the shared platform address, as it does today.

## Motivation

Customers ask to control their egress addresses for four reasons:

- **Partner allowlists.** A partner accepts traffic only from addresses the customer registered with them.
- **A reputation of their own.** A customer that sends a lot of traffic to the same sites doesn't want to share a reputation with strangers, or be rate limited because of someone else's traffic.
- **Many exit addresses for one workload.** A forward proxy or crawler needs hundreds or thousands of exit addresses, and chooses one for each outbound connection. Its clients often choose the exit address by hostname, so the proxy must send each request from a specific address.
- **Different workloads, different addresses.** Two applications on the same network shouldn't have to leave from the same address.

The platform can't do any of this today. Each location has a few NAT translators, and each translator has one shared address per IP family. The data plane decides which translator carries each connection and doesn't publish that choice. For the same reason, the [internet access enhancement](../internet-egress.md) dropped its outbound address field from interface status.

### Goals

1. A project can reserve public egress addresses in a location and keep them until it releases them.
2. A project can send the internet traffic of one network, or of one instance interface, through those addresses.
3. One instance can use many exit addresses and choose one for each connection, using standard socket options and no platform software.
4. Instances on the same network can leave from different addresses.
5. The API reads like the NAT gateways and static addresses engineers use on other clouds. You declare what you want in `spec` and read the result in `status`.
6. Customers create and reference resources only in their own project.
7. The same API supports dedicated addresses, addresses shared between a customer's projects, and platform addresses shared with other customers.
8. IPv4 and IPv6 both work.
9. Operators can tell which project used an exit address and port at a given time, and can cut off one project without affecting other projects on the same address.

### Non-goals

- Bringing your own address ranges. The pool's `source` field leaves room to add this later.
- Inbound connections to egress addresses. [Network load balancers](../network-load-balancers.md) provide inbound public addresses.
- Egress addresses for traffic that leaves through edge proxies. This design covers instance traffic through the NAT translators.
- Rules that allow or deny destinations. Galactic traffic policy already does that.
- Pricing. This design describes quota, but not prices.

## Proposal

### User stories

1. **Forward proxy.** I run a forward proxy on one instance with a thousand dedicated IPv4 exit addresses. My clients choose an exit address by hostname, and the proxy sends each request from the address the client chose.
2. **Partner allowlist.** I give a partner two addresses to allowlist. Every instance on my `prod` network leaves from one of them. The addresses stay the same when instances are replaced or when the platform fails over a translator.
3. **One workload apart.** My batch workload leaves from its own address, so it can't hurt the reputation of my web tier on the same network.
4. **Shared within my organization.** My platform team owns a pool and lets several application projects send through it, so partners allowlist one set of addresses for the whole company.
5. **Static but shared.** I need a published set of addresses I can give to partners, but I don't need addresses of my own. I use the platform's static shared pool.

### Overview

| Resource | Where it lives | Who creates it | What it does |
|---|---|---|---|
| `IPAddressPool` | Your project | You | Reserves public addresses in one location |
| `NATGateway` | Your project | You | Sends traffic from a network or interface out through pools |
| `NATGatewayClass` | Platform catalog, read-only in every project | Operators | Sets the isolation and capacity tier of a gateway |
| `IPAddressPoolShare` | The pool owner's project | The pool's owner | Lets another project use a pool |
| `Network.spec.egress.internet.natGateway` | A field on an existing resource | You | Sets the network's default gateway |
| Instance interface `egress.natGateway` | A field on an existing resource | You | Overrides the network's default for one interface |

The following diagram shows how the resources reference each other. Solid arrows are required references. Dashed arrows are optional.

```mermaid
flowchart LR
  subgraph project["Your project"]
    pool["IPAddressPool<br/>proxy-pool"]
    gw["NATGateway<br/>proxy-egress"]
    net["Network<br/>prod"]
    wl["Workload<br/>interface eth0"]
    gw -- "addresses" --> pool
    gw -- "network" --> net
    net -. "default gateway" .-> gw
    wl -. "override" .-> gw
  end
  subgraph catalog["Platform catalog, read-only in every project"]
    cls["NATGatewayClass"]
    ppool["IPAddressPool<br/>platform-static"]
  end
  gw -- "className" --> cls
  gw -. "or a platform pool" .-> ppool
```

### Address pools

A pool reserves public addresses in one location. It can hold IPv4 addresses, IPv6 addresses, or both. The pool keeps its addresses until you delete it. If you set `reclaimPolicy: Retain`, the project keeps the addresses even after you delete the pool, the same way interface addresses work today.

This example reserves four IPv4 `/24` prefixes, 1,024 addresses in all:

```yaml
apiVersion: networking.datumapis.com/v1alpha
kind: IPAddressPool
metadata:
  name: proxy-pool
spec:
  location: us-central-1
  ipv4:
    prefixes:
      - prefixLength: 24
        count: 4
  ipv6:
    prefixLength: 96
  reclaimPolicy: Retain
status:
  addresses:
    ipv4: [203.0.113.0/24, ...]
    ipv6: [2001:db8:e9::/96]
  conditions:
    - type: Ready
      status: "True"
    - type: Announced
      status: "True"
```

`Announced` is `True` once the location advertises every prefix in the pool to the internet.

A small pool asks for single addresses instead of prefixes:

```yaml
spec:
  location: us-central-1
  ipv4:
    count: 2
```

Network Services allocates pool addresses from IP address management (IPAM) classes in the platform project, the same way it allocates interface and load balancer addresses. Operators add one egress class for IPv4 and one for IPv6.

### NAT gateways

A gateway is a routing resource. It names the network it serves, the pools its addresses come from, and how each connection gets an address.

```yaml
apiVersion: networking.datumapis.com/v1alpha
kind: NATGateway
metadata:
  name: proxy-egress
spec:
  network: { name: prod }
  className: dedicated-capacity
  addresses:
    - pool: proxy-pool
  translation: SourceMapped
  drainSeconds: 350
```

The `translation` field has two values:

- **`Hashed`** (default). The translator assigns each connection an address from the gateway's pools. The choice depends on the interface and the destination, so an interface keeps reaching a destination from the same address while the pools stay the same. NAT gateways on other clouds work this way, and most networks need nothing more.
- **`SourceMapped`**. The workload chooses the exit address by choosing its private source address. For details, see [Pick an exit address for each connection](#pick-an-exit-address-for-each-connection). Use this for forward proxies and other workloads that choose an address for each connection.

`drainSeconds` sets how long an address you remove keeps carrying its open connections before the translator closes them.

### Pick a gateway for a network or an interface

A network names a default gateway. Every interface on the network uses it unless the interface names a different gateway.

```yaml
kind: Network
metadata:
  name: prod
spec:
  egress:
    internet:
      mode: Enabled
      natGateway: { name: partner-egress }
```

To override the default for one interface, set the gateway on the interface in your Compute workload:

```yaml
kind: Workload
spec:
  template:
    spec:
      networkInterfaces:
        - network: { name: prod }
          egress:
            natGateway: { name: proxy-egress }
```

The platform picks a gateway in this order:

```mermaid
flowchart LR
  A{"Does the interface<br/>name a gateway?"} -- yes --> I["Use the interface's gateway"]
  A -- no --> B{"Does the network<br/>name a gateway?"}
  B -- yes --> N["Use the network's gateway"]
  B -- no --> D["Use the shared platform address,<br/>as today"]
```

An interface can only use a gateway that serves its own network. If you name a gateway that serves a different network, the API rejects the change and names both networks in the error.

### Pick an exit address for each connection

Every interface already owns an IPv6 `/96` block, and Galactic configures the whole block on the instance. A `/96` leaves 32 bits for the host part, which is exactly the size of one IPv4 address. With `SourceMapped`, the last 32 bits of the source address are the IPv4 exit address:

| Interface block | Exit address you want | Source address to send from |
|---|---|---|
| `fd00:db8:1:0:1::/96` | `203.0.113.17` | `fd00:db8:1:0:1::203.0.113.17` |
| `fd00:db8:1:0:1::/96` | `203.0.113.42` | `fd00:db8:1:0:1::203.0.113.42` |

RFC 6052 uses the same layout to embed an IPv4 address in an IPv6 destination address. This design applies it to the source instead.

```mermaid
flowchart LR
  subgraph inst["Instance: block fd00:db8:1:0:1::/96"]
    P["Forward proxy"]
    S1["Send from<br/>fd00:db8:1:0:1::203.0.113.17"]
    S2["Send from<br/>fd00:db8:1:0:1::203.0.113.42"]
    P --> S1
    P --> S2
  end
  S1 --> T["NAT translator<br/>reads the last 32 bits"]
  S2 --> T
  T -- "from 203.0.113.17" --> D1["Destination A"]
  T -- "from 203.0.113.42" --> D2["Destination B"]
```

A forward proxy sets up one upstream source address for each exit address, and binds each outbound connection to the source for the exit it wants. Envoy, for example, can use one forward proxy cluster per exit address, each with its own bind address, and pick the cluster from a request header. Nothing on the instance needs to know about the platform.

The instance must treat every address in its block as local. Galactic already configures the whole `/96` on the interface, so on most operating systems one local route for the block is enough. The gateway's status lists each interface's block so you can generate the proxy's configuration from it.

One gateway setting covers every address a workload may use, however many there are. The translator doesn't need a separate entry for each address.

### Send some destinations through other addresses

Most gateways don't need this. If specific destinations must see specific addresses, add rules to the gateway:

```yaml
kind: NATGateway
metadata:
  name: partner-egress
spec:
  network: { name: prod }
  addresses:
    - pool: general-egress
  rules:
    - name: partner-a
      to: [198.51.100.0/24]
      addresses:
        - pool: partner-a-allowlisted
```

Each rule matches destination prefixes. Rules can't overlap. The API rejects two rules that could match the same destination, so rule order never changes the result. Google Cloud NAT rules work the same way. Traffic that matches no rule uses the gateway's top-level `addresses`.

### What you see in status

The gateway's status shows which interfaces it serves, which addresses it uses, and whether it works in each location:

```yaml
kind: NATGateway
status:
  sourceMapping:
    interfaces:
      - instance: proxy-0
        interface: eth0
        sourceBlock: fd00:db8:1:0:1::/96
  locations:
    - location: us-central-1
      addresses:
        ipv4: [203.0.113.0/24, ...]
      attachedInterfaces: 1
      capacity: Normal
  conditions:
    - type: Ready
      status: "True"
```

The network's status shows which gateway the network uses, so you don't have to check every interface:

```yaml
kind: Network
status:
  egress:
    internet:
      natGateway: partner-egress   # or PlatformDefault
```

Each interface reports the gateway it uses. If the gateway can't serve the interface, the interface's `InternetEgressReady` condition becomes `False` and gives a reason.

## Tenancy

### Customers work only in their own project

Network Services and Compute already keep customer resources in the customer's project. They keep platform catalogs, such as runtime classes and instance types, in the platform project, and show a read-only copy in every project. This design follows the same rules:

- Pools, gateways, and shares live in projects.
- Every reference you write points to a resource in the same project. A gateway names a pool in its project, and an interface names a gateway in its project.
- A resource that comes from somewhere else appears in your project as a read-only copy. Platform pools and pools other projects share with you work this way. You reference the copy by name, the same way you reference your own pool.
- Translators, translator pools, and data plane bindings are platform resources. Customers never see them or name them.

```mermaid
flowchart TB
  subgraph platform["Platform project"]
    PC["NATGatewayClass catalog"]
    PP["Platform pools<br/>platform-static"]
  end
  subgraph owner["Project: platform-team"]
    OP["IPAddressPool<br/>corporate-egress"]
    SH["IPAddressPoolShare<br/>to app-a"]
    SH --> OP
  end
  subgraph app["Project: app-a"]
    C1["NATGatewayClass<br/>read-only copy"]
    C2["IPAddressPool platform-static<br/>read-only copy"]
    C3["IPAddressPool corporate-egress<br/>read-only copy"]
    GW["NATGateway"]
    GW --> C1
    GW --> C3
    GW -.-> C2
  end
  PC -- "copied into every project" --> C1
  PP -- "copied into every project" --> C2
  SH -- "copied into app-a only" --> C3
```

### Gateway classes

The gateway's class sets how isolated it is. Operators publish classes in the platform catalog, the same way they publish runtime classes:

| Class | What you get | How the platform provides it |
|---|---|---|
| `shared` (default) | Your own addresses on translators that every customer uses | A connection limit for each gateway on the location's shared translators |
| `dedicated-capacity` | Your own addresses and a guaranteed share of connections and ports | Reserved connection space and port ranges on the shared translators |
| `dedicated-nodes` | Translators no other customer uses | A set of translators reserved for this gateway |

The class doesn't depend on where the addresses come from. A `shared` gateway can use dedicated addresses, and a `dedicated-nodes` gateway can use a pool that another project shared with it.

```yaml
kind: NATGatewayClass   # catalog entry, read-only in every project
metadata:
  name: dedicated-capacity
status:
  description: Reserved connection capacity on shared translators.
  limits:
    connectionsPerGateway: 100000
  availableIn: [us-central-1]
```

Classes other than `shared` depend on your plan, so a project sees only the classes it can use.

### Where a pool's addresses come from

Every pool you can reference reports where its addresses come from:

| `status.source` | Who owns the addresses | Who else uses them | How it appears in your project |
|---|---|---|---|
| `Project` | Your project | Nobody, unless you share the pool | A pool you created |
| `SharedByProject` | Another project, usually in your organization | The owner and the projects it shared with | A read-only copy that names the owner |
| `Platform` | The platform | Other customers | A catalog entry |

A gateway's spec looks the same for every source. It names a pool, and the pool's status says where the addresses come from and what that means for you.

### Share a pool with your other projects

To let another project use your pool, create a share in the project that owns the pool. The owner controls the share and can revoke it.

```yaml
kind: IPAddressPoolShare   # in the owner's project
metadata:
  name: share-with-app-a
spec:
  pool: corporate-egress
  consumer:
    project: app-a
```

The other project then sees a read-only copy of the pool:

```yaml
kind: IPAddressPool        # in app-a, read-only
metadata:
  name: corporate-egress
status:
  source: SharedByProject
  owner:
    project: platform-team
  addresses:
    ipv4: [192.0.2.64/29]
  conditions:
    - type: Granted
      status: "True"
```

Sharing a pool has these effects:

- **The owner and the consumers have different jobs.** The owner pays for the addresses and decides who uses them. Each consumer decides which of its networks send through them.
- **Each project gets its own port blocks on every shared address.** One project can't use up another project's ports, and an address and port still identify one project.
- **Revoking a share drains first.** The consumer's open connections continue for the gateway's `drainSeconds`. Then its interfaces stop reaching the internet, as described in [Interfaces fail closed](#interfaces-fail-closed).

`SourceMapped` works on a shared pool. Two projects can choose the same address at the same time, but each gets its own port blocks, so operators can still tell them apart.

### Platform pools shared with other customers

Platform pools carry the most risk. The platform owns the addresses, many customers use the same ones, and one customer's behavior affects every other customer's reputation. Today's shared default already works this way. This design describes it formally and adds a stable, published pool next to it.

Platform pools hold IPv4 addresses only. IPv6 has enough space to give each project its own range, as described in [IPv4 and IPv6](#ipv4-and-ipv6).

| Pool | How stable | Can partners allowlist it? | Who can use it |
|---|---|---|---|
| `platform-default` | Can change at any time | No | Every network without a gateway, as today |
| `platform-static` | Published list, with notice before any change | Yes, but other customers share it | Customers who choose it in a gateway and have an account in good standing |

You don't reference `platform-default`. It is what "no gateway" means, and the network's status reports it as `PlatformDefault`.

`platform-static` is a catalog entry:

```yaml
kind: IPAddressPool        # catalog entry, read-only in every project
metadata:
  name: platform-static
status:
  source: Platform
  sharing: SharedWithOtherCustomers
  locations:
    - location: us-central-1
      addresses: [192.0.2.0/26]
  publishedList: https://<published-ranges-endpoint>/egress.json
  changeNotice: 30d
  restrictions:
    translation: Hashed
    blockedDestinationPorts: [25]
```

You use it like any other pool. The gateway's status shows which addresses your project gets:

```yaml
kind: NATGateway
spec:
  addresses: [ { pool: platform-static } ]
status:
  locations:
    - location: us-central-1
      assignedAddresses: [192.0.2.4, 192.0.2.19]
```

Each project gets a small, stable set of addresses from the pool, not the whole pool. In the following diagram, a project's set overlaps with only a few other projects. Each project also gets its own port blocks on each address.

```mermaid
flowchart LR
  subgraph pool["platform-static: 64 addresses"]
    A1["192.0.2.4"]
    A2["192.0.2.19"]
    A3["192.0.2.33"]
    A4["192.0.2.50"]
  end
  P1["Project 1"] -- "ports 1024-2047" --> A1
  P1 -- "ports 1024-2047" --> A2
  P2["Project 2"] -- "ports 2048-3071" --> A2
  P2 -- "ports 1024-2047" --> A3
  P3["Project 3"] -- "ports 1024-2047" --> A4
  P3 -- "ports 2048-3071" --> A1
```

Platform pools need these controls:

- **A few addresses per project.** Each project gets a small, stable set, for example 2 of 64 addresses. An abusive customer can only damage the reputation of its own few addresses. An abuse report narrows to the few customers on that address. Partners allowlist only the addresses a customer actually uses.
- **Port blocks per project.** The translator assigns ports on each address in blocks, when a project needs them, up to a limit per project. Large carrier NATs work this way (RFC 6888, RFC 7422). One customer can't use up an address's ports, and operators only need to log block assignments, not every connection.
- **Rate limits per project.** Limits on new connections per second, packets per second, and bandwidth.
- **Outbound port 25 blocked.** Shared addresses can't send mail by default, as on most clouds. Customers can ask for a review to unblock it.
- **Fast removal of one customer.** Operators can take away one project's port blocks without affecting anyone else on the address. Suspending a project does the same for the whole account.
- **Reputation monitoring.** Operators check every platform address against the main blocklists. They retire a damaged address with the published notice and move its customers to a spare, so each pool keeps spare addresses.
- **`Hashed` translation only.** If customers could choose shared addresses, one customer could concentrate its traffic on one address.
- **Clear warnings.** Status and docs say that allowlisting these addresses also admits other customers, and that partners should require authentication rather than trust the address alone.
- **A simple upgrade path.** A customer that outgrows shared addresses points its gateway at a pool of its own. Nothing else changes.

## Architecture

### One connection, end to end

The following diagram follows one connection from a forward proxy that uses `SourceMapped` to an IPv4 destination. Green boxes are new. The table under the diagram shows the addresses at each step.

![Dedicated IPv4 egress for a workload, one connection end to end, with the addresses at each step](dedicated-egress.svg)

1. The proxy sends from `fd00:db8:1:0:1::203.0.113.17` to the destination's DNS64 address, `64:ff9b::198.51.100.10`. DNS64 gives IPv4-only destinations an IPv6 address the instance can reach.
2. The worker node checks that the source is inside the interface's block, then sends the packet over the Galactic fabric to the location's NAT translators.
3. The translator reads the interface's gateway binding. The binding says the interface uses `SourceMapped` and lists the prefixes it may exit from. `203.0.113.17` is in one of them.
4. The translator converts the packet to IPv4, from `203.0.113.17` to `198.51.100.10`, and sends it to the internet. It may change the source port.
5. The location announces `203.0.113.0/24`, so the reply returns to the translator. The translator reverses the conversion and sends the reply back over the fabric.
6. The destination saw `203.0.113.17`, the address the proxy chose.

### How a translator picks the exit address

The platform makes these decisions for every new connection. The worker node applies traffic policy, and the translator makes the rest of the decisions:

```mermaid
flowchart TB
  S["New outbound connection"] --> TP{"Does traffic policy<br/>allow internet access?"}
  TP -- no --> X["Drop"]
  TP -- yes --> B{"Does the interface<br/>have a gateway binding?"}
  B -- no --> DEF["Use the shared<br/>platform address"]
  B -- yes --> U{"Can the gateway serve<br/>this location?"}
  U -- no --> FC["Drop and report<br/>InternetEgressReady=False"]
  U -- yes --> R{"Does a gateway rule<br/>match the destination?"}
  R -- yes --> RP["Use the rule's pools"]
  R -- no --> GP["Use the gateway's pools"]
  RP --> M{"Translation mode"}
  GP --> M
  M -- Hashed --> H["Pick an address from<br/>interface and destination"]
  M -- SourceMapped --> SM{"Are the last 32 bits<br/>of the source in the pools?"}
  SM -- yes --> E["Use that address"]
  SM -- no --> H
  H --> PB["Assign a port from<br/>the project's port block"]
  E --> PB
```

### From the API to the data plane

The following diagram shows which resources each component writes, from the customer's project down to the translators. Resource names match the API tables in [APIs this feature depends on](#apis-this-feature-depends-on).

```mermaid
flowchart TB
  subgraph proj["Project control plane"]
    P["IPAddressPool"]
    G["NATGateway"]
    N["Network"]
    W["Workload"]
  end
  subgraph plat["Platform control plane"]
    IC["IPClaim<br/>one per pool prefix"]
    IPP["IPPool<br/>egress ranges per location"]
    NC["NetworkContext<br/>one per network and location"]
    NIC["NetworkInterfaceClaim<br/>and NetworkInterface"]
    RC["ResourceClaim<br/>quota"]
  end
  subgraph cell["Cell"]
    VA["VPCAttachment<br/>unchanged"]
    TPB["TrafficPolicy and<br/>TrafficPolicyBinding<br/>unchanged"]
    NGB["NATGatewayBinding<br/>new, one per attachment"]
    NAP["NATAddressPool<br/>new, one per pool and location"]
    ES["EgressShard<br/>one per translator"]
    ADV["BGPAdvertisement<br/>one per pool and location"]
  end
  P -- "Network Services creates" --> IC
  IC -- "allocated from" --> IPP
  P -- "quota" --> RC
  G --> NC
  N --> NC
  W -- "Compute creates" --> NIC
  NIC --> VA
  NC --> NGB
  NIC --> NGB
  VA -. "same name" .- NGB
  VA -. "same name" .- TPB
  P --> NAP
  NGB -- "names" --> NAP
  NAP -- "selects by label" --> ES
  NAP --> ADV
```

1. **Pool.** Network Services creates one `IPClaim` for each prefix the pool asks for, against the egress `IPClass`. IPAM allocates each claim from an `IPPool` that operators load with routable egress ranges for the location. The pool becomes `Ready` when every claim is bound.
2. **Gateway and network.** Network Services checks each gateway's pools, access, and class. It writes the network's gateway into each location's `NetworkContext`, next to the internet mode the context already carries.
3. **Interface.** Compute copies the interface's `egress.natGateway` to the `NetworkInterfaceClaim` it already creates. The bound `NetworkInterface` carries the setting and the interface's `/96` block to the cell.
4. **Cell.** Before the instance starts, the Network Services cell controller writes a `NATGatewayBinding` with the same name as the interface's `VPCAttachment`, next to the `TrafficPolicyBinding` it already writes.
5. **Translator pools.** Network Services writes one `NATAddressPool` for each customer pool and location, and one `BGPAdvertisement` for its prefixes. The `NATAddressPool` selects `EgressShard` translators by label.
6. **Galactic.** The translators load the bindings and pools, and each translator reports what it applied. Status flows back to the binding, then to the interface, gateway, and pool.

## APIs this feature depends on

This feature adds two Galactic APIs and four Network Services APIs. It also changes a few fields on existing resources, and uses IPAM, quota, IAM, and location APIs as they are.

```mermaid
flowchart TB
  subgraph customer["Customer-facing APIs"]
    direction LR
    C1["networking.datumapis.com<br/>IPAddressPool, NATGateway,<br/>IPAddressPoolShare (new)<br/>NATGatewayClass (new, catalog)<br/>Network, NetworkInterfaceClaim (changed)"]
    C2["compute.datumapis.com<br/>Workload, Instance (changed)"]
  end
  subgraph platform["Platform APIs"]
    direction LR
    M1["ipam.miloapis.com<br/>IPClass, IPPool, IPClaim (used)"]
    M2["quota.miloapis.com<br/>ResourceRegistration, ResourceClaim,<br/>GrantCreationPolicy (used)"]
    M3["iam.miloapis.com<br/>ProtectedResource, Role (used)"]
    M4["networking.datumapis.com<br/>NetworkContext, NetworkInterface (changed)"]
  end
  subgraph galactic["Galactic APIs, galactic.datumapis.com"]
    direction LR
    G1["NATGatewayBinding,<br/>NATAddressPool (new)"]
    G2["EgressShard (status adds pools)<br/>BGPAdvertisement (used)"]
    G3["VPCAttachment, TrafficPolicy,<br/>TrafficPolicyBinding (unchanged)"]
  end
  customer --> platform --> galactic
```

### Summary of every API

| API | Group | Owner | Change | Role in this feature |
|---|---|---|---|---|
| `IPAddressPool` | `networking.datumapis.com` | Network Services | New | Reserves public egress addresses in a location |
| `NATGateway` | `networking.datumapis.com` | Network Services | New | Sends a network's internet traffic through pools |
| `NATGatewayClass` | `networking.datumapis.com` | Network Services | New, catalog | Isolation and capacity tier |
| `IPAddressPoolShare` | `networking.datumapis.com` | Network Services | New | Grants another project use of a pool |
| `Network` | `networking.datumapis.com` | Network Services | Changed | Default gateway in spec, effective gateway in status |
| `NetworkInterfaceClaim`, `NetworkInterface` | `networking.datumapis.com` | Network Services | Changed | Interface override in spec, effective gateway and source block in status |
| `NetworkContext` | `networking.datumapis.com` | Network Services | Changed | Carries the network's gateway to each location |
| `Workload`, `Instance` | `compute.datumapis.com` | Compute | Changed | Interface override in spec, effective gateway in status |
| `IPClass`, `IPPool`, `IPClaim` | `ipam.miloapis.com` | Milo IPAM | Used, new class objects | Allocates pool prefixes |
| `ResourceRegistration`, `ResourceClaim`, `GrantCreationPolicy` | `quota.miloapis.com` | Milo | Used, new registrations | Limits addresses, gateways, and classes |
| `ProtectedResource`, `Role` | `iam.miloapis.com` | Milo | Used, new objects | Permissions, including `use` on pools |
| `Location` | `locations.miloapis.com` | Milo | Used | Where a pool's addresses live |
| `NATGatewayBinding` | `galactic.datumapis.com` | Galactic | New | Per-interface translation settings |
| `NATAddressPool` | `galactic.datumapis.com` | Galactic | New | Prefixes, limits, and translators for one pool in one location |
| `EgressShard` | `galactic.datumapis.com` | Galactic | Status only | One translator; reports the pools it applied |
| `BGPAdvertisement` | `galactic.datumapis.com` | Galactic | Used | Announces pool prefixes from the location |
| `VPCAttachment` | `galactic.datumapis.com` | Galactic | Unchanged | Names the binding and carries the interface's block |
| `TrafficPolicy`, `TrafficPolicyBinding` | `galactic.datumapis.com` | Galactic | Unchanged | Decides whether traffic may reach the internet |
| `NetworkEgressPolicy` | `galactic.datumapis.com` | Galactic | Not used | See [Existing Galactic APIs](#existing-galactic-apis) |

### New Galactic APIs

[datum-cloud/galactic#1863](https://github.com/datum-cloud/galactic/issues/1863) tracks the Galactic work. Galactic adds two resources. Customers never see them. The Network Services cell controller writes them, and operators can write them by hand for the first slice in the [Rollout plan](#rollout-plan).

#### `NATGatewayBinding`

A `NATGatewayBinding` tells the translators how to translate one interface's internet traffic. It has the same name and namespace as the interface's `VPCAttachment`, the same way `TrafficPolicyBinding` does. An attachment with no binding uses the shared translator address, as today.

```yaml
apiVersion: galactic.datumapis.com/v1alpha1
kind: NATGatewayBinding
metadata:
  name: att-7f3k2   # same name as the VPCAttachment
  namespace: tenant-namespace
spec:
  tenant:
    project: example-project
    network: prod
    interface: proxy-0/eth0
  sourcePrefix: fd00:db8:1:0:1::/96
  translation: SourceMapped        # or Hashed
  addressPools:
    - name: example-project-proxy-pool-us-central-1
  rules:
    - name: partner-a
      to: [198.51.100.0/24]
      addressPools:
        - name: example-project-partner-a-us-central-1
  drainSeconds: 350
status:
  observedGeneration: 3
  translators:
    - name: translator-a
      state: Applied               # Applied, Pending, or Failed
      observedGeneration: 3
    - name: translator-b
      state: Applied
      observedGeneration: 3
  conditions:
    - type: Ready
      status: "True"
```

- `tenant` identifies the customer for attribution. Translators write it into every port block log record.
- `sourcePrefix` is the interface's block. The worker node's source check uses the same block.
- `addressPools` and `rules` name `NATAddressPool` resources in the translators' namespace. Rules can't overlap, and the API rejects bindings whose rules do.
- `status.translators` lists each translator that can serve the attachment and whether it applied this generation, the same way `TrafficPolicyBinding` reports each node.
- The binding applies in every traffic policy mode, including `Off` and `Audit`, because it chooses an address rather than allowing or denying traffic.

#### `NATAddressPool`

A `NATAddressPool` gives a set of translators prefixes they may translate to, and the limits that apply to them. It lives in the same namespace as the location's `EgressShard` resources.

```yaml
apiVersion: galactic.datumapis.com/v1alpha1
kind: NATAddressPool
metadata:
  name: example-project-proxy-pool-us-central-1
  namespace: egress
spec:
  shardSelector:
    matchLabels:
      galactic.datumapis.com/egress-pool: default
  ipv4Prefixes: [203.0.113.0/24]
  ipv6Prefixes: [2001:db8:e9::/96]
  addressClaimRefs:
    - project: platform-project
      namespace: egress
      name: example-project-proxy-pool-ipv4-0
  sharing: Exclusive               # or PortBlocks
  portBlocks:
    size: 1024
    maxBlocksPerTenant: 64
  capacity:
    reservedConnections: 100000    # from the gateway class
  limits:
    newConnectionsPerSecondPerTenant: 2000
  blockedDestinationPorts: [25]
status:
  shards:
    - name: translator-a
      state: Applied
      connections: 4120
    - name: translator-b
      state: Applied
      connections: 0
  conditions:
    - type: Ready
      status: "True"
```

- `shardSelector` picks translators with the existing `EgressShard` labels. The `dedicated-nodes` class uses a pool label that only its own translators carry.
- `sharing: Exclusive` gives one tenant the whole port range. `PortBlocks` hands out port blocks per tenant, for pools shared between projects or with other customers.
- `addressClaimRefs` point back to the IPAM claims that hold the prefixes, the same way `EgressShard` records its own address claims.
- A translator accepts replies for every prefix in every pool it applied. When a prefix is removed, the translator keeps serving open connections for the binding's drain time.

### Existing Galactic APIs

| API | How this feature uses it | Change |
|---|---|---|
| `EgressShard` | One per translator. `NATAddressPool` selects shards by their existing pool and cell labels. Each shard keeps its own shared address for traffic without a binding. | Status adds the pools the shard applied |
| `VPCAttachment` | Its name is the binding's name. It carries the interface's block. | None |
| `TrafficPolicy`, `TrafficPolicyBinding` | Still decide whether an interface may reach the internet. The translators only see traffic that traffic policy allowed. | None |
| `BGPAdvertisement` | Announces each pool's prefixes from the location's edge routers, with the same preference for the primary translator the shared address uses today. | None to the API |
| `NetworkEgressPolicy` | Not used. Traffic policy replaced it for turning internet access on and off, and this design doesn't revive it. | None |

Galactic also needs data plane changes that have no API of their own:

- **Tenant identity in connection tracking.** The translator must record which tenant owns each connection so that port blocks, limits, and logs work per tenant.
- **Port block assignment and logging.** Each block assigned or released produces one log record with the address, port range, tenant, and times.
- **Source checks on worker nodes.** Drop packets whose source isn't inside the sending attachment's block. For details, see [Source checks](#source-checks).

### Network Services APIs

New resources, all in `networking.datumapis.com`, are described in [Proposal](#proposal) and [Tenancy](#tenancy): `IPAddressPool`, `NATGateway`, `NATGatewayClass`, and `IPAddressPoolShare`.

Changed resources:

| Resource | Field | Change |
|---|---|---|
| `Network` | `spec.egress.internet.natGateway` | New. The network's default gateway. |
| `Network` | `status.egress.internet.natGateway` | New. The gateway the network uses, or `PlatformDefault`. |
| `NetworkInterfaceClaim` | `spec.egress.internet.natGateway` | New. The interface's override. It sits next to the existing `mode` field, which still accepts only `Inherit`. |
| `NetworkInterface` | `spec.egress.internet.natGateway` | New. Copied from the claim. |
| `NetworkInterface`, `NetworkInterfaceClaim` | `status.egress.internet` | New. The effective gateway, translation mode, and source block. |
| `NetworkContext` | `spec.egress.internet.natGateway` | New. The network's default gateway for one location, next to the existing `mode`. |

`InternetEgressReady` on the interface gains the reasons in [Interfaces fail closed](#interfaces-fail-closed).

### IPAM APIs

Network Services uses the Milo IPAM API, `ipam.miloapis.com`, the same way it already does for interface and load balancer addresses.

| Resource | How this feature uses it |
|---|---|
| `IPClass` | Operators add two classes in the platform project: one for IPv4 egress prefixes and one for IPv6 egress prefixes. Network Services config names them, as it names the load balancer classes today. |
| `IPPool` | Operators load each location's routable egress ranges into pools for those classes. |
| `IPClaim` | Network Services creates one claim for each prefix or address an `IPAddressPool` asks for. The claim's `reclaimPolicy` follows the pool's. |

```yaml
apiVersion: ipam.miloapis.com/v1alpha1
kind: IPClaim
metadata:
  name: example-project-proxy-pool-ipv4-0
spec:
  className: datum-egress-public-ipv4
  ipFamily: IPv4
  prefixLength: 24
  reclaimPolicy: Retain
status:
  phase: Bound
  allocatedCIDR: 203.0.113.0/24
```

### Compute APIs

| Resource | Field | Change |
|---|---|---|
| `Workload` | `spec.template.spec.networkInterfaces[].egress.natGateway` | New. Copied to every instance's interface claim. |
| `Instance` | `spec.networkInterfaces[].egress.natGateway` | New. Copied to the interface claim. |
| `Instance` | `status.networkInterfaces[].egress` | New. The effective gateway and the interface's source block, so the workload can be configured from it. |

The instance runtime doesn't change. The guest already receives the whole `/96`.

### Quota, IAM, and location APIs

| Resource | Group | How this feature uses it |
|---|---|---|
| `ResourceRegistration` | `quota.miloapis.com` | Registers IPv4 egress addresses, IPv6 egress prefixes, gateways, and one resource per gateway class. |
| `ResourceClaim` | `quota.miloapis.com` | Created when a pool or gateway is created. A pool claims one unit per IPv4 address. |
| `GrantCreationPolicy` | `quota.miloapis.com` | Grants each plan its limits. A zero grant hides a gateway class or platform pool from that plan. |
| `ProtectedResource` | `iam.miloapis.com` | Registers the four new resources, including a separate `use` permission on `IPAddressPool`. |
| `Role` | `iam.miloapis.com` | Adds the new permissions to the existing network roles, and adds a role that can only use pools. |
| `Location` | `locations.miloapis.com` | A pool's `spec.location` uses the same location reference as `NetworkContext`. |

## Design details

### IPv4 and IPv6

Instances reach IPv4 destinations through DNS64 and NAT64, as they do today. With `SourceMapped`, the last 32 bits of the source are the IPv4 exit address.

IPv6 destinations see the pool's IPv6 prefix. With `SourceMapped`, the translator keeps the last 32 bits of the source and replaces the rest with the pool's IPv6 `/96`. A workload that sends from `...::203.0.113.17` leaves from `203.0.113.17` to IPv4 destinations and from `2001:db8:e9::203.0.113.17` to IPv6 destinations. One source address gives a predictable exit address in both families. RFC 6296 describes the same kind of prefix swap.

| Pool holds | IPv4 destinations see | IPv6 destinations see |
|---|---|---|
| IPv4 and IPv6 | A pool IPv4 address | A pool IPv6 address |
| IPv4 only | A pool IPv4 address | The shared platform IPv6 address, and the gateway's status says so |
| IPv6 only | The shared platform IPv4 address, and the gateway's status says so | A pool IPv6 address |

For platform pools, each project gets its own IPv6 `/64` instead of a share of a common range. IPv6 space is cheap, so each project keeps its own reputation without port blocks.

### Traffic policy and NAT gateways do different jobs

Galactic traffic policy decides whether an interface may reach the internet, and which destinations it may reach. The NAT gateway decides which address that traffic leaves from. The two can't conflict, because the gateway only sees traffic that traffic policy already allowed.

An earlier draft added a NAT action to traffic policy rules. This design drops that idea for three reasons:

- **Different owners.** Security teams own traffic policy, and network teams own egress addresses. Putting both in one ordered rule list means reordering a rule can quietly change an exit address.
- **Different lifecycles.** Traffic policy can be off or in audit mode in a cell, but an exit address must apply in every mode.
- **Not what engineers expect.** No major cloud puts source NAT in security policy. AWS, Google Cloud, and Azure all model it as a gateway or router that a network points at.

To let an interface reach only some destinations, write traffic policy. The gateway sends whatever traffic policy allows through its pools.

### Sources that don't name a pool address

With `SourceMapped`, a workload can send from a source whose last 32 bits aren't in any of the gateway's pools, such as the interface's ordinary address. The translator uses `Hashed` for that connection, over the same pools. It never falls back to the shared platform address, because you chose this gateway.

Dropping that traffic instead would catch a misconfigured proxy early. It would also break DNS, package updates, and health checks from the same instance. [Open questions](#open-questions) lists this choice.

### Interfaces fail closed

If an interface's gateway can't serve it, the interface doesn't quietly fall back to the shared address, because that would break the allowlists you created the gateway for. Instead, the translator drops the interface's internet traffic, and the interface's `InternetEgressReady` condition becomes `False` with one of these reasons:

| Reason | Meaning |
|---|---|
| `NATGatewayNotFound` | The named gateway doesn't exist. |
| `NoAddressesInLocation` | None of the gateway's pools has addresses in the interface's location. |
| `PoolNotGranted` | The owner revoked a shared pool, or never granted it. |
| `CapacityExhausted` | The gateway reached its class's limit. |

If you'd rather keep internet access than keep a fixed address, leave the gateway unset and use the platform default.

### Changes to running workloads

You can change gateway, network, and interface egress settings while instances run. A change updates the cell's bindings:

- New connections use the new path immediately.
- Open connections keep their address until they close or the gateway's `drainSeconds` ends, whichever is first.
- Removing a prefix from a pool drains the same way.

The default `drainSeconds` is 350, which matches the AWS NAT gateway.

### Source checks

`SourceMapped` trusts the source address to name the exit address. So a workload must not be able to send from another interface's block. Worker nodes drop any packet whose source isn't inside the sending interface's own block. Without this check, one customer could leave from another customer's dedicated addresses. `SourceMapped` can't ship until this check does.

### Capacity and fairness

All tenants on a translator share its connection table and each address's ports. The gateway's class decides how much of them a gateway can use:

- A `shared` gateway has a connection limit, so it can't fill the table.
- A `dedicated-capacity` gateway has reserved table space and port ranges.
- A `dedicated-nodes` gateway has translators of its own.

Each dedicated address has its full port range for each destination. So a pool of thousands of addresses carries far more connections to one destination than the shared address can. The connection table becomes the limit, not the ports.

The gateway's status reports capacity as `Normal`, `Constrained`, or `Exhausted`. Operators alert on the translators' own metrics.

### Attribution

Operators must be able to answer "who sent this?" from an exit address, a port, and a time. Every translator logs each port block it assigns or releases, with the address, port range, project, network, interface, start time, and end time. An operator tool answers the question from those logs and keeps them for a stated period.

- A dedicated address identifies one project.
- A platform address identifies the few projects that share it, and the port block identifies one of them.

The [internet access enhancement](../internet-egress.md) lists attribution for each network as a launch blocker. Port block logs close that gap for today's shared default too, so they come first in the [Rollout plan](#rollout-plan).

### Route announcements

Operators, not customers, announce a pool's prefixes from its location. When a location has more than one translator, every translator that can serve the pool carries the same prefixes, and the announcement prefers the primary translator, as it does for the shared address today. Geolocation feeds (RFC 8805), routing registry entries, and RPKI records for egress prefixes are operator work outside this API. The pool's `Announced` condition reports when its prefixes are reachable.

### Quota and access control

- **Quota.** Each project has a quota for IPv4 addresses in pools, for gateways, and for each gateway class. IPv6 pools have a separate, larger quota.
- **Permissions.** Using a pool in a gateway needs a separate `use` permission on the pool, as on other clouds. A network team can let an application team use a pool without letting it change the pool. Creating an `IPAddressPoolShare` needs admin permission on the pool.
- **Plans.** Gateway classes and platform pools depend on your plan and account standing.

## Rollout plan

Each phase builds on the one before it.

```mermaid
flowchart LR
  P1["1. Attribution and fairness<br/>on the shared default"] --> P2["2. Dedicated addresses,<br/>set by operators"]
  P2 --> P3["3. Customer API for<br/>dedicated pools"]
  P3 --> P4["4. Share pools<br/>between projects"]
  P3 --> P5["5. Platform<br/>static pool"]
  P3 --> P6["6. dedicated-nodes<br/>class"]
```

1. **Attribution and fairness on today's shared default.** Connection tracking per project, port blocks, block logs, and per-project limits on the existing shared translators. This closes the attribution launch blocker, and every later phase needs it.
2. **Dedicated addresses, set by operators.** The first Galactic slice in galactic#1863: translator pools, gateway bindings, and source checks, set by operators for one workload in one location. This proves `SourceMapped` end to end with a forward proxy before any customer API exists.
3. **Customer API for dedicated pools.** `IPAddressPool` and `NATGateway` with the `shared` and `dedicated-capacity` classes, the network and interface fields, quota, and permissions.
4. **Pools shared between projects.** `IPAddressPoolShare` and the read-only copies.
5. **The platform static pool.** `platform-static`, its published list and change feed, address sets per project, reputation monitoring, and the port 25 block.
6. **The `dedicated-nodes` class**, when a customer needs translators of its own.

Each phase ships in the staging lab first and passes the same checks:

- A destination sees the expected address.
- Replies return to the instance.
- A translator failover keeps the address.
- Traffic from any other workload never leaves from a dedicated address.

## Drawbacks

- **More resources in each cell.** Every interface on a gateway gets one more cell resource. This matches the per-interface model Galactic already uses for traffic policy.
- **Choosing an exit address by source address is new.** Engineers know NAT gateways, but choosing an exit address through the last bits of a source address is specific to this platform. The gateway's status lists each interface's block so nobody has to work it out, and `Hashed` stays the default.
- **Failing closed can surprise you.** If a gateway has no addresses in a location, its interfaces there lose internet access instead of falling back. The condition reasons aim to make the cause obvious.
- **Platform pools carry abuse risk.** Only operations can manage it. The controls in [Platform pools shared with other customers](#platform-pools-shared-with-other-customers) are required before launch.

## Alternatives

- **A NAT action in traffic policy.** Dropped. For details, see [Traffic policy and NAT gateways do different jobs](#traffic-policy-and-nat-gateways-do-different-jobs).
- **An egress policy that selects workloads by label.** Cilium, OpenShift, Antrea, and Calico select workloads by label and assign them an egress address. When two selectors match the same workload, the result is undefined or random. This approach also doesn't read like a cloud NAT gateway, and the platform doesn't copy instance labels to where the translators could use them. Naming a gateway on the interface or network is clearer.
- **One public address per interface.** The interface's existing `addresses` field maps one external address onto the interface, with at most four per interface. It doesn't scale to thousands of exit addresses, and it implies inbound access that this design doesn't want.
- **Running the proxy at the edge.** A managed forward proxy at the edge would avoid translator changes. Customers want to run their own proxy on Compute, with their own logic.
- **Routing each network to its own translators.** Galactic closed earlier attempts at egress routing per network. Choosing addresses on the shared translators, with dedicated translators only as a class, reuses paths that work today.

## Open questions

1. **Unmatched sources with `SourceMapped`.** Should the translator use `Hashed` over the gateway's pools (proposed), or drop the traffic?
2. **Capacity sizing.** How much table space should a `dedicated-capacity` gateway reserve, and how does a customer ask for more?
3. **Source checks today.** Do worker nodes already drop traffic sent from another interface's block? If not, source checks block phase 2.
4. **Platform pool sizes.** How many `platform-static` addresses does each project get, and how many spares does each location keep?
5. **Change notice.** Is 30 days right for `platform-static`, and how do operators announce an emergency retirement?
6. **Gateways in several locations.** Should a gateway list pools per location, or use every pool that has addresses in the interface's location (proposed)?

## References

- [Internet access for a network](../internet-egress.md): the internet mode this design builds on, and the attribution launch blocker
- [A network interface a workload can be handed](../network-interfaces.md): the interface claim and its egress placeholder
- [A network in every location it is used](../network-in-every-location.md): the per-location context that carries the network's gateway
- [Network load balancers](../network-load-balancers.md): inbound public addresses
- [datum-cloud/galactic#1863](https://github.com/datum-cloud/galactic/issues/1863): Galactic data plane work
- AWS NAT gateways, Google Cloud NAT rules, and Azure NAT Gateway: the gateway model this API follows
- RFC 6052 (IPv4-embedded IPv6 addresses), RFC 6146 (stateful NAT64), RFC 6296 (IPv6 prefix translation), RFC 4787 and RFC 5382 (NAT behavior), RFC 6888 and RFC 7422 (carrier NAT port blocks and logging), RFC 8805 (geolocation feeds)
