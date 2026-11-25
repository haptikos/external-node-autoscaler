package cloudprovider

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/accounts"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/ovh"
	ovhfake "github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/ovh/fake"
)

type many struct {
	a, b     *ovhfake.API
	provider *CloudProvider
}

// setupMany is one NodeClass renting from two accounts of the same provider,
// one of them in two regions.
func setupMany(t *testing.T) *many {
	t.Helper()
	source := accounts.Static{}
	apis := map[string]*ovhfake.API{}
	for _, name := range []string{"ovh-a", "ovh-b"} {
		api := ovhfake.New()
		t.Cleanup(api.Close)
		p, err := ovh.New(ovh.Config{Endpoint: api.URL, ApplicationKey: "ak", ApplicationSecret: "as", ConsumerKey: "ck", Project: ovhfake.Project, ClusterName: "hub"})
		if err != nil {
			t.Fatal(err)
		}
		source[name], apis[name] = p, api
	}
	spec := v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{
		{Account: "ovh-a", Region: "GRA11"}, {Account: "ovh-a", Region: "SBG5"}, {Account: "ovh-b", Region: "GRA11"},
	}}
	kube := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(nodeClass("wide", true, spec)).Build()
	provider := New(kube, kube, source, nil, Config{Namespace: "karpenter-external", LiqoVersion: "v1.2.0", StockLimit: stockLimit})
	return &many{a: apis["ovh-a"], b: apis["ovh-b"], provider: provider}
}

func requiring(nc *v1.NodeClaim, key, value string) *v1.NodeClaim {
	nc.Spec.Requirements = append(nc.Spec.Requirements, v1.NodeSelectorRequirementWithMinValues{
		Key: key, Operator: corev1.NodeSelectorOpIn, Values: []string{value},
	})
	return nc
}

// Karpenter keys instance types by name, so a flavor sold in three places
// has to be one type with three offerings, not three types or one place.
func TestAFlavorSoldInSeveralPlacesIsOneTypeWithAnOfferingEach(t *testing.T) {
	e := setupMany(t)
	pool := &v1.NodePool{}
	pool.Spec.Template.Spec.NodeClassRef = &v1.NodeClassReference{Name: "wide"}
	its, err := e.provider.GetInstanceTypes(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, it := range its {
		if it.Name != ovhCPU {
			continue
		}
		found++
		got := map[string]bool{}
		for _, o := range it.Offerings {
			got[o.Requirements.Get(AccountLabel).Any()+"/"+o.Zone()] = true
		}
		if len(got) != 3 || !got["ovh-a/GRA11"] || !got["ovh-a/SBG5"] || !got["ovh-b/GRA11"] {
			t.Errorf("offerings = %v", got)
		}
	}
	if found != 1 {
		t.Errorf("%s is offered as %d instance types", ovhCPU, found)
	}
}

func TestNoStockInOneAccountFallsThroughToTheOther(t *testing.T) {
	e := setupMany(t)
	// Refused by flavor, so in both of ovh-a's regions.
	e.a.Refuse[ovhCPU] = ovhfake.Refusal{Status: http.StatusConflict, Message: "Not enough resources available"}
	got, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "wide", ovhCPU))
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.ProviderID != "byon://ovh-b/ovh-1" || got.Labels[AccountLabel] != "ovh-b" || got.Labels[ProviderLabel] != "ovh" {
		t.Errorf("rented as %s with labels %v", got.Status.ProviderID, got.Labels)
	}
}

