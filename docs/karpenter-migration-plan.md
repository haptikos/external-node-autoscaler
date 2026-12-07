# Plan: move scaling decisions to Karpenter

Status: plan, nothing built yet. Written 2026-11-09.

## Goal

Write as little code as possible by giving each job to something that already
does it:

| Job | Owner |
| --- | --- |
| Who needs what: pending pods, bin-packing, machine choice, limits, idle, consolidation, drift | **Karpenter core** (as a library) |
| How a machine connects to the hub | **`liqoctl`** (shelled out to, as today) |
| How to create and delete a machine at a provider, and what it boots with | **our code** |

The result is one Go binary: Karpenter core plus our `CloudProvider` plus one
small "joiner" controller. The Python operator stays in the repo, untouched,
until the Go version matches it in the experiment cluster, and is deleted
then. (It was, on 2026-11-14; see Step 7.)

## What was checked, and what changed

Checked against source on 2026-11-09: `kubernetes-sigs/karpenter` at `main`
(`1763b53`, latest release tag `v1.15.1`) and `liqotech/liqo` at `v1.2.0`.

### Confirmed

| Earlier claim | Evidence |
| --- | --- |
| A Node is matched to its NodeClaim by `spec.providerID` only | `pkg/utils/nodeclaim/nodeclaim.go`, `AllNodesForNodeClaim` |
| A missing `karpenter.sh/unregistered` taint only logs an error and emits an event; registration continues | `pkg/controllers/nodeclaim/lifecycle/registration.go` |
| Registration deadline is 15 minutes | `liveness.go`, `registrationTimeout`. It is a constant: **not configurable** |
| Karpenter only touches NodePools/NodeClaims whose `nodeClassRef` group/kind is one of ours, so it can sit next to another Karpenter | `pkg/utils/nodepool/nodepool.go`, `IsManaged` |
| A NodePool is not usable until its NodeClass has a `Ready` condition | `pkg/controllers/nodepool/readiness/controller.go` |
| Liqo never sets `spec.providerID`, so we must patch it | no occurrence of `providerID` anywhere in Liqo's Go source |
| Importing Liqo as a Go library would fight Karpenter's dependencies | Liqo: k8s `0.35.2`, controller-runtime `0.23.1`. Karpenter: k8s `0.36.1`, controller-runtime `0.24.1`. Keep shelling out to `liqoctl` |
| No ready-made provider to reuse for our clouds | Web search: nothing for Vultr; one unofficial OVH project aimed at OVH's managed Kubernetes, not plain VMs |

### Corrected

1. **Initialization is looser than I said.** I claimed the node's allocatable
   had to cover the declared machine capacity. It does not. Karpenter needs:
   Node `Ready`, no startup taints, no `not-ready`/`unreachable` taints, and
   each *requested extended resource* (for example `nvidia.com/gpu`) non-zero in
   allocatable (`initialization.go`). The slice does not have to match the
   instance type exactly.

2. **The teardown deadlock I described does not exist; a different problem
   does.** The real order (`lifecycle/controller.go`, `finalize`) is:
   NodeClaim deleted → Karpenter deletes the Node → drains it → Node object is
   gone → *only then* `CloudProvider.Delete` is called. Karpenter is not
   holding the Node while it waits for us. The real risk is the reverse: Liqo's
   virtual kubelet is still running when the Node object disappears, and it
   **re-creates the Node** (`cmd/virtual-kubelet/root/root.go`, the status
   error handler creates the node when it is not found). That "ghost" node has
   no providerID, so Karpenter ignores it, and it lives until our `Delete`
   unpeers. Expected to be seconds and self-healing; must be seen in the spike.

3. **Karpenter core does not remember sold-out machine types.** On
   `InsufficientCapacityError` it deletes the NodeClaim and tries again
   (`launch.go`). The "skip what just failed" memory is the provider's job: we
   keep a short-lived list and report those offerings as `Available: false`
   from `GetInstanceTypes`. Without it Karpenter retries the same sold-out
   flavor forever.

4. **We do not need to label and taint the virtual node ourselves.** Karpenter
   copies the NodePool's labels and taints onto the Node at registration, and
   Liqo keeps labels and taints it did not set itself
   (`liqoNodeProvider/utils.go`: it subtracts only its own last-applied set and
   merges). So `ensure_node_metadata` is not ported.

### New findings

5. **The NodePool must describe what Liqo does to pods**, or Karpenter's
   scheduling simulation is wrong:
   - Liqo's webhook adds a required node affinity `liqo.io/type=virtual-node`
     to pods in namespaces offloaded with the `Remote` strategy. The NodePool
     template needs that label, or Karpenter finds no pool for those pods and
     never scales. (`liqo.io` is not a label domain Karpenter restricts.)
   - Every virtual node carries the taint
     `virtual-node.liqo.io/not-allowed=true:NoExecute`. The NodePool template
     needs the same taint, or Karpenter rents machines for pods in
     non-offloaded namespaces that can never land on them.

6. **`liqoctl peer` in v1.2.0 takes `--cpu`, `--memory`, `--pods` and
   `--resource nvidia.com/gpu=N`.** That may remove the hand-built
   ResourceSlice in `liqo.py` (`create_slice`), which the code itself marks as
   "not evaluated yet". To check in the spike.

