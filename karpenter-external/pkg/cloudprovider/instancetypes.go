package cloudprovider

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/log"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers"
)

const gpuResource corev1.ResourceName = "nvidia.com/gpu"

// The hub's policy, not the flavor's: MAX_PODS_PER_MACHINE in the Python
// operator.
const maxPodsPerMachine = 50

// A flavor that just refused to launch is offered as unavailable for a while.
// Karpenter core does not remember a failed launch: it drops the NodeClaim
// and asks again, and without this it would pick the same flavor every time.
//
// How long grows with every refusal in a row at the same place: 3 minutes,
// then 9, 27, 81 and so on. One refusal is usually a moment's shortage; the
// sixth is a flavor that does not work there, and asking every 3 minutes
// costs a failed launch each time.
const (
	soldOutFirst = 3 * time.Minute
	soldOutGrow  = 3
	// "No stock" is the provider answering honestly, and stock comes back at
	// any moment: by default it is asked for again a minute later, every
	// time. Zero is no wait at all, which is an attempt every few seconds.
	DefaultStockLimit = time.Minute
	// A flavor that is accepted and then fails to build, or is refused for
	// a reason someone has to read, can be left alone for a day.
	DefaultFaultLimit = 24 * time.Hour
)

type strike struct {
	// why is the last refusal in a few words, for whoever is waiting.
	why   string
	count int
	last  time.Time
	wait  time.Duration
}

// soldOut remembers which (account, region, flavor) recently refused to
// launch, and how many times in a row.
type soldOut struct {
	mu      sync.Mutex
	until   map[string]time.Time
	strikes map[string]strike
	now     func() time.Time
}

func newSoldOut() *soldOut {
	return &soldOut{until: map[string]time.Time{}, strikes: map[string]strike{}, now: time.Now}
}

