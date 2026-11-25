// Package cloudprovider is what Karpenter calls to make a machine exist.
//
// Karpenter decides that a machine is needed and which types would do. This
// package picks one, rents it, and boots it into the join bootstrap. From
// there the joiner (Step 3 of docs/karpenter-migration-plan.md) peers it; a
// machine rented here that nothing peers never becomes a node, and Karpenter
// deletes it at its 15 minute registration deadline.
package cloudprovider

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/awslabs/operatorpkg/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/accounts"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/bootstrap"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/pki"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers"
)

const (
	// ProviderIDPrefix + account + "/" + the provider's own instance id.
	// The account, not the provider type: it is what says whose credentials
	// can reach the machine.
	// The joiner writes the same string to the virtual node's
	// spec.providerID, and that match is the ONLY thing tying a Node to its
	// NodeClaim.
	ProviderIDPrefix = "byon://"

	// ProviderLabel and AccountLabel are on every instance type, NodeClaim
	// and node: which kind of provider the machine is rented from ("ovh"),
	// and which ProviderAccount. A NodePool or a pod can require either the
	// way it would a zone.
	ProviderLabel = v1alpha1.Group + "/provider"
	AccountLabel  = v1alpha1.Group + "/account"

	// Managed is the `managed-by` value on everything this controller
	// creates on the hub.
	Managed = "karpenter-external"
	// NodeClaimLabel names the NodeClaim a credentials Secret belongs to.
	NodeClaimLabel = v1alpha1.Group + "/nodeclaim"

	// Keys of the credentials Secret. All PEM.
	SecretClientCert = "client.crt"
	SecretClientKey  = "client.key"
	SecretServerCA   = "server-ca.crt"
)

// Config is what every machine is booted with, whatever the pool.
type Config struct {
	// Namespace holds one credentials Secret per machine.
	Namespace string
	// LiqoVersion must match the hub's Liqo and the liqoctl in the image.
	LiqoVersion string
	// HubEgressIPs, when set, are the only sources a machine's firewall
	// admits to its k3s API and WireGuard ports.
	HubEgressIPs []string
	// StockLimit and FaultLimit cap how long a flavor is avoided in one
	// account and region after it had no stock, or failed for another
	// reason. A FaultLimit of zero means the default. A StockLimit of zero
	// means "no stock" is never avoided: it is asked for on every attempt.
	StockLimit time.Duration
	FaultLimit time.Duration
	// Events, when set, is where a NodePool is told that a machine type it
	// asks for cannot be rented right now.
	Events events.Recorder
}

func init() {
	// Unregistered, Karpenter treats a requirement on the label as a custom
	// label to stamp on nodes rather than a property of the instance type.
	v1.WellKnownLabels = v1.WellKnownLabels.Insert(ProviderLabel, AccountLabel)
}

type CloudProvider struct {
	kubeClient client.Client
	// accounts is where machines can be rented, by ProviderAccount name.
	accounts accounts.Source
	cfg      Config
	soldOut  *soldOut

	// secrets reads straight from the API server; see writeCredentials.
	secrets client.Reader
	// peering is nil when there is no Liqo to talk to (unit tests of
	// renting). Teardown then only releases the machine.
	peering Peering

	mu         sync.Mutex
	unpeerings map[string]*unpeering
	// failed is provider ids already counted as a failed build.
	failed map[string]bool
	// unrentable is, per NodePool, what was last reported as impossible to
	// rent.
	unrentable map[string]string
	// podsTold is when the pods waiting for a NodePool were last told so.
	podsTold map[string]time.Time
	now      func() time.Time
}

func New(kubeClient client.Client, secrets client.Reader, source accounts.Source, peering Peering, cfg Config) *CloudProvider {
	if cfg.StockLimit < 0 {
		cfg.StockLimit = DefaultStockLimit
	}
	if cfg.FaultLimit <= 0 {
		cfg.FaultLimit = DefaultFaultLimit
	}
	return &CloudProvider{kubeClient: kubeClient, secrets: secrets, accounts: source, peering: peering, cfg: cfg,
		soldOut: newSoldOut(), unpeerings: map[string]*unpeering{}, failed: map[string]bool{}, unrentable: map[string]string{}, podsTold: map[string]time.Time{}, now: time.Now}
}

