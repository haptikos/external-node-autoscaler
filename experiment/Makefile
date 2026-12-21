# Create/destroy orchestration for the experiment harness.
#
#   make up     empty AWS account -> hub ready for peering
#   make down   everything gone, nothing billing
#
# Both are idempotent and tolerate partial state: re-running `up` after a
# failure resumes, and `down` never fails on things that are already gone.
# Order matters and is not negotiable — see README, "Create and destroy order".

SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

TF_DIR              ?= terraform
# The solution: the controller, its chart, and the Liqo values. Outside
# experiment/ because they are what is being demonstrated, not the harness.
AUTOSCALER_DIR      ?= ../src
AUTOSCALER_CHART    ?= ../charts/external-node-autoscaler
LIQO_VALUES         ?= ../liqo-values/values-eks.yaml
# The demo workload. Lives here because it exists only to generate demand.
INFERENCE_CHART     ?= charts/inference

LIQO_VERSION        ?= v1.2.0

# aws-load-balancer-controller. Pinned like everything else here: the chart
# tracks the controller's own version, and a floating tag means a controller
# upgrade lands during an unrelated `make up`.
#
# A helm install rather than an EKS add-on because AWS publishes no add-on for
# it — `aws eks describe-addon-versions` lists none under any owner — and it
# lives here rather than in terraform so `down` keeps working against a cluster
# that is already gone.
ALB_CONTROLLER_VERSION ?= 3.5.0
LIQO_NAMESPACE      ?= liqo
INFERENCE_NS        ?= inference

# MUST match the inference chart's `gateway.namespace`: teardown finds the
# ALB-backed Ingress by it.
GATEWAY_NS          ?= inference-gw

# Karpenter with our provider (../src), run from the working tree: the
# image is built here and pushed to the ECR repository terraform creates, so
# a change can be tried before it is committed or published.
AUTOSCALER_NS       ?= external-node-autoscaler
AUTOSCALER_TAG      ?= dev
# How long an out-of-stock machine type is skipped before it is asked for
# again (the chart's config.noStockMaxWait, default 1m). 0 here: no wait, an
# attempt on every provisioning cycle (every few seconds while a pod waits),
# one NodeClaim and one refused request each time.
NO_STOCK_MAX_WAIT   ?= 0
# Karpenter's feature gates. Empty keeps the chart's default, NodeRepair=true.
KARPENTER_GATES     ?=
# "skip" leaves NodePool/NodeClaim CRDs alone, for a hub that already runs
# another Karpenter.
KARPENTER_CORE_CRDS ?= install

# AWS's own Karpenter, to run external-node-autoscaler beside it. MUST be the version
# of sigs.k8s.io/karpenter in ../src/go.mod: the two share the NodePool
# and NodeClaim CRDs, and this chart is what installs them.
AWS_KARPENTER_VERSION ?= 1.15.1

# Kubeconfig for a hand-managed K3s cluster. Only `liqoctl unpeer` needs it;
# rented machines peer and unpeer themselves.
K3S_KUBECONFIG      ?= k3s.yaml

# How long `make down` waits for Karpenter to release rented machines.
DRAIN_TIMEOUT       ?= 300

# How long `make down` waits for the gateway's ALB. Overrun it and the load
# balancer outlives the cluster that knew how to delete it.
ALB_TIMEOUT         ?= 180

# Replicas ARE the demand: one pending pod is one unit in the pool it selects.
GPU_REPLICAS        ?= 1
# Same for the CPU stand-in. Its pod takes more than half of the cpu-dryrun
# pool's machines, so N replicas rents N machines.
CPU_REPLICAS        ?= 1

TF = terraform -chdir=$(TF_DIR)

# The state bucket is per account. Lazily expanded, so nothing calls AWS unless
# a terraform target actually runs; override by exporting CURRENT_AWS_ACC_ID.
CURRENT_AWS_ACC_ID  ?= $(shell aws sts get-caller-identity --query Account --output text 2>/dev/null)
TF_INIT = $(TF) init -input=false -backend-config="bucket=byon-ff-$(CURRENT_AWS_ACC_ID)"

# Reading an output from a destroyed/empty state must not abort the Makefile —
# `down` has to work against a half-gone stack. Nothing is silently discarded:
# stderr goes to a file so tf_explain can show it when a required value is empty.
TF_ERR := /tmp/.byon-tf-err
tf_out  = $$($(TF) output -raw $(1) 2>$(TF_ERR) || true)

