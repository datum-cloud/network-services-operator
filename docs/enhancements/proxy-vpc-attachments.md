# Proxy VPC attachments

Envoy proxies that reach backends through Galactic need a `VPCAttachment` on
the cluster they run on. The `galactic-proxyattachment` controller in the
manager creates them. It is off unless `gateway.proxyAttachments.enabled` is
set, and it needs `gateway.proxyAttachments.gatewayAddressPrefix`.

## What it creates

One attachment per proxy node and VPC, for every VPC that has at least one
relayed backend EndpointSlice on the cluster. A replacement pod on the same
node updates `status.podName` on the existing attachment.

The controller patches `status.vpc`, `status.vpcAttachment` and
`status.podName`, and never `status.node`. The data plane owns that field.

## Deletion grace period

An attachment whose proxy pod vanished, or whose VPC lost its last backend, is
not deleted at once. The controller stamps the attachment with the
`galactic.datumapis.com/proxy-pending-deletion` annotation (RFC 3339 time) and
requeues. It deletes the attachment once
`gateway.proxyAttachments.deletionGracePeriod` (default 30s) has passed. If the
pod or a backend returns first, the annotation is removed and the attachment
and its identifier are kept. The timestamp lives on the attachment, so it
survives a manager restart. The same path covers the last backend of a VPC.

## Decisions

### Cluster and namespace

The proxy attachment lives on the gateway cluster, in the namespace of the proxy
pods (`gateway.proxyAttachments.namespace`, defaulting to the downstream gateway
namespace). That is where the sidecar and the Galactic controller look. Tenant
namespaces on cell clusters are not used, because the gateway cluster only
receives the relayed backend slices.

`spec.vpc.name` is `vpc-` followed by the VPC identifier as zero-padded
lower-case hex, since the gateway cluster has no VPC object to name.

### Attachment identifier band

`status.vpcAttachment` is 16 bits. Proxies probe the band `0xFC00` to `0xFFFE`.
Workload identifier derivation (`VPCAttachmentBase62For`) is unchanged, so it
can also land in the band.

To avoid a clash the controller seeds the taken set from every `VPCAttachment`
visible on the gateway cluster for the VPC, proxy-labelled or not, and probes
the band around it.

Residual risk: a workload attachment on another cluster that already holds a
band identifier is not visible to the gateway cluster, so a proxy can still
pick the same value in that VPC. Closing this needs either a shared allocator or
a derivation change for workloads, which is out of scope here.

### Gateway address

Addresses are `/128` host addresses drawn from
`gateway.proxyAttachments.gatewayAddressPrefix`, derived from a hash of the VPC,
node and attempt. An attachment keeps the address it was created with. A new
attachment skips any address another proxy attachment in the same VPC holds, so
two proxies in one VPC never share an address. The same address in different
VPCs is allowed, because each VPC has its own VRF.

### Downstream cluster access

The controller uses the downstream cluster client. The downstream role in
`config/rbac_downstream/role.yaml` grants pods (get, list, watch), endpointslices,
`vpcattachments` (full verbs) and `vpcattachments/status` (get, update, patch).

The `VPCAttachment` CRD (`galactic.datumapis.com`) is not vendored here. Galactic
publishes it as `config/crd/galactic.datumapis.com_vpcattachments.yaml`, and the
Galactic install on the gateway cluster provides it. The controller needs it
present before `gateway.proxyAttachments.enabled` is turned on.
