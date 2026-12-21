# experiment

Everything needed to try the solution on a **brand-new AWS account** — no
pre-existing VPC, cluster, registry or state. Terraform builds the hub, Helm
installs Karpenter with this repo's provider, and a throwaway workload
generates the demand that makes it rent machines.

Nothing here is part of the solution. `../src`, `../charts` and
`../liqo-values` are; this directory is the harness that runs them.

```
terraform/        the AWS hub: VPC, EKS, node group, addons, an image repository
charts/inference/ a demo workload whose only job is to be unschedulable
Makefile          create, destroy, and the test scenarios
```

## Prerequisites

- `terraform`, `aws`, `kubectl`, `helm` and `docker` on PATH, and credentials
  for the target account. `make preflight` checks them.
- `liqoctl`, matching the chart's Liqo version.
- **An S3 bucket for terraform state**, named `byon-ff-<your account id>`, in the
  backend's region. It is the one thing terraform cannot create for itself —
  it needs the bucket before it can hold its own state:

  ```bash
  aws s3 mb "s3://byon-ff-$(aws sts get-caller-identity --query Account --output text)" \
    --region eu-central-1
  ```

  The Makefile derives that name for you and passes it to `terraform init`;
  export `CURRENT_AWS_ACC_ID` to override.
- An account at OVH, Vultr or Hetzner Cloud, and its API keys. They go into the cluster as
  Secrets after `make up`, which prints the commands; nothing secret is in
  this repo or in terraform.

Optional: `terraform.tfvars`, copied from `terraform.tfvars.example`. Every
value has a working default.

## Create and destroy

```bash
make up      # terraform -> kubeconfig -> liqo -> build + push the image -> install the autoscaler
make down    # release rented machines, then tear the hub down
```

Both are idempotent and tolerate partial state: re-running `up` after a failure
resumes, and `down` never fails on things that are already gone.

`make up` builds the controller from your working tree and keeps the image in
an ECR repository terraform creates next to the hub, so a change can be tried
before it is committed or published. After a code change:
`make autoscaler-image autoscaler`.

The hub then rents nothing until it is told where from. `make up` ends by
printing these steps:

```bash
kubectl -n external-node-autoscaler create secret generic vultr-creds \
  --from-literal=VULTR_API_KEY=...
kubectl apply -f ../src/examples/accounts.yaml   # edit first
kubectl get provideraccounts                           # READY must be True
kubectl apply -f ../src/examples/ovh-cpu-pool.yaml
kubectl apply -f ../src/examples/gpu-pool.yaml
```

For a CPU pool at Hetzner instead: `export HCLOUD_TOKEN=...`, then
`make hetzner-account hetzner-pool`.

Accounts and their keys are objects in the cluster, not install settings:
adding or fixing one needs no `make autoscaler` and no restart. See "Accounts"
in `../src/README.md`. A copy of `accounts.yaml` named
`accounts.local.yaml` is gitignored, for the one with your project id in it.

**Order is not negotiable in `down`.** It drains first, because Karpenter is
the only thing that hands rented machines back and it dies with the cluster.
Destroy the hub while a machine is peered and that machine keeps running — and
keeps billing — with nothing left alive to release it. Draining is deleting
the NodePools and waiting for their NodeClaims to go.

`make help` lists every target.

| Variable | Default | Meaning |
| --- | --- | --- |
| `KARPENTER_GATES` | empty | Replaces the chart's feature gates, which default to `NodeRepair=true` |
| `KARPENTER_CORE_CRDS` | `install` | `skip` leaves NodePool and NodeClaim CRDs alone, for a hub that already runs another Karpenter |
| `AUTOSCALER_TAG` | `dev` | Image tag, overwritten on every build |

### Beside AWS's own Karpenter

The two can share a hub: they use the same NodePool and NodeClaim types, and
each acts only on the pools that name its kind of NodeClass. To try it, on a
hub where ours is not installed yet:

```bash
echo 'aws_karpenter = true' >> terraform/terraform.tfvars
make tf-apply                               # its IAM role and queue
make aws-karpenter                          # its chart, which brings the shared CRDs
make autoscaler KARPENTER_CORE_CRDS=skip    # ours, leaving those CRDs alone
```