# Why an output came back empty. `make` runs a non-interactive shell and
# inherits only exported environment variables — never aliases or shell
# functions — so a `tf` alias or an aws-vault wrapper that works when you type
# it by hand is simply not here.
define tf_explain
echo "make: terraform output '$(1)' came back empty."; \
echo "  cwd:       $$(pwd)"; \
echo "  command:   $(TF) output -raw $(1)"; \
echo "  terraform: $$(command -v terraform || echo 'NOT ON PATH')"; \
echo "  AWS_PROFILE=$${AWS_PROFILE:-<unset>} AWS_REGION=$${AWS_REGION:-<unset>}"; \
if [ -s $(TF_ERR) ]; then echo "  terraform said:"; sed 's/^/    /' $(TF_ERR); \
else echo "  terraform exited quietly — the output is probably not in state yet."; fi; \
echo "  note: make does not inherit shell aliases or functions. If you normally"; \
echo "        run terraform through a wrapper, its credentials are absent here."; \
exit 1
endef

.PHONY: help
help: ## Show this help
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) \
	  | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}'

################################################################################
# up
################################################################################

.PHONY: up
up: preflight tf-apply kubeconfig kube-proxy-fence liqo-install alb-controller autoscaler-image autoscaler next-steps ## Full create: terraform -> liqo -> build, push and install the autoscaler

