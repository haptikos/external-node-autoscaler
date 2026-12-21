package cloudprovider

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	"sigs.k8s.io/karpenter/pkg/operator/options"

	vultrfake "github.com/haptikos/external-node-autoscaler/src/pkg/providers/vultr/fake"
)

// fakePeering records what teardown asked of the hub, in order.
type fakePeering struct {
	mu        sync.Mutex
	peered    bool
	reachable bool
	unpeerErr error
	sweepErr  error
	// dirtyFor is how many more times Clean answers "not yet".
	dirtyFor int
	// release lets a test hold the unpeer open, as a real one is for minutes.
	release chan struct{}
	calls   []string
}

func (f *fakePeering) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakePeering) log() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, " ")
}

func (f *fakePeering) Peered(context.Context, string) (bool, error) { return f.peered, nil }
func (f *fakePeering) Reachable(context.Context, []byte) bool       { return f.reachable }

func (f *fakePeering) Unpeer(ctx context.Context, _ []byte) error {
	// The caller's context ends when Delete returns; an unpeer tied to it
	// would be killed seconds into a handshake that takes minutes.
	if ctx.Err() != nil {
		f.record("unpeer-cancelled")
	}
	if f.release != nil {
		<-f.release
	}
	f.record("unpeer")
	return f.unpeerErr
}

func (f *fakePeering) Sweep(_ context.Context, machine string) error {
	f.record("sweep:" + machine)
	return f.sweepErr
}

func (f *fakePeering) Clean(context.Context, string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dirtyFor > 0 {
		f.dirtyFor--
		return false, nil
	}
	return true, nil
}

// rented is an env with one machine rented, running and reachable, and a
// peering that teardown can be asked about.
func rented(t *testing.T) (*env, *fakePeering, *v1.NodeClaim) {
	t.Helper()
	e := setup(t)
	peering := &fakePeering{peered: true, reachable: true}
	e.provider.peering = peering
	nc := claim("cpu-dryrun-abc12", "cpu", cpu2)
	got, err := e.provider.Create(ctx, nc)
	if err != nil {
		t.Fatal(err)
	}
	nc.Status.ProviderID = got.Status.ProviderID
	// The fake rents machines with no address, as Vultr does at first.
	e.api.SetIP("inst-1", "203.0.113.7")
	return e, peering, nc
}

// deleteUntilGone calls Delete the way Karpenter does: again and again until
// it hears NodeClaimNotFound.
func deleteUntilGone(t *testing.T, e *env, nc *v1.NodeClaim) {
	t.Helper()
	for i := 0; i < 200; i++ {
		err := e.provider.Delete(ctx, nc)
		if cloudprovider.IsNodeClaimNotFoundError(err) {
			return
		}
		if err != nil {
			t.Fatalf("delete: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the machine was never reported gone")
}

// ------------------------------------------------------------------ delete --

// Unpeer needs the machine alive. The sweep strips finalizers that would
// otherwise wait forever for it. Only then may the machine go.
func TestDeleteUnpeersThenSweepsThenReleases(t *testing.T) {
	e, peering, nc := rented(t)
	deleteUntilGone(t, e, nc)

	log := peering.log()
	if !strings.HasPrefix(log, "unpeer sweep:cpu-dryrun-abc12") {
		t.Errorf("order = %q, want unpeer, then sweep", log)
	}
	if strings.Contains(log, "unpeer-cancelled") {
		t.Error("the unpeer ran on a context that was already cancelled")
	}
	if deletes := e.api.Deletes(); len(deletes) == 0 || deletes[0] != "inst-1" {
		t.Errorf("deletes = %v", deletes)
	}
}

// Karpenter calls Delete from a worker it needs back. An unpeer takes
// minutes.
func TestDeleteDoesNotWaitForTheUnpeerAndDoesNotReleaseDuringIt(t *testing.T) {
	e, peering, nc := rented(t)
	peering.release = make(chan struct{})

	for i := 0; i < 3; i++ {
		done := make(chan error, 1)
		go func() { done <- e.provider.Delete(ctx, nc) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("call %d: %v", i, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Delete blocked on the unpeer")
		}
	}
	// Releasing the machine mid-unpeer leaves the hub holding finalizers
	// that can no longer clear.
	if len(e.api.Deletes()) != 0 {
		t.Fatal("the machine was released while it was still being unpeered")
	}
	if log := peering.log(); log != "" {
		t.Errorf("calls during the unpeer = %q, want none finished and no second unpeer", log)
	}

	close(peering.release)
	deleteUntilGone(t, e, nc)
	if strings.Count(peering.log(), "unpeer") != 1 {
		t.Errorf("unpeered %d times", strings.Count(peering.log(), "unpeer"))
	}
}

func TestAFailedUnpeerStillSweepsAndReleases(t *testing.T) {
	e, peering, nc := rented(t)
	peering.unpeerErr = errors.New("exit 1: timed out")
	deleteUntilGone(t, e, nc)
	if !strings.Contains(peering.log(), "sweep:cpu-dryrun-abc12") || len(e.api.Deletes()) == 0 {
		t.Errorf("calls = %q, deletes = %v", peering.log(), e.api.Deletes())
	}
}

// `liqoctl unpeer` against one of these burns its whole timeout finding out
// there was nothing to undo, or nobody to talk to.
func TestNoGracefulUnpeerWhenThereIsNothingToUndoOrNobodyToTalkTo(t *testing.T) {
	for label, arrange := range map[string]func(*env, *fakePeering){
		"never peered":    func(_ *env, p *fakePeering) { p.peered = false },
		"machine is dead": func(_ *env, p *fakePeering) { p.reachable = false },
		"no address":      func(e *env, _ *fakePeering) { e.api.SetIP("inst-1", "0.0.0.0") },
		"credentials missing": func(e *env, _ *fakePeering) {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "external-node-autoscaler", Name: SecretName("cpu-dryrun-abc12")}}
			_ = e.kube.Delete(ctx, secret)
		},
	} {
		e, peering, nc := rented(t)
		arrange(e, peering)
		deleteUntilGone(t, e, nc)
		log := peering.log()
		if strings.Contains(log, "unpeer") {
			t.Errorf("%s: attempted a graceful unpeer (%q)", label, log)
		}
		// The hub is cleaned all the same: a half-built peering leaves
		// objects behind too.
		if !strings.HasPrefix(log, "sweep:cpu-dryrun-abc12") || len(e.api.Deletes()) == 0 {
			t.Errorf("%s: calls = %q, deletes = %v", label, log, e.api.Deletes())
		}
	}
}

// A sweep that failed must not be followed by releasing the machine: the
// retry would then have nobody to unpeer from. Karpenter calls again.
func TestAFailedSweepKeepsTheMachineUntilItSucceeds(t *testing.T) {
	e, peering, nc := rented(t)
	peering.peered = false
	peering.sweepErr = errors.New("the API server is unavailable")
	if err := e.provider.Delete(ctx, nc); err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("err = %v, want the sweep's error", err)
	}
	if len(e.api.Deletes()) != 0 {
		t.Fatal("the machine was released after a failed sweep")
	}
	peering.sweepErr = nil
	deleteUntilGone(t, e, nc)
}

