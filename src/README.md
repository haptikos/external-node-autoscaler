# external-node-autoscaler (`src/`)

Karpenter core, linked as a library, with a provider for external clouds.
Karpenter decides who needs a machine; `liqoctl` connects it; the code here is
only how a machine is made. It replaced the Python operator this repo
started with; how, and what each live run showed, is in
[`../docs/karpenter-migration-plan.md`](../docs/karpenter-migration-plan.md).

**What is here:** three providers, Vultr, OVH and Hetzner Cloud, behind one
interface; any number of accounts at each; one NodePool can rent across
accounts and regions on price and fall through when one is sold out or refuses; GPU pools. Not yet:
custom images, extra user data, volumes, and replacing machines when a
NodeClass changes (Step 6 of the plan).

**What has run for real,** on an EKS hub with real Liqo: the whole life of a
CPU machine at Vultr, OVH and Hetzner and of a GPU machine at OVH; one pool renting
from OVH in two regions and Vultr at once; waiting for stock; switching to
OVH when Vultr refused; five machines at once at Hetzner; deleting a machine before it joined; running beside
AWS's Karpenter. **What has not:** a GPU machine at Vultr, a pool that
mixes Hetzner with another provider, repair of a machine that dies after
joining, a burst of more than five machines, and two accounts of the same
provider, which has only run against stand-in APIs.

```
cmd/controller/              main: Karpenter's controllers + ours
pkg/apis/v1alpha1/           ExternalNodeClass, ProviderAccount
pkg/accounts/                turns ProviderAccounts and their Secrets into providers
pkg/cloudprovider/           Create / Delete / Get / List / GetInstanceTypes
pkg/controllers/account/     sets ProviderAccount Ready, or says why not; guards its deletion
pkg/controllers/nodeclass/   sets ExternalNodeClass Ready, or says why not
pkg/controllers/join/        peers a booted machine, ties its node to the NodeClaim
pkg/controllers/leaked/      releases machines the provider has that nothing tracks
pkg/liqo/                    runs liqoctl; probes a machine; cleans the hub after one
pkg/providers/               the contract every provider implements
pkg/providers/vultr/         the Vultr API: catalog, rent, list, release
pkg/providers/ovh/           the same for OVH Public Cloud
pkg/providers/hetzner/       the same for Hetzner Cloud
pkg/providers/*/fake/        stand-in APIs for tests
pkg/pki/                     per-machine certificate authorities
pkg/bootstrap/               cloud-init user data, and provision.sh
examples/                    a NodeClass and NodePool to start from
../charts/external-node-autoscaler/  the chart, including the ExternalNodeClass CRD
```

Pinned to Karpenter `v1.15.1`. Its CRDs (NodePool, NodeClaim, NodeOverlay) are
applied from upstream at that tag by `make crds`, not vendored. On a cluster
that already runs another Karpenter, use `make crds CORE_CRDS=skip`: the two
share those CRDs, and applying ours would replace the other one's version.
The other Karpenter must be built on the same `v1.15.1`. Each acts only on the
NodePools that name its own kind of NodeClass, and events from this one come
from `external-node-autoscaler`.

## Use

Every target that touches a cluster needs `CONTEXT=<kube context>` and refuses
to run if `kubectl` is pointed anywhere else.

```sh
make test
make install CONTEXT=<hub> CLUSTER_NAME=<name>   # CRDs + chart, image from GHCR
kubectl -n external-node-autoscaler create secret generic vultr-creds \
  --from-literal=VULTR_API_KEY=...
kubectl apply -f examples/accounts.yaml # edit first: keep the accounts you have
kubectl get provideraccounts            # READY True
kubectl apply -f examples/cpu-pool.yaml
kubectl get externalnodeclasses         # READY True
kubectl get nodepools                   # READY True
```

`CLUSTER_NAME` has no default and must be unique among the clusters that rent
from the same provider accounts: it is how each tells its machines from the
others', and the cleanup releases machines carrying its mark that it has no
NodeClaim for.

`make run CONTEXT=<hub> CLUSTER_NAME=<name>` runs the controller from your machine against the
cluster instead of installing it. Do not do both at once: the local one skips
leader election.