.PHONY: preflight
preflight: ## Verify the toolchain and the liqoctl/chart version lock
	@missing=0; \
	for t in terraform aws kubectl helm docker; do \
	  command -v $$t >/dev/null 2>&1 || { echo "MISSING: $$t"; missing=1; }; \
	done; \
	if command -v liqoctl >/dev/null 2>&1; then \
	  v=$$(liqoctl version --client 2>/dev/null | grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+' | head -1); \
	  if [ "$$v" != "$(LIQO_VERSION)" ]; then \
	    echo "WARNING: liqoctl $$v != chart $(LIQO_VERSION). They must match on BOTH clusters."; \
	  fi; \
	else \
	  echo "NOTE: liqoctl not installed — needed for the manual peering step."; \
	fi; \
	[ $$missing -eq 0 ] || { echo "install the missing tools and retry"; exit 1; }

.PHONY: tf-init
tf-init: ## terraform init
	@[ -n "$(CURRENT_AWS_ACC_ID)" ] || { \
	  echo "CURRENT_AWS_ACC_ID is empty — the state bucket name needs it."; \
	  echo "Export it, or fix your AWS credentials so 'aws sts get-caller-identity' works."; \
	  exit 1; }
	$(TF_INIT)

.PHONY: tf-apply
tf-apply: tf-init ## terraform apply
	$(TF) apply -auto-approve -input=false

.PHONY: kubeconfig
kubeconfig: ## Point local kubectl at the hub
	@cmd="$(call tf_out,update_kubeconfig_command)"; \
	[ -n "$$cmd" ] || { $(call tf_explain,update_kubeconfig_command); }; \
	echo "+ $$cmd"; eval "$$cmd"

.PHONY: kube-proxy-fence
kube-proxy-fence: ## Keep kube-proxy off Liqo virtual nodes (the one add-on terraform cannot fence)
	@# terraform/addons.tf fences vpc-cni and eks-pod-identity-agent through an
	@# `affinity` block in configuration_values. kube-proxy's add-on schema is
	@# `additionalProperties: false` over {conntrack, ipvs, mode, podAnnotations,
	@# podLabels, resources} — no affinity knob — so it is patched here instead.
	@#
	@# Taints are not the alternative: the shipped DaemonSet tolerates
	@# {"operator": "Exists"}, so no taint holds it back. Node affinity is the
	@# only lever. Dropping a node out of the affinity is also the cleanup — the
	@# controller then deletes the pod stuck on it.
	@#
	@# RE-RUN AFTER A VERSION BUMP: the add-on carries
	@# resolve_conflicts_on_update = OVERWRITE, which restores the unfenced
	@# template. `make up` re-runs this for you.
	@terms=$$(kubectl -n kube-system get ds kube-proxy \
	    -o jsonpath='{.spec.template.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[*].matchExpressions[*].key}' \
	    2>/dev/null) || { \
	  echo "kube-proxy DaemonSet not found in kube-system — is the add-on installed?"; \
	  exit 1; }; \
	if [ -z "$$terms" ]; then \
	  echo "== kube-proxy: setting the virtual-node fence (it ships no nodeAffinity) =="; \
	  kubectl -n kube-system patch daemonset kube-proxy --type=merge -p \
	    '{"spec":{"template":{"spec":{"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"liqo.io/type","operator":"DoesNotExist"}]}]}}}}}}}'; \
	elif printf '%s\n' $$terms | grep -qx 'liqo.io/type'; then \
	  echo "kube-proxy: already fenced off virtual nodes"; \
	else \
	  echo "== kube-proxy: appending the virtual-node fence to its nodeAffinity =="; \
	  kubectl -n kube-system patch daemonset kube-proxy --type=json -p \
	    '[{"op":"add","path":"/spec/template/spec/affinity/nodeAffinity/requiredDuringSchedulingIgnoredDuringExecution/nodeSelectorTerms/0/matchExpressions/-","value":{"key":"liqo.io/type","operator":"DoesNotExist"}}]'; \
	fi

.PHONY: liqo-install
liqo-install: ## Install/upgrade Liqo on the hub with the pinned values
	@endpoint="$(call tf_out,cluster_endpoint)"; \
	pod_cidr="$(call tf_out,vpc_cidr)"; \
	svc_cidr="$(call tf_out,cluster_service_cidr)"; \
	[ -n "$$endpoint" ] || { $(call tf_explain,cluster_endpoint); }; \
	helm repo add liqo https://helm.liqo.io/ >/dev/null 2>&1 || true; \
	helm repo update liqo >/dev/null; \
	helm upgrade --install liqo liqo/liqo \
	  --version $(LIQO_VERSION) \
	  --namespace $(LIQO_NAMESPACE) --create-namespace \
	  -f $(LIQO_VALUES) \
	  --set-string apiServer.address="$$endpoint" \
	  --set-string ipam.podCIDR="$$pod_cidr" \
	  --set-string ipam.serviceCIDR="$$svc_cidr" \
	  --disable-openapi-validation \
	  --wait --timeout 15m

.PHONY: alb-controller
alb-controller: ## Install/upgrade aws-load-balancer-controller (creates the `alb` IngressClass)
	@# Required by the inference chart's gateway. Without it the Ingress is
	@# created and NOTHING reconciles it: no ALB, no events, no error. That
	@# silence is why this is a target rather than a documented step.
	@#
	@# serviceAccount.name and the namespace must match the pod-identity
	@# association in terraform/alb-controller.tf, or every AWS call fails with
	@# AccessDenied. vpcId is explicit because discovery is unreliable and a wrong
	@# value surfaces as an ALB stuck "provisioning".
	@#
	@# NOT fenced off virtual nodes: it does not need to be while every pool
	@# carries taints. A NodePool declared with no `taints:` yields an untainted
	@# node this could land on — and it would be torn down with the machine.
	@cluster="$(call tf_out,cluster_name)"; \
	vpc="$(call tf_out,vpc_id)"; \
	region="$(call tf_out,region)"; \
	[ -n "$$cluster" ] || { $(call tf_explain,cluster_name); }; \
	[ -n "$$vpc" ] || { $(call tf_explain,vpc_id); }; \
	helm repo add eks https://aws.github.io/eks-charts >/dev/null 2>&1 || true; \
	helm repo update eks >/dev/null; \
	helm upgrade --install aws-load-balancer-controller \
	  eks/aws-load-balancer-controller \
	  --version $(ALB_CONTROLLER_VERSION) \
	  --namespace kube-system \
	  --set-string clusterName="$$cluster" \
	  --set-string region="$$region" \
	  --set-string vpcId="$$vpc" \
	  --set serviceAccount.create=true \
	  --set-string serviceAccount.name=aws-load-balancer-controller \
	  --wait --timeout 5m
	@echo ""
	@echo "IngressClasses now available:"
	@kubectl get ingressclass 2>/dev/null || true

.PHONY: inference
inference: ## Install/upgrade the offloaded namespace + vLLM
	helm upgrade --install inference $(INFERENCE_CHART) \
	  --namespace $(INFERENCE_NS) --create-namespace

################################################################################
# external-node-autoscaler (our controller, built on Karpenter)
################################################################################

.PHONY: hub-context
hub-context:
	@# Everything below installs a controller that rents machines and deletes
	@# nodes. It must only ever land on the hub terraform built, whatever
	@# kubectl happens to be pointed at.
	@cluster="$(call tf_out,cluster_name)"; \
	[ -n "$$cluster" ] || { $(call tf_explain,cluster_name); }; \
	ctx=$$(kubectl config current-context 2>/dev/null || true); \
	case "$$ctx" in \
	  *":cluster/$$cluster") ;; \
	  *) echo "kubectl context is '$$ctx', not the hub '$$cluster'. Run 'make kubeconfig' first."; exit 1 ;; \
	esac

.PHONY: autoscaler-image
autoscaler-image: ## Build external-node-autoscaler from the working tree and push it to ECR
	@repo="$(call tf_out,autoscaler_image_repository)"; \
	region="$(call tf_out,region)"; \
	[ -n "$$repo" ] || { $(call tf_explain,autoscaler_image_repository); }; \
	aws ecr get-login-password --region "$$region" \
	  | docker login --username AWS --password-stdin "$${repo%%/*}"; \
	docker build --platform linux/amd64 --build-arg LIQO_VERSION=$(LIQO_VERSION) \
	  -t "$$repo:$(AUTOSCALER_TAG)" $(AUTOSCALER_DIR); \
	docker push "$$repo:$(AUTOSCALER_TAG)"