func TestAPodCanPinTheRegionOrTheAccount(t *testing.T) {
	e := setupMany(t)
	got, err := e.provider.Create(ctx, requiring(claim("cpu-dryrun-abc12", "wide", ovhCPU), corev1.LabelTopologyZone, "SBG5"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels[corev1.LabelTopologyZone] != "SBG5" || e.a.Posts()[0]["region"] != "SBG5" {
		t.Errorf("zone label %q, rented in %v", got.Labels[corev1.LabelTopologyZone], e.a.Posts()[0]["region"])
	}
	got, err = e.provider.Create(ctx, requiring(claim("cpu-dryrun-def34", "wide", ovhCPU), AccountLabel, "ovh-b"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels[AccountLabel] != "ovh-b" || len(e.b.Posts()) != 1 {
		t.Errorf("account label %q, ovh-b posts = %d", got.Labels[AccountLabel], len(e.b.Posts()))
	}
}

// Both stand-ins number their instances from 1, as two real accounts may
// well reuse an id. Only the account in the provider id tells them apart.
func TestAMachineIsReleasedInTheAccountItWasRentedFrom(t *testing.T) {
	e := setupMany(t)
	inA, err := e.provider.Create(ctx, requiring(claim("cpu-dryrun-abc12", "wide", ovhCPU), AccountLabel, "ovh-a"))
	if err != nil {
		t.Fatal(err)
	}
	inB, err := e.provider.Create(ctx, requiring(claim("cpu-dryrun-def34", "wide", ovhCPU), AccountLabel, "ovh-b"))
	if err != nil {
		t.Fatal(err)
	}
	if inA.Status.ProviderID != "byon://ovh-a/ovh-1" || inB.Status.ProviderID != "byon://ovh-b/ovh-1" {
		t.Fatalf("ids = %s, %s", inA.Status.ProviderID, inB.Status.ProviderID)
	}
	listed, err := e.provider.List(ctx)
	if err != nil || len(listed) != 2 {
		t.Fatalf("list = %d machines, err = %v", len(listed), err)
	}
	inB.Name = "cpu-dryrun-def34"
	if err := e.provider.Delete(ctx, inB); err != nil {
		t.Fatal(err)
	}
	if len(e.a.Live()) != 1 || len(e.b.Live()) != 0 {
		t.Errorf("left: ovh-a %d, ovh-b %d; want the machine in ovh-a untouched", len(e.a.Live()), len(e.b.Live()))
	}
}

// Karpenter deletes NodeClaims missing from List, so an account that cannot
// be asked must fail the whole listing when machines are rented from it, and
// only then: one that was never used must not stop the others being listed.
func TestAnUnusableAccountFailsListOnlyIfMachinesAreRentedFromIt(t *testing.T) {
	e := setupMany(t)
	rentedInB, err := e.provider.Create(ctx, requiring(claim("cpu-dryrun-abc12", "wide", ovhCPU), AccountLabel, "ovh-b"))
	if err != nil {
		t.Fatal(err)
	}
	usable := e.provider.accounts
	e.provider.accounts = partly{Source: usable, broken: "ovh-a"}
	listed, err := e.provider.List(ctx)
	if err != nil || len(listed) != 1 {
		t.Fatalf("ovh-a unusable and unused: %d machines, err = %v", len(listed), err)
	}

	recorded := claim("cpu-dryrun-abc12", "wide", ovhCPU)
	recorded.Status.ProviderID = rentedInB.Status.ProviderID
	if err := e.provider.kubeClient.Create(ctx, recorded); err != nil {
		t.Fatal(err)
	}
	e.provider.accounts = partly{Source: usable, broken: "ovh-b"}
	if _, err := e.provider.List(ctx); err == nil {
		t.Error("listed without the account a nodeclaim's machine is rented from")
	}
}

// partly is a Source with one account that cannot be used.
type partly struct {
	accounts.Source
	broken string
}

func (p partly) Get(ctx context.Context, name string) (providers.Provider, error) {
	if name == p.broken {
		return nil, errors.New("there is no Secret for it")
	}
	return p.Source.Get(ctx, name)
}

// recorded keeps what was published.
type recorded struct{ events []events.Event }

func (r *recorded) Publish(evts ...events.Event) { r.events = append(r.events, evts...) }

// Karpenter drops a pool with nothing in stock before scheduling, and the
// pending pod's event then blames another pool's taint. The NodePool has to
// be told what it is actually waiting for.
func TestAPoolWaitingForAMachineTypeIsToldWhich(t *testing.T) {
	e := setupMany(t)
	told := &recorded{}
	e.provider.cfg.Events = told
	pool := &v1.NodePool{}
	pool.Name = "gpu"
	pool.Spec.Template.Spec.NodeClassRef = &v1.NodeClassReference{Name: "wide"}
	pool.Spec.Template.Labels = map[string]string{"byon/pool": "gpu"}
	pool.Spec.Template.Spec.Taints = []corev1.Taint{{Key: "byon/pool", Value: "gpu", Effect: corev1.TaintEffectNoSchedule}}
	pending := func(name, wantsPool, node string) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "inference", UID: types.UID(name)}}
		p.Spec.NodeSelector = map[string]string{"byon/pool": wantsPool}
		p.Spec.Tolerations = []corev1.Toleration{{Key: "byon/pool", Operator: corev1.TolerationOpExists}}
		p.Spec.NodeName = node
		p.Status.Phase = corev1.PodPending
		return p
	}
	for _, p := range []*corev1.Pod{pending("wants-gpu", "gpu", ""), pending("wants-cpu", "cpu-dryrun", ""), pending("placed", "gpu", "some-node")} {
		if err := e.provider.kubeClient.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	// b3-16 is the stand-in's flavor that OVH marks unavailable. That stops
	// nobody asking for it; being told "no stock" does, for a while.
	noStock := ovhfake.Refusal{Status: http.StatusBadRequest, Message: "flavor b3-16 is out of stock on region GRA11"}
	e.a.Refuse["b3-16"], e.b.Refuse["b3-16"] = noStock, noStock
	if _, err := e.provider.Create(ctx, claim("gpu-abc12", "wide", "b3-16")); !cloudprovider.IsInsufficientCapacityError(err) {
		t.Fatalf("err = %v, want InsufficientCapacityError", err)
	}
	if len(e.a.Posts())+len(e.b.Posts()) != 2 {
		t.Fatalf("posts = %v and %v, want it asked for in both accounts", e.a.Posts(), e.b.Posts())
	}
	pool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{{
		Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"b3-16"},
	}}
	its, err := e.provider.GetInstanceTypes(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	listed := false
	for _, it := range its {
		if it.Name == "b3-16" {
			listed = true
			if len(it.Offerings.Available()) != 0 {
				t.Error("an unavailable flavor has an available offering")
			}
		}
	}
	if !listed {
		t.Fatal("b3-16 is not listed at all; a machine running on it would look as if its type had gone")
	}
	// One for the pool, one for the pod that is waiting for it, and none for
	// the pod that asked for another pool or the one that is already running.
	if len(told.events) != 2 {
		t.Fatalf("events = %+v", told.events)
	}
	onPod := told.events[1]
	if pod, ok := onPod.InvolvedObject.(*corev1.Pod); !ok || pod.Name != "wants-gpu" ||
		onPod.Message != "Waiting for NodePool gpu, where nothing can be rented now: b3-16 (out of stock)." {
		t.Errorf("pod event = %+v", onPod)
	}
	got := told.events[0]
	if want := "Nothing in this pool can be rented now, so its pods stay Pending: b3-16 (out of stock)."; got.Message != want {
		t.Errorf("message = %q, want %q", got.Message, want)
	}
	if got.InvolvedObject != pool || got.Reason != "MachineTypeUnavailable" {
		t.Errorf("event = %+v", got)
	}

	// A pool that can rent everything it names is told nothing, and neither
	// is one that names no machine types.
	told.events = nil
	pool.Spec.Template.Spec.Requirements[0].Values = []string{ovhCPU}
	if _, err := e.provider.GetInstanceTypes(ctx, pool); err != nil || len(told.events) != 0 {
		t.Errorf("a rentable pool: events = %+v, err = %v", told.events, err)
	}
	pool.Spec.Template.Spec.Requirements = nil
	if _, err := e.provider.GetInstanceTypes(ctx, pool); err != nil || len(told.events) != 0 {
		t.Errorf("a pool naming no types: events = %+v, err = %v", told.events, err)
	}

	// Refused for another reason reads differently from "no stock".
	e.a.Refuse[ovhCPU] = ovhfake.Refusal{Status: http.StatusBadRequest, Message: "this flavor needs a support request"}
	e.b.Refuse[ovhCPU] = e.a.Refuse[ovhCPU]
	_, _ = e.provider.Create(ctx, claim("cpu-dryrun-abc12", "wide", ovhCPU))
	pool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{{
		Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{ovhCPU},
	}}
	if _, err := e.provider.GetInstanceTypes(ctx, pool); err != nil || len(told.events) == 0 || !strings.Contains(told.events[0].Message, ovhCPU+" (refused recently)") {
		t.Errorf("after refusals everywhere: events = %+v, err = %v", told.events, err)
	}
}

// Ten types out of stock must not be ten events or a hundred lines.
func TestManyUnrentableTypesAreOneShortLine(t *testing.T) {
	reasons := map[string]string{}
	for _, name := range []string{"a10-45", "a10-90", "a10-180", "l4-90", "l4-180", "t2-45", "t2-90", "h100-380", "l40s-90", "d2-4"} {
		reasons[name] = "out of stock"
	}
	reasons["d2-4"] = "refused recently"
	want := "a10-180 (out of stock), a10-45 (out of stock), a10-90 (out of stock), d2-4 (refused recently), h100-380 (out of stock) and 5 more"
	if got := summarize(reasons); got != want {
		t.Errorf("summary = %q", got)
	}
	if got := summarize(nil); got != "" {
		t.Errorf("nothing to report: %q", got)
	}
}