// place is one rentFrom entry with its account resolved.
type place struct {
	account  string
	provider providers.Provider
	providers.Place
}

func (p place) key() string { return p.account + "/" + p.Region }

// placesFor is where nodeClass can rent right now, in its own order. An
// entry whose account cannot be used is left out and reported: the others
// can still rent. Validate is what makes such a NodeClass not Ready.
func (c *CloudProvider) placesFor(ctx context.Context, nodeClass *v1alpha1.ExternalNodeClass) ([]place, []error) {
	var out []place
	var unusable []error
	for i := range nodeClass.Spec.RentFrom {
		entry := &nodeClass.Spec.RentFrom[i]
		provider, err := c.accounts.Get(ctx, entry.Account)
		if err != nil {
			unusable = append(unusable, fmt.Errorf("account %s: %w", entry.Account, err))
			continue
		}
		out = append(out, place{account: entry.Account, provider: provider, Place: providers.Place{Region: entry.Region, Image: entry.ImageName()}})
	}
	return out, unusable
}

// SecretName is the Secret holding the credentials for one machine.
func SecretName(nodeClaimName string) string {
	return "machine-" + nodeClaimName
}

func providerID(account, id string) string {
	return ProviderIDPrefix + account + "/" + id
}

func parseProviderID(id string) (account, instanceID string, err error) {
	rest, ok := strings.CutPrefix(id, ProviderIDPrefix)
	account, instanceID, found := strings.Cut(rest, "/")
	if !ok || !found || account == "" || instanceID == "" {
		return "", "", fmt.Errorf("provider id %q is not %s<account>/<id>", id, ProviderIDPrefix)
	}
	return account, instanceID, nil
}

func (c *CloudProvider) nodeClass(ctx context.Context, name string) (*v1alpha1.ExternalNodeClass, error) {
	nodeClass := &v1alpha1.ExternalNodeClass{}
	if err := c.kubeClient.Get(ctx, types.NamespacedName{Name: name}, nodeClass); err != nil {
		return nil, err
	}
	return nodeClass, nil
}

// Validate is everything about a NodeClass that only a provider can check.
// The NodeClass status controller turns the answer into its Ready condition,
// so a mistake shows on the object before anything is rented.
//
// Every entry must check out. A NodeClass that is half usable would rent
// from one place while looking as if it could fall back to the other.
func (c *CloudProvider) Validate(ctx context.Context, nodeClass *v1alpha1.ExternalNodeClass) error {
	if len(nodeClass.Spec.RentFrom) == 0 {
		return fmt.Errorf("spec.rentFrom is empty; name at least one account and region")
	}
	for name, q := range nodeClass.Spec.ReservedResources() {
		if q.Sign() < 0 {
			return fmt.Errorf("spec.reserved.%s is %s; it cannot be negative", name, q.String())
		}
	}
	for i := range nodeClass.Spec.RentFrom {
		entry := &nodeClass.Spec.RentFrom[i]
		provider, err := c.accounts.Get(ctx, entry.Account)
		if err != nil {
			return fmt.Errorf("spec.rentFrom[%d]: account %s cannot be used: %w", i, entry.Account, err)
		}
		if err := provider.Validate(ctx, providers.Place{Region: entry.Region, Image: entry.ImageName()}); err != nil {
			return fmt.Errorf("spec.rentFrom[%d] (account %s, region %s): %w", i, entry.Account, entry.Region, err)
		}
	}
	return nil
}