.PHONY: autoscaler
autoscaler: hub-context ## Install/upgrade external-node-autoscaler from the ECR image
	$(MAKE) -C $(AUTOSCALER_DIR) crds CONTEXT="$$(kubectl config current-context)" CORE_CRDS=$(KARPENTER_CORE_CRDS)
	@repo="$(call tf_out,autoscaler_image_repository)"; \
	cluster="$(call tf_out,cluster_name)"; \
	egress="$(call tf_out,hub_egress_ips)"; \
	[ -n "$$repo" ] || { $(call tf_explain,autoscaler_image_repository); }; \
	kubectl create namespace $(AUTOSCALER_NS) --dry-run=client -o yaml | kubectl apply -f - >/dev/null; \
	helm upgrade --install external-node-autoscaler $(AUTOSCALER_CHART) \
	  --namespace $(AUTOSCALER_NS) \
	  --set-string image.repository="$$repo" \
	  --set-string image.tag="$(AUTOSCALER_TAG)" \
	  --set-string config.clusterName="$$cluster" \
	  --set-string config.liqoVersion="$(LIQO_VERSION)" \
	  --set-string config.liqoNamespace="$(LIQO_NAMESPACE)" \
	  --set-string config.hubEgressIps="$$egress" \
	  --set-string config.noStockMaxWait="$(NO_STOCK_MAX_WAIT)" \
	  $(if $(KARPENTER_GATES),--set-string config.featureGates="$(KARPENTER_GATES)")
	@# The tag is reused on every build, so an unchanged release would keep
	@# running the old image. Restarting makes it pull.
	kubectl -n $(AUTOSCALER_NS) rollout restart deployment -l app.kubernetes.io/instance=external-node-autoscaler
	kubectl -n $(AUTOSCALER_NS) rollout status deployment -l app.kubernetes.io/instance=external-node-autoscaler --timeout=180s
	@echo ""
	@echo "Next: the checklist under 'First live run' in ../docs/karpenter-migration-plan.md"
	@echo "  # once: a Secret with the provider's keys, then the account that names it"
	@echo "  kubectl -n $(AUTOSCALER_NS) create secret generic vultr-creds --from-literal=VULTR_API_KEY=..."
	@echo "  kubectl apply -f $(AUTOSCALER_DIR)/examples/accounts.yaml   # edit first"
	@echo "  kubectl get provideraccounts                               # READY must be True"
	@echo "  kubectl apply -f $(AUTOSCALER_DIR)/examples/cpu-pool.yaml"
	@echo "  kubectl get externalnodeclasses,nodepools"
	@echo "  make test-cpu"
	@echo "  kubectl -n $(AUTOSCALER_NS) logs -f deploy/external-node-autoscaler"

.PHONY: aws-karpenter
aws-karpenter: hub-context ## Install AWS's Karpenter beside ours. Needs `aws_karpenter = true` in terraform.tfvars
	@# Brings Karpenter's own CRDs, so install external-node-autoscaler after it with
	@#   make autoscaler KARPENTER_CORE_CRDS=skip
	@# It rents nothing by being here: it acts only on NodePools that name an
	@# EC2NodeClass, and ours only on those naming an ExternalNodeClass.
	@#
	@# One replica and small requests: the hub's nodes are small, and the
	@# chart's defaults (2 replicas, 1 CPU each) would not fit.
	@cluster="$(call tf_out,cluster_name)"; \
	queue="$(call tf_out,aws_karpenter_queue)"; \
	[ -n "$$queue" ] || { echo "no aws_karpenter_queue output: set aws_karpenter = true in terraform.tfvars and run make tf-apply"; exit 1; }; \
	helm upgrade --install karpenter oci://public.ecr.aws/karpenter/karpenter \
	  --version $(AWS_KARPENTER_VERSION) \
	  --namespace kube-system \
	  --set-string settings.clusterName="$$cluster" \
	  --set-string settings.interruptionQueue="$$queue" \
	  --set-string serviceAccount.name=karpenter \
	  --set replicas=1 \
	  --set controller.resources.requests.cpu=200m \
	  --set controller.resources.requests.memory=512Mi \
	  --set controller.resources.limits.memory=512Mi \
	  --wait --timeout 5m
	kubectl get crd nodepools.karpenter.sh nodeclaims.karpenter.sh ec2nodeclasses.karpenter.k8s.aws