Keep passing `KARPENTER_CORE_CRDS=skip` on such a hub. AWS's Karpenter must be
the version `../src/go.mod` names (`AWS_KARPENTER_VERSION`). Events from
ours come from `external-node-autoscaler`; AWS's are from `karpenter`.

## Trying it

```bash
make test-cpu      # a CPU-only pod asks for a machine. Rents a CPU MACHINE.
make test-gpu      # vLLM asks for a GPU. RENTS A GPU MACHINE.
make test-cleanup  # turn them off and watch the machines released
```

`test-cpu` is the cheap rehearsal: the same loop end to end — Pending pod, rent,
K3s and Liqo join, peer, Running, empty, released — against a 2 vCPU box from the
`cpu-dryrun` pool, which skips the NVIDIA stack and joins in about three and a
half minutes instead of many. Prove the plumbing there before spending on an
accelerator to prove the same plumbing. Its pod takes more than half a machine,
so `CPU_REPLICAS=4 make test-cpu` rents four.

Both test targets name the full workload state, because `helm upgrade` re-renders
from `values.yaml` every time: `test-cpu` turns vLLM *off* explicitly, since the
chart default is on and a CPU test that forgot would rent a GPU too.

**How many replicas the hub can actually take.** Each peered machine costs two
pod slots on the *hub* — a `gw-` gateway and a `vk-` virtual kubelet — and the
cheap shape (3 x t3.small) allows 11 pods a node, 23 of which are already spoken
for. Ten free slots is five peerings. Machines rented past that boot fine and
then cannot peer: their gateway pod has nowhere to go, and `liqoctl peer` waits
for it. Karpenter gives up on a NodeClaim whose node has not appeared after 15
minutes and releases the machine, so the overshoot costs a quarter of an hour
of each machine rather than hanging. Raise `node_count` or
`node_instance_type` before raising `CPU_REPLICAS` much past four.

`test-gpu` just applies the inference chart. There is no synthetic load
generator: vLLM's own `nodeSelector` and its `nvidia.com/gpu` request are the
demand, so what you are watching is what a real workload would do. The pod stays
Pending until a machine joins — that Pending *is* the signal Karpenter scales
on. While nothing can be rented, `kubectl describe pod` says why in a
`MachineTypeUnavailable` event.

Karpenter is never reconfigured by either target. Pools are declared
permanently and an idle pool rents nothing, so which one answers is decided
entirely by what the workload asks for. Change a pool with `kubectl apply`; it
takes effect for the next machine.

`test-cleanup` removes the workload but leaves the NamespaceOffloading in place,
so the namespace stays offloaded and the next `test-gpu` needs no setup.
Releasing is not instant: a machine has to be empty for its pool's
`consolidateAfter` (5 minutes in the CPU example, 10 in the GPU one).

## What it costs

Not free-tier. A new account is enough to *run* this, but EKS is billed from the
first minute: the control plane is about $0.10/hour, plus the node group and any
NAT gateways. The shipped `terraform.tfvars.example` picks the cheap shape —
`t3.small` nodes in public subnets, no NAT — and rented machines are billed by
their own provider on top.

`make down` is the bill switch. Run it when you stop, and check your providers'
consoles afterwards if it warned about NodeClaims it could not release.

Two AWS things outlive a careless teardown, and both keep charging. Rented
machines are the first, which is what `drain` is for. The second is the **ALB**
behind the gateway Ingress that `test-gpu` creates: only the
aws-load-balancer-controller can delete it, and it dies with the cluster, so
`uninstall-charts` deletes that Ingress and *waits* before terraform touches
anything. If it warns that the Ingress did not finish deleting, look under
**EC2 > Load Balancers** — a surviving ALB also blocks `make tf-destroy`,
because the security group the controller created for it is one terraform does
not know about:

```bash
vpc=$(terraform -chdir=terraform output -raw vpc_id)
aws elbv2 describe-load-balancers \
  --query "LoadBalancers[?VpcId=='$vpc'].[LoadBalancerName,LoadBalancerArn]" --output table
aws elbv2 delete-load-balancer --load-balancer-arn <arn>
```

Deleting the load balancer releases its security group a minute or so later;
re-run `make tf-destroy` after that.
