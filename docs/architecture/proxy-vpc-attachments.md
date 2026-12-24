# Proxy VPC attachments

Envoy proxies that reach backends through Galactic need a `VPCAttachment` on
the cluster they run on. The `galactic-proxyattachment` controller in the
manager creates them. It is off unless `gateway.proxyAttachments.enabled` is
set, and it needs `gateway.proxyAttachments.gatewayAddressPrefix`.

## What it creates

One attachment per proxy node and VPC, for every VPC that has at least one
relayed backend EndpointSlice on the cluster. The last backend going deletes
the attachments. A replacement pod on the same node updates `status.podName` on
the existing attachment.

The controller patches `status.vpc`, `status.vpcAttachment` and
`status.podName`, and never `status.node`. The data plane owns that field.

## Decisions

### Cluster and namespace

The proxy attachment lives on the gateway cluster, in the namespace of the proxy
pods (`gateway.proxyAttachments.namespace`, defaulting to the downstream gateway
namespace). That is where the sidecar and the Galactic controller look. Tenant
namespaces on cell clusters are not used, because the gateway cluster only
receives the relayed backend slices.

`spec.vpc.name` is `vpc-` followed by the lower-case hex of the VPC identifier,
since the gateway cluster has no VPC object to name.

### Attachment identifier band

`status.vpcAttachment` is 16 bits. Values `0xFC00` to `0xFFFE` are reserved for
proxies. `VPCAttachmentBase62For` no longer returns a value in the band: a
derived value that lands in it is folded back below `0xFC00`. Values below the
band are unchanged, so existing derivations keep their results. Proxy
identifiers probe inside the band for a value unused in the same VPC.

### Gateway address

Addresses are `/128` host addresses drawn from
`gateway.proxyAttachments.gatewayAddressPrefix`, derived from a hash of the VPC,
node and attempt. An attachment keeps the address it was created with. A new
attachment skips any address another proxy attachment in the same VPC holds, so
two proxies in one VPC never share an address. The same address in different
VPCs is allowed, because each VPC has its own VRF.