.PHONY: next-steps
next-steps: ## Print the manual steps that remain
	@echo ""
	@echo "══════════════════════════════════════════════════════════════════════"
	@echo " Hub is up, and Karpenter is running on it. It rents nothing yet."
	@echo "══════════════════════════════════════════════════════════════════════"
	@echo ""
	@echo " 1. PROVIDER KEYS, as Secrets in $(AUTOSCALER_NS) (nothing secret lives"
	@echo "    in this repo). One per account you rent from:"
	@echo "      kubectl -n $(AUTOSCALER_NS) create secret generic vultr-creds \\"
	@echo "        --from-literal=VULTR_API_KEY=..."
	@echo "      kubectl -n $(AUTOSCALER_NS) create secret generic ovh-creds \\"
	@echo "        --from-literal=OVH_APPLICATION_KEY=... \\"
	@echo "        --from-literal=OVH_APPLICATION_SECRET=... \\"
	@echo "        --from-literal=OVH_CONSUMER_KEY=..."
	@echo "    Hetzner: export HCLOUD_TOKEN=... && make hetzner-account hetzner-pool"
	@echo ""
	@echo " 2. THE ACCOUNTS that name them (edit a copy first; accounts.local.yaml"
	@echo "    is gitignored):"
	@echo "      kubectl apply -f $(AUTOSCALER_DIR)/examples/accounts.yaml"
	@echo "      kubectl get provideraccounts          # READY must be True"
	@echo ""
	@echo " 3. POOLS. The two the test targets below select:"
	@echo "      kubectl apply -f $(AUTOSCALER_DIR)/examples/ovh-cpu-pool.yaml   # cpu-dryrun"
	@echo "      kubectl apply -f $(AUTOSCALER_DIR)/examples/gpu-pool.yaml       # gpu"
	@echo "      kubectl get externalnodeclasses,nodepools"
	@echo ""
	@echo " 4. DEMAND:"
	@echo "      make test-cpu       rents a CPU machine"
	@echo "      make test-gpu       RENTS A GPU MACHINE"
	@echo "      make test-cleanup"
	@echo ""
	@echo " WATCH:"
	@echo "      kubectl -n $(AUTOSCALER_NS) logs -f deploy/external-node-autoscaler"
	@echo "      kubectl get nodeclaims -w"
	@echo "      kubectl get nodes -l liqo.io/type=virtual-node -L karpenter.sh/nodepool"
	@echo ""
	@egress="$(call tf_out,hub_egress_ips)"; \
	if [ -n "$$egress" ]; then \
	  echo " The hub leaves through: $$egress"; \
	  echo " Rented machines admit only that address. A provider key with an IP"; \
	  echo " allowlist needs it too."; \
	else \
	  echo " NOTE: no stable hub egress address (public-subnet mode): rented"; \
	  echo "       machines admit 6443/tcp and the WireGuard ports from ANY source."; \
	  echo "       Set use_private_subnets = true to pin them."; \
	fi
	@echo ""

################################################################################
# down
################################################################################

.PHONY: down
down: drain uninstall-charts liqo-uninstall tf-destroy ## Full teardown, in the only safe order

.PHONY: drain
drain: ## Remove demand and let Karpenter release rented machines before the hub dies
	@# First, always. Karpenter is the only thing that hands rented machines
	@# back, and it dies with the cluster: destroy the hub while a machine is
	@# peered and that machine keeps running, and billing, with nothing alive to
	@# release it.
	@#
	@# Deleting the pools deletes their NodeClaims, and Karpenter drains,
	@# unpeers and releases each machine while it is still alive to do so.
	@echo "== draining rented capacity (up to $(DRAIN_TIMEOUT)s) =="
	@if ! kubectl cluster-info >/dev/null 2>&1; then \
	  echo "   hub unreachable — skipping (check your providers for orphaned instances by hand)"; exit 0; \
	fi; \
	helm uninstall inference --namespace $(INFERENCE_NS) >/dev/null 2>&1 || true; \
	if kubectl get crd nodeclaims.karpenter.sh >/dev/null 2>&1; then \
	  kubectl delete nodepools.karpenter.sh --all --wait=false >/dev/null 2>&1 || true; \
	  deadline=$$(( $$(date +%s) + $(DRAIN_TIMEOUT) )); \
	  while [ $$(date +%s) -lt $$deadline ]; do \
	    n=$$(kubectl get nodeclaims.karpenter.sh --no-headers 2>/dev/null | wc -l | tr -d ' '); \
	    [ "$$n" = "0" ] && { echo "   all NodeClaims released"; break; }; \
	    echo "   $$n NodeClaim(s) left..."; sleep 15; \
	  done; \
	  n=$$(kubectl get nodeclaims.karpenter.sh --no-headers 2>/dev/null | wc -l | tr -d ' '); \
	  [ "$$n" = "0" ] || echo "   WARNING: $$n NodeClaim(s) still present — CHECK YOUR PROVIDERS FOR RUNNING INSTANCES"; \
	else \
	  echo "   Karpenter is not installed — nothing to drain"; \
	fi