func (c *CloudProvider) Create(ctx context.Context, nodeClaim *v1.NodeClaim) (*v1.NodeClaim, error) {
	nodeClass, err := c.nodeClass(ctx, nodeClaim.Spec.NodeClassRef.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, cloudprovider.NewNodeClassNotReadyError(fmt.Errorf("resolving node class, %w", err))
		}
		return nil, fmt.Errorf("resolving node class, %w", err)
	}
	if ready := nodeClass.StatusConditions().Get(status.ConditionReady); !ready.IsTrue() {
		message := "not reconciled yet"
		if ready != nil && ready.Message != "" {
			message = ready.Message
		}
		return nil, cloudprovider.NewNodeClassNotReadyError(fmt.Errorf("node class %s is not ready: %s", nodeClass.Name, message))
	}
	places, unusable := c.placesFor(ctx, nodeClass)
	if len(places) == 0 {
		return nil, cloudprovider.NewNodeClassNotReadyError(fmt.Errorf("node class %s has nowhere it can rent from: %w", nodeClass.Name, errors.Join(unusable...)))
	}
	byKey := map[string]place{}
	for _, pl := range places {
		byKey[pl.key()] = pl
	}

	instanceTypes, err := c.instanceTypesFor(ctx, nodeClass)
	if err != nil {
		return nil, fmt.Errorf("reading instance types, %w", err)
	}

	// Create can be called twice for one NodeClaim: Karpenter retries when
	// it fails to record the first answer. Renting again would leave two
	// machines with one name and only one of them tracked.
	listed := map[string]bool{}
	for _, pl := range places {
		if listed[pl.account] {
			continue
		}
		listed[pl.account] = true
		existing, err := pl.provider.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("account %s: %w", pl.account, err)
		}
		for _, m := range existing {
			if m.Name == nodeClaim.Name {
				log.FromContext(ctx).Info("machine already rented for this nodeclaim; adopting it", "account", pl.account, "id", m.ID, "instance-type", m.Flavor)
				return c.toNodeClaim(pl.account, pl.provider.Type(), m, instanceTypes), nil
			}
		}
	}

	// The NodeClaim lists every instance type that would do; which one to
	// rent, and where, is ours to pick. Cheapest first across every account
	// and region, and only those big enough for the pods this machine is
	// for, so a stock shortage falls back UP and never to a machine too
	// small to run them.
	//
	// The instance type's own requirements are checked by hand:
	// InstanceTypes.Compatible only looks at offerings (zone, capacity type)
	// and would let through a type the NodeClaim never listed.
	reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...)
	type candidate struct {
		it       *cloudprovider.InstanceType
		offering *cloudprovider.Offering
	}
	var candidates []candidate
	for _, it := range instanceTypes {
		if !reqs.IsCompatible(it.Requirements, scheduling.AllowUndefinedWellKnownLabels) {
			continue
		}
		for _, offering := range it.Offerings.Available().Compatible(reqs) {
			candidates = append(candidates, candidate{it, offering})
		}
	}
	if len(candidates) == 0 {
		// Out of stock must not read like an outage: Karpenter drops this
		// NodeClaim and tries again, where any other error is retried in
		// place.
		return nil, cloudprovider.NewInsufficientCapacityError(fmt.Errorf("no instance type in stock satisfies the nodeclaim"))
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].offering.Price < candidates[j].offering.Price
	})

	// CAs first, machine second. The controller can then reach a cluster
	// that has not booted yet, and a machine that never boots leaves nothing
	// behind but a Secret the NodeClaim owns.
	files, creds, err := pki.Generate()
	if err != nil {
		return nil, fmt.Errorf("generating machine certificates, %w", err)
	}
	if err := c.writeCredentials(ctx, nodeClaim, creds); err != nil {
		return nil, fmt.Errorf("storing machine credentials, %w", err)
	}

	var faults []error
	// An account that cannot be reached, or rejects the credentials, is
	// skipped for the rest of this attempt: its other flavors and regions
	// would fail the same way, and another account may still have a machine.
	skip := map[string]bool{}
	for _, cand := range candidates {
		account := cand.offering.Requirements.Get(AccountLabel).Any()
		pl, ok := byKey[account+"/"+cand.offering.Zone()]
		if !ok || skip[account] {
			continue
		}
		userData, err := bootstrap.CloudConfig(bootstrap.Machine{
			Name:           nodeClaim.Name,
			PKI:            files,
			LiqoVersion:    c.cfg.LiqoVersion,
			HubEgressIPs:   c.cfg.HubEgressIPs,
			SSHPublicKeys:  nodeClass.Spec.SSHPublicKeys,
			SSHAllowedFrom: nodeClass.Spec.SSHAllowedFrom,
			GPU:            nodeClass.Spec.GPU,
			Provider:       pl.provider.Type(),
			Pool:           nodeClaim.Labels[v1.NodePoolLabelKey],
		})
		if err != nil {
			return nil, err
		}
		m, err := pl.provider.Create(ctx, providers.CreateInput{Name: nodeClaim.Name, Flavor: cand.it.Name, Place: pl.Place, UserData: userData})
		if err == nil {
			c.soldOut.rented(account, pl.Region, cand.it.Name)
			log.FromContext(ctx).Info("rented machine", "account", account, "provider", pl.provider.Type(), "id", m.ID, "instance-type", cand.it.Name, "region", pl.Region)
			return c.toNodeClaim(account, pl.provider.Type(), m, instanceTypes), nil
		}
		logger := log.FromContext(ctx).WithValues("account", account, "instance-type", cand.it.Name, "region", pl.Region)
		var refusal *providers.Refusal
		if !errors.As(err, &refusal) || refusal.Kind == providers.Auth {
			// About the account, not the flavor. Marking flavors sold out
			// here would bury the real message under "no stock" next time.
			logger.Error(err, "account cannot rent")
			faults = append(faults, fmt.Errorf("account %s: %w", account, err))
			skip[account] = true
			continue
		}
		// Next candidate either way: every refusal here is per flavor, and
		// the fallback is the point. Remembered, so Karpenter stops choosing
		// it for a while.
		if refusal.Kind == providers.Capacity {
			why := whyCapacity(refusal)
			avoided := c.soldOut.mark(account, pl.Region, cand.it.Name, c.cfg.StockLimit, why)
			logger.Info(why, "reason", refusal.Error(), "avoiding-for", avoided.String())
			continue
		}
		logger = logger.WithValues("avoiding-for", c.soldOut.mark(account, pl.Region, cand.it.Name, c.cfg.FaultLimit, whyRefused).String())
		// The provider's own text is the diagnosis ("open a support request
		// for access", "invalid os_id"), so it is passed on rather than
		// classified. The one split kept is severity.
		logger.Error(err, "provider refused the instance")
		faults = append(faults, fmt.Errorf("account %s, %s: %w", account, cand.it.Name, err))
	}
	if len(faults) > 0 {
		return nil, fmt.Errorf("renting a machine, %w", errors.Join(faults...))
	}
	return nil, cloudprovider.NewInsufficientCapacityError(fmt.Errorf("no stock for any of %d candidate(s)", len(candidates)))
}

