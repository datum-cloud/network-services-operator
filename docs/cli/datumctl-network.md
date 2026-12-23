# Manage networks with `datumctl network`

The `network` plugin for [`datumctl`](https://github.com/datum-cloud/datumctl) manages networks, network services, the network interfaces instances hold on them, and the access rules that let workloads outside Datum join a network. It writes the same `Network` and `NetworkService` resources as the cloud portal, and its `describe` output comes from the same code the Patch assistant uses, so the two never describe a network differently.

## Install the plugin

Once the catalog lists it:

```sh
datumctl plugin install network
datumctl network version
```

From a checkout:

```sh
make install-network-plugin
datumctl network version
```

The catalog entry is added by hand for the first release, the same way as `alb`'s: publish a release, then open the output of `hack/plugin-catalog-entry.sh network <tag>` as `plugins/network.yaml` against [datum-cloud/datumctl-plugins](https://github.com/datum-cloud/datumctl-plugins). After that, every release updates it on its own.

`datumctl network version` needs no login, no project, and no network.

## Networks

A network is a private, IPv6-only address space your workloads attach to. Datum assigns it an IPv6 /48 when it is created, so the name is the only required choice.

```sh
datumctl network create backend
datumctl network create backend --mtu 1400 --wait
datumctl network list
datumctl network describe backend
```

A new network is in no location. It reaches a location when a workload placed there attaches to it:

```sh
datumctl compute deploy api --image ghcr.io/acme/api:1.4.2 --location us-east-1 --network backend
```

The MTU is the only setting that can change after create, and the change applies to every instance on the network:

```sh
datumctl network update backend --mtu 1400
```

Deleting a network lists the workloads that lose it, the network services that stop serving, and any kept interfaces whose addresses are given up, before asking you to type its name. Removal finishes once every instance has let go of its address.

```sh
datumctl network delete backend
```

## Network services

A network service gives a workload's instances on one network a stable name and named ports. A load balancer reaches it by the service's name and a port name.

```sh
datumctl network service create api --workload api-backend --port http:8080
datumctl alb create shop --network-service api --port http
```

Select by label instead of by workload with `--selector app=web`. The labels have to be on the instances' network interfaces, not only on the workload.

`update` replaces what you name: `--workload` or `--selector` replaces the selection, and `--port` replaces the whole port list, so name every port the service should keep. Deleting a service lists the load balancers that stop reaching it.

## Interfaces

Each instance holds a network interface on its workload's network. A workload can ask to keep an instance's addresses when the instance goes away; the kept interface holds them until an instance of the same name returns.

```sh
datumctl network interface list --network backend
datumctl network interface list --kept
```

A kept interface cannot be released on its own yet. `datumctl network interface release` refuses and changes nothing. Deleting its network gives it up.

## Access rules

An access rule lets a workload outside Datum join a network with a token its own platform issues, such as a Kubernetes service account's. It names a workload identity issuer registered in the project, the network, and the claims a token must carry. Connect judges each rule and records on it whether the network's settings use it.

```sh
datumctl network access-rule create billing --issuer prod-cluster --network backend \
  --claim /sub=system:serviceaccount:payments:billing
datumctl network access-rule show billing
datumctl network access-rule disable billing
```

- `create` looks up the issuer's and the network's UIDs and pins both; `--issuer-uid` and `--network-uid` give them instead, for someone who can't read issuers or networks. Each `--claim` names one top-level claim and its one value.
- `create` and `enable` refuse a second enabled rule for the same issuer and network unless you pass `--force`, since Connect can then leave out both, and the first rule's workloads lose their sessions.
- They wait for Connect's verdict on the rule's current generation: exit `0` when it is accepted, `7` (`NETWORK_NOT_READY`) when Connect refuses it, with its reason and message, and `10` (`NETWORK_TIMEOUT`) when nothing judges it, as in a project without a managed gateway. `--no-wait` returns once the rule is written.
- `disable` returns once the change is stored, and the sessions the rule admitted end once gateways receive it. `delete` asks you to type the rule's name unless you pass `--yes`, and fails on a rule that doesn't exist unless you pass `--ignore-not-found`.
- `list`, `show`, `disable` and `delete` don't wait on the networking entitlement check, so withdrawing access never does.

## When something is not working

`describe` ends with a one-line diagnosis that names the cause and who has to act, for a network or a service:

```sh
datumctl network describe backend
datumctl network service describe api
```

A service's `describe` also lists the instances that are not serving and what they report. Those are usually a workload problem, not a network one.

## Output

Every read takes `-o table|wide|json|yaml|name`. Errors print a fix and exit with a stable code named `NETWORK_*`, the same codes as `alb`, plus `NETWORK_NOT_READY` and `NETWORK_TIMEOUT` for an access rule's verdict. `--yes` skips confirmation; without it, a destructive command run non-interactively refuses rather than guessing.
