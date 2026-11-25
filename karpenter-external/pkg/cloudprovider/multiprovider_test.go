package cloudprovider

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/accounts"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/ovh"
	ovhfake "github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/ovh/fake"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/vultr"
	vultrfake "github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/vultr/fake"
)

const ovhCPU = "d2-4"

type both struct {
	vultr    *vultrfake.API
	ovh      *ovhfake.API
	provider *CloudProvider
}

// setupBoth is one NodeClass renting from an account at each provider, which is what lets
// a single NodePool choose between them.
func setupBoth(t *testing.T) *both {
	t.Helper()
	vultrAPI, ovhAPI := vultrfake.New(), ovhfake.New()
	t.Cleanup(vultrAPI.Close)
	t.Cleanup(ovhAPI.Close)
	ovhProvider, err := ovh.New(ovh.Config{Endpoint: ovhAPI.URL, ApplicationKey: "ak", ApplicationSecret: "as", ConsumerKey: "ck", Project: ovhfake.Project, ClusterName: "hub"})
	if err != nil {
		t.Fatal(err)
	}
	spec := v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "ewr"}, {Account: "ovh", Region: "GRA11"}}}
	kube := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(nodeClass("mixed", true, spec)).Build()
	provider := New(kube, kube, accounts.Static{"vultr": vultr.NewRenter(vultr.New(vultrAPI.URL, "test-token", "hub")), "ovh": ovhProvider}, nil,
		Config{Namespace: "karpenter-external", LiqoVersion: "v1.2.0", StockLimit: stockLimit})
	return &both{vultr: vultrAPI, ovh: ovhAPI, provider: provider}
}

func TestOneNodeClassOffersBothProvidersFlavors(t *testing.T) {
	e := setupBoth(t)
	nc := &v1alpha1.ExternalNodeClass{}
	nc.Name = "mixed"
	pool := &v1.NodePool{}
	pool.Spec.Template.Spec.NodeClassRef = &v1.NodeClassReference{Name: "mixed"}
	its, err := e.provider.GetInstanceTypes(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	where := map[string]string{}
	for _, it := range its {
		where[it.Name] = it.Requirements.Get(ProviderLabel).Any() + "/" + it.Requirements.Get(corev1.LabelTopologyZone).Any()
	}
	if where[cpu2] != "vultr/ewr" || where[ovhCPU] != "ovh/GRA11" {
		t.Errorf("%s at %q, %s at %q", cpu2, where[cpu2], ovhCPU, where[ovhCPU])
	}
}

// Cheapest wins across providers. In the stand-in catalogs, as in the real
// ones when this was written, OVH's d2-4 undercuts Vultr's 2 CPU plan.
func TestTheCheapestFlavorWinsWhicheverProviderSellsIt(t *testing.T) {
	e := setupBoth(t)
	got, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "mixed", cpu2, ovhCPU))
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels[ProviderLabel] != "ovh" || len(e.vultr.Posts()) != 0 {
		t.Errorf("rented at %q, vultr posts = %d; want the cheaper ovh flavor", got.Labels[ProviderLabel], len(e.vultr.Posts()))
	}
}

// The exit check of Step 5, in the direction the prices give it: the cheaper
// provider is sold out and the pool falls through to the other.
func TestASoldOutProviderFallsThroughToTheOther(t *testing.T) {
	e := setupBoth(t)
	e.ovh.Refuse[ovhCPU] = ovhfake.Refusal{Status: http.StatusConflict, Message: "Not enough resources available"}
	got, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "mixed", cpu2, ovhCPU))
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels[ProviderLabel] != "vultr" || got.Labels[corev1.LabelInstanceTypeStable] != cpu2 {
		t.Errorf("nodeclaim = %s %v", got.Status.ProviderID, got.Labels)
	}
	// Remembered: the next attempt does not ask OVH for it again.
	if _, err := e.provider.Create(ctx, claim("cpu-dryrun-def34", "mixed", cpu2, ovhCPU)); err != nil {
		t.Fatal(err)
	}
	if n := len(e.ovh.Posts()); n != 1 {
		t.Errorf("%d creates at ovh, want the sold-out flavor asked for once", n)
	}
}

func TestAMachineAtOVHIsDescribedLikeAnyOther(t *testing.T) {
	e := setupBoth(t)
	got, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "mixed", ovhCPU))
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.ProviderID != "byon://ovh/ovh-1" || got.Labels[ProviderLabel] != "ovh" ||
		got.Labels[corev1.LabelInstanceTypeStable] != ovhCPU || got.Labels[corev1.LabelTopologyZone] != "GRA11" {
		t.Errorf("nodeclaim = %s %v", got.Status.ProviderID, got.Labels)
	}
	// 2 CPU - 700m: the reserve is the hub's policy, the same at either.
	if cpu := got.Status.Allocatable[corev1.ResourceCPU]; cpu.MilliValue() != 1300 {
		t.Errorf("allocatable cpu = %s", cpu.String())
	}
	// The machine is told which provider it is on, and gets its document raw.
	userData, _ := e.ovh.Posts()[0]["userData"].(string)
	if !strings.HasPrefix(userData, "#cloud-config") || !strings.Contains(userData, "byon/hoster=ovh") {
		t.Errorf("userData does not look like the bootstrap for ovh: %.80q", userData)
	}
}

