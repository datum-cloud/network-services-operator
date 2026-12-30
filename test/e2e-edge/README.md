# End-to-end edge guarantees

These tests prove that the Datum edge *behaves* the way customers expect, by
sending real traffic through the real proxy and checking what actually comes
back. They are the standing guarantees described in
[`docs/testing/README.md`](../../docs/testing/README.md).

## How a guarantee is checked

Every scenario follows the same three-part check, in priority order:

1. **The traffic verdict (always decisive).** The test makes a real request and
   asserts on the real response — a blocked attack, a 503, a branded page, a
   200 from a healthy listener. If the edge behaves wrongly, this fails. A test
   is never satisfied by the platform merely *reporting* success.
2. **The configuration is genuinely present.** A
   [parity check](../parity/README.md) confirms the running proxy actually
   carries the configuration it was told to — closing the blind spot where a
   successful-looking response hides a rule that protects nothing.
3. **It's the right configuration serving the request.** A build marker
   confirms the response came from the configuration under test, not from stale
   config left over from a previous state — so a pass can't be a timing fluke.

The first is the point; the second and third exist so a surprising result
becomes a diagnosis rather than a mystery.

## The scenarios

Each one holds a guarantee in place. Most of them come from a past production
incident.

### Web-app firewall enforcement
A malicious request (matching the firewall's attack rules) must be refused,
while a legitimate request to the same endpoint still succeeds. The test also
flips the policy into observe-only mode and confirms the same attack is then
*allowed* — proving the block is genuinely driven by the customer's firewall
policy and not by some unrelated default. This guards the customer's actual
protection, and the risk that a single bad firewall rule wedges the whole
listener.

### Programmed means every serving edge
A Gateway's status on the hub is aggregated across every edge it is placed on.
With the only edge's Envoy Gateway held back, a new Gateway must read
`Programmed=Unknown` with reason `Pending` and a message naming that edge, on
the hub and on the customer-facing Gateway. Once the edge is released it must
read `True` with a message counting every edge, and a real request must then
succeed. This guards against a Gateway reporting ready while an edge has not
got it yet, and against a single edge speaking for the whole fleet.

### Offline backend returns a clean 503
When a backend connector is offline, the customer-facing path must return a
real 503 — not hang, and not serve a blank. This is checked as an observed
response on the user path, because that's what a customer experiences.

### Branded error page reaches the customer
When the edge serves an error, the customer must receive Datum's styled page,
confirmed by finding the page's content in the actual response body — not by
trusting that the configuration was applied. Production once needed manual
restarts to make this take effect, exactly the kind of inert-configuration gap
this scenario now catches.

### One bad certificate can't break its neighbors
A single invalid certificate must not take down the other, healthy listeners
sharing the same proxy. The test introduces a genuinely bad certificate and
confirms its listener is isolated while sibling listeners keep serving real
traffic — the "one bad resource freezes everything" failure mode, contained.

### One tenant's broken login policy can't black out the shared gateway
A tenant OIDC policy that points at a missing secret must not drop every other
tenant's traffic on the shared gateway. The test proves both defenses: the
operator holds such a policy back until its secret is present (so the poison
never reaches the proxy), and — even if the poison is placed directly on the
gateway — a neighbor's route keeps serving after the shared proxy is restarted
cold, while the bad route fails on its own. This doubles as the Envoy Gateway
upgrade gate: it is green on a fail-safe version (v1.7.x, v1.9.2) and flips red only if
EG runs v1.8.x while the upstream bug is unfixed, so "green" never gets misread as
"the upstream bug is fixed".

### A site never answers for another site's connection
Hostnames on the edge share an IP and a certificate, so a browser reuses one
site's connection for another. A request that arrives on the wrong site's
connection must be answered 421, which tells the browser to retry on a
connection of its own, not 404. The test negotiates TLS for one site, asks for
another, and expects 421, while each site still serves 200 on its own and an
unknown hostname over plain HTTP still gets 404.

### A late private-network record still reaches the edge
When a workload runs in another location, the record that tells the edge which private network it lives in arrives after the proxy's route. The edge must bind the route to that network as soon as the record lands, not when something unrelated rebuilds it. The test holds the record back, then delivers it with nothing else changed, for a new proxy and again after an upgrade moves the backend to a new address, and requires the binding within 45 seconds each time. Without the fix the binding never appears and every request to the proxy fails.

### A basic auth Secret stays with its client
The client that writes a basic auth Secret also deletes it. As in Envoy Gateway,
the operator sets no owner on the Secret and never deletes it. When a client
deletes its basic auth policy and creates it again under the same name, the
Secret stays, with no owner. The new policy must become Accepted. The edge must
then answer 401 with no credentials and 200 with valid ones, from a
configuration built after the delete. When the client deletes the policy and
then the Secret, both go, with nothing left in Terminating. A deleted proxy
takes its policy with it, and the Secret stays until its client deletes it.
An earlier release made the policy an owner of its Secret. When the operator
starts, it removes that owner and keeps any other owner.

## Running them

The scenarios run against the production-fidelity environment:

```
task test-infra:up        # bring the edge online (proxy + extension server + firewall)
task test-infra:smoke     # quick confidence check: real traffic serves
task test-infra:e2e       # the full guarantee suite above
```

See [`Taskfile.test-infra.yml`](../../Taskfile.test-infra.yml) for the
environment these assume.

## Layout

- Scenario folders (`waf-enforcement/`, `connector-offline-503/`,
  `branded-error-page/`, `atomic-reject-isolation/`,
  `oidc-missing-secret-isolation/`, `misdirected-request/`) — one guarantee each.
- `_steps/` — shared, reusable checks (send-a-request, confirm-configuration,
  capture-the-build-marker) so every scenario asserts behavior the same way.
- `_fixtures/` — the supporting pieces a scenario needs (a sample backend, an
  attack corpus, a pre-made bad certificate, the offline-backend stand-in).

## A note on honesty

Where the edge genuinely cannot yet do something, the suite says so rather than
papering over it. The "offline backend recovers" path is deliberately held back
because the edge today does not reliably re-apply configuration when a backend
comes *back* online — and the test proves that gap exists instead of pretending
it's closed. A guarantee we can't keep is documented as a gap, not asserted as
a pass.
