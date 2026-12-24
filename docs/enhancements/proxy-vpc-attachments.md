# Proxy VPC attachments

Envoy proxies that reach backends through Galactic need a `VPCAttachment` on
the cluster they run on. The `galactic-proxyattachment` controller in the
cell process creates them, on the edge cluster the proxies run on. It is off
unless `galactic.proxyAttachments.enabled` is set, and it needs
`galactic.proxyAttachments.namespace` and
`galactic.proxyAttachments.gatewayAddressPrefix`.

Turning the setting off removes what it created: with `enabled` false and a
`namespace` set, the controller watches only its own attachments and deletes
them after the grace period. Leave `namespace` unset to run no controller.

## What it creates

One attachment per proxy node and VPC, for every VPC that an HTTPProxy route on
this cluster reaches. The controller resolves each VPC backend of each HTTPProxy
replica with the extension server's own resolver (`VPCBackendTenants`), so an
attachment exists exactly where the extension server binds a route to a VPC.
That includes a backend in another cell, whose slice reaches this edge as a copy
the write-back published, as long as the resolver trusts the copy. A VPC with
backends but no route here gets no attachment. A replacement pod on the same
node updates `status.podName` on the existing attachment. When two pods share a
node, the attachment goes to the one that is Ready and not terminating, then to
the newest, so a surge rollout keeps VPC traffic on the serving pod until its
replacement passes readiness.

The controller patches `status.vpc`, `status.vpcAttachment` and
`status.podName`, and never `status.node`. The data plane owns that field.

## Deletion grace period

An attachment whose proxy pod vanished, or whose VPC lost its last backend, is
not deleted at once. The controller stamps the attachment with the
`galactic.datumapis.com/proxy-pending-deletion` annotation (RFC 3339 time) and
requeues. It deletes the attachment once
`galactic.proxyAttachments.deletionGracePeriod` (default 30s) has passed. If the
pod or a backend returns first, the annotation is removed and the attachment
and its identifier are kept. The timestamp lives on the attachment, so it
survives a restart. The same path covers the last backend of a VPC and an
attachment left behind after the setting is turned off.

## Decisions

### Cluster and namespace

The controller runs in the cell process and uses its local cluster. The Envoy
pods run on the edge clusters, where only the cell process runs. The hub (the
Karmada control plane) has neither the proxy pods nor the `VPCAttachment` CRD,
so a controller wired to it would create nothing. On the edge cluster the proxy
pods, the workload backends and the workload attachments are all local.

The attachment lives in the namespace of the proxy pods
(`galactic.proxyAttachments.namespace`, required). That is where the sidecar and
the Galactic controller look.

`spec.vpc.name` is `vpc-` followed by the VPC identifier as zero-padded
lower-case hex.

### Attachment identifier band

`status.vpcAttachment` is 16 bits. Proxies probe the band `0xFC00` to `0xFFFE`.
Workload identifier derivation (`VPCAttachmentBase62For`) is unchanged, so it
can also land in the band.

To avoid a clash the controller seeds the taken set from every `VPCAttachment`
on the cluster for the VPC, proxy-labelled or not, and probes the band around
it. The workload allocator does the same in the other direction: it skips
identifiers held by NetworkAttachmentDefinitions and by `VPCAttachment`s in the
same VPC (`status.vpc`, or the VPC label). That lookup runs whether or not the
proxy controller is enabled. Proxies and workloads now share a cluster, so both
sides see every attachment and the clash is closed on a cluster. Two clusters
can still pick the same value in a VPC, which is harmless because an attachment
is local to its cluster.

### Orphaned attachments

Attachments carry no owner reference. The controller finds its own by namespace
and by the value of the `galactic.datumapis.com/proxy` label, which is a hash of
`proxyName`. Changing `namespace` or `proxyName`, or turning
`galactic.enabled` off, leaves the attachments of the earlier settings in place
with their VPC access, because no controller looks for them any more. Before
making such a change, set `galactic.proxyAttachments.enabled` to false and wait
for the grace period so the controller removes them. Afterwards, sweep any that
remain: list `VPCAttachment`s with the label key `galactic.datumapis.com/proxy`
and delete the ones that no running configuration owns.

### Gateway address

Addresses are `/128` host addresses drawn from
`galactic.proxyAttachments.gatewayAddressPrefix`, derived from a hash of the VPC,
node and attempt. The prefix must be unique per cell. The hash takes only the VPC and node name,
so two cells that share a node name and a `gatewayAddressPrefix` derive the same
`/128` in a VPC. Give each cell its own prefix, or make sure node names are
unique across cells. An attachment keeps the address it was created with. A new
attachment skips any address another proxy attachment in the same VPC holds, so
two proxies in one VPC never share an address. The same address in different
VPCs is allowed, because each VPC has its own VRF.

### Cluster access

The cell role already grants `vpcattachments` and `vpcattachments/status` to the
NetworkInterface reconciler, and `endpointslices`. This change adds `pods` (get,
list, watch) to that role; the role already reads `httpproxies` and
`namespaces`, which the route resolution needs. The controller adds no `VPCAttachment` grant of its
own. The role is cluster-wide, so the controller's writes are confined to the
proxy namespace by its own filter, not by RBAC.

The `VPCAttachment` CRD (`galactic.datumapis.com`) is not vendored here. The
Galactic install on the edge cluster provides it.

## When the controller reconciles

Desired state is global to the cluster, so every event maps to one request. The
controller watches the inputs the extension server's VPC binding resolves a
route from, and wakes on the same events: HTTPProxy replicas, proxy pods,
EndpointSlices that carry the tenant-id label or the upstream-owner label (the
edge copy of the slice built for a networkService backend carries only the
latter), and Namespaces, because whether a copy of a slice from another cell is
trusted depends on the namespace's cluster label. Proxy pods are read through a
cache limited to the proxy namespace and pod selector. A failure for one VPC
(an identifier over 48 bits, an exhausted identifier band or gateway prefix) is
reported at the end of the pass and does not stop the other VPCs or the
deletion of attachments no longer wanted.

## Scope: which VPCs a proxy is attached to

Attachments follow the routes. A proxy node is attached only to VPCs that an
HTTPProxy on its cluster routes to, so the shared Envoy fleet is not authorized
into tenant networks that no route on that edge uses. The scope is per cluster,
not per proxy node: every proxy node matching the namespace and pod selector
gets the attachments for every routed VPC on its cluster. Another Envoy fleet in
the proxy namespace that matches the pod selector is treated the same way, so
keep the selector specific to the fleet.

## Known gap: readiness window

The attachment moves to a replacement pod once that pod is Ready, but that pod
already receives traffic before its VPC interface exists. Closing the window
needs a readiness gate on the proxy pod, or waiting until the data plane reports
the interface. It is left as a follow-up.