.PHONY: uninstall-charts
uninstall-charts: ## helm uninstall the in-cluster charts (best effort)
	@echo "== uninstalling charts =="
	@helm uninstall inference --namespace $(INFERENCE_NS) 2>/dev/null || true
	@helm uninstall external-node-autoscaler --namespace $(AUTOSCALER_NS) 2>/dev/null || true
	@# AWS's own Karpenter, when `make aws-karpenter` put it there.
	@helm uninstall karpenter --namespace kube-system 2>/dev/null || true
	@# Only the aws-load-balancer-controller can delete the ALB behind this
	@# Ingress, through a finalizer. `helm uninstall` does not wait for it and
	@# tf-destroy kills the controller, leaving an ALB that bills and a security
	@# group that blocks the VPC destroy. So wait here, while it is still alive.
	@echo "== releasing the gateway load balancer (up to $(ALB_TIMEOUT)s) =="
	@if kubectl get namespace $(GATEWAY_NS) >/dev/null 2>&1; then \
	  kubectl delete ingress --all --namespace $(GATEWAY_NS) --timeout=$(ALB_TIMEOUT)s \
	    || echo "   WARNING: the gateway Ingress did not finish deleting. CHECK EC2 > LOAD BALANCERS FOR A SURVIVING ALB -- it is still billing, and it will block 'make tf-destroy'"; \
	else \
	  echo "   no $(GATEWAY_NS) namespace -- nothing to release"; \
	fi
	@kubectl delete namespace $(GATEWAY_NS) --ignore-not-found --timeout=120s 2>/dev/null || true
	@kubectl delete namespace $(INFERENCE_NS) --ignore-not-found --timeout=120s 2>/dev/null || true
	@kubectl delete namespace $(AUTOSCALER_NS) --ignore-not-found --timeout=120s 2>/dev/null || true

.PHONY: liqo-uninstall
liqo-uninstall: ## Unpeer then remove Liqo (best effort)
	@echo "== unpeering and removing Liqo =="
	@if ! kubectl cluster-info >/dev/null 2>&1; then \
	  echo "   hub unreachable — skipping"; exit 0; \
	fi; \
	if command -v liqoctl >/dev/null 2>&1 && [ -f "$(K3S_KUBECONFIG)" ]; then \
	  liqoctl unpeer --remote-kubeconfig "$(K3S_KUBECONFIG)" --skip-confirm 2>/dev/null \
	    || echo "   liqoctl unpeer failed or nothing peered — continuing"; \
	fi; \
	if command -v liqoctl >/dev/null 2>&1; then \
	  liqoctl uninstall --skip-confirm 2>/dev/null || true; \
	fi; \
	helm uninstall liqo --namespace $(LIQO_NAMESPACE) 2>/dev/null || true

.PHONY: tf-destroy-cluster
tf-destroy-cluster: uninstall-charts
	@# The addons are listed explicitly rather than left to dependency expansion.
	@# They are separate resources that only reference the cluster through its
	@# name, so a plan targeting module.eks alone can leave them in state
	@# pointing at a cluster that no longer exists.
	@echo "== terraform destroy: node group + addons + cluster =="
	@[ -d "$(TF_DIR)/.terraform" ] || $(TF) init -input=false
	$(TF) destroy -auto-approve -input=false \
	  -target=module.eks_managed_node_group \
	  -target=aws_eks_addon.vpc_cni \
	  -target=aws_eks_addon.kube_proxy \
	  -target=aws_eks_addon.coredns \
	  -target=aws_eks_addon.pod_identity_agent \
	  -target=module.eks
	@echo ""
	@echo "kept: module.vpc and the ECR repository with the pushed controller"
	@echo "image. Remove the rest with:"
	@echo "  make tf-destroy"

.PHONY: tf-destroy
tf-destroy: ## terraform destroy
	@echo "== terraform destroy =="
	@[ -d "$(TF_DIR)/.terraform" ] || $(TF_INIT)
	$(TF) destroy -auto-approve -input=false

################################################################################
# hetzner
################################################################################
#
# The CPU test at Hetzner Cloud:
#   export HCLOUD_TOKEN=...      Read & Write token of the Cloud project
#   make hetzner-types           what HETZNER_LOCATION sells, cheapest first
#   make hetzner-account         Secret + ProviderAccount `hetzner`, waits for Ready
#   make hetzner-pool            pool cpu-dryrun in HETZNER_LOCATION, waits for Ready
#   make test-cpu                rents one machine
#   make test-cleanup
#   make hetzner-servers         what Hetzner still has for this cluster: must be empty

HETZNER_LOCATION ?= hel1
HETZNER_POOL     ?= $(AUTOSCALER_DIR)/examples/hetzner-cpu-pool.yaml
HETZNER_API      ?= https://api.hetzner.cloud/v1