// mark records a refusal and returns how long the flavor is avoided for,
// never longer than limit. With no limit nothing is recorded. why is the
// refusal in a few words.
func (s *soldOut) mark(account, region, flavor string, limit time.Duration, why string) time.Duration {
	if limit <= 0 {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := account + "/" + region + "/" + flavor
	now := s.now()
	previous, ok := s.strikes[key]
	// A refusal long after the last one starts over: it was tried again in
	// between only if it was wanted, and nobody knows what happened since.
	if ok && now.Sub(previous.last) > 3*previous.wait {
		previous = strike{}
	}
	wait := soldOutFirst
	for i := 0; i < previous.count && wait < limit; i++ {
		wait *= soldOutGrow
	}
	if wait > limit {
		wait = limit
	}
	s.strikes[key] = strike{why: why, count: previous.count + 1, last: now, wait: wait}
	s.until[key] = now.Add(wait)
	return wait
}

// rented forgets the refusals: the flavor works there.
func (s *soldOut) rented(account, region, flavor string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := account + "/" + region + "/" + flavor
	delete(s.strikes, key)
	delete(s.until, key)
}

func (s *soldOut) has(account, region, flavor string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := account + "/" + region + "/" + flavor
	until, ok := s.until[key]
	if ok && !s.now().Before(until) {
		delete(s.until, key)
		return false
	}
	return ok
}

// why is the last refusal of the flavor there, in a few words.
func (s *soldOut) why(account, region, flavor string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.strikes[account+"/"+region+"/"+flavor].why
}

// The reasons a machine type cannot be rented, as shown on the pool and pod.
const (
	whyNoStock = "out of stock"
	// The provider would rent it, but not to this account: a quota or a
	// spending limit. Waiting does not help; asking the provider does.
	whyLimit   = "account limit reached"
	whyRefused = "refused recently"
)

// whyCapacity tells an account's limit from the provider having none. Both
// are retried the same way, but only one of them passes by itself.
func whyCapacity(refusal error) string {
	text := strings.ToLower(refusal.Error())
	if strings.Contains(text, "limit") || strings.Contains(text, "quota") {
		return whyLimit
	}
	return whyNoStock
}

// shape is one flavor name and every place it can be rented.
type shape struct {
	flavor    providers.Flavor
	offerings cloudprovider.Offerings
	regions   []string
	types     []string
	accounts  []string
}

// instanceTypesFor is everything nodeClass can rent, in Karpenter's terms.
//
// Karpenter keys instance types by name alone, so a flavor sold in several
// places is ONE instance type with an offering per account and region. Each
// offering has its own price and its own stock.
func (c *CloudProvider) instanceTypesFor(ctx context.Context, nodeClass *v1alpha1.ExternalNodeClass) ([]*cloudprovider.InstanceType, error) {
	places, _ := c.placesFor(ctx, nodeClass)
	reserved := nodeClass.Spec.ReservedResources()
	shapes := map[string]*shape{}
	var failures []error
	for _, pl := range places {
		flavors, err := pl.provider.Flavors(ctx, pl.Region, nodeClass.Spec.GPU)
		if err != nil {
			// The other places can still rent.
			failures = append(failures, fmt.Errorf("account %s, region %s: %w", pl.account, pl.Region, err))
			continue
		}
		for _, f := range flavors {
			s, seen := shapes[f.Name]
			if !seen {
				s = &shape{flavor: f}
				shapes[f.Name] = s
			} else if s.flavor.CPU != f.CPU || s.flavor.MemoryBytes != f.MemoryBytes || s.flavor.GPUs != f.GPUs {
				// One name, two machines: Karpenter could only plan with one
				// of them, and would be wrong about the other.
				log.FromContext(ctx).V(1).Info("a flavor name means a different machine here; not offering it from this place",
					"flavor", f.Name, "account", pl.account, "region", pl.Region)
				continue
			}
			s.offerings = append(s.offerings, &cloudprovider.Offering{
				Requirements: scheduling.NewRequirements(
					// The region is the zone: neither provider has anything
					// finer here, and the standard label lets a pod or
					// NodePool choose a region the usual way.
					scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, pl.Region),
					scheduling.NewRequirement(v1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, v1.CapacityTypeOnDemand),
					scheduling.NewRequirement(ProviderLabel, corev1.NodeSelectorOpIn, pl.provider.Type()),
					scheduling.NewRequirement(AccountLabel, corev1.NodeSelectorOpIn, pl.account),
				),
				Price:     f.HourlyPrice,
				Available: !c.soldOut.has(pl.account, pl.Region, f.Name),
			})
			s.regions = append(s.regions, pl.Region)
			s.types = append(s.types, pl.provider.Type())
			s.accounts = append(s.accounts, pl.account)
		}
	}
	if len(shapes) == 0 && len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	for _, err := range failures {
		log.FromContext(ctx).Error(err, "reading flavors; renting from the other places only")
	}

	// Map order would reshuffle equal prices between calls.
	names := make([]string, 0, len(shapes))
	for name := range shapes {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]*cloudprovider.InstanceType, 0, len(names))
	for _, name := range names {
		out = append(out, instanceType(shapes[name], reserved))
	}
	return out, nil
}

func instanceType(s *shape, reserved corev1.ResourceList) *cloudprovider.InstanceType {
	f := s.flavor
	capacity := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(int64(f.CPU), resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(f.MemoryBytes, resource.DecimalSI),
		corev1.ResourcePods:   *resource.NewQuantity(maxPodsPerMachine, resource.DecimalSI),
	}
	if f.GPUs > 0 {
		capacity[gpuResource] = *resource.NewQuantity(int64(f.GPUs), resource.DecimalSI)
	}
	return &cloudprovider.InstanceType{
		Name: f.Name,
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, f.Name),
			scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, "amd64"),
			scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, string(corev1.Linux)),
			scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, s.regions...),
			scheduling.NewRequirement(v1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, v1.CapacityTypeOnDemand),
			scheduling.NewRequirement(ProviderLabel, corev1.NodeSelectorOpIn, s.types...),
			scheduling.NewRequirement(AccountLabel, corev1.NodeSelectorOpIn, s.accounts...),
		),
		Offerings: s.offerings,
		Capacity:  capacity,
		Overhead:  &cloudprovider.InstanceTypeOverhead{KubeReserved: reserved},
	}
}
