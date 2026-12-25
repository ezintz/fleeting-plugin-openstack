fleeting-plugin-openstack
=========================

GitLab fleeting plugin for OpenStack.

https://docs.gitlab.com/runner/executors/docker_autoscaler.html


Credits
-------

This plugin builds on the work of two upstream projects — huge thanks to
both teams:

- [sardinasystems/fleeting-plugin-openstack][sardinas] — the original plugin
  this fork is based on.
- [hdacloud/fleeting-plugin-openstack][hda] (Jakob Probst and the HDA
  team) — source of the boot-volume, flavor-by-name, image-by-metadata,
  and SSH `os_admin_user` fallback features cherry-picked into this fork.

This fork's own contribution on top is `subnet_id` support in the
`networks` array — see [Subnet support](#subnet-support).

[sardinas]: https://github.com/sardinasystems/fleeting-plugin-openstack
[hda]: https://code.fbi.h-da.de/hdacloud/fleeting-plugin-openstack


Plugin Configuration
--------------------

The following parameters are supported:

| Parameter             | Type   | Description |
|-----------------------|--------|-------------|
| `cloud`               | string | Name of the cloud config from clouds.yaml to use |
| `clouds_config`       | string | Optional. Path to clouds.yaml |
| `auth_from_env`       | bool   | Optional. Authenticate from the `OS_*` environment variables even when a cloud name is set. Without it a cloud name wins — including one arriving as `OS_CLOUD`. |
| `name`                | string | **Required.** Names this group's instances and ports. Two configurations sharing it share one namespace and will delete each other's resources, so an empty or space-padded name is refused at startup. This includes other forks of the Sardina Systems plugin, which mark their instances the same way: give each its own name. |
| `nova_microversion`   | string | Optional. Microversion for the Openstack Nova client. Defaults to 2.79 (fine for Train+). `OS_COMPUTE_API_VERSION` overrides this setting. |
| `boot_time`           | string | Optional. How long to wait for an `ACTIVE` instance to finish booting. Until then the plugin looks for the Cloud-Init or Ignition completion marker in the console log; afterwards the instance counts as ready either way. Unset means no wait and no check. Must not be negative — that would report every `ACTIVE` instance as ready without checking. |
| `use_ignition`        | bool   | Enable Fedora CoreOS / Flatcar Linux Ignition support |
| `server_spec`         | object | Server spec used to create instances. See: [Compute API](https://docs.openstack.org/api-ref/compute/#create-server) |
| `volume_type`         | string | Optional. Volume type name, must be used in conjunction with `volume_size` |
| `volume_size`         | int    | Optional. Size of disk volume in gigabytes, must be used in conjunction with `volume_type` |
| `token_min_validity`  | string | Optional. `always` (the default) fetches a fresh Keystone token before every instance create. A duration such as `10m` renews only when the token expires within that window; `0s` disables renewal entirely. |
| `disable_orphan_port_sweep` | bool | Optional. Stops the plugin reclaiming pre-created ports no instance owns. Set it if the OpenStack project is shared with something else that writes the plugin's port tags — see [Subnet support](#subnet-support). |
| `disable_legacy_port_cleanup` | bool | Optional. Stops the plugin tearing down an instance's ports on the strength of their description, leaving tags as the only proof it acts on. Safe once no instance predates port tagging — see [Subnet support](#subnet-support). |

`volume_size` and `volume_type` take effect only together — they describe one
boot volume between them — and the plugin refuses to start with one of the two
set, rather than quietly booting from ephemeral disk instead.

They are also mutually exclusive with defining your own root volume via
`server_spec.block_device_mapping_v2`: if a block device with `boot_index = 0`
is already declared there, the plugin refuses to start.

Credentials come from clouds.yaml whenever a cloud name is set, and `OS_CLOUD`
in the runner's environment sets one just as `cloud` does — so a deployment
that injects `OS_USERNAME` and `OS_PASSWORD` alongside it is not using them.
`auth_from_env = true` is how you say the environment wins. Either way the
plugin logs which of the two it authenticated with at startup.

#### Environment credentials

The `OS_*` path reads what an OpenRC file sets: `OS_AUTH_URL`, `OS_USERNAME`
and `OS_PASSWORD` or `OS_APPLICATION_CREDENTIAL_ID`/`_SECRET`, the project and
domain scope, `OS_REGION_NAME`, and `OS_TOKEN` for a Keystone token obtained
elsewhere — the environment's equivalent of a clouds.yaml `auth.token` entry.

TLS comes from the same place: `OS_CACERT` for a private CA, `OS_CERT` and
`OS_KEY` together for a client certificate, and `OS_INSECURE=true` to skip
verification, which stands in for the `verify` key a clouds.yaml entry would
carry. These are read down both paths — gophercloud already applies them over
clouds.yaml's own `cacert`, `cert` and `key` — so the same variables mean the
same thing whichever way the runner authenticates.

A pre-issued token, from either source, turns Keystone renewal off. Keystone
gives a token issued from a token the original's expiry, so `token_min_validity`
could never buy any validity with one; the plugin says so at startup rather
than spending a round trip per create discovering it. Every build then has to
finish inside whatever life the token arrived with, which is what makes a token
a poor credential for a long-running runner — see below.

#### Why `token_min_validity` exists

gophercloud already renews the token reactively: it retries once on a `401`.
That covers every call the plugin makes, because the plugin is the one that
sees the `401`.

It does not cover `POST /servers`. Nova accepts the request, keeps the token,
and reuses it minutes later on the compute node — to create the root volume in
Cinder, among other things. That call is Nova's, so a token that expires in
between surfaces as a failed build rather than as an error any client could
retry. Keystone tokens typically live an hour, so a create issued in their last
minutes is accepted and then dies partway through.

The only lever a client has is which token it hands over, so the plugin fetches
a fresh one before every create. That gives each build a full token lifetime to
finish in — the most a client can offer.

A threshold (`token_min_validity = "10m"`) is available but weaker: it
guarantees only the configured minimum, so a build can start with ten minutes
and one second of token left and still die if it runs longer. `always` is
literal — every create gets a token issued for it, including each of the
serial creates in a scale-up — and one Keystone authentication per instance is
negligible next to the API calls booting one already makes.

The threshold setting renews at most once a minute. That only ever bites on a
cloud whose tokens are shorter-lived than the configured minimum, where the
threshold can never be satisfied and every call would otherwise fetch another
token just as short. It does not apply to the token startup authenticated
with, so the first create after a restart renews regardless — where renewal
is possible at all. Authenticated from a token someone else obtained (a
token-based `clouds.yaml` entry, or `OS_TOKEN`) there is nothing to renew
with, and the plugin warns at startup instead.

Renewal is best-effort. If Keystone is unreachable but the token in hand has
not expired, the plugin logs a warning and creates the instance on it anyway —
refusing would make every scale-up depend on Keystone being reachable at that
exact moment, which is a worse failure mode than the one this guards against.
Only a failure over an already-expired token aborts the create.

Neither setting *closes* the window. A build slower than a full token lifetime
still fails, because nothing a client does changes what Nova has already
accepted. The complete fix is server-side: see [service user
tokens](https://docs.openstack.org/nova/latest/admin/configuration/service-user-token.html),
which let Nova present its own valid token alongside an expired user token so
the operation is allowed to finish.


### Server spec extensions

The `server_spec` block accepts everything the [Compute API][nova] supports,
plus the following plugin-specific fields. `name` must contain exactly one
integer verb, such as `runner-%d`; the plugin refuses to start otherwise. Each
`*_name` / `*_from_metadata`
field is resolved against OpenStack on every VM creation, so renames or new
image uploads are picked up automatically.

| Field                     | Type   | Description |
|---------------------------|--------|-------------|
| `image_name`              | string | Resolve `imageRef` by image name on each VM creation. Takes precedence over the other two ways of naming an image |
| `image_ref_from_metadata` | string | Read `imageRef` from this key of the *runner manager's own* Nova metadata, so the manager has to be an OpenStack instance. Takes precedence over `imageRef` |
| `flavor_name`             | string | Resolve `flavorRef` by flavor name on each VM creation. Only public flavors are found; name a private one by `flavorRef` |

Three `server_spec.metadata` keys belong to the plugin and are written onto
every instance it creates:

| Key | Value | If you set it |
| --- | --- | --- |
| `fleeting-cluster` | the group `name` | Warned about at startup; your value never reaches Nova |
| `fleeting-instance` | a per-create token | **Rejected at startup** — it is what ties an instance to the ports pre-created for it |
| `fleeting-image` | the Glance reference the instance booted from | **Rejected at startup** — it is how connection details stay right after the configured image moves |

See also [Subnet support](#subnet-support) for the `networks[].subnet_id`
field.

[nova]: https://docs.openstack.org/api-ref/compute/#create-server


### Subnet support

The `networks` array in `server_spec` accepts an optional `subnet_id` field.
When specified, the plugin pre-creates a Neutron port on the given subnet and
passes the port ID to Nova. This is useful when a network has multiple subnets
and you need instances placed on a specific one.

```toml
# Network only (Nova picks the subnet)
networks = [ { uuid = "network-uuid" } ]

# Network + specific subnet
networks = [ { uuid = "network-uuid", subnet_id = "subnet-uuid" } ]
```

Every pre-created port is stamped, at creation, with five markers:

| Field | Value | Purpose |
| --- | --- | --- |
| Neutron tags | `fleeting-plugin-openstack` and `fleeting-cluster:<name>` | **Ownership.** The only thing cleanup decides on |
| Neutron tag | `fleeting-instance:<token>`, matching the instance's `fleeting-instance` Nova metadata | **Liveness.** Which instance the port was made for |
| Neutron tag | `fleeting-created:<unix seconds>` | **Age.** When the plugin created the port |
| `name` | `<instance>-<token>` | Label, and how a create whose response was lost is found again |
| `description` | `fleeting-plugin-openstack:<name>` | Human-readable label |

Tags carry ownership because nothing else does it safely. A description is
free-form text anyone can set, including onto a port the plugin never made;
tags are a separate namespace, Neutron filters them server-side with AND
semantics, and Nova leaves them alone when it binds the port. So a port that
comes back from a tag query was demonstrably created by this plugin, for this
group. `fleeting-cluster` is the same key that marks the group's servers in
Nova metadata, so ports and instances carry one consistent marker across both
services.

Ports are cleaned up when their instance is deleted. But a port only becomes
findable by instance once Nova writes `device_id` onto it, which happens on
the compute node after scheduling — anything that loses the port before that
(a build that dies unscheduled, a server deleted by hand, a `DeleteServer`
that fails) leaks an address from the subnet's allocation pool permanently.
So `Update` also sweeps, every 5 minutes, and it answers two questions in
order.

**Is the port ours?** Both ownership tags, or it is not touched. Full stop.

What the tags prove is that nothing else in the project uses those two
strings. They are a namespace, not a credential — Neutron scopes port
permissions by project, so anyone who can tag a port here can already delete
it here, and there is nothing to be gained by dressing a port up in these
markers to have the sweep remove it. So the prerequisite is the ordinary one
for an autoscaler: **an OpenStack project this plugin is the only such user
of**. If the project is shared with something that might write the same tags,
set `disable_orphan_port_sweep = true` and reclaim ports by hand. The plugin
logs which way it is running at startup.

**Is it still in use?** It fails all three of:

- a `device_id` naming a server the group still has;
- an instance carrying that token in the group's current server list, in any state;
- a creation stamp inside the last 30 minutes.

The token is what makes the second question answerable. A build can sit
unscheduled for hours waiting on capacity or on a volume, and its port stays
unattached the whole time; age alone cannot tell that apart from a leak, so as
long as Nova still lists the instance, the port is left alone. The 30-minute
grace covers only what the token cannot: between creating the port and Nova
listing the server, no server carries it yet.

It is a token rather than the server name because names repeat. They come from
a counter that restarts with the plugin process, so after a restart a fresh
`vm-1` would shield the leaked port of an earlier `vm-1` for as long as it
lived. A token is generated once per create, written to the port tag and the
server metadata in the same breath, and never handed out again.

A `device_id` is Neutron's record of a binding, not Nova's, and it outlives a
teardown Neutron never finished — port cleanup gives up after 30 seconds and
the instance deletion succeeds either way. Skipping every port that has one
would hide such a port from every later sweep, so a `device_id` naming
nothing in the group's server list is put to Nova directly. Only a `404`
authorises the delete, and that delete is a single attempt: a `409` is the
cloud saying the binding is real after all, and the port is left alone.

The age is a tag rather than Neutron's `created_at` because `created_at`
only exists on clouds running the `standard-attr-timestamp` extension, and
comes back zero everywhere else. Keeping it in memory instead would answer for
one process only — a restart between creating the port and Nova listing the
server, or a second plugin process mid-rollout, would each see a live port
with no record and take it for a leak. On the port, the stamp reads the same
from any process. A port whose stamp is missing, unparseable, or in the future
(a clock that went backwards) is never deleted.

Neutron has no way to set tags in the create call, so they go on in a second
request. A port that could not be tagged is deleted again rather than left
behind — an untagged port is one the sweep could never prove it owns, and so
one it could never reclaim. That compensating delete runs on a context
detached from the caller's, since the likeliest reason tagging failed is that
the caller's context was cancelled between the two requests.

The create itself can fail the same way — the response lost to a timeout, a
dropped connection, a proxy — leaving Neutron with a port whose ID the plugin
never learned. That one is recovered by name: every pre-created port is named
`<instance>-<token>` for the same per-create token that goes into the tags,
and Neutron matches names exactly, so the failure path lists that one name and
removes the untagged, unattached port it finds. Both searches run on a context
of their own, since the likeliest reason either request failed is the caller
giving up mid-flight.

What stays beyond reach is a port Neutron materialises after that search has
already looked. It keeps the plugin's description, so it is counted and
reported at startup along with the pre-tagging ones, for a manual cleanup.

The server create at the end of all this has the same failure mode with a
worse consequence. Nova answers `POST /servers` before the instance reaches a
compute node, so a lost response leaves a server that exists and is about to
be given the ports just made for it — and deleting them there takes the
network away from a machine that is booting. Only a `4xx`, which is Nova
having read the request and declined it, sends the ports straight back.
Anything else is put to the group's server listing by creation token: a
server carrying it means the create worked and only the acknowledgement went
missing, so the instance is adopted rather than abandoned. If no server
carries it, or the listing cannot be had, the ports stay and the sweep
decides about them later on that same token.

> **Requirements:** port tagging needs Neutron's `standard-attr-tag`
> extension (or the older `tag-ext`), checked once at startup, *and*
> permission to use it. The extension list says what Neutron implements;
> policy says who may write tags, and only the first attempt tells them
> apart — so an account that may create and delete ports but not tag them is
> found out on the first create, which then goes through untagged. Either
> way pre-creation still works and ports are still torn down with their
> instances; what is lost is the sweep, since an unattached port nobody can
> prove ownership of is one the only safe thing to do with is nothing. The
> plugin says which of the two it hit, at startup or on that first create.
>
> The one case where it does not carry on untagged is a denial whose port
> could not be removed again. Continuing would retire the sweep — the only
> thing that could still have collected that port — and put a second port up
> beside it for the same instance, so that create fails instead and says the
> port is still there. The next one tries the tag write again.
>
> The sweep does not depend on the current configuration still pre-creating
> ports. Remove `subnet_id` and the ports the old configuration left are
> still tagged, still provably this group's, and still reclaimed — that is
> the moment they most need it, since nothing will ever attach them again.
>
> Two group `name` values are rejected at startup instead, both because the
> tag they produce would not work: one long enough to push
> `fleeting-cluster:<name>` past Neutron's 60-character tag limit, and one
> containing a comma. The comma is the separator in Neutron's `?tags=` filter
> and cannot be escaped, so such a tag can be written to a port but never
> matched — creates would keep working while the sweep quietly found nothing.
> Rename the group.

> **Upgrading:** ports created by earlier versions have no tags and no name.
> They are still torn down with their instance — teardown also accepts an
> exact-match description, and there the port is already attached to the
> server being deleted, so there is little ambiguity about whose it is. The
> sweep will never reclaim them, though: with no tags there is no proof of
> ownership, and no token to attribute them to an instance. At startup the
> plugin counts the unattached ones and logs how many need deleting by hand.
>
> That description fallback is the one place the plugin deletes without
> proof, and the bare `fleeting-plugin-openstack` marker is shared by every
> group that has ever run here — so a port an operator created by hand with
> that exact description, attached to a worker, would go with it. Once the
> startup count reaches zero and no instance predates tagging, set
> `disable_legacy_port_cleanup = true` and tags become the only thing the
> plugin deletes on, anywhere.
>
> Find them yourself with:
>
> ```sh
> openstack port list --long -f value \
>   -c ID -c Description -c "Device ID" -c Tags |
>   awk '$2 == "fleeting-plugin-openstack" && $3 == ""'
> ```

The plugin also forwards `server_spec.security_groups` to the
pre-created port — without that, Nova would only attach the tenant
default group (Nova does not retroactively apply server-level
security groups to ports it did not create). Note that the Neutron
port API requires security group **UUIDs**, not names, so when
`subnet_id` is set every entry in `security_groups` must be a UUID.


### Default connector config

| Parameter                | Default  |
|--------------------------|----------|
| `os`                     | `linux`  |
| `arch`                   | `amd64`  |
| `protocol`               | `ssh`    |
| `username`               | `unset`  |
| `use_static_credentials` | `false`  |

`os`, `arch` and `protocol` left unset are taken from the image's `os_type` and
`architecture` properties where it has them. Without `use_ignition` the plugin
cannot install a key of its own and refuses to start unless
`use_static_credentials = true`.

When `username` is left unset, the plugin falls back to the image's
`os_admin_user` metadata property. The same account is used both to
authorize the plugin's SSH key (via Ignition) and to open the connection,
so the two cannot drift apart. If neither is set, the plugin fails with a
clear error rather than silently using the wrong user.

The image is read at startup, whichever way `server_spec` names it —
`imageRef`, `image_name` or `image_ref_from_metadata` — so instances that
were already running when the runner restarted can be connected to before
any new one is created. An `imageRef` that cannot be read still fails
startup, since it names an image by ID and getting that wrong is a
configuration error. The two indirect forms only warn: every create
resolves them again, so a Glance that is briefly unavailable does not
ground a fleet that would otherwise come up.

Those two forms are also expected to move — republishing a worker image
under the same name is how a fleet is updated — and an instance booted
before the move still has to be reached as the *old* image's
`os_admin_user`, with its `os_type` and architecture. So the reference each
instance booted from is recorded in its Nova metadata under
`fleeting-image`, and connection details are derived from that rather than
from whatever the last create resolved. For instances predating this the
plugin falls back to Nova's own `image` field, and for a volume-booted one
that has neither (Nova reports no image for those) to the group's most
recent resolution, which is what every instance used to get.

### Which address the runner connects to

The plugin reports an instance's **fixed** (tenant-internal) address as
`internal_addr` and its **floating** (externally routable) address as
`external_addr`. GitLab Runner dials `internal_addr` unless you set
`use_external_addr = true` in `[runners.autoscaler.connector_config]`, so:

- Runner **inside the same tenant network** as its workers — the default —
  connects over the fixed address. No floating IP is needed at all.
- Runner **outside** the tenant — set `use_external_addr = true` and give
  the workers floating IPs.

If an instance only has one kind of address, both fields report it. When
several addresses qualify, IPv4 is preferred over IPv6 and the choice is
stable across calls. Setting `accessIPv4` on the server overrides all of
this and is used for both fields.

### Instances the plugin deletes on its own

Besides the instances GitLab Runner asks it to remove, the plugin deletes
any instance in its group that Nova reports as `ERROR`, `SHUTOFF`,
`UNKNOWN`, `DELETED`, `SOFT_DELETED`, `SUSPENDED`, `SHELVED`,
`SHELVED_OFFLOADED`, `PAUSED`, `RESCUE` or `VERIFY_RESIZE`. None of these
returns to service without someone acting on it, and the runner never issues a
removal for them on its own initiative, so without this they would sit in the
tenant consuming quota forever.

Note this includes an instance that was stopped rather than broken — by a
guest-initiated shutdown, a host evacuation, or an operator running
`openstack server stop`, `pause`, `suspend`, `shelve`, `rescue` or `resize`.
CI workers are ephemeral, so there is nothing to preserve, but don't use a
group's `name` metadata tag on an instance you intend to work on by hand.


OpenStack setup
---------------

1. You should create a special user (recommended) and project (optional),
   then export clouds.yaml with credentials for that cloud.

  1. Optional: You can also use OS\_\* environment variables to authenticate.

2. You may create a tenant network for workers, in that case don't forget to add a router.
   In that case manager VM should have two ports: external and that tenant network,
   so it will be able to connect to the worker instances.

3. You should upload a special image with container runtime installed in it.
   For example we use [Flatcar Linux](https://stable.release.flatcar-linux.net/amd64-usr/current/)

4. *(Optional)* You should generate SSH keypair which will be used by manager instance to connect to workers.
   Public key must be added to Nova from the user.

   Note: that key required only for Cloud-Init based images. For a Flatcar plugin can generate dynamic ssh key and pass it via Ignition script.

Preparation of the resources could be done by Heat using [heat/stack.yaml](heat/stack.yaml).
But consider it as an example.


Example runner config
---------------------
```toml
concurrent = 16
check_interval = 0
shutdown_timeout = 0
log_level = "info"

[session_server]
session_timeout = 1800
listen_address = ":8093"
advertise_address = "mgr.scalingrunner.cloud:8093"

[[runners]]
name = "manager"
url = "https://gitlab.com"
token = "token"
executor = "docker-autoscaler"
output_limit = 10240
shell = "bash"
environment = [
  "FF_NETWORK_PER_BUILD=1",
  "FF_USE_FASTZIP=1",
  "ARTIFACT_COMPRESSION_LEVEL=default",
  "CACHE_COMPRESSION_LEVEL=fastest",
  "FASTZIP_ARCHIVER_BUFFER_SIZE=67108864"
  ]

[runners.cache]
Type = "s3"
Shared = true

[runners.cache.s3]
ServerAddress = "s3.foo.bar"
AccessKey = "access"
SecretKey = "secret"
BucketName = "cache"

[runners.docker]
disable_entrypoint_overwrite = false
oom_kill_disable = false
disable_cache = true
shm_size = 0
network_mtu = 0
# host = "unix:///run/user/1000/podman/podman.sock"
# tls_verify = false
# image = "quay.io/podman/stable"
image = "almalinux:9"
privileged = true
pull_policy = ["always", "always"]

[runners.autoscaler]
capacity_per_instance = 1
max_use_count = 10
max_instances = 16
# NOTE: If you manually download plugin and place it into your PATH:
# plugin = "fleeting-plugin-openstack"
# Or just run `gitlab-runner fleeting install` and it'll download OCI image automatically.
plugin = "ghcr.io/ezintz/fleeting-plugin-openstack:0.35.1"

[runners.autoscaler.plugin_config]
cloud = "runner"
clouds_config = "/etc/gitlab-runner/clouds.yaml"
name = "scaling-runner-stack-id"  # required, and unique per runner configuration
nova_microversion = "2.79" # train+
boot_time = "10m"
use_ignition = true  # enable injection of dynamic SSH key into Ignition config
# token_min_validity = "always"  # default: fresh Keystone token before every create ("10m" to renew only near expiry, "0s" to disable)
# disable_orphan_port_sweep = true  # only if this OpenStack project is shared with something that writes the plugin's port tags
# disable_legacy_port_cleanup = true  # once no instance predates port tagging: delete ports on tags alone, never on a description
# auth_from_env = true  # authenticate from OS_* even though `cloud` is set above
# volume_type = "ssd"  # optional: boot from a fresh volume of this type...
# volume_size = 40     # ...and this size (GB). Both required together.

[runners.autoscaler.plugin_config.server_spec]
name = "scaling-runner-%d"                                               # %d replaced with instance index
description = "GitLab CI Docker runners with autoscaling"
tags = ["GitLab", "CI", "Docker", "Scaling"]
imageRef = "d5460af5-83f3-47d7-9c4f-80294c66b267"                       # Flatcar Linux (ID)
image_name = "flatcar"                                                  # Resolve imageRef by name on each VM creation.
# image_ref_from_metadata = "runner-image"                              # Alternative: resolve imageRef via image metadata key.
flavorRef = "4e9d4fa4-a703-4850-8bc1-58b5e139ab57"                      # xlarge flavor
# flavor_name = "xlarge"                                                # Alternative: resolve flavorRef by name on each VM creation.
# key_name = "ci-admin"                                                 # SSH public key for worker nodes
networks = [ { uuid = "f05e7f64-9e0f-4c5c-acb0-b636000d7301", subnet_id = "a1b2c3d4-0000-1111-2222-e05e7f649e0f" } ]  # tenant network + subnet
security_groups = [ "cee22d91-bb9a-455d-be88-e911d3cb066a" ]            # allow SSH ingress from tenant network
scheduler_hints = { group = "a9c941cb-5b34-46e0-8fc6-7471e3b77c75" }    # [Soft-]Anti-Affinity group
# May be used to pass #cloud-config or ignition scripts.
# If use_ignition == true, plugin will try parse existing script to inject passwd.users entry.
# Example: disable OS auto-updates
user_data = '''
{
  "ignition": {
    "version": "3.4.0"
  },
  "storage": {
    "files": [
      {
        "overwrite": true,
        "path": "/etc/flatcar/update.conf",
        "contents": {
          "compression": "",
          "source": "data:,SERVER%3Ddisabled%0AREBOOT_STRATEGY%3Doff%0A"
        },
        "mode": 272
      }
    ]
  }
}
'''

[runners.autoscaler.connector_config]
# username = "fedora"                    # Can be extracted from Image metadata os_admin_user
# password = ""                          # not used
# key_path = "/etc/gitlab-runner/id_rsa" # private key passed to server_spec.key_name. Required in cloud-init mode, optional for Ignition.
# use_static_credentials = true          # Tells to use key provided above.
keepalive = "30s"
timeout = "0m"
use_external_addr = false

[[runners.autoscaler.policy]]
idle_count = 2
idle_time = "30m0s"
scale_factor = 0.0
scale_factor_limit = 0
```


Contributing
------------

Bug reports, feature requests and pull requests are welcome:
[open an issue][issues] or send a pull request against `main`. For a bug,
include the plugin version, the runner log and your `plugin_config` without
credentials.

Report security problems privately, as described in [SECURITY.md](SECURITY.md),
not in a public issue.

CI runs these checks on every pull request:

```bash
go test -race -v ./...   # the race detector is required: some tests only fail under it
golangci-lint run
```

[issues]: https://github.com/ezintz/fleeting-plugin-openstack/issues


Verifying releases
------------------

Every release is built by the [SLSA3 Go builder][slsa-go] (signed in-toto
provenance attached to each binary) and the resulting multi-arch OCI image
is signed with [cosign][cosign] keyless via the GitHub OIDC token. Both
signatures are recorded in the public [Rekor][rekor] transparency log.

### Verify the binary

```bash
# Download the binary and its provenance from the release
gh release download v0.35.1 --repo ezintz/fleeting-plugin-openstack \
  --pattern 'fleeting-plugin-openstack-linux-amd64*'

slsa-verifier verify-artifact \
  --provenance-path fleeting-plugin-openstack-linux-amd64.intoto.jsonl \
  --source-uri github.com/ezintz/fleeting-plugin-openstack \
  --source-tag v0.35.1 \
  fleeting-plugin-openstack-linux-amd64
```

Releases from v0.35.1 on also carry `checksums.txt` (SHA-256 of every binary,
provenance file and SBOM) and one SPDX SBOM per binary (`*.spdx.json`). The
checksums catch a damaged download; only the provenance check above proves
where the binary was built.

### Verify the OCI image

```bash
cosign verify \
  --certificate-identity-regexp 'https://github.com/ezintz/fleeting-plugin-openstack/.github/workflows/release.yml@.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/ezintz/fleeting-plugin-openstack:0.35.1
```

Up to and including 0.35.0 only the exact `X.Y.Z` tags are signed. From
0.35.1 on, the moving tags (`latest`, `X`, `X.Y`) point at the same
signed image.

Pin to an immutable digest in production (`...@sha256:...`) instead of a
mutable tag.

[slsa-go]: https://github.com/slsa-framework/slsa-github-generator/blob/main/internal/builders/go/README.md
[cosign]: https://docs.sigstore.dev/cosign/
[rekor]: https://docs.sigstore.dev/rekor/overview/
