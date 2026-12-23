# `datumctl network access-rule`

| | |
|---|---|
| **Status** | Proposed |
| **Author** | Engineering |
| **Created** | 2026-12-23 |

## Summary

A `NetworkAccessRule` lets tokens from one of a project's workload identity issuers join one of its networks. The
`network` plugin gains `access-rule` commands to manage these rules: `create`, `list`, `show`, `disable`, `enable` and
`delete`.

## Motivation

Today a customer writes a rule as YAML and copies two UIDs by hand: the network's and the issuer's, since both
references are pinned. A second rule for the same issuer and network, added by mistake, can cut off every workload the
first one let in, because Connect then leaves out both.

## Goals

- Write a rule from names: the commands look up both UIDs.
- Refuse a rule that would clash with an enabled one, unless forced.
- Report Connect's verdict as Connect wrote it, and tell a refusal apart from a rule nothing has judged yet.
- Never let anything delay withdrawing access: `disable` and `delete` read nothing they don't need, and wait on no
  entitlement.

## Non-goals

- Judging rules. Connect is the judge; the commands copy none of its policy.
- Proving that a gateway has applied a rule. Accepted means Connect counts the rule in the network's settings;
  delivery is reported on the gateway's placement.
- Commands for the issuer itself. Those are Milo's.

## Product model

| Resource | Owner | What it says |
|---|---|---|
| `WorkloadIdentityIssuer` | Milo | Whose tokens a project trusts: an issuer's address, and its keys. On its own it lets nothing in |
| `NetworkAccessRule` | network-services-operator | Which of an issuer's tokens may join a network: the issuer, the network, and the claims a token must carry |

The shape is the familiar one from workload identity federation elsewhere, such as Anthropic's federation issuers and
rules: an issuer is trust, and a rule picks some of its tokens by exact claims and names what they may reach. Datum
will have more than one kind of rule, each owned by the service that enforces its target, so each kind has its own
command, with the same verbs.

## Command surface

```sh
datumctl network access-rule create NAME --issuer ISSUER --network NETWORK --claim /sub=VALUE
datumctl network access-rule list [--network NETWORK] [--issuer ISSUER]
datumctl network access-rule show NAME
datumctl network access-rule disable NAME
datumctl network access-rule enable NAME
datumctl network access-rule delete NAME [--ignore-not-found]
```

`create` and `enable` also take `--force`, `--no-wait` and `--timeout`. `create` takes `--issuer-uid` and
`--network-uid`, for someone who can't read issuers or networks. Every command takes the plugin's `--project`, `-o`
and `--yes`.

## Behaviour

**`create`** looks up the issuer and the network by name and pins both by UID. Each `--claim` names one top-level
claim, as a JSON pointer, and its one value; at most 16, and the claims a gateway checks itself (`iss`, `aud`, `exp`,
`nbf`, `iat`, `jti`) are refused.

**Rivals.** `create` and `enable` refuse a second enabled rule for the same issuer UID and network UID, naming it,
unless `--force`. The check reads the project's rules first, so two commands at once can both pass it; Connect stays
the judge.

**The verdict.** `create` and `enable` then wait, up to `--timeout` (60 seconds), for Connect's `Accepted` condition
at the rule's current generation:

| Exit | Meaning |
|---|---|
| `0` | Connect accepted the rule. The output says gateway delivery is unconfirmed |
| `7` (`NETWORK_NOT_READY`) | Connect refused it; its reason and message are printed as written. A refusal is reported once the same reason has stood for 15 seconds, since some clear by themselves |
| `10` (`NETWORK_TIMEOUT`) | Nothing judged the rule in time. Connect judges rules only in a project with a managed gateway, and only where the feature is on |
| `5` (`NETWORK_CONFLICT`) | A rival exists, or the rule was replaced while the command waited |

**`enable`** on an enabled rule writes nothing and reports the current verdict. Otherwise it patches only the rule it
read and checked, carrying its `resourceVersion`, rereads it on a conflict, and refuses a rule that was replaced
meanwhile.

**`disable`** writes the change without reading the rule first, and returns once it is stored. The sessions the rule
admitted end once gateways receive the change.

**`delete`** asks for the rule's name unless `--yes`, and fails on a missing rule unless `--ignore-not-found`, so a
mistyped name can't look like success.

**`show`** (or `describe`) prints the rule, both references, its claims and Connect's verdict. **`list`** shows each
rule's network, issuer, claims, state and verdict.

**Permissions.** The API enforces `networks.use` when a rule is created, its claims change, or it is enabled; a refusal
prints the API's own message. Reading an issuer needs Milo's issuer viewer role, which `--issuer-uid` avoids.

**Text from the API** (names, claims, Connect's messages, and the API's own errors) is printed with control and
invisible characters escaped, so it can't split a table row or reach the terminal as an escape sequence.

**Next steps** the commands print always name the project, and the session when there is one, so a pasted command
acts on the same project. An unknown `-o` is refused before anything is sent.

## Implementation

| Where | What |
|---|---|
| `internal/cmd/network/accessrule` | The commands, behind a small `Env` interface: the API client and project, the input and output streams, the output format, the clock, and a typed confirmation. It depends only on Kubernetes' client libraries and this repository's API types, and uses a dynamic client for the rule, the network and Milo's issuer, which it reads unstructured |
| `internal/cmd/network/accessrule.go` | The adapter: the client from the plugin's credentials, the plugin's global flags, its confirmation, and its error type, keeping each exit code and escaping text from the API |
| `internal/cmd/alb/plugincli` | A per-command mark that skips the networking entitlement check, set on `list`, `show`, `disable` and `delete`; `create` and `enable` stay gated |
| `internal/cmd/alb/util` | Two exit codes, `NOT_READY` (7) and `TIMEOUT` (10), shared by both plugins |

The rule commands carry their own claim parsing, waiting and escaping rather than sharing a package with another
plugin, so each kind of rule can grow its own flags.

## Testing

- The package's tests run against a fake dynamic client: creating from names and from UIDs, rivals, every exit code,
  the 15-second settle on a refusal, stale verdicts from an earlier generation, a rule replaced while waiting, the
  delete confirmations, and every output format. A randomized test checks the wait against 3,000 histories of verdicts
  under a simulated clock.
- The `network` package's tests run the commands through the plugin's root: which commands skip the entitlement check,
  that errors keep their exit codes, that text from the API is escaped, and the global `--yes`.