define need_hcloud_token
[ -n "$${HCLOUD_TOKEN:-}" ] || { echo "export HCLOUD_TOKEN=<Read & Write API token of the Hetzner Cloud project>"; exit 1; }
endef

.PHONY: hetzner-types
hetzner-types: ## List x86 server types sold in HETZNER_LOCATION (default hel1), cheapest first. Needs HCLOUD_TOKEN
	@$(need_hcloud_token)
	@command -v jq >/dev/null || { echo "needs jq"; exit 1; }
	@# Under 50 types exist, so one page is all of them.
	@curl -fsS -H "Authorization: Bearer $$HCLOUD_TOKEN" "$(HETZNER_API)/server_types?per_page=50" \
	  | jq -r --arg loc "$(HETZNER_LOCATION)" ' \
	      .server_types[] | select(.architecture == "x86") | . as $$t \
	      | (.prices[] | select(.location == $$loc)) as $$p \
	      | [$$t.name, $$t.cores, $$t.memory, $$p.price_hourly.net, (if $$t.deprecation then "deprecated" else "" end)] \
	      | @tsv' \
	  | sort -t$$'\t' -k4,4g \
	  | { printf 'TYPE\tCPU\tGB\tEUR/h(net)\tNOTE\n'; cat; } | column -t -s$$'\t'
	@echo ""
	@echo "The pool's instance-type list ($(HETZNER_POOL)) should name 2 vCPU types from here."

.PHONY: hetzner-account
hetzner-account: hub-context ## Store HCLOUD_TOKEN as Secret hetzner-creds, create ProviderAccount hetzner, wait for Ready
	@$(need_hcloud_token)
	@kubectl -n $(AUTOSCALER_NS) create secret generic hetzner-creds \
	  --from-literal=HCLOUD_TOKEN="$$HCLOUD_TOKEN" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
	@printf '%s\n' \
	  'apiVersion: byon.haptikos.io/v1alpha1' \
	  'kind: ProviderAccount' \
	  'metadata: {name: hetzner}' \
	  'spec: {type: hetzner, credentialsSecret: hetzner-creds}' \
	  | kubectl apply -f -
	@kubectl wait provideraccount/hetzner --for=condition=Ready --timeout=120s \
	  || { kubectl get provideraccount hetzner -o wide; exit 1; }

.PHONY: hetzner-pool
hetzner-pool: hub-context ## Apply the Hetzner CPU pool (replaces cpu-dryrun) in HETZNER_LOCATION, wait for its NodeClass
	sed 's/region: hel1$$/region: $(HETZNER_LOCATION)/' $(HETZNER_POOL) | kubectl apply -f -
	@kubectl wait externalnodeclass/hetzner-cpu --for=condition=Ready --timeout=120s \
	  || { kubectl describe externalnodeclass hetzner-cpu | tail -20; exit 1; }
	kubectl get externalnodeclasses,nodepools

.PHONY: hetzner-servers
hetzner-servers: ## Ask Hetzner directly which of this cluster's servers exist (what bills). Needs HCLOUD_TOKEN
	@$(need_hcloud_token)
	@cluster="$(call tf_out,cluster_name)"; \
	[ -n "$$cluster" ] || { $(call tf_explain,cluster_name); }; \
	curl -fsS -G -H "Authorization: Bearer $$HCLOUD_TOKEN" "$(HETZNER_API)/servers" \
	  --data-urlencode "label_selector=byon.haptikos.io/cluster==$$cluster" \
	  | jq -r '.servers[] | [.id, .name, .server_type.name, (.location.name // .datacenter.location.name), .status, (.public_net.ipv4.ip // "-"), .created] | @tsv' \
	  | { printf 'ID\tNAME\tTYPE\tLOC\tSTATUS\tIPV4\tCREATED\n'; cat; } | column -t -s$$'\t'

################################################################################
# tests
################################################################################