// The machine vanished by some other path: deleted by hand, reclaimed by the
// provider. The hub still holds its peering, and this is Karpenter's last
// call for it.
func TestAMachineThatIsAlreadyGoneStillGetsItsHubCleaned(t *testing.T) {
	e, peering, nc := rented(t)
	e.api.Remove("inst-1")
	if err := e.provider.Delete(ctx, nc); !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("err = %v, want NodeClaimNotFoundError", err)
	}
	if peering.log() != "sweep:cpu-dryrun-abc12" {
		t.Errorf("calls = %q", peering.log())
	}
}

// Seen on the first live run: one sweep was not enough. Liqo re-created the
// ForeignCluster and the namespace hung in Terminating, and because "gone"
// had already been reported the NodeClaim was dropped and nothing swept
// again. "Gone" now waits for a clean hub.
func TestAGoneMachineIsNotReportedGoneUntilTheHubIsClean(t *testing.T) {
	e, peering, nc := rented(t)
	e.api.Remove("inst-1")
	peering.dirtyFor = 2
	for i := 0; i < 2; i++ {
		// Waiting is nil, not an error: Karpenter calls again in 5s without
		// logging a "Reconciler error" for what is a normal few seconds.
		if err := e.provider.Delete(ctx, nc); err != nil {
			t.Fatalf("call %d: err = %v, want nil while the hub is cleaned", i, err)
		}
	}
	if err := e.provider.Delete(ctx, nc); !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("err = %v, want NodeClaimNotFoundError once clean", err)
	}
	if got := strings.Count(peering.log(), "sweep:"); got != 3 {
		t.Errorf("%d sweeps, want one per call", got)
	}
}

// A cleanup that never finishes must not stay quiet: past
// HubCleanupErrorAfter it is an error again, naming how long and where to
// look. Once clean, it ends.
func TestAStuckHubCleanupBecomesAnErrorAfterAWhile(t *testing.T) {
	e, peering, nc := rented(t)
	now := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	e.provider.now = func() time.Time { return now }
	e.api.Remove("inst-1")
	peering.dirtyFor = 1000
	// Not the default, so the setting is what decides.
	e.provider.cfg.HubCleanupErrorAfter = 5 * time.Minute

	if err := e.provider.Delete(ctx, nc); err != nil {
		t.Fatalf("first wait: err = %v, want nil", err)
	}
	now = now.Add(5*time.Minute - time.Second)
	if err := e.provider.Delete(ctx, nc); err != nil {
		t.Fatalf("just inside patience: err = %v, want nil", err)
	}
	now = now.Add(2 * time.Second)
	err := e.provider.Delete(ctx, nc)
	if err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("past patience: err = %v, want an error", err)
	}
	for _, want := range []string{nc.Name, "5m1s", "foreignclusters"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not mention %q", err, want)
		}
	}

	peering.dirtyFor = 0
	if err := e.provider.Delete(ctx, nc); !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("once clean: err = %v, want NodeClaimNotFoundError", err)
	}
	// The clock is per teardown: nothing is left behind for a reused name.
	if got := e.provider.sweepingFor(nc.Name); got != 0 {
		t.Errorf("a new teardown of the same name starts at %v, want 0", got)
	}
}

