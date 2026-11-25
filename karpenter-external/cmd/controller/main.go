// Karpenter core, linked as a library, with our CloudProvider plugged in.
// Everything about WHO needs a machine lives upstream; this binary only adds
// how one is made.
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

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/accounts"
	byon "github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/cloudprovider"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/controllers/account"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/controllers/join"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/controllers/leaked"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/controllers/nodeclass"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/liqo"
)

// peering is everything the hub can do to a machine's Liqo peering, assembled
// from the three things that do it.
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
	// The name events carry in their "From" column, and the client's user
	// agent. Karpenter's default is "karpenter", which is also what AWS's
	// says: on a hub that runs both, nobody could tell whose event it is.
	operator.AppName = "karpenter-external"
	ctx, op := operator.NewOperator()

	namespace := env("SYSTEM_NAMESPACE", "kube-system")

	// No default. It is the mark that says which machines at a provider are
	// this cluster's, and the cleanup releases marked machines that have no
	// NodeClaim: two clusters sharing an account under one name would each
	// release the other's.
	clusterName := env("CLUSTER_NAME", "")
	if clusterName == "" {
		fmt.Fprintln(os.Stderr, "CLUSTER_NAME is not set (chart value config.clusterName). It must be unique among the clusters renting from the same provider accounts.")
		os.Exit(1)
	}

	// liqoctl will not use in-cluster credentials by itself. Outside a
	// cluster (`make run`) it is left to find a kubeconfig the kubectl way,
	// which is the one this process is already using.
	liqoctl := &liqo.Liqoctl{
		Bin:       env("LIQOCTL_BIN", "liqoctl"),
		Namespace: env("LIQO_NAMESPACE", "liqo"),
		Timeout:   lo.Must(time.ParseDuration(env("PEER_TIMEOUT", "10m"))),
	}
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		liqoctl.HubKubeconfig = filepath.Join(os.TempDir(), "hub.kubeconfig")
		lo.Must0(liqo.WriteInClusterKubeconfig(liqoctl.HubKubeconfig))
	}

	// Read straight from the API server: nothing here is worth a
	// cluster-wide watch, and a cached read of a Secret would start one.
	reader := op.Manager.GetAPIReader()
	hub := &liqo.Hub{Reader: reader, Writer: op.GetClient()}

	// Where machines are rented is ProviderAccount objects, and their keys
	// are read from Secrets when used. Nothing about a provider is fixed at
	// startup, so nothing about one can stop the controller starting.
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
		// How long a machine type is avoided, at most, after "no stock" and
		// after any other failure.
		StockLimit: lo.Must(time.ParseDuration(env("NO_STOCK_MAX_WAIT", byon.DefaultStockLimit.String()))),
		FaultLimit: lo.Must(time.ParseDuration(env("FAILED_MAX_WAIT", byon.DefaultFaultLimit.String()))),
		// Space or comma separated. Empty is valid: with no stable egress
		// address to pin, machines admit the hub from any source.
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
