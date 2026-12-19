# Manage Application Load Balancers with `datumctl alb`

The `alb` plugin for [`datumctl`](https://github.com/datum-cloud/datumctl) lets you create and manage Application Load Balancers on Datum Cloud from your terminal. It writes the same `HTTPProxy`, traffic protection, and basic auth resources as the cloud portal.

## Install the plugin

The plugin is not in the Datum catalog yet, and `datumctl plugin install` cannot reach it in the meantime: that command derives the archive name from the repository name, so it looks for `datumctl-network-services-operator_*` and this repository publishes `datumctl-alb_*`. Install it by hand until the catalog lists it.

From a checkout:

```sh
make install-plugin
datumctl alb version
```

From a release, once one exists, picking the archive for your platform:

```sh
gh release download <tag> --repo datum-cloud/network-services-operator \
  --pattern 'datumctl-alb_Darwin_arm64.tar.gz'
tar -xzf datumctl-alb_Darwin_arm64.tar.gz
mkdir -p ~/.datumctl/plugins
install -m 0755 datumctl-alb ~/.datumctl/plugins/datumctl-alb
datumctl alb version
```

Keep the `datumctl-alb` filename. A binary in that directory named plain `alb` is refused, because datumctl only runs a short-named plugin it has an install record for, and `datumctl plugin trust` does not write one.

A copy on your `PATH` works too, and there trust is what unblocks it:

```sh
make build-plugin
cp bin/datumctl-alb ~/bin/            # anywhere on PATH
datumctl plugin trust alb
```

datumctl refuses to run an unmanaged `datumctl-*` binary until you allow it, because running one hands it a credentials helper. Trust records the path and a hash of the binary, so rebuild it and you trust it again.

### Getting it into the catalog

`datumctl plugin install alb` reads the official index at [datum-cloud/datumctl-plugins](https://github.com/datum-cloud/datumctl-plugins), which pins every archive by SHA256 and re-verifies them in CI. So the entry cannot be written before the release it points at exists. Three steps, in order:

1. **Publish a release.** `release-plugin.yml` runs on `release: published` and attaches the archives and `checksums.txt`.
2. **Add the `datumctl-plugin` topic** to this repository, which the index requires of a submitted plugin.
3. **Open `plugins/alb.yaml`** against the index. Generate it from the release rather than by hand, so the hashes are the ones users will actually download:

   ```sh
   hack/plugin-catalog-entry.sh alb v0.29.0 > alb.yaml
   ```

   It refuses to emit a partial entry, since one that lists four platforms installs cleanly on those and fails on the fifth.

Only that first entry is manual. Every release after it updates the index on its own: `release-plugin.yml` calls `datum-cloud/actions/update-plugin-index`, which rewrites the version and all five checksums in an existing `plugins/alb.yaml` and opens the PR. It does not create the file, and fails the release job while it is absent.

`datumctl alb version` needs no login, no project, and no network, so run it first whenever something else fails.

## Get started

```sh
datumctl alb create my-app --endpoint https://origin.example.com
datumctl alb describe my-app
datumctl alb hostname add my-app app.example.com
```

Create waits for Datum to assign a default hostname (for example `<uid>.datumproxy.net`). Point a CNAME at that hostname, or attach a custom hostname you already own.

## Create a load balancer

```sh
datumctl alb create my-app --endpoint https://origin.example.com
datumctl alb create --display-name "Customer API" --endpoint https://origin.example.com
datumctl alb create my-app --network-service storefront --port http
datumctl alb create my-app --endpoint https://origin.example.com --hostname app.example.com
datumctl alb create my-app --endpoint https://origin.example.com --no-wait
datumctl alb create my-app --endpoint https://8.8.8.8 --tls-hostname origin.example.com
```

Origins given at create time form the default `/` route. `--endpoint` is a URL and may repeat. `--network-service` names an existing NetworkService in the project and must be paired with the `--port` **name** that service declares (`http`, not `8080`). The plugin never creates, edits, or deletes a NetworkService; if the one you name does not exist, create fails with not-found.

Omit the object name and pass `--display-name` to derive a DNS-safe name the same way the cloud portal does (kebab-case plus a short random suffix). The printed create message shows the name that was used.

Defaults match the cloud portal:

- Force HTTPS is on
- Traffic protection is `Enforce` at paranoia 1
- No custom hostnames are required

Pass `--no-waf` to skip traffic protection, or `--waf-mode Observe` to log without blocking.

## Routes and origins

A route is a path prefix plus the pool of origins that serve it.

```sh
datumctl alb route list my-app
datumctl alb route add my-app --path /api --endpoint https://api.example.com
datumctl alb route add my-app --path /checkout \
  --endpoint https://a.example.com --endpoint https://b.example.com
datumctl alb route update my-app --path / --network-service storefront --port http
datumctl alb route remove my-app --path /api
```

`route update` replaces every origin on that path and leaves other routes alone. An origin that stays in the pool keeps its weight, TLS hostname and filters. To change a single origin:

```sh
datumctl alb route backend list my-app
datumctl alb route backend add my-app --path /api --endpoint https://api-2.example.com
datumctl alb route backend update my-app --path /api --endpoint https://api-2.example.com --weight 3
datumctl alb route backend remove my-app --path /api --endpoint https://api.example.com
```

### Weights

Requests on a route are split across its origins by weight. Weights are relative: origins at 1 and 3 get 25% and 75%. An origin with no weight counts as 1. `route backend list` shows each origin's `WEIGHT` and `SHARE`, and `describe` shows them beside each origin once a route has more than one.

- `route backend add --weight N` sets the new origin's weight. Without it, the origin gets the average weight of the pool, so adding one beside two origins at 50 gives it 50 rather than 1 (under 1%). A pool where no origin has a weight stays that way.
- `route backend update --weight N` changes one origin in place. `--weight 0` drains it: it stays in the pool and gets no new requests.
- A change that would leave every origin on a route at weight 0 is refused, because the route would then serve nothing.

### Load balancing and health checks

These apply to every route's origins, and are set with `alb update`:

```sh
datumctl alb update my-app --algorithm round-robin
datumctl alb update my-app --hash-header X-User-ID
datumctl alb update my-app --algorithm default
datumctl alb update my-app --health-checks
datumctl alb update my-app --consecutive-5xx 3 --base-ejection-time 1m --max-ejection-percent 50
datumctl alb update my-app --no-health-checks
```

`--algorithm` takes `round-robin`, `random`, `least-request` or `consistent-hash`. `consistent-hash` keeps a client on one origin by hashing its source IP, or the header named by `--hash-header`, which implies `consistent-hash` on its own. `default` removes the setting, which leaves Envoy Gateway on least request; `describe` shows that as `least request (default)`.

Passive health checks stop sending requests to an endpoint after a run of 5xx responses, then let it back in after the ejection time, which grows with each repeat. Any tuning flag turns them on and keeps the values already set. Unset values take the API defaults: 5 consecutive 5xx, 30s, and at most 50% of a backend's endpoints ejected at once. There are no active probes yet.

Removing the last origin on a route is refused; remove the route instead. The default `/` route cannot be removed while other routes exist unless you pass `--force`, and the last remaining route cannot be removed at all. Force HTTPS shows in `route list` as a `system` route and is controlled by `alb update`, not `route remove`.

Rules written outside this plugin with exact or regex path matches, header or method conditions, or several matches show as `advanced` in `route list`. The plugin leaves them alone; edit those with `datumctl apply -f`.

Every mutation re-reads the load balancer, patches with its `resourceVersion`, and retries once if something else changed it in between.

A route takes up to 16 origins. Each URL origin is sent its own hostname as the Host header, so origins on different hostnames can share a route.

A Host override on the route (`alb header set my-app Host=...`) is the exception: it sends the same Host to every origin, so in a pool spanning several hostnames any origin that routes by hostname (Vercel, Netlify, Fly.io, Cloudflare Pages) answers the wrong site or a 404. It looks like it worked.

A connector origin must be the only origin in its route.

## Hostnames

```sh
datumctl alb hostname add my-app app.example.com
datumctl alb hostname list my-app
datumctl alb hostname remove my-app app.example.com
```

The generated hostname is assigned by the platform and shown by `describe`. Custom hostnames must be unique on the platform, and must sit on a domain in the project that is already verified. `hostname add` and `create --hostname` refuse a hostname until then (exit status 6), since the load balancer would otherwise sit in Programming until the domain verifies. This plugin does not create domains; use `datumctl get domains` to see verification state. `hostname remove` does not ask for confirmation. `list` shows the generated hostname and a `CUSTOM` summary (first attached name, `+N` when there are more); `describe` prints each custom hostname with available / DNS / cert status.

### Wildcards

```sh
datumctl alb hostname add my-app '*.s3.example.com'
datumctl alb describe my-app
```

Quote the wildcard so the shell leaves the `*` alone. A wildcard serves every name beneath its base and reserves them for your project; its certificate covers names one label down. The platform admits it only where wildcards are enabled and only once `s3.example.com`, or a parent, is verified by its DNS TXT record — a domain verified over HTTP or through a Datum DNS zone does not count. `hostname add` refuses a wildcard until such a domain exists. It does not wait for the platform, though: a wildcard refused for another reason, such as wildcards not being enabled, shows that reason under the hostname in `describe`.

`describe` ends with the DNS records still to publish, read from the load balancer's status: the routing CNAME, the `_acme-challenge` certificate CNAME, and the domain's ownership TXT, each once. Records the platform publishes in a Datum DNS zone are listed apart, and a domain whose registry does not yet delegate to Datum DNS gets a `DNS not delegated` hint that points at the certificate record.

```
DNS records to publish:
  NAME                             TYPE    CONTENT                            PURPOSE
  *.s3.example.com                 CNAME   ruth-fourth-hrkgk.datumproxy.net   Routing
  _acme-challenge.s3.example.com   CNAME   k3f9q2x7.acme-dns.example.net      Certificate
```

A wildcard is issued a certificate only for projects Datum has enabled for wildcard hostnames. Until then `describe` shows the reason under the hostname, and the cause is the project's enablement, not DNS. Contact Datum to enable wildcards, or attach an exact hostname instead.

```
Custom hostnames:
  *.s3.example.com  available=True  dns=True  cert=False
    Wildcard hostnames are not enabled for this project, so no certificate is issued. Contact Datum to enable them, or use an exact hostname.
```

## Access logs

```sh
datumctl alb logs
datumctl alb logs my-app other-app --code 502
datumctl alb logs my-app --since 1h --limit 50
datumctl alb logs my-app --method GET --code 500 --code 502
datumctl alb logs my-app --host app.example.com --follow
```

Rows come from the same project logs API the cloud portal uses. With no name, logs from every load balancer in the project are aggregated and a `PROXY` column shows which one served each request; pass one or more names to narrow to those. `--method` and `--code` filter in the query; `--host` filters after fetch. `--follow` polls for new lines (there is no live tail). `-o wide` adds request id and upstream.

## Traffic protection

```sh
datumctl alb waf set my-app --mode Enforce --paranoia 1
datumctl alb waf set my-app --mode Observe --paranoia 2
datumctl alb waf describe my-app
datumctl alb waf disable my-app
```

`tpp` is an alias for `waf`. `--paranoia` sets both the blocking and the detection level to the same value, and takes 1 to 4; the cloud portal offers only 1 and 2, so a policy set to 3 or 4 here cannot be changed there.

`waf disable` deletes the policy without asking.

## Request headers

```sh
datumctl alb header set my-app Host=origin.example.com
datumctl alb header set my-app X-Debug=1
datumctl alb header list my-app
datumctl alb header unset my-app X-Debug
```

`--host-header` on `create` is the same Host override the portal offers. Additional headers are allowed here.

## What the portal does with what this writes

The portal manages one route: a pool of origins on `/`, with their weights, the load balancing algorithm and passive health checks. Those are the same fields this plugin writes, so either can change them.

The portal has no concept of a second route, a path match, or a per-origin filter. When a load balancer has any of them it treats the pool as advanced and locks the origins, weights, algorithm, health checks, TLS, redirect and Host override, so it does not drop what it cannot show. Custom hostnames, traffic protection and basic auth stay editable there. Use `datumctl alb` for a load balancer with more than one route.

Two smaller differences worth knowing:

- Traffic protection here takes paranoia 1 to 4; the portal offers only 1 and 2. Setting 3 or 4 is fine, the portal just cannot change it.
- The portal shows a load balancer's display name from its own annotation, which this plugin does not write. A load balancer created here shows its object name in the portal until you rename it there.

## Basic authentication

```sh
echo 'secret' | datumctl alb auth set my-app --user admin --password-stdin
datumctl alb auth list my-app
datumctl alb auth unset my-app
```

Passwords are never printed. Usernames are stored in an htpasswd secret using SHA-1 hashes, matching Envoy Gateway.

Three things worth knowing:

- **Every `--user` in one command gets the same password.** The password is read once from stdin. Distinct passwords per user are not possible here.
- **`set` replaces the whole user list**, it does not merge. Pass every user you want to keep.
- `unset` removes the policy and the secret together.
- **The policy guards the load balancer's route, not its Gateway.** Every rule of the load balancer is
  behind the password, over both HTTP and HTTPS. The Gateway stays free of the filter because the
  certificate solver serves `/.well-known/acme-challenge/<token>` there; a Gateway-targeted policy
  answers that challenge with a 401, and the hostname's certificate then never issues.

`auth list` and `describe` show every basic auth policy on the load balancer, not only the one `auth set` writes. That includes a policy you attach to one rule yourself. Each line names the rules it guards (`all` for the whole load balancer), its usernames, and whether the edge accepted it:

```text
USERNAME   RULES   POLICY     STATUS
admin      all     my-app     accepted
alice      api     api-auth   pending
```

The status is `accepted`, `pending` until the edge reports, or `not accepted` with the reason. `auth set` and `unset` change only the policy named after the load balancer.

## Previewing a change

Every command that writes takes `--dry-run`, which sends the change to the API for validation and discards it:

```sh
datumctl alb route add my-app --path /api --endpoint https://api.example.com --dry-run
datumctl alb delete my-app --dry-run
```

Other flags every command takes: `-y`/`--yes` to skip a confirmation, `-q`/`--quiet` to drop the next-steps footer, and `-v`/`--verbose` to print the underlying cause of an error.

Failures print an exit code with a name — `exit status 6 # ALB_INVALID`. The names are `ALB_USAGE` (2), `ALB_FORBIDDEN` (3), `ALB_NOT_FOUND` (4), `ALB_CONFLICT` (5), `ALB_INVALID` (6), `ALB_UNAVAILABLE` (8) and `ALB_ABORTED` (9).

Two things to know if you script this:

- **`create` can exit non-zero having created the load balancer.** With `--wait` (the default) a timeout waiting for the hostname is an error, but the load balancer exists. Re-running `create` then fails on the name. Check with `describe` before retrying, or pass `--no-wait`.
- **Confirmation prompts assume yes when there is no terminal.** `route remove` and `route backend remove` proceed in a pipeline or CI. Only `delete` refuses without `--yes`.

## Update and delete

```sh
datumctl alb update my-app --display-name "Production API"
datumctl alb update my-app --no-force-https
datumctl alb delete my-app --yes
```

`update` covers settings that apply to the whole load balancer: the display name (stored as `kubernetes.io/display-name`, 50 characters max), Force HTTPS, and the load balancing algorithm and health checks described under [Load balancing and health checks](#load-balancing-and-health-checks). Origins live on routes; passing `--endpoint` here points you at `route update`.

Delete also removes the attached traffic protection policy and basic auth configuration. NetworkServices a route referenced are left in place.

## Output

`list` accepts `-o table|wide|json|yaml|name`. `describe`, `logs`, `waf describe` and `version` accept the same minus `name`. `header list` and `auth list`, and every command that writes, print prose and ignore `-o`.

`json` and `yaml` emit the underlying API objects, with one exception: `route backend list` emits a path-and-origins shape of its own.

`list --status active|pending|error` narrows the table; `Active` means the platform has programmed the load balancer.
