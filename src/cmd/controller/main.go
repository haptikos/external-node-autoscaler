// Karpenter core as a library, with our CloudProvider plugged in.
//
// The wiring in main() is adapted from kwok/main.go in sigs.k8s.io/karpenter
// v1.15.1, Copyright The Kubernetes Authors, licensed under the Apache
// License 2.0 (http://www.apache.org/licenses/LICENSE-2.0). Changed here: our
// CloudProvider in place of kwok's, our own controllers added, and the
// settings read from the environment.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/samber/lo"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/overlay"
	"sigs.k8s.io/karpenter/pkg/controllers"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/operator"

	"github.com/haptikos/external-node-autoscaler/src/pkg/accounts"
	byon "github.com/haptikos/external-node-autoscaler/src/pkg/cloudprovider"
	"github.com/haptikos/external-node-autoscaler/src/pkg/controllers/account"
	"github.com/haptikos/external-node-autoscaler/src/pkg/controllers/join"
	"github.com/haptikos/external-node-autoscaler/src/pkg/controllers/leaked"
	"github.com/haptikos/external-node-autoscaler/src/pkg/controllers/nodeclass"
	"github.com/haptikos/external-node-autoscaler/src/pkg/liqo"
)

// peering combines the Liqo operations teardown needs.
type peering struct {
	*liqo.Hub
	liqo.Probe
	*liqo.Liqoctl
}

func env(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

func main() {
	// Event source and user agent; distinct from AWS Karpenter's "karpenter".
	operator.AppName = "external-node-autoscaler"
	ctx, op := operator.NewOperator()

	namespace := env("SYSTEM_NAMESPACE", "kube-system")

	// Required: it marks this cluster's machines, and cleanup releases marked
	// machines without a NodeClaim.
	clusterName := env("CLUSTER_NAME", "")
	if clusterName == "" {
		fmt.Fprintln(os.Stderr, "CLUSTER_NAME is not set (chart value config.clusterName). It must be unique among the clusters renting from the same provider accounts.")
		os.Exit(1)
	}

	// In cluster, liqoctl needs a kubeconfig written for it.
	liqoctl := &liqo.Liqoctl{
		Bin:       env("LIQOCTL_BIN", "liqoctl"),
		Namespace: env("LIQO_NAMESPACE", "liqo"),
		Timeout:   lo.Must(time.ParseDuration(env("PEER_TIMEOUT", "10m"))),
	}
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		liqoctl.HubKubeconfig = filepath.Join(os.TempDir(), "hub.kubeconfig")
		lo.Must0(liqo.WriteInClusterKubeconfig(liqoctl.HubKubeconfig))
	}

	// Uncached; a cached Secret read would watch all Secrets.
	reader := op.Manager.GetAPIReader()
	hub := &liqo.Hub{Reader: reader, Writer: op.GetClient()}

	// Accounts and keys are read on use, never at startup.
	registry := &accounts.Registry{
		Accounts:  op.GetClient(),
		Secrets:   reader,
		Namespace: namespace,
		Factories: accounts.Factories(clusterName),
	}

	undecorated := byon.New(op.GetClient(), reader, registry, peering{hub, liqo.Probe{}, liqoctl}, byon.Config{
		Namespace:   namespace,
		LiqoVersion: env("LIQO_VERSION", "v1.2.0"),
		Events:      op.EventRecorder,
		// Max avoidance after "no stock" and after other failures.
		StockLimit: lo.Must(time.ParseDuration(env("NO_STOCK_MAX_WAIT", byon.DefaultStockLimit.String()))),
		FaultLimit: lo.Must(time.ParseDuration(env("FAILED_MAX_WAIT", byon.DefaultFaultLimit.String()))),
		// How long a hub cleanup may take before it is logged as an error.
		HubCleanupErrorAfter: lo.Must(time.ParseDuration(env("HUB_CLEANUP_ERROR_AFTER", byon.DefaultHubCleanupErrorAfter.String()))),
		// Space or comma separated; empty admits any source.
		HubEgressIPs: strings.FieldsFunc(os.Getenv("HUB_EGRESS_IPS"), func(r rune) bool { return r == ',' || r == ' ' }),
	})
	cloudProvider := overlay.Decorate(undecorated, op.GetClient(), op.InstanceTypeStore)
	repairPolicyMatcher := lo.Must(health.NewRepairPolicyMatcher(ctx, cloudProvider))
	clusterState := state.NewCluster(op.Clock, op.GetClient(), cloudProvider, state.WithRepairPolicyMatcher(repairPolicyMatcher))
	op.
		WithControllers(ctx, controllers.NewControllers(
			ctx,
			op.Manager,
			op.Clock,
			op.GetClient(),
			op.EventRecorder,
			cloudProvider,
			undecorated,
			clusterState,
			op.InstanceTypeStore,
			op.PredictionStore,
		)...).
		WithControllers(ctx,
			account.NewController(op.GetClient(), registry),
			nodeclass.NewController(op.GetClient(), undecorated),
			join.NewController(op.GetClient(), reader, namespace, undecorated, liqo.Probe{}, liqoctl),
			leaked.NewController(undecorated),
		).
		Start(ctx)
}