7. **The experiment hub has no Karpenter today** (it uses a managed node
   group), so coexistence is not a concern there. The hub runs Kubernetes 1.36
   and Karpenter `main` builds against 1.36 libraries; pin a release tag and
   check its compatibility table before starting.

8. **Small in-tree template exists.** `kwok/` in the Karpenter repo is a
   complete provider in about 1,000 lines including its NodeClass, and its
   `main.go` is 59 lines. Start from a copy of it. Community providers for
   plain-VM clouds (Hetzner, Linode, UpCloud) exist as further reference; I
   have not read their code.

### Resolved after review (2026-11-09)

9. **The providerID survives a virtual-kubelet restart.** Read from the code
   of Liqo's virtual-kubelet fork (`liqotech/virtual-kubelet` at `cb08879`,
   the commit Liqo v1.2.0 pins). On start, `ensureNode` (`node/node.go`) first
   patches the **status subresource** of the existing Node, which cannot
   change `spec`; it only calls `Create` when the Node is not found. Liqo's
   own writes (`liqoNodeProvider/utils.go`, `patchNode`) are strategic merge
   patches computed from two copies of its in-memory node, so a field it does
   not know about is never in the patch.

10. **The 15-minute deadline, and what happens when it passes.** The clock
    starts when the NodeClaim's `Registered` condition is first set, in
    practice at NodeClaim creation (`liveness.go`). When it runs out,
    Karpenter deletes the NodeClaim, which calls our `Delete` and returns the
    machine. The pod is still pending, so Karpenter rents another one. A box
    that needs more than 15 minutes therefore loops forever, paying for each
    attempt, and the NodePool is marked `NodeRegistrationHealthy=False`.
    There is no heartbeat or "in progress" signal, and the value is a Go
    constant, not a setting.

    What counts as registered is narrow, though: a Node object with the
    matching providerID. It does not have to be Ready, and the
    `Initialized` phase that follows has no deadline that I could find.
    Measured join time today is 5–10 minutes, so it fits, with thin margin on
    GPU boxes. Options, in order of preference:
    - **Pre-baked image** with the NVIDIA driver, container toolkit and k3s
      binaries already installed. Removes most of the boot time. Moved up to
      Step 5.
    - **Peer before the GPU is ready.** Needs `provision.sh` reordered; today
      the driver is installed before k3s on purpose, so k3s detects the
      NVIDIA runtime. Only if the image is not enough.
    - **Change the constant** in a fork of Karpenter core. Avoid: it costs a
      fork to maintain.

11. **A pod landing on the node before Karpenter has labelled it: closed.**
    The joiner patches the Node as soon as the object exists, before it is
    Ready, and that one patch sets both the providerID and the
    `karpenter.sh/unregistered:NoExecute` taint. Karpenter removes the taint
    only after it has copied the pool's labels and taints over. On Liqo
    adding taints itself: the VirtualNode object has a `taints` field (the
    Python operator uses it today), but `liqoctl peer` has no flag for it in
    v1.2.0, and `liqoctl create virtualnode` only takes `--labels`. We do not
    need either.

### Still unverified

- Does Karpenter's drain (Eviction API) work cleanly on offloaded pods?
  Checked once Step 3 runs end to end.
- How long the ghost node (correction 2) lives, and whether anything
  schedules to it.

## Target design

```
NodePool ──nodeClassRef──▶ ExternalNodeClass (our CRD: provider sections, image, userData, volumes)
   │
Karpenter core (unchanged, linked as a library)
   │ Create / Delete / Get / List / GetInstanceTypes / IsDrifted
   ▼
our CloudProvider ──▶ provider API (Vultr, OVH)      machine boots: cloud-init + provision.sh (unchanged)
   │ stores per-machine CAs + kubeconfig in a Secret
   ▼
joiner controller (watches NodeClaims)
   1. machine answers and is stamped "bootstrap complete"
   2. liqoctl peer  (with resource flags)
   3. as soon as the Node object exists (before Ready), one patch:
      spec.providerID + karpenter.sh/unregistered taint
   ▼
Karpenter registers the node, syncs labels/taints, schedules pods
```

`Delete`: `liqoctl unpeer`; if the box is dead, the existing hub-side cleanup
(`force_teardown`); then destroy the machine; return `NodeClaimNotFoundError`
once the provider no longer lists it. It must return quickly and be safe to
call every 5 seconds.

### What happens to the current code

| Today | Fate |
| --- | --- |
| `controller.py`, `packing.py`, `pools.py`, `resources.py` (about 1,330 lines) | Deleted. Karpenter does this |
| `config.py` (423) | Deleted. Replaced by NodePool + ExternalNodeClass schemas |
| `liqo.py` `create_slice`, `ensure_node_metadata` | Not ported (findings 4 and 6), if the spike agrees |
| `liqo.py` peer / unpeer / `machine_ready` / `force_teardown` | Ported to Go, still calling `liqoctl` |
| `pki.py`, `cloudinit.py` | Ported to Go (`crypto/x509`, templates) |
| `providers/vultr`, `providers/ovh` | Ported to Go on `govultr` and `go-ovh` |
| `provision.sh` | Unchanged |
| pool `priority` between providers | NodePool `weight`, or price |
| `minMachines` | Karpenter static NodePools (`spec.replicas`), if enabled in the pinned release; otherwise dropped |
| `systemReserve` / `daemonsetReserve` | Instance type `Overhead`; DaemonSet overhead is computed by Karpenter |