// writeCredentials stores what the controller keeps for one machine. Owned by
// the NodeClaim, so Kubernetes removes it when the NodeClaim is finally gone
// and there is no reaping to write.
func (c *CloudProvider) writeCredentials(ctx context.Context, nodeClaim *v1.NodeClaim, creds *pki.Credentials) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      SecretName(nodeClaim.Name),
			Namespace: c.cfg.Namespace,
			Labels:    map[string]string{"managed-by": Managed, NodeClaimLabel: nodeClaim.Name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "karpenter.sh/v1",
				Kind:       "NodeClaim",
				Name:       nodeClaim.Name,
				UID:        nodeClaim.UID,
			}},
		},
		Data: map[string][]byte{
			SecretClientCert: creds.ClientCert,
			SecretClientKey:  creds.ClientKey,
			SecretServerCA:   creds.ServerCA,
		},
	}
	// Create, and replace if it is already there: a retried Create must not
	// be stopped by the Secret from the attempt before it, and whichever
	// machine held the old credentials was never rented.
	//
	// Deliberately never READ through this client. It is cache-backed, and
	// one Get of a Secret starts a watch on every Secret in the cluster,
	// which would need cluster-wide read access to all of them.
	err := c.kubeClient.Create(ctx, secret)
	if apierrors.IsAlreadyExists(err) {
		err = c.kubeClient.Update(ctx, secret)
	}
	return err
}

