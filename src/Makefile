# Karpenter core with our provider.

KARPENTER_VERSION      ?= v1.15.1
CONTROLLER_GEN_VERSION ?= v0.20.1
CRD_BASE  := https://raw.githubusercontent.com/kubernetes-sigs/karpenter/$(KARPENTER_VERSION)/pkg/apis/crds
CHART     := ../charts/external-node-autoscaler
NAMESPACE ?= external-node-autoscaler
IMAGE     ?= ghcr.io/haptikos/external-node-autoscaler
IMAGE_TAG ?= latest
# The mark on this cluster's machines at every provider. No default: see
# config.clusterName in the chart.
CLUSTER_NAME ?=
CORE_CRDS ?= install
export GOTOOLCHAIN ?= auto

help: ## Show this help
	@grep -hE '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | sed -E 's/:.*## /\t/' | expand -t 14

# Everything that touches a cluster needs the context spelled out. Your
# kubectl may be pointed somewhere else entirely, and this controller manages
# nodes wherever it is started.
check-context:
	@test -n "$(CONTEXT)" || { echo "set CONTEXT=<hub kube context>; current is '$$(kubectl config current-context)'"; exit 1; }
	@test "$$(kubectl config current-context)" = "$(CONTEXT)" || { echo "current context is '$$(kubectl config current-context)', not '$(CONTEXT)'"; exit 1; }

test: ## Vet and unit tests
	go vet ./...
	go test ./...

generate: ## Regenerate deep copies and the ExternalNodeClass CRD from the Go types
	go run sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION) \
	  object crd paths=./pkg/apis/... output:crd:artifacts:config=$(CHART)/crds

build: ## Compile the controller to bin/
	go build -o bin/controller ./cmd/controller

image: ## Build the container image locally (linux/amd64, like CI)
	docker build --platform linux/amd64 -t $(IMAGE):$(IMAGE_TAG) .

# CORE_CRDS=skip is for a hub that already runs another Karpenter (AWS's, say):
# NodePool and NodeClaim are shared between the two, and applying ours would
# replace the version that one was installed with.
crds: check-context ## Install Karpenter's CRDs (from upstream) and ours. CORE_CRDS=skip leaves Karpenter's alone
ifeq ($(CORE_CRDS),skip)
	@kubectl get crd nodepools.karpenter.sh nodeclaims.karpenter.sh >/dev/null || { echo "CORE_CRDS=skip, but this cluster has no Karpenter CRDs to use"; exit 1; }
	@echo "leaving Karpenter's own CRDs as they are; this build expects $(KARPENTER_VERSION)"
else
	kubectl apply -f $(CRD_BASE)/karpenter.sh_nodepools.yaml
	kubectl apply -f $(CRD_BASE)/karpenter.sh_nodeclaims.yaml
	kubectl apply -f $(CRD_BASE)/karpenter.sh_nodeoverlays.yaml
endif
	kubectl apply -f $(CHART)/crds/

check-cluster-name:
	@[ -n "$(CLUSTER_NAME)" ] || { echo "set CLUSTER_NAME=<a name unique among the clusters renting from the same provider accounts>"; exit 1; }

install: check-cluster-name crds ## Install/upgrade the chart on the hub. Needs CLUSTER_NAME
	helm upgrade --install external-node-autoscaler $(CHART) \
	  --kube-context "$(CONTEXT)" \
	  --namespace $(NAMESPACE) --create-namespace \
	  --set-string image.repository="$(IMAGE)" \
	  --set-string image.tag="$(IMAGE_TAG)" \
	  --set-string config.clusterName="$(CLUSTER_NAME)"

uninstall: check-context ## Remove the chart. NodePools, NodeClaims and CRDs are left alone
	helm uninstall external-node-autoscaler --kube-context "$(CONTEXT)" --namespace $(NAMESPACE)

run: check-context check-cluster-name ## Run the controller from this machine against the hub, instead of installing it. Needs CLUSTER_NAME
	CLUSTER_NAME="$(CLUSTER_NAME)" SYSTEM_NAMESPACE=kube-system KUBERNETES_MIN_VERSION=1.19.0-0 \
	DISABLE_LEADER_ELECTION=true LOG_LEVEL=debug \
	go run ./cmd/controller

.PHONY: help check-context check-cluster-name test generate build image crds install uninstall run