Rough size of new Go code: 1,500–2,000 lines plus tests.

## Steps

Each step ends with something that can be seen working. Do not start a step
before the previous one's exit check passes.

### Step 0 — Spike: can a Liqo virtual node be a Karpenter node? (2–3 days)

No real provider code. This step decides whether the rest happens.

**Skipped (2026-11-09), by decision.** The questions it was meant to answer
are now answered by the real thing in Step 3. The risk that carries is that a
design problem with Liqo virtual nodes shows up after Steps 1 and 2 are
written rather than before. The outline is kept for the list of checks, which
Step 3's exit now inherits.

1. Copy `kwok/` from the pinned Karpenter release into a scratch module.
   Change `Create` to rent nothing and return a providerID of the form
   `byon://<nodeclaim-name>`; `Get` returns found until a flag file says
   otherwise.
2. Install it and the Karpenter CRDs on the experiment hub. Create a NodePool
   with the Liqo label and taint from finding 5 plus a pool taint.
3. Scale `cpu-demand` to 1. A NodeClaim appears.
4. By hand: rent a Vultr CPU box with the current tooling, `liqoctl peer` with
   `--cpu/--memory/--pods`, then `kubectl patch node` to set the providerID.

Exit checks:
- NodeClaim reaches `Registered` and `Initialized`; the pod runs.
- NodePool labels and taints appear on the Node and are still there after 10
  minutes and after restarting the virtual-kubelet pod.
- providerID is still set after that restart.
- `kubectl delete nodeclaim`: pods are evicted, the Node goes away, `Delete`
  is called. Note how long the ghost node lives and whether anything
  schedules to it.
- Scale to 0: Karpenter marks the node empty and removes it.
- Repeat the peer step with `--resource nvidia.com/gpu=1` on a GPU box and
  time rent → Node object exists, against the 15 minutes (item 10).

If registration or label sync fails, stop and reassess. If only the GPU
timing fails, the fix is a pre-baked image (Step 5), not a redesign.

### Step 1 — Skeleton binary, CRD, chart (2–3 days)

- New Go module `src/` in this repo, from the kwok copy.
- `ExternalNodeClass` CRD, minimal: one provider section (Vultr: region,
  `osId`), `gpu`, `sshKeys`. Schema validation in the CRD.
- NodeClass status controller that sets `Ready`.
- Chart `charts/external-node-autoscaler/`; image carries the `liqoctl` binary and
  Liqo's license, as the current image does.
- CI job alongside the existing two workflows.

Exit: the binary runs on the hub, a NodePool reports `NodeClassReady=True`.

**Done 2026-11-09**, verified on a local kind cluster (Kubernetes 1.31), not
on the hub: chart installs with its own RBAC and no errors in the log, the
CRD rejects invalid NodeClasses, a valid one goes Ready, and a pending pod
produces one NodeClaim of the right size. `Create` does not rent yet. Two
things differ from the list above: image and chart are not versioned or
released (commit-tagged image only, until cutover), and `sshKeys` is named
`sshPublicKeys`.

### Step 2 — Vultr provider (4–5 days)

- `GetInstanceTypes`: from Vultr's plans API: cpu, memory, GPU count, hourly
  price, per-region availability. Apply the reserve as `Overhead`.
- `Create`: mint the CAs (port of `pki.py`), store the Secret, render
  cloud-init (port of `cloudinit.py`), create the instance, return the
  NodeClaim with providerID, instance type label and capacity. Out of stock →
  `InsufficientCapacityError` and add the flavor to the sold-out list
  (finding 3).
- `Delete`, `Get`, `List`.
- Translate `test_vultr_provider`, `test_pki`, `test_cloudinit` with the code.

Exit: a pending pod makes a real Vultr box appear and boot k3s. It does not
join yet.

**Code done 2026-11-09; the exit check is NOT met.** Written and tested
without a Vultr key, by decision. Verified: unit tests, and one run on a local
kind cluster against a stand-in API (rent, sold-out fallback, credentials
Secret, release, Secret cleanup, no permission errors). No request has been
sent to the real Vultr API.

Decisions made while writing it:

- **No SDK.** Plain HTTP, as the Python provider does: five calls.
- **Machine name = NodeClaim name.** It is the k3s node name, Liqo cluster id
  and virtual node name. The `external-vultr-xxxx` naming is gone.
- **Ownership by tag, not name prefix.** Each instance is tagged
  `byon-cluster-<config.clusterName>` and only tagged instances are listed or
  deleted.
- **providerID is `byon://vultr/<instance id>`.**
- **Credentials Secret is owned by the NodeClaim**, so Kubernetes deletes it
  with the NodeClaim. `drop_secret` and its reaping are not ported.