### Accounts

Where machines can be rented is one `ProviderAccount` object per real
account. It holds what is not secret and names a Secret, in the controller's
namespace, that holds the keys:

| Field | Meaning |
| --- | --- |
| `spec.type` | `vultr`, `ovh` or `hetzner` |
| `spec.credentialsSecret` | Secret with `VULTR_API_KEY`; or with `OVH_APPLICATION_KEY`, `OVH_APPLICATION_SECRET` and `OVH_CONSUMER_KEY`; or with `HCLOUD_TOKEN`, a Read & Write API token of one Hetzner Cloud project |
| `spec.ovh.endpoint` | Which OVH API: `ovh-eu` (default), `ovh-ca`, `ovh-us`. Not a region |
| `spec.ovh.project` | The Public Cloud project id. Required for `ovh` |
| `spec.ovh.subsidiary` | Which OVH price list (`FR`, `CA`, ...). Defaults to the endpoint's own |

- **Keys are read when used.** A Secret created, fixed or replaced takes
  effect within half a minute, with no restart.
- **`kubectl get provideraccounts -o wide`** shows whether the provider
  accepts the keys, and the reason when it does not. An OVH consumer key must
  have been validated once in a browser; a fresh one fails like a wrong one.
- **One object per real account.** A second object with the same Vultr key, the
  same OVH project or the same Hetzner token is refused, and says which one it duplicates.
- **An account cannot be deleted while this cluster's machines are rented
  from it.** It waits, and says how many. If the keys no longer work it
  cannot tell and keeps waiting; removing its finalizer by hand then means
  whatever still runs there is no longer tracked.

### Settings

| Chart value | Meaning |
| --- | --- |
| `config.clusterName` | Mark on every machine: a tag at Vultr, a name prefix at OVH, the label `byon.haptikos.io/cluster` at Hetzner. Only machines carrying it are ever listed or deleted. Clusters sharing an account must differ, it must not change while machines exist, and it must not contain `--`. For Hetzner it must also be a valid label value (at most 63 characters of letters, digits, `-`, `_`, `.`) |
| `config.liqoVersion` | Liqo version each machine installs. Must match the hub and the image |
| `config.liqoNamespace` | Where Liqo is installed, on the hub and on every machine |
| `config.peerTimeout` | How long one `liqoctl peer` may take. Boot time plus this must fit in Karpenter's 15 minutes |
| `config.noStockMaxWait` | Longest a machine type is avoided in one account and region after "no stock". Default `1m`; `0` asks on every attempt |
| `config.failedMaxWait` | The same after a failed build or a refusal with a reason. Default `24h` |
| `config.hubCleanupErrorAfter` | How long a released machine's peering may take to leave the hub before the controller logs an error. The cleanup is retried before and after. Default `2m`; `0` logs from the first retry |
| `config.hubEgressIps` | Space separated. When set, the only sources a machine admits to its k3s API and WireGuard ports |

## How a machine becomes a node

1. Karpenter creates a NodeClaim. `Create` mints the machine's certificate
   authorities, stores a client credential in a Secret, and rents the machine
   with those CAs in its cloud-init.
2. The joiner looks at the NodeClaim every 15 seconds: does the machine have
   an address, does its k3s answer, is its node Ready and labelled
   `external-node-autoscaler/bootstrap=complete` by `provision.sh`.
3. When it is, the joiner runs `liqoctl peer`, telling Liqo to advertise
   exactly the capacity Karpenter planned for. Liqo creates a virtual node
   named after the machine, which is named after the NodeClaim.
4. The joiner writes the NodeClaim's providerID onto that node, together with
   Karpenter's `unregistered` taint.
5. Karpenter recognises the node, copies the pool's labels and taints onto
   it, removes its taint, and pods schedule.

To see where one is stuck: `kubectl describe nodeclaim <name>`, and the
controller log filtered on `nodeclaim.join`.

## How a machine goes away

Karpenter decides (the node is empty, the pool was deleted, the NodeClaim
never registered) and deletes the NodeClaim. It drains the Node and removes
it, then calls `Delete` every few seconds until the machine is gone:

1. **Unpeer**, with `liqoctl unpeer`, if there is a peering and the machine
   answers. It runs in the background and can take minutes.
2. **Clean the hub**, always: the tenant namespace, ForeignCluster, slice,
   virtual node and namespace map, stripping the finalizers that would
   otherwise wait forever for a machine that is about to stop existing. One
   leftover here stops offloading for every other machine.
3. **Release the machine** at the provider.
4. Report it gone once the provider says so. Kubernetes then removes the
   credentials Secret with the NodeClaim.

A machine that died, or never peered, skips step 1. One that vanished by some
other path still gets step 2.

Two things Karpenter does not do, which are handled here:

- **Leaked machines.** Every 5 minutes, any machine carrying this cluster's
  tag that no NodeClaim accounts for, and is more than 10 minutes old, is
  released. This is why `config.clusterName` must be unique per cluster on a
  shared account: a second cluster with the same name would see the first
  one's machines as leaked and delete them.
- **Dead machines.** A virtual node NotReady for 10 minutes is replaced,
  without waiting for its pods to be evicted: a machine that only lost its
  tunnel loses the pods still running on it.
  This is Karpenter's `NodeRepair` feature gate, which Karpenter leaves off
  and the chart turns on (`config.featureGates`). Off, a machine that still
  exists but stopped answering stays, and bills, until its NodeClaim is
  deleted by hand. A machine deleted at its provider is replaced within a
  couple of minutes either way.

The permissions `liqoctl` needs are broad: it creates a namespace per machine
with a gateway, an identity and RBAC of its own. They include Secrets
cluster-wide and the right to grant roles. See the chart's `rbac.yaml`.

## Configuring a pool

A pool is two objects.

**ExternalNodeClass** says where to rent and what the machine boots with:

| Field | Meaning |
| --- | --- |
| `spec.rentFrom[].account` | A ProviderAccount's name. Required |
| `spec.rentFrom[].region` | Region in the provider's spelling: `ewr` at Vultr, `GRA11` at OVH, `fsn1` at Hetzner. Required |
| `spec.rentFrom[].image` | Operating system by name match in that region. Default `Ubuntu 24.04` |
| `spec.gpu` | Install the NVIDIA stack. Default `false` |
| `spec.reserved.cpu` | CPU each machine keeps for k3s and Liqo. Default `700m` |
| `spec.reserved.memory` | Memory each machine keeps. Default `1536Mi` |
| `spec.sshPublicKeys` | Keys authorized on every machine, for debugging. Without any, the machine's firewall keeps SSH closed |
| `spec.sshAllowedFrom` | Addresses or CIDRs allowed to reach SSH when keys are set. Empty is any source |

`rentFrom` takes up to 20 entries, and the same account may appear once per
region. The pool rents from whichever entry sells the cheapest machine that
fits, and moves to the next when one has no stock. Every account named must
be Ready, or the NodeClass is not: a pool that looks as if it can fall back
and cannot is worse than one that says so.

Mistakes in shape are rejected at `kubectl apply`. What only the provider can
tell (an account that is not usable, a region the provider sells nothing in,
an image name that matches nothing) is reported on the object within a minute, and the NodePool will not
launch until it is fixed: `kubectl describe externalnodeclass <name>`.

Machine types are Vultr plan ids, OVH flavor names and Hetzner server type
names (`cx22`, `cpx31`, `ccx13`...) in the NodePool's
`node.kubernetes.io/instance-type` requirement. Karpenter rents the cheapest
one that fits the pending pods and falls back to the next when there is no
stock. A GPU machine is only offered with its GPU when `spec.gpu` is true.