// toNodeClaim describes a rented machine the way Karpenter wants it back.
func (c *CloudProvider) toNodeClaim(account, provider string, m *providers.Machine, instanceTypes []*cloudprovider.InstanceType) *v1.NodeClaim {
	nodeClaim := &v1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{
			CreationTimestamp: metav1.NewTime(m.Created),
			Labels: map[string]string{
				corev1.LabelTopologyZone: m.Region,
				v1.CapacityTypeLabelKey:  v1.CapacityTypeOnDemand,
				corev1.LabelArchStable:   "amd64",
				corev1.LabelOSStable:     string(corev1.Linux),
				ProviderLabel:            provider,
				AccountLabel:             account,
			},
		},
		Status: v1.NodeClaimStatus{ProviderID: providerID(account, m.ID)},
	}
	if m.Flavor != "" {
		nodeClaim.Labels[corev1.LabelInstanceTypeStable] = m.Flavor
	}
	for _, it := range instanceTypes {
		if it.Name == m.Flavor {
			// Both are what is left after the reserve, not the machine's
			// size. A Liqo virtual node reports the capacity it was given
			// at peering as capacity AND allocatable, and Karpenter compares
			// the node's capacity with this: stating the full machine here
			// fails that check for the life of every node.
			nodeClaim.Status.Capacity = it.Allocatable()
			nodeClaim.Status.Allocatable = it.Allocatable()
		}
	}
	return nodeClaim
}

// machine finds a rented machine by providerID.
func (c *CloudProvider) machine(ctx context.Context, id string) (string, providers.Provider, *providers.Machine, error) {
	account, instanceID, err := parseProviderID(id)
	if err != nil {
		return "", nil, nil, err
	}
	r, err := c.accounts.Get(ctx, account)
	if err != nil {
		return "", nil, nil, fmt.Errorf("provider id %q: account %s cannot be used: %w", id, account, err)
	}
	m, err := r.Get(ctx, instanceID)
	if errors.Is(err, providers.ErrNotFound) {
		return account, r, nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("instance %s is gone", id))
	}
	return account, r, m, err
}

// MachineFailedError is a rented machine the provider gave up on building.
// Waiting will not help; the NodeClaim has to go so another is rented.
type MachineFailedError struct {
	Reason string
}

func (e *MachineFailedError) Error() string { return e.Reason }

// Address is where the hub reaches the machine's k3s API. Empty with no error
// is normal for a machine that was just rented: the provider has not assigned
// an address yet. A machine the provider failed to build is a
// MachineFailedError.
func (c *CloudProvider) Address(ctx context.Context, id string) (string, error) {
	account, _, m, err := c.machine(ctx, id)
	if err != nil {
		return "", err
	}
	if m.Failed != "" {
		// Otherwise the replacement asks for the same flavor in the same
		// place and fails the same way.
		// Marked once per machine: this is asked again until its
		// NodeClaim is gone.
		c.mu.Lock()
		counted := c.failed[id]
		c.failed[id] = true
		c.mu.Unlock()
		if !counted {
			avoided := c.soldOut.mark(account, m.Region, m.Flavor, c.cfg.FaultLimit, whyRefused)
			log.FromContext(ctx).Info("avoiding the flavor that failed to build", "account", account, "region", m.Region, "instance-type", m.Flavor, "avoiding-for", avoided.String())
		}
		return "", &MachineFailedError{Reason: m.Failed}
	}
	return m.IP, nil
}

func (c *CloudProvider) Get(ctx context.Context, id string) (*v1.NodeClaim, error) {
	account, r, m, err := c.machine(ctx, id)
	if err != nil {
		return nil, err
	}
	return c.toNodeClaim(account, r.Type(), m, nil), nil
}