func TestHubCleanupErrorAfterZeroReportsAtOnce(t *testing.T) {
	e, peering, nc := rented(t)
	e.api.Remove("inst-1")
	peering.dirtyFor = 1
	e.provider.cfg.HubCleanupErrorAfter = 0
	if err := e.provider.Delete(ctx, nc); err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Errorf("err = %v, want an error on the first wait", err)
	}
}

// ------------------------------------------------------------------ leaked --

func TestReapLeakedReleasesOnlyOldMachinesNothingAccountsFor(t *testing.T) {
	e := setup(t)
	peering := &fakePeering{}
	e.provider.peering = peering
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	e.provider.now = func() time.Time { return now }
	old, fresh := now.Add(-time.Hour).Format(time.RFC3339), now.Add(-time.Minute).Format(time.RFC3339)
	ours := []string{"byon-cluster-hub"}

	e.api.Instances = []vultrfake.Instance{
		{"id": "leaked", "label": "cpu-dryrun-leak1", "tags": ours, "date_created": old},
		// Karpenter records the provider id a moment after renting.
		{"id": "just-rented", "label": "cpu-dryrun-new01", "tags": ours, "date_created": fresh},
		{"id": "tracked-by-id", "label": "renamed", "tags": ours, "date_created": old},
		// Create is still in flight: the NodeClaim has no provider id yet.
		{"id": "tracked-by-name", "label": "cpu-dryrun-boot1", "tags": ours, "date_created": old},
		// Not ours to judge, however old.
		{"id": "other-cluster", "label": "cpu-dryrun-zzzzz", "tags": []string{"byon-cluster-staging"}, "date_created": old},
		{"id": "by-hand", "label": "someones-vm", "date_created": old},
	}
	byID := claim("cpu-dryrun-abc12", "cpu", cpu2)
	byID.Status.ProviderID = "byon://vultr/tracked-by-id"
	for _, nc := range []*v1.NodeClaim{byID, claim("cpu-dryrun-boot1", "cpu", cpu2)} {
		if err := e.kube.Create(ctx, nc); err != nil {
			t.Fatal(err)
		}
	}

	if err := e.provider.ReapLeaked(ctx); err != nil {
		t.Fatal(err)
	}
	if deletes := e.api.Deletes(); len(deletes) != 1 || deletes[0] != "leaked" {
		t.Errorf("released %v, want only the leaked machine", deletes)
	}
	// It may have been peered before it lost its NodeClaim.
	if peering.log() != "sweep:cpu-dryrun-leak1" {
		t.Errorf("calls = %q", peering.log())
	}
}

// A provider that could not be listed is not a provider with no machines,
// and nothing may be concluded from what was not seen.
func TestReapLeakedDoesNothingWhenTheProviderCannotBeListed(t *testing.T) {
	e := setup(t)
	e.api.Close()
	if err := e.provider.ReapLeaked(ctx); err == nil {
		t.Error("no error when the provider is unreachable")
	}
}

// main panics at startup on a policy set Karpenter rejects.
func TestRepairPoliciesAreOnesKarpenterAccepts(t *testing.T) {
	e := setup(t)
	// The policies are only compiled with the NodeRepair gate on, which is
	// exactly when a bad set would stop the controller from starting.
	opts := &options.Options{}
	opts.FeatureGates.NodeRepair = true
	matcher, err := health.NewRepairPolicyMatcher(options.ToContext(ctx, opts), e.provider)
	if err != nil || matcher == nil {
		t.Fatalf("Karpenter rejects the repair policies: matcher=%v err=%v", matcher, err)
	}
	for _, policy := range e.provider.RepairPolicies() {
		// The hub evicts pods from a NotReady node after 5 minutes. A
		// shorter wait here would replace machines that only blinked.
		if policy.TolerationDuration <= 5*time.Minute {
			t.Errorf("%s=%s is replaced after %s", policy.ConditionType, policy.ConditionStatus, policy.TolerationDuration)
		}
		// Unset would inherit the pool's, which is usually none: a pod that
		// refuses eviction would then hold a dead machine forever.
		if policy.TerminationGracePeriod == nil || *policy.TerminationGracePeriod != 0 {
			t.Errorf("%s=%s waits for a drain: %v", policy.ConditionType, policy.ConditionStatus, policy.TerminationGracePeriod)
		}
	}
}