- **Sold-out memory grows** (changed 2026-11-11; it was a flat 3 minutes):
  3 minutes, then 9, 27, 81 and so on for each refusal in a row of one
  flavor in one account and region. "No stock" is avoided for one minute by
  default (changed 2026-11-12: `config.noStockMaxWait` is `1m`, `"0"` asks on
  every attempt, and OVH's `available` flag is no longer read, so a flavor
  it marks unavailable is asked for like any other); a failed
  build or a refusal with a reason stops at a day (chart values
  `config.noStockMaxWait`, `config.failedMaxWait`). Renting there, or a
  refusal long after the last one, starts over. It is in memory only, so a
  controller restart forgets it. It is per region and flavor, and also covers
  flavors Vultr refuses for other reasons (for example a gated GPU plan).
- **Plans that cannot work are not offered at all** (no local disk, AMD GPU,
  fractional GPU), where the Python operator warned at startup and skipped
  them on create.
- **A GPU plan whose count Vultr does not report** (dedicated metal) is
  offered with no GPU. The Python operator rented one to measure it;
  Karpenter has no equivalent. `gpuPerFlavor` in the provider is the override.
- **No key is not a crash.** The controller runs and the NodeClass says why
  it is not Ready.
- **`provision.sh` is copied** into the Go module, with a test that fails if
  the copies differ.

#### Unverified against real Vultr

To check with the first live run, cheapest plan, before anything else:

1. `tags` is accepted on instance create and returned on list. Everything
   that finds our machines depends on it; the Python operator used name
   prefixes instead, so this is new.
2. `hourly_cost` exists on plans. If not, price falls back to
   `monthly_cost / 730`, which keeps the order right.
3. `GET /instances/{id}` returns 404 soon after a delete. `Delete` only
   reports the machine gone on that 404; if Vultr keeps answering for a
   deleted instance, NodeClaims will hang in deletion.
4. The create response carries `instance.id`.
5. A NodeClaim name is accepted as `label` and `hostname` unchanged.
6. The cloud-init document, now rendered by a different YAML library, boots a
   machine to `bootstrap=complete`. It parses to the same structure in tests;
   only a real boot proves it.

### Step 3 — Joiner (3–4 days)

- Reconciler on NodeClaims that are launched but not registered: the three
  actions in the design above. Port `machine_ready` and `peer` only.
- Every action must be safe to repeat.

Exit: the README demo, part 1, with no hands: scale to 1, a box is rented,
joins, the pod runs. Plus the checks inherited from the skipped Step 0:
labels, taints and providerID survive a virtual-kubelet restart; no second
NodeClaim while the first boots.

**Code done 2026-11-10; the exit check is NOT met.** No real machine and no
real Liqo were involved. Verified: unit tests with fakes for the machine and
for the `liqoctl` binary, and one run on a local kind cluster where a
hand-made Node with Liqo's label and taint stood in for the virtual node. In
that run the joiner stamped the node, and Karpenter registered it, copied the
pool's labels and taints over, removed the `unregistered` taint, kept Liqo's
taint, and took the NodeClaim to `Initialized` and `Ready` with no second
NodeClaim and no permission errors. That is the Karpenter half of the skipped
Step 0, confirmed.

Decisions made while writing it:

- **`liqoctl peer` creates the ResourceSlice**, with `--cpu`, `--memory`,
  `--pods` and `--resource`. The hand-built slice (`create_slice`) is not
  ported.
- **What Liqo advertises is the NodeClaim's allocatable**, the figure
  Karpenter planned with, not what the machine measures. The Python operator
  measured the machine. If a real machine has less than its plan says minus
  the reserve, pods will be placed that do not fit; the reserve (700m CPU,
  1536Mi by default, `spec.reserved` on the NodeClass) is the margin.
- **"Peered" is known by the virtual node existing.** After a successful
  `liqoctl peer` the joiner waits two minutes for the node before peering
  again. That memory is in-process; a restart in that window peers once more.
- **Labels and taints are left to Karpenter.** `ensure_node_metadata` is not
  ported.
- **Not ported: the stuck-peering diagnosis** (`report_blocked`,
  `stuck_peering_pods`, `PeeringBlocked`), which named the reason a handshake
  was hanging while it hung. A hanging peering now shows only as liqoctl's
  timeout message. Worth bringing back if peerings stall in practice.
- **The hub kubeconfig for liqoctl points at the token file** rather than
  copying the token, because the projected token rotates.
- **liqoctl's permissions are the Python chart's**, unchanged and broad.

**Correction to finding 4 and item 11.** I wrote that one patch could add the
`unregistered` taint to the node. Node taints have no merge key, so a patch
naming the list replaces it: the first version of the joiner would have
deleted Liqo's own taint. A unit test caught it. The joiner now sends the
whole list under an optimistic lock, as Karpenter does. The same property
means **Liqo could in principle overwrite Karpenter's taints** if it ever
patches the list from a stale copy; reading its code it only patches when its
own VirtualNode taints change, but this is the first thing to watch live.

#### Unverified against real Liqo

1. The virtual node is named after the machine. Read from Liqo's source (the
   slice is named after the provider cluster id); everything in the joiner
   looks the node up by the NodeClaim's name.
2. `liqoctl peer` run twice against the same machine is harmless.
3. `--resource nvidia.com/gpu=1` puts a GPU on the virtual node.
4. `liqoctl` works with a kubeconfig that uses `tokenFile`.
5. Karpenter's labels and taints, and the providerID, are still on the node
   after ten minutes and after a virtual-kubelet restart.