// OVH accepts a create and then fails to build it. That must not wait out
// the registration deadline, and the next attempt must not pick the same
// flavor.
func TestAMachineTheProviderFailedToBuildIsReportedAndItsFlavorAvoided(t *testing.T) {
	e := setupBoth(t)
	got, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "mixed", ovhCPU))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.provider.Address(ctx, got.Status.ProviderID); err != nil {
		t.Fatalf("a machine still building: %v", err)
	}
	e.ovh.SetStatus("ovh-1", "ERROR")
	_, err = e.provider.Address(ctx, got.Status.ProviderID)
	var failed *MachineFailedError
	if !errors.As(err, &failed) {
		t.Fatalf("err = %v, want a MachineFailedError", err)
	}
	if _, err := e.provider.Create(ctx, claim("cpu-dryrun-def34", "mixed", ovhCPU)); !cloudprovider.IsInsufficientCapacityError(err) {
		t.Errorf("the same flavor again: err = %v, want insufficient capacity", err)
	}
	// It still exists at OVH, so teardown still has something to release.
	got.Name = "cpu-dryrun-abc12"
	if err := e.provider.Delete(ctx, got); err != nil {
		t.Fatal(err)
	}
	if left := e.ovh.Live(); len(left) != 0 {
		t.Errorf("the failed instance was not released: %v", left)
	}
}

// A provider that rejects the credentials is skipped, not blamed on its
// flavors, and the other one still rents.
func TestARejectedKeyAtOneProviderDoesNotStopTheOther(t *testing.T) {
	e := setupBoth(t)
	e.ovh.Refuse[ovhCPU] = ovhfake.Refusal{Status: http.StatusForbidden, Message: "This credential is not valid"}
	e.ovh.Refuse["b3-8"] = e.ovh.Refuse[ovhCPU]
	got, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "mixed", ovhCPU, "b3-8", cpu2))
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels[ProviderLabel] != "vultr" {
		t.Errorf("rented at %q", got.Labels[ProviderLabel])
	}
	if n := len(e.ovh.Posts()); n != 1 {
		t.Errorf("ovh was asked %d times; one refusal of the key is enough", n)
	}
}

func TestNoStockAtEitherProviderIsInsufficientCapacity(t *testing.T) {
	e := setupBoth(t)
	e.vultr.Refuse[cpu2] = noStock
	e.ovh.Refuse[ovhCPU] = ovhfake.Refusal{Status: http.StatusConflict, Message: "Not enough resources available"}
	_, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "mixed", cpu2, ovhCPU))
	if !cloudprovider.IsInsufficientCapacityError(err) {
		t.Fatalf("err = %v, want InsufficientCapacityError", err)
	}
}

// A NodePool, or a pod, can pin the provider like a zone.
func TestARequirementOnTheProviderLabelIsHonoured(t *testing.T) {
	e := setupBoth(t)
	nc := claim("cpu-dryrun-abc12", "mixed", cpu2, ovhCPU)
	nc.Spec.Requirements = append(nc.Spec.Requirements, v1.NodeSelectorRequirementWithMinValues{
		Key: ProviderLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{"ovh"},
	})
	got, err := e.provider.Create(ctx, nc)
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels[ProviderLabel] != "ovh" || len(e.vultr.Posts()) != 0 {
		t.Errorf("rented at %q with %d vultr posts", got.Labels[ProviderLabel], len(e.vultr.Posts()))
	}
}

func TestListDeleteAndLeakedCoverBothProviders(t *testing.T) {
	e := setupBoth(t)
	onVultr, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "mixed", cpu2))
	if err != nil {
		t.Fatal(err)
	}
	onOVH, err := e.provider.Create(ctx, claim("cpu-dryrun-def34", "mixed", ovhCPU))
	if err != nil {
		t.Fatal(err)
	}
	list, err := e.provider.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Status.ProviderID != onOVH.Status.ProviderID || list[1].Status.ProviderID != onVultr.Status.ProviderID {
		t.Errorf("list = %v", list)
	}
	// Each delete goes to the provider named in the providerID.
	for _, nc := range []*v1.NodeClaim{onVultr, onOVH} {
		nc.Name = "x"
		if err := e.provider.Delete(ctx, nc); err != nil {
			t.Fatal(err)
		}
	}
	if len(e.vultr.Live()) != 0 || len(e.ovh.Live()) != 0 {
		t.Errorf("left: vultr %d, ovh %d", len(e.vultr.Live()), len(e.ovh.Live()))
	}
}

func TestANodeClassNamingAnAccountThatDoesNotExistIsNotValid(t *testing.T) {
	e := setupBoth(t)
	delete(e.provider.accounts.(accounts.Static), "ovh")
	nc := &v1alpha1.ExternalNodeClass{Spec: v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "ewr"}, {Account: "ovh", Region: "GRA11"}}}}
	err := e.provider.Validate(ctx, nc)
	if err == nil || !strings.Contains(err.Error(), `no ProviderAccount named "ovh"`) {
		t.Errorf("err = %v", err)
	}
}
