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

One attachment per proxy node and VPC, for every VPC that has at least one
backend EndpointSlice on the cluster (a slice with the galactic tenant-id label and
endpoints; the copies the write-back publishes to the hub are skipped). A replacement pod on the same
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

### Gateway address

Addresses are `/128` host addresses drawn from
`galactic.proxyAttachments.gatewayAddressPrefix`, derived from a hash of the VPC,
node and attempt. An attachment keeps the address it was created with. A new
attachment skips any address another proxy attachment in the same VPC holds, so
two proxies in one VPC never share an address. The same address in different
VPCs is allowed, because each VPC has its own VRF.

### Cluster access

The cell role already grants `vpcattachments` and `vpcattachments/status` to the
NetworkInterface reconciler, and `endpointslices`. This change adds `pods` (get,
list, watch) to that role. The controller adds no `VPCAttachment` grant of its
own. The role is cluster-wide, so the controller's writes are confined to the
proxy namespace by its own filter, not by RBAC.

The `VPCAttachment` CRD (`galactic.datumapis.com`) is not vendored here. The
Galactic install on the edge cluster provides it.

## Open decision: which VPCs a proxy is attached to

Today a proxy node gets an attachment into every VPC that has a backend on its
cluster. The shared Envoy fleet is therefore authorized into each of those
tenants' networks, and any other Envoy fleet in the proxy namespace that matches
the pod selector is treated the same way. The alternative is to attach only the
VPCs that the node's gateways route to. That needs the gateway and route state
from the hub, which the cell does not have today. This is not decided, and the
setting stays off until it is: either scope the attachments, or record here that
fleet-wide access is intended.
