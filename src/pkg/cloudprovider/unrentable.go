package cloudprovider

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

// reportUnrentable says, on the NodePool and in the log, which of the machine
// types a pool asks for cannot be rented right now, and why.
//
// Karpenter does not. A pool whose every type is out of stock is dropped
// before scheduling, so the pending pod's event names some OTHER pool's
// taint, and the log only says the pool's requirements "filtered out all
// instance types". Both read as a mistake in the manifests when the answer is
// simply to wait.
//
// One short line per pool, whatever the number of types: the first few by
// name, the rest as a count. Only for pools that name their machine types:
// one that takes anything is not waiting for any of them in particular.
func (c *CloudProvider) reportUnrentable(ctx context.Context, nodePool *v1.NodePool, instanceTypes []*cloudprovider.InstanceType) {
	reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodePool.Spec.Template.Spec.Requirements...)
	if !reqs.Has(corev1.LabelInstanceTypeStable) {
		return
	}
	// Per machine type, the short reason; where exactly goes to the debug log.
	now := map[string]string{}
	detail := map[string][]string{}
	rentable := 0
	for _, it := range instanceTypes {
		if !reqs.IsCompatible(it.Requirements, scheduling.AllowUndefinedWellKnownLabels) {
			continue
		}
		offerings := it.Offerings.Compatible(reqs)
		if len(offerings) == 0 {
			continue
		}
		if len(offerings.Available()) > 0 {
			rentable++
			continue
		}
		// Unavailable only ever means refused a moment ago. Of several
		// places, a reason other than stock is the one worth reading.
		now[it.Name] = whyNoStock
		for _, o := range offerings {
			account, region := o.Requirements.Get(AccountLabel).Any(), o.Zone()
			if why := c.soldOut.why(account, region, it.Name); why != "" && why != whyNoStock {
				now[it.Name] = why
			}
			detail[it.Name] = append(detail[it.Name], account+"/"+region)
		}
	}
	summary := summarize(now)

	c.mu.Lock()
	before := c.unrentable[nodePool.Name]
	if summary == "" {
		delete(c.unrentable, nodePool.Name)
	} else {
		c.unrentable[nodePool.Name] = summary
	}
	c.mu.Unlock()

	logger := log.FromContext(ctx).WithValues("NodePool", nodePool.Name)
	if summary == "" {
		if before != "" {
			logger.Info("every machine type of the pool can be rented again")
		}
		return
	}
	message := "Cannot be rented now: " + summary + "."
	if rentable == 0 {
		message = "Nothing in this pool can be rented now, so its pods stay Pending: " + summary + "."
	}
	// The log on a change only; this runs every few seconds.
	if before != summary {
		logger.Info(message)
		logger.V(1).Info("where each was tried", "places", detail)
	}
	if c.cfg.Events == nil {
		return
	}
	// One event per pool, however many types it is waiting for.
	c.cfg.Events.Publish(events.Event{
		InvolvedObject: nodePool,
		Type:           corev1.EventTypeWarning,
		Reason:         "MachineTypeUnavailable",
		Message:        message,
		DedupeValues:   []string{nodePool.Name, message},
	})
	if rentable > 0 {
		return
	}
	// And one on every pod that is waiting for this pool, because the pod is
	// where people look, and what Karpenter writes there is about another
	// pool.
	pods, err := c.waitingFor(ctx, nodePool)
	if err != nil {
		logger.V(1).Info("could not list the pods waiting for the pool", "error", err.Error())
		return
	}
	for i := range pods {
		c.cfg.Events.Publish(events.Event{
			InvolvedObject: &pods[i],
			Type:           corev1.EventTypeWarning,
			Reason:         "MachineTypeUnavailable",
			Message:        fmt.Sprintf("Waiting for NodePool %s, where nothing can be rented now: %s.", nodePool.Name, summary),
			DedupeValues:   []string{string(pods[i].UID), nodePool.Name, summary},
		})
	}
}

// waitingFor is the pods with no node that this pool, and its taints, would
// accept. A pod that selects nothing in particular is waiting for every pool.
func (c *CloudProvider) waitingFor(ctx context.Context, nodePool *v1.NodePool) ([]corev1.Pod, error) {
	c.mu.Lock()
	recent := c.now().Sub(c.podsTold[nodePool.Name]) < podsToldEvery
	if !recent {
		c.podsTold[nodePool.Name] = c.now()
	}
	c.mu.Unlock()
	if recent {
		return nil, nil
	}
	all := &corev1.PodList{}
	if err := c.kubeClient.List(ctx, all); err != nil {
		return nil, err
	}
	template := nodePool.Spec.Template
	offers := scheduling.NewNodeSelectorRequirementsWithMinValues(template.Spec.Requirements...)
	offers.Add(scheduling.NewLabelRequirements(template.Labels).Values()...)
	var out []corev1.Pod
	for i := range all.Items {
		pod := &all.Items[i]
		if pod.Spec.NodeName != "" || pod.Status.Phase != corev1.PodPending || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if scheduling.Taints(template.Spec.Taints).ToleratesPod(pod) != nil {
			continue
		}
		if !offers.IsCompatible(scheduling.NewPodRequirements(pod), scheduling.AllowUndefinedWellKnownLabels) {
			continue
		}
		out = append(out, *pod)
	}
	return out, nil
}

// podsToldEvery is how often the pods of one starved pool are looked up. This
// is reached every few seconds, and the event on a pod only has to be recent.
const podsToldEvery = time.Minute

// listed is how many machine types are named before the rest become a count.
const listed = 5

// summarize is "a10-45 (out of stock), d2-4 (refused recently) and 8 more".
func summarize(reasons map[string]string) string {
	names := make([]string, 0, len(reasons))
	for name := range reasons {
		names = append(names, name)
	}
	sort.Strings(names)
	var parts []string
	for i, name := range names {
		if i == listed {
			break
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", name, reasons[name]))
	}
	out := strings.Join(parts, ", ")
	if more := len(names) - listed; more > 0 {
		out += fmt.Sprintf(" and %d more", more)
	}
	return out
}