6. Rent → node, on a GPU machine, fits in 15 minutes.

### Step 4 — Teardown (3–4 days)

- `Delete` as designed, including the dead-box path (port `force_teardown`).
- Machines that never join: Karpenter deletes the NodeClaim at 15 minutes and
  calls `Delete`; check nothing is left on the hub or at Vultr.
- Leaked machines (a box at the provider with no NodeClaim): a small sweep
  using `List`, replacing `reap_orphans`.

Exit: README demo part 4 (scale to 0, machine returned). Killing a box at the
provider mid-run leaves no tenant namespace, ForeignCluster or Secret behind.

**Code done 2026-11-10; the exit check is NOT met.** No real machine and no
real Liqo. Verified: unit tests (also under the race detector), and one run
on a local kind cluster against the stand-in API, where a pre-seeded machine
with no NodeClaim was released, a rented one was left alone, deleting the
pool released it after a hub cleanup that had nothing to clean, and the
controller started with `NodeRepair=true`.

Decisions made while writing it:

- **`Delete` never blocks.** Karpenter calls it from a worker and repeats it
  every few seconds; the unpeer runs in the background and each call checks
  on it. The record of an unpeer in flight is in memory, so a restart starts
  it again.
- **The order is unpeer, clean the hub, release.** The hub cleanup runs
  after every unpeer, successful or not, and before the machine is released.
- **A failed hub cleanup keeps the machine**, and Karpenter calls again.
  The alternative releases a machine whose peering then can never be undone
  gracefully.
- **No graceful unpeer** when there is no peering, no address, no
  credentials, or the machine does not answer a 5 second probe.
- **Dead machines need Karpenter's `NodeRepair` gate**, which Karpenter
  leaves off and the chart turns on by default (decided 2026-11-11).
  Policies: NotReady or Unknown for 10 minutes, replace, with a drain
  limit of 0 (no wait for evictions; decided 2026-11-11). Without
  the gate a dead machine stays until its NodeClaim is deleted by hand. The
  Python operator reaped these itself (`reap_dead`).
- **Leaked machines: every 5 minutes, older than 10 minutes**, matched to a
  NodeClaim by provider id or by name.
- **Not ported: orphan peerings** (a peering on the hub whose machine and
  NodeClaim are both gone). Every path that removes a NodeClaim now cleans
  the hub first, so there should be none; if one appears it is a bug to
  find, and `liqoctl unpeer` by hand clears it.
- **Not ported: `make recycle` / the condemned ConfigMap.** `kubectl delete
  nodeclaim <name>` does the same thing.

#### Unverified against real Liqo

1. `liqoctl unpeer` with no TTY does not stop to ask for confirmation. The
   Python operator ran it the same way.
2. After the hub cleanup, a NEW machine can be peered and its pods offload.
   This is the failure the cleanup's ordering exists to prevent.
3. The ghost node (correction 2): how long Liqo's re-created Node lives
   between Karpenter deleting it and the unpeer, and whether anything
   schedules onto it.
4. Karpenter's drain evicts offloaded pods cleanly.

## First live run

Everything from Steps 2 to 4 that only real infrastructure can confirm, in
the order that finds problems cheapest. CPU pool, cheapest plan, one machine.
Have the Vultr console open: if anything hangs, delete the instance there.

The hub and the image come from `experiment/`: `make up` (then `make up-karpenter`) builds the
image from the working tree, pushes it to an ECR repository terraform creates,
and installs the chart from it. Nothing needs to be committed first.

**2026-11-10, EKS hub, Vultr `ewr`, `vc2-2c-4gb`: rows 1 to 5 passed.** From
NodeClaim to Ready in 3 min 33 s. The virtual node is named after the
NodeClaim, carries the providerID, the pool's labels and both taints, and
advertises exactly the NodeClaim's allocatable. Pod Running, log stream works.
Found on the way: a Vultr key with an IP allowlist must include the hub's
egress address, and a 401 was misreported as "no stock" (fixed).

**Rows 7 and 8 passed the same day.** Workload scaled to 0; after
`consolidateAfter` Karpenter chose the node as empty, and 19 seconds later
everything was gone: unpeer and hub cleanup took 8 seconds, then the instance
was released at Vultr. Nothing left on the hub: no tenant namespace,
ForeignCluster, ResourceSlice, VirtualNode, NamespaceMap, Node, NodeClaim or
credentials Secret.

**Rows 6 and 9 passed.** A second machine rented after that teardown peered
and ran the pod. Deleting its virtual-kubelet pod changed nothing on the node:
providerID, pool labels, both taints and allocatable all survived the restart.

**Row 10, half passed.** Instance deleted in the Vultr console: Karpenter
noticed the missing instance itself (no `NodeRepair` needed for this case),
dropped the NodeClaim, and a replacement was Ready 3 minutes later. But the
hub was NOT left clean: Liqo re-created the ForeignCluster two seconds after
the sweep, and the tenant namespace hung in Terminating on a `Renew` and a
Secret holding crdreplicator finalizers. Fixed in code, not yet re-run: a gone
machine is reported gone only once the hub is clean, the sweep repeating until
then, and the sweep now releases `Renew` objects. Re-run with the fix: the
old NodeClaim stayed in deletion for 33 seconds over five sweeps, then went,
and nothing of it was left on the hub. Still untested: a machine
that exists but is dead, which is the case `NodeRepair` is for.