Every machine carries three labels a NodePool or a pod can require:
`byon.haptikos.io/provider` (`vultr`, `ovh` or `hetzner`), `byon.haptikos.io/account`
(the ProviderAccount's name) and its region as `topology.kubernetes.io/zone`.

Removing a `rentFrom` entry does not strand its machines: they are still
released through their account. Karpenter sees them as drifted and replaces
them.

A machine type that is refused for a reason, or accepted and then fails to
build, is left out for a while in that account and region, so the next attempt
takes another: 3 minutes, then 9, 27, 81 and so on for each refusal in a row,
up to a day (`config.failedMaxWait`). Renting it there again starts over, and
so does restarting the controller.

"No stock" is waited out for a minute (`config.noStockMaxWait`), then the type
is asked for again, for as long as a pod waits for it: one NodeClaim that
comes and goes, and one refused request, per minute. Other types and places
of the pool are still tried in the same attempt. `"0"` is no wait at all, an
attempt every few seconds; above 3 minutes the wait grows as above up to the
value. A provider listing a type as unavailable never stops an attempt: the
answer to the request is what counts.

**When a pod stays Pending and nothing is rented**, `kubectl describe pod`
shows a `MachineTypeUnavailable` event such as `Waiting for NodePool gpu,
where nothing can be rented now: a10-45 (out of stock).` The pool has the
same event, also when only some of its machine types are affected: `Cannot be
rented now: a10-45 (out of stock), d2-4 (refused recently) and 8 more.` The
first five types are named and the rest counted. The controller log has the
line when it changes, and at debug level the accounts and regions tried.

The reason is one of three. `out of stock` passes by itself. `account limit
reached` is a quota or spending limit of the account at the provider: it is
retried the same way, but only the provider can lift it, and its own text is
in the controller log. `refused recently` is anything else, also in the log.

Karpenter writes its own `FailedScheduling` event next to ours, and in this
case it is misleading: a pool with nothing in stock is left out before
scheduling, so that event names another pool's taint.

Not offered, because a machine rented from them would not work or cannot be
ranked:

- Vultr: plans with no local disk, AMD GPU plans, fractional (shared) GPU
  plans.
- OVH: Windows flavors, and flavors with no hourly price in OVH's public
  catalog. A flavor OVH marks unavailable is offered and asked for like any
  other.
- Hetzner: Arm (CAX) server types, since `provision.sh` installs amd64
  binaries, and types past their deprecation date. Hetzner Cloud sells no GPU
  types, so a GPU pool never rents there.

Prices come from each provider: Vultr's plan list, OVH's public catalog
for the account's price list, and Hetzner's net hourly price per location. They are compared as numbers, dollars against
euros, with no conversion.

**NodePool** is Karpenter's own object: machine types, labels, taints, limits,
when to give a machine back. Two entries are required for Liqo and are easy to
miss; both are in `examples/cpu-pool.yaml` with the reason:

- label `liqo.io/type: virtual-node`
- taint `virtual-node.liqo.io/not-allowed=true:NoExecute`

## provision.sh

`pkg/bootstrap/provision.sh` is what every rented machine runs on first
boot: k3s, Liqo, the firewall, and on a GPU machine the NVIDIA driver,
container toolkit and device plugin. It is embedded in the binary and sent as
cloud-init user data, so changing it needs a new image, and only machines
rented afterwards run the new version.

- **The firewall comes first**, before anything is installed: everything
  inbound is denied except the hub's ports, from `config.hubEgressIps` when
  that is set. SSH is closed unless the NodeClass has `sshPublicKeys`.
- **What it downloads is pinned**: the k3s version and the hash of its
  installer, the hash of `liqoctl` for the Liqo version, and the hash of the
  NVIDIA device plugin manifest, all at the top of the script. A mismatch
  stops the boot. Moving a version means moving its hash; a Liqo version with
  no hash listed is refused. The Dockerfile pins the same `liqoctl`.
- Not pinned: packages from `apt` (Ubuntu's and NVIDIA's repositories), which
  are checked against their repository keys only.

## Changing the NodeClass type

Edit `pkg/apis/v1alpha1/externalnodeclass.go`, then `make generate`. That
rewrites the deep copies and the CRD in the chart. CI fails if they are stale.

## Changing the Karpenter version

Bump it in `go.mod` and `KARPENTER_VERSION` in the Makefile together, then
re-diff `charts/external-node-autoscaler/templates/rbac.yaml` against
`kwok/charts/templates/clusterrole.yaml` in the Karpenter repo at the new tag.
A missing permission does not fail the install; it shows up as one controller
logging `forbidden` in a loop.