func (c *CloudProvider) List(ctx context.Context) ([]*v1.NodeClaim, error) {
	names, err := c.accounts.Names(ctx)
	if err != nil {
		return nil, err
	}
	var out []*v1.NodeClaim
	for _, account := range names {
		r, err := c.accounts.Get(ctx, account)
		if err != nil {
			// Nothing partial: Karpenter deletes NodeClaims it does not
			// find in this list. But an account nothing was ever rented
			// from (a Secret not created yet) has nothing to leave out, and
			// must not stop the others being listed.
			inUse, listErr := c.accountInUse(ctx, account)
			if listErr != nil {
				return nil, listErr
			}
			if inUse {
				return nil, fmt.Errorf("account %s cannot be used: %w", account, err)
			}
			continue
		}
		machines, err := r.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("account %s: %w", account, err)
		}
		for _, m := range machines {
			out = append(out, c.toNodeClaim(account, r.Type(), m, nil))
		}
	}
	return out, nil
}

// accountInUse is whether any NodeClaim's machine was rented from account.
func (c *CloudProvider) accountInUse(ctx context.Context, account string) (bool, error) {
	nodeClaims := &v1.NodeClaimList{}
	if err := c.kubeClient.List(ctx, nodeClaims); err != nil {
		return false, err
	}
	for i := range nodeClaims.Items {
		if strings.HasPrefix(nodeClaims.Items[i].Status.ProviderID, providerID(account, "")) {
			return true, nil
		}
	}
	return false, nil
}

func (c *CloudProvider) GetInstanceTypes(ctx context.Context, nodePool *v1.NodePool) ([]*cloudprovider.InstanceType, error) {
	nodeClass, err := c.nodeClass(ctx, nodePool.Spec.Template.Spec.NodeClassRef.Name)
	if err != nil {
		// A NodePool pointing at nothing has no instance types; Karpenter
		// reports the missing NodeClass on the NodePool itself.
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("resolving node class, %w", err)
	}
	instanceTypes, err := c.instanceTypesFor(ctx, nodeClass)
	if err == nil {
		c.reportUnrentable(ctx, nodePool, instanceTypes)
	}
	return instanceTypes, err
}

func (c *CloudProvider) IsDrifted(_ context.Context, _ *v1.NodeClaim) (cloudprovider.DriftReason, error) {
	return "", nil
}

func (c *CloudProvider) Reboot(_ context.Context, _ *v1.NodeClaim, _ string) error {
	return cloudprovider.NewNodeRebootNotImplementedError()
}

// RepairPolicies only take effect with Karpenter's NodeRepair feature gate.
// Karpenter leaves it off; the chart turns it on.
//
// A virtual node that stays NotReady this long is a machine that died or
// lost its tunnel for good; either way its pods are not running. Replacing
// it is the expensive answer, so the wait is long, and it must stay above
// the hub's own 5 minute not-ready eviction so pods have already been moved
// by the time the machine goes.
//
// The drain limit is zero: the machine is released without waiting for its
// pods to be evicted. Left unset, a pod that refuses eviction (a
// PodDisruptionBudget, do-not-disrupt) would keep a dead machine renting for
// as long as it liked.
func (c *CloudProvider) RepairPolicies() []cloudprovider.RepairPolicy {
	noDrain := time.Duration(0)
	return []cloudprovider.RepairPolicy{
		{ConditionType: corev1.NodeReady, ConditionStatus: corev1.ConditionFalse, TolerationDuration: 10 * time.Minute, TerminationGracePeriod: &noDrain, Action: cloudprovider.ReplaceNode},
		{ConditionType: corev1.NodeReady, ConditionStatus: corev1.ConditionUnknown, ReasonRegex: ".*", TolerationDuration: 10 * time.Minute, TerminationGracePeriod: &noDrain, Action: cloudprovider.ReplaceNode},
	}
}

func (c *CloudProvider) Name() string {
	return "byon"
}

func (c *CloudProvider) GetSupportedNodeClasses() []status.Object {
	return []status.Object{&v1alpha1.ExternalNodeClass{}}
}