| # | Do | Confirms |
| --- | --- | --- |
| 1 | Install with a real key, no NodePool. `kubectl get externalnodeclasses` | Key works, region and OS resolve |
| 2 | Apply `examples/cpu-pool.yaml`, run `make test-cpu` in `experiment/` | One NodeClaim, one instance in the console, tagged `byon-cluster-<name>`, labelled with the NodeClaim's name |
| 3 | Watch the controller log, `nodeclaim.join` | Machine gets an address, boots to `bootstrap complete`: the cloud-init document works |
| 4 | Wait | `liqoctl peer` succeeds; a node named after the NodeClaim appears |
| 5 | `kubectl get nodeclaim -o wide` | Registered, then Ready; pod runs. Time from step 2 |
| 6 | `kubectl get node <n> -o yaml` now, after 10 minutes, and after deleting the virtual-kubelet pod | Pool labels, taints and providerID survive |
| 7 | Scale the workload to 0, wait `consolidateAfter` | Drain, unpeer, hub cleaned, instance gone from the console, NodeClaim gone |
| 8 | `kubectl get ns,foreignclusters \| grep <name>` | Nothing left on the hub |
| 9 | Repeat 2 to 5 | A second machine still peers and offloads |
| 10 | With a machine running, delete it in the Vultr console | With `NodeRepair=true`: replaced after about 10 minutes, hub cleaned |

### Step 5 — GPU and OVH

**Status: code done, tested against stand-in APIs; nothing has run at OVH and
no GPU machine has been rented.**

- A provider contract (`pkg/providers`): flavors, validate, create, get,
  list, delete, and three kinds of refusal (no stock, bad credentials, fault).
  The Karpenter side no longer knows any provider by name.
- OVH provider on `go-ovh`, a port of the Python one with its hard-won
  notes kept. Second section in the NodeClass (`spec.ovh.region`,
  `imageName`).
- Prices and GPU counts come from OVH's public catalog
  (`/order/catalog/public/cloud`), not a static table: checked against the
  real catalog on 2026-11-11 (154 priced flavors; `d2-4` 0.0206, `a10-45`
  0.76 with 1 GPU). `_GPU_PER_FLAVOR` is kept as the fallback.
- One NodePool offers flavors from both providers; cheapest first, and a
  refusal at one falls through to the other. Label
  `byon.haptikos.io/provider` on every instance type, NodeClaim and node.
- OVH has no instance tags, so this cluster's machines are marked by name:
  `byon-<clusterName>--<nodeclaim>`. The machine's own identity (k3s node,
  Liqo cluster id) is still the NodeClaim name, set in the cloud-config.
- `examples/gpu-pool.yaml`: one GPU pool across both providers.

Not done:

- **Pre-baked GPU image.** GPU joins are reported at 5 to 10 minutes against
  Karpenter's 15; left until a live GPU run says it is needed. The NodeClass
  field for a custom image belongs to Step 6 either way.

Unverified until a live run (OVH account needed):

- The create payload and response shape, and that OVH accepts `--` in an
  instance name.
- `GET /instance` without a region returns every region.
- A deleted instance answers 404, or lingers as `DELETED` (both handled).
- The wording of stock and quota refusals (matched on prose).
- That cloud-init gets the document raw and boots it.
- The provider label reaches the virtual node.
- GPU: `--resource nvidia.com/gpu=N` at peering, and join time under 15 min.

First OVH run, 2026-11-11 (`GRA11`, `d2-4`): credentials, region and image
validated; the create was accepted with `--` in the name; then OVH put the
instance in status `ERROR` with no address, twice. Why is not known (the
OVH API gives no reason; Horizon does). The controller did not notice and
waited out the 15 minute registration deadline each time. Fixed: status
`ERROR` is reported as a failed machine, the joiner deletes its NodeClaim at
once, and the flavor is avoided for 3 minutes so the next attempt takes
another. A bare `d2-4` created by hand (plain name, no user data) failed the
same way, so it is OVH's side, not the request.

Re-run the same day with the fix: `d2-4` failed again and was replaced by
`b3-8` in about 40 seconds (twice). `b3-8` went from rented to a Ready
virtual node in 3.5 minutes (twice), pods ran, and after the pods were
deleted both machines were unpeered and released, leaving no instance at OVH
and no ForeignCluster, tenant namespace or machine Secret on the hub. Not
looked at while the nodes existed: their labels, taints and allocatable.
Still open at OVH: the wording of stock and quota refusals, and any GPU.

Exit: README demo part 3 (vLLM on an OVH A10), and a sold-out flavor at one
provider falls through to the other. **Not met.**

### Step 5b — Accounts as objects (added 2026-11-11)

**Status: code done, unit tested, run on a local kind cluster against
stand-in APIs, and run on the hub at OVH (two regions) and Vultr.**

