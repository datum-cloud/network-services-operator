# e2e version pins

The prod-fidelity e2e env (`task test-infra:up`) stands up two Kind clusters — an
upstream control plane running the operator and a downstream cluster running the
Envoy Gateway data plane — to mirror the production edge. Some tool versions
there are pinned as compat workarounds (drop once upstream catches up); others
are deliberate prod-fidelity pins (drop only when production moves). Both are
tracked here so no pin lingers unexamined. See #278.

## Workaround pins — remove when the cause is gone

| Pin | Version | Where | Why | Unpin when |
| --- | --- | --- | --- | --- |
| kind | `v0.33.0` | `Makefile:204` (`KIND_VERSION`) | `Taskfile.test-infra.yml:25` hardcodes `bin/kind-v0.33.0` to ship the prod node image; the Makefile pin was bumped from v0.27.0 so `make kind` builds that exact binary. The hardcoded path and the Makefile var can silently drift. | The Taskfile references the Makefile `KIND` var instead of the hardcoded `bin/kind-v0.33.0` path, so one pin governs both. Then this is just the normal kind pin. |

Helm and kustomize are ordinary pins. From v5.8, kustomize leaves the namespace
off objects that a chart renders without one
([kubernetes-sigs/kustomize#6058](https://github.com/kubernetes-sigs/kustomize/issues/6058)).
The Vector chart is one of those, so `config/tools/billing-usage-collector` sets
it with a patch. Drop the patch once kustomize fixes that.

## Deliberate prod-fidelity pins — remove only on prod upgrade

| Pin | Version | Where | Why | Unpin when |
| --- | --- | --- | --- | --- |
| Envoy Gateway + SDK | `1.9.4` + SDK `v1.8.1` | `Taskfile.test-infra.yml`, `config/e2e-downstream/eg-downstream/kustomization.yaml`, `config/tools/envoy-gateway-downstream/kustomization.yaml` | The production edge's Envoy Gateway, with its runtime flags and two replicas. The SDK is the one production's extension server is built with. | Production edge Envoy Gateway changes. |
| kindest/node | `v1.35.5` | `Taskfile.test-infra.yml:37` | Exact production edge node image. | Production Kubernetes upgrade. |
| Envoy proxy | `contrib-v1.39.1`, amd64 build by digest | `config/e2e-downstream/envoyproxy.yaml`, `config/dev/downstream_resources/downstream-gateway.yaml` | Exact production edge proxy, amd64 build: the WAF filter is amd64-only and loads only into an amd64 Envoy. An arm64 host runs both under amd64 emulation. | Production edge Envoy image changes. |
| coraza-waf | `v2.0.4` | `Taskfile.test-infra.yml`, `config/e2e-downstream/envoyproxy.yaml`, `config/dev/downstream_resources/downstream-gateway.yaml` | Exact production WAF filter. It is amd64-only. | Production WAF image changes. |
| galactic-vrf sidecar | `v0.12.0` | `config/e2e-downstream/envoyproxy.yaml`, `config/dev/downstream_resources/downstream-gateway.yaml` | Exact production VPC-ingress sidecar. galactic `main` since [datum-cloud/galactic#1823](https://github.com/datum-cloud/galactic/pull/1823) needs Galactic Worker and exits at start without it. | Production sidecar image changes. Pin a build that needs Galactic Worker only after [datum-cloud/network-services-operator#1058](https://github.com/datum-cloud/network-services-operator/issues/1058) and a Worker in the e2e env. |