.PHONY: test-cpu
test-cpu: ## Apply the inference chart CPU-only: a machine gets rented, no GPU. Rents a CPU MACHINE.
	@# The cheap half of test-gpu: the same loop -- Pending pod, rent, K3s + Liqo
	@# join, peer, Running, empty, released -- against a 2 vCPU box that joins in
	@# about three and a half minutes. Prove the plumbing here before spending
	@# on an accelerator.
	@#
	@# vLLM is turned OFF explicitly, not defensively: vllm.enabled defaults to
	@# TRUE, so a CPU test that only set cpu.enabled would also rent a GPU.
	@echo "== CPU-only workload on ($(CPU_REPLICAS) replica(s)) -- this rents a CPU machine, no GPU =="
	helm upgrade --install inference $(INFERENCE_CHART) \
	  --namespace $(INFERENCE_NS) --create-namespace \
	  --set vllm.enabled=false \
	  --set cpu.enabled=true \
	  --set cpu.replicas=$(CPU_REPLICAS)
	@echo ""
	@echo "Watch it work:"
	@echo "  kubectl -n $(AUTOSCALER_NS) logs -f deploy/external-node-autoscaler"
	@echo "  kubectl -n $(INFERENCE_NS) get pods -l app=cpu-demand -w"
	@echo "  kubectl get nodeclaims -w"
	@echo "  kubectl get nodes -l liqo.io/type=virtual-node -L karpenter.sh/nodepool"
	@echo ""
	@echo "What to check:"
	@echo "  * the pod stays Pending until a machine joins -- that IS the demand"
	@echo "  * the nodepool column reads cpu-dryrun, not gpu"
	@echo "  * once Running, a timestamp lands every 5s and names the machine:"
	@echo "      kubectl -n $(INFERENCE_NS) logs -f deploy/cpu-demand -c heartbeat"
	@echo "    Liqo proxies that stream from the rented box, so a ticking clock"
	@echo "    is the control-plane path working, not just the pod existing."
	@echo "  * and the data path, which is a separate thing to be broken:"
	@echo "      kubectl -n $(INFERENCE_NS) port-forward svc/cpu-demand-svc 8080:8080"
	@echo "      curl -s -o /dev/null -w '%{http_code}\n' localhost:8080   # 200"
	@echo ""
	@echo "  CPU_REPLICAS=4 make test-cpu   one pod per machine, so four machines"
	@echo "  make test-cleanup              turn it off and watch them released"

.PHONY: test-gpu
test-gpu: ## Apply the inference chart: vLLM asks for a GPU and one gets rented. RENTS A GPU MACHINE.
	@# Karpenter is NOT reconfigured. Pools are declared permanently and an
	@# idle pool rents nothing, so the demand is entirely vLLM's nodeSelector plus
	@# its nvidia.com/gpu request -- exactly what a real workload would do.
	@echo "== vLLM on -- THIS RENTS A GPU MACHINE =="
	helm upgrade --install inference $(INFERENCE_CHART) \
	  --namespace $(INFERENCE_NS) --create-namespace \
	  --set vllm.enabled=true \
	  --set vllm.replicas=$(GPU_REPLICAS) \
	  --set cpu.enabled=false
	@echo ""
	@echo "Watch it work:"
	@echo "  kubectl -n $(AUTOSCALER_NS) logs -f deploy/external-node-autoscaler"
	@echo "  kubectl -n $(INFERENCE_NS) get pods -w"
	@echo "  kubectl get nodeclaims -w"
	@echo "  kubectl get nodes -l liqo.io/type=virtual-node -L karpenter.sh/nodepool"
	@echo ""
	@echo "What to check:"
	@echo "  * the pod stays Pending until a machine joins -- that IS the demand"
	@echo "  * exactly one machine appears, in pool gpu"
	@echo "  * while nothing can be rented, 'kubectl describe pod' says why, in a"
	@echo "    MachineTypeUnavailable event"
	@echo "  * first start is slow: image and model weights download on a cold box."
	@echo ""
	@echo "  make test-cleanup    turn it off and watch the machine released"

.PHONY: test-cleanup
test-cleanup: ## Turn the workloads off and wait for the machines to be released
	@# BOTH, always. `helm upgrade` re-renders from values.yaml plus these
	@# --sets, so anything not named here reverts to its chart default — and
	@# vllm.enabled defaults to TRUE. Dropping either flag from this line does
	@# not leave the other workload alone, it turns it back on.
	helm upgrade --install inference $(INFERENCE_CHART) \
	  --namespace $(INFERENCE_NS) --create-namespace \
	  --set vllm.enabled=false \
	  --set cpu.enabled=false
	@echo "== waiting for Karpenter to release the machines =="
	@# Not instant: a machine has to be empty for its pool's consolidateAfter
	@# before Karpenter releases it. Raise DRAIN_TIMEOUT for a pool that waits
	@# longer than the default covers.
	@deadline=$$(( $$(date +%s) + $(DRAIN_TIMEOUT) )); \
	while [ $$(date +%s) -lt $$deadline ]; do \
	  n=$$(kubectl get nodes -l liqo.io/type=virtual-node --no-headers 2>/dev/null | wc -l | tr -d ' '); \
	  [ "$$n" = "0" ] && { echo "   released"; break; }; \
	  echo "   $$n virtual node(s) left..."; sleep 15; \
	done; \
	n=$$(kubectl get nodes -l liqo.io/type=virtual-node --no-headers 2>/dev/null | wc -l | tr -d ' '); \
	[ "$$n" = "0" ] || echo "   WARNING: $$n still present -- check the pools' consolidateAfter, then your provider console"