Why: with credentials in the controller's environment there was exactly one
account per provider type, a NodeClass could name one region per provider,
and a wrong or missing key was only noticed after a restart.

- **`ProviderAccount`** (cluster-scoped): `type`, `credentialsSecret`, and
  for OVH the endpoint, project and subsidiary. The Secret holds keys only.
  Its own Ready condition, proven by listing the account's machines.
- **`ExternalNodeClass.spec.rentFrom`**: a list of `{account, region,
  image}`, replacing `spec.vultr` and `spec.ovh`. No conversion: `v1alpha1`
  had no users but the test hub. `osId` is gone; `image` is a name match at
  both providers.
- **Keys are read when used** (`pkg/accounts`), at most every 30 seconds, and
  a provider is rebuilt only when its account or Secret changed, so its
  catalog cache survives.
- **providerID is now `byon://<account>/<instance id>`.** Machines rented
  under the old `byon://<type>/...` form are not recognised: scale to zero
  before upgrading.
- **A flavor sold in several places is one instance type with an offering
  per account and region**, each with its own price and sold-out memory.
  Karpenter's own offering matching does the choosing; verified in its
  source that offerings are matched on arbitrary well-known labels, and
  `byon.haptikos.io/account` is registered as one.
- **Nodes gain the label `byon.haptikos.io/account`.**
- **The same real account twice is refused** for the newer object (same
  Vultr key, or same OVH endpoint and project).
- **An account is not deleted while this cluster's machines are rented from
  it** (finalizer).
- Providers no longer see the NodeClass; they take a region, an image and a
  flavor.
- Chart: the `vultr` and `ovh` value sections and the `envFrom` are gone.
  `experiment/Makefile` no longer looks for Secrets.

Seen on kind (2026-11-11): a pod with no preference fell through from
account `ovh-a` (sold out in both its regions) to `ovh-b`; a pod requiring
`byon.haptikos.io/provider: vultr` rented at Vultr; an account whose Secret
did not exist reported that, and became Ready within a minute of the Secret
being created, with no restart; deleting an account with a machine rented
waited, said so, and completed once the pool was deleted. The kind run also
caught that the first duplicate-entry rule was too costly for the API server
to accept; it is now the list's own key (`account` + `region`).

An unusable account that nothing was ever rented from is skipped by `List`
and by the leaked-machine check, so it cannot block the others. One that
NodeClaims are rented from still fails `List` as a whole, because Karpenter
deletes NodeClaims it does not find there.

Run on the hub, 2026-11-11 (`src/examples/multi-pool.yaml`: OVH
`GRA11`, OVH `SBG5`, Vultr `ewr`, three pods): all three places rented
within 15 seconds; a pod pinned by zone landed in `SBG5`, one pinned by
provider and zone in `GRA11`; every machine was a Ready virtual node about
3.5 minutes after it was rented, with the provider, account and zone labels,
both taints, `byon://<account>/<id>` and allocatable equal to its
NodeClaim's. Deleting the pool released everything at both providers and
left the hub clean.

Looked at briefly and left (2026-11-11): Karpenter has no setting for the
fourth machine below. When it plans again it offers each pending pod the
still-booting machines in name order and takes the first that fits
(`provisioning/scheduling/scheduler.go`), so an unpinned pod can take the
machine a pinned pod was rented for.

Seen in that run, and it is Karpenter's planning, not ours: a FOURTH machine.
Twenty seconds in, with the three machines still booting, Karpenter planned
again, placed the unpinned pod on the booting `SBG5` machine, found the
`SBG5`-pinned pod without a place and rented a second `SBG5` machine. The
Vultr machine was left empty and returned by consolidation two minutes after
it joined. The same thing was seen on kind in Step 5. It costs one small
machine for a few minutes whenever pinned and unpinned pods are pending
together.

Not verified: two accounts of one type at a real provider; that Karpenter treats a removed
`rentFrom` entry as drift (read in its source, `nodeclaim/disruption/drift.go`,
not run).

First GPU attempt, 2026-11-11: OVH marked `a10-45` unavailable in `GRA11`,
the only GPU flavor the test project has quota for. The pod stayed Pending,
correctly, but nothing said why: Karpenter's event on the pod blamed the
`cpu-dryrun` pool's taint, and its log said the `gpu` pool's requirements
"filtered out all instance types". Changed: an unavailable flavor is now
listed with an unavailable offering instead of being dropped, and a pool
that names it gets one short `MachineTypeUnavailable` event and log line
naming up to five such types, each as out of stock or refused recently, and
counting the rest. A pool with nothing left to rent also puts that event on
each pending pod it would accept, at most once a minute, because the pod is
where people look. Karpenter's own misleading event cannot be removed and
stays next to it. Dropping the flavor was also a latent defect: a machine already
running on a flavor that went out of stock would have looked to Karpenter as
if its instance type had stopped existing.

### Step 6 — Instance options and drift (3–4 days)

- NodeClass fields: custom image or snapshot per provider, `userData`
  pre/post hooks added around the bootstrap (never replacing it), volumes
  that live and die with the machine.
- `IsDrifted`: hash of the NodeClass spec stored on the NodeClaim at create.

Exit: changing the image in the NodeClass replaces machines one by one.

### Step 7 — Cut over (2–3 days)

- `experiment/` Makefile and terraform install the new chart.
- Rewrite `README.md` and `src/docs/scaling.md` sections that describe the
  scaling logic.
- Delete `src/` and `charts/external-node-autoscaler/`.

**Done 2026-11-14, before Step 6**, which is the next stage.

- Naming, settled 2026-11-25. The Go module was first written in
  `karpenter/`, then renamed `karpenter-external/` along with the chart,
  image, namespace and release. That overstated it: this is still the
  external-node-autoscaler, which uses Karpenter for the scheduling and
  Karpenter's custom-provider format, not a variant of Karpenter. So the
  project keeps its own name everywhere it is named — module in `src/`
  (`github.com/haptikos/external-node-autoscaler/src`), chart
  `charts/external-node-autoscaler/`, image, namespace, Helm release, app
  name, workflow and tag lines — and "Karpenter" is left only where Karpenter
  itself is meant (its CRDs, feature gates, AWS's Karpenter, this plan).
  Paths earlier in this document are written the new way, so `src/` there
  means the Go module unless it says Python.

- The Python operator that lived in `src/`, its chart in
  `charts/external-node-autoscaler/` and the workflow that released the
  Python image are replaced by the Go ones under the same names.
  `pkg/bootstrap/provision.sh` is now the only copy of the script, and the
  test that compared the two is gone with it.
- `make up` in `experiment/` is the Karpenter path (it was `make
  up-karpenter`): build, push to ECR, install. It no longer installs the
  inference chart, whose defaults would rent a GPU as soon as a pool exists;
  `make test-cpu` and `make test-gpu` do that. `make down` drains by deleting
  NodePools.
- Releases: `.github/workflows/external-node-autoscaler.yml` tests, builds
  and releases the image as `ghcr.io/<repo>`, continuing the Python
  operator's `autoscaler-v*` tag line (0.1.0 is the Python one), then calls
  `chart.yml`, which publishes `charts/external-node-autoscaler` on the
  `chart-v*` line. Neither workflow has run yet. With no `feat:` commit
  since 0.1.0 the automatic bump is a patch; release the rewrite as 0.2.0
  with a manual `minor` run or a `feat:` commit.
- `README.md` describes Karpenter. Its demo recordings are still the Python
  operator's, and say so.
- `src/docs/scaling.md` went with `src/`: what it described (packing, pool
  priority, idle timers) is Karpenter's now and documented there.

Hardening after a review, 2026-11-14. **None of it has run on a real
machine**; the pinned downloads were checked in an Ubuntu container only.

- `config.clusterName` has no default and the chart and the binary refuse to
  start without it: with a shared default, two clusters on one account would
  each release the other's machines as leaked.
- `provision.sh` enables the firewall before installing anything (it was the
  last step), and closes SSH unless the NodeClass has `sshPublicKeys`; a new
  `sshAllowedFrom` narrows the sources. The first live boot must confirm k3s
  and Liqo still come up with `ufw` already on.
- k3s is pinned (`v1.37.2+k3s1`, the stable channel on that day; which
  version the live runs of 2026-11-12 got from the unpinned channel is not
  recorded), and its installer, `liqoctl` and the NVIDIA device plugin
  manifest are checked against hashes before they run.

Also since Step 5, all on the EKS hub (2026-11-12):

- **"No stock" is retried every minute** (`config.noStockMaxWait: 1m`; it was
  a wait growing to 9 minutes). OVH's `available` flag is no longer read: it
  said no for 19 hours and a request would have been the only way to know
  sooner. `"0"` retries every 10 seconds, which is 6 NodeClaims and 6 refused
  requests a minute per waiting pool.
- **A GPU machine at OVH** (`a10-45`): rented when stock appeared, Ready
  virtual node in about 6 minutes, vLLM serving in about 8, released clean.
- **An account limit is not "out of stock"**: Vultr refused the A16 with
  "maximum monthly fee limit", and the event and log now say `account limit
  reached`. The pool then rented the A10 at OVH on the next attempt.
- **Deleting a NodeClaim before its machine joined** released the machine
  and left nothing on the hub, in 18 seconds.
- **Beside AWS's Karpenter 1.15.1**: its chart installed the shared CRDs,
  ours was installed with `CORE_CRDS=skip`, both ran. With a `t4g.small` pool
  of its own and our pod pending, it created nothing and ours rented. Events
  from ours now come from `external-node-autoscaler`.
- The A16 at Vultr (`vcg-a16-6c-60g-16vram`) is counted as one GPU by a table
  entry, because Vultr's plan list gives no count. Unconfirmed on a real
  node: the account's fee limit stopped the test.

Total after the spike: roughly 4–5 weeks of one person.

## Decisions (2026-11-09)

1. The Python operator is **deleted** at Step 7. No Karpenter-free mode.
2. **One NodeClass with a section per provider**, so one NodePool can choose
   across OVH and Vultr. *Replaced 2026-11-11 by a `rentFrom` list of
   accounts and regions, with accounts as their own objects (Step 5b).*
3. **Karpenter `v1.15.1`.** It is the latest release and the first line built
   against Kubernetes 1.36 libraries (`k8s.io/api v0.36.1`); `v1.14.3` is
   still on 1.35.
