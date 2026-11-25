package vultr_test

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/vultr"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/vultr/fake"
)

var ctx = context.Background()

func setup(t *testing.T) (*fake.API, *vultr.Provider) {
	t.Helper()
	api := fake.New()
	t.Cleanup(api.Close)
	return api, vultr.New(api.URL, "test-token", "hub")
}

func flavors(t *testing.T, p *vultr.Provider, region string, gpu bool) map[string]vultr.Flavor {
	t.Helper()
	list, err := p.Flavors(ctx, region, gpu)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]vultr.Flavor{}
	for _, f := range list {
		out[f.Name] = f
	}
	return out
}

func create(t *testing.T, p *vultr.Provider, plan string) (*vultr.Instance, error) {
	t.Helper()
	return p.Create(ctx, vultr.CreateInput{Name: "cpu-dryrun-abc12", Plan: plan, Region: "ewr", OSID: 2284, UserData: "#cloud-config\n"})
}

// ---------------------------------------------------------------- catalog --

// Vultr's ram is MB where another provider's is GB. Read as GB, every shape
// is a thousand times too big and the pool never scales up.
func TestRAMIsMegabytesAndVCPUsAreCores(t *testing.T) {
	_, p := setup(t)
	f := flavors(t, p, "ewr", false)["vc2-2c-4gb"]
	if f.MemoryMB != 4096 || f.CPU != 2 {
		t.Errorf("flavor = %+v, want 4096 MB and 2 CPU", f)
	}
}

func TestHourlyPriceFallsBackToMonthly(t *testing.T) {
	_, p := setup(t)
	all := flavors(t, p, "ewr", true)
	if got := all["vc2-2c-4gb"].HourlyPrice; got != 0.03 {
		t.Errorf("price with hourly_cost = %v, want 0.03", got)
	}
	// No hourly_cost on this one. The exact figure matters less than the
	// order: a GPU box must never look cheaper than a CPU one.
	gpu := all["vcg-l40s-16c-180g-48vram"].HourlyPrice
	if gpu <= all["vc2-4c-8gb"].HourlyPrice || gpu < 1 || gpu > 2 {
		t.Errorf("price from monthly_cost = %v", gpu)
	}
}

func TestAWholeCardCountIsReadFromTheAPI(t *testing.T) {
	_, p := setup(t)
	if got := flavors(t, p, "ewr", true)["vcg-l40s-16c-180g-48vram"].GPUs; got != 1 {
		t.Errorf("GPUs = %d, want 1", got)
	}
}

// Without the NVIDIA stack installed the card is invisible to Kubernetes, so
// advertising it would place GPU pods on a node that can never run them.
func TestAGPUFlavorOffersNoGPUWhenTheNodeClassDoesNotInstallTheDriver(t *testing.T) {
	_, p := setup(t)
	if got := flavors(t, p, "ewr", false)["vcg-l40s-16c-180g-48vram"].GPUs; got != 0 {
		t.Errorf("GPUs = %d, want 0", got)
	}
}

func TestGPUBrandNoneIsNotAGPU(t *testing.T) {
	_, p := setup(t)
	if got := flavors(t, p, "ewr", true)["vc2-2c-4gb"].GPUs; got != 0 {
		t.Errorf("GPUs = %d on a plan whose gpu_brand is \"none\"", got)
	}
}

// A fraction is not rounded to 1: the stock driver cannot drive vGPU, so the
// machine would never finish booting.
func TestAFractionalGPUFlavorIsNotOffered(t *testing.T) {
	_, p := setup(t)
	if _, ok := flavors(t, p, "ewr", true)["vcg-a40-6c-30g-12vram"]; ok {
		t.Error("a fractional vGPU flavor is offered")
	}
}

func TestAnAMDFlavorIsNotOffered(t *testing.T) {
	_, p := setup(t)
	if _, ok := flavors(t, p, "ewr", true)["vcg-mi325x-252c-2872g-1536vram"]; ok {
		t.Error("an AMD GPU flavor is offered; provision.sh installs the NVIDIA stack")
	}
}

// Dedicated metal reports a brand and no count. None is invented: it is
// offered as a machine with no GPU, so no GPU pod lands on a guess.
func TestDedicatedMetalReportsNoCountAndNoneIsInvented(t *testing.T) {
	_, p := setup(t)
	f, ok := flavors(t, p, "lhr", true)["vcg-a40-24c-120g-48vram"]
	if !ok {
		t.Fatal("flavor missing")
	}
	if f.GPUs != 0 || f.CPU != 24 || f.MemoryMB != 122880 {
		t.Errorf("flavor = %+v", f)
	}
}

// The A16 plans come with no count either; the one that is listed by hand is
// offered with it.
func TestAPlanWithNoCountTakesItFromTheTable(t *testing.T) {
	_, p := setup(t)
	f, ok := flavors(t, p, "fra", true)["vcg-a16-6c-60g-16vram"]
	if !ok || f.GPUs != 1 {
		t.Errorf("flavor = %+v, listed %v, want 1 GPU", f, ok)
	}
}

func TestAPlanNotSoldHereIsNotOffered(t *testing.T) {
	_, p := setup(t)
	if _, ok := flavors(t, p, "ewr", false)["vc2-8c-32gb"]; ok {
		t.Error("a plan sold only in lax is offered in ewr")
	}
	if _, ok := flavors(t, p, "lax", false)["vc2-8c-32gb"]; !ok {
		t.Error("the plan is missing in the region that sells it")
	}
}

func TestABlockStorageOnlyPlanIsNotOffered(t *testing.T) {
	_, p := setup(t)
	all := flavors(t, p, "ewr", false)
	if _, ok := all["vx1-g-2c-8g"]; ok {
		t.Error("a plan with no local disk is offered")
	}
	if _, ok := all["vx1-l-2c-8g"]; !ok {
		t.Error("a plan with a local disk alongside block storage is missing")
	}
}

// `type=all` matters: the default response omits whole families, and a GPU
// plan missing from the catalog looks exactly like one out of stock.
func TestTheCatalogAsksForEveryPlanTypeAndIsCached(t *testing.T) {
	api, p := setup(t)
	flavors(t, p, "ewr", false)
	flavors(t, p, "lax", true)
	var planCalls []string
	for _, r := range api.Requests() {
		if strings.HasPrefix(r, "GET /plans") {
			planCalls = append(planCalls, r)
		}
	}
	if len(planCalls) != 1 || !strings.Contains(planCalls[0], "type=all") {
		t.Errorf("plan requests = %v", planCalls)
	}
}

func TestHasRegion(t *testing.T) {
	_, p := setup(t)
	if ok, _ := p.HasRegion(ctx, "ewr"); !ok {
		t.Error("ewr not recognised")
	}
	if ok, _ := p.HasRegion(ctx, "nowhere"); ok {
		t.Error("a region no plan is sold in is recognised")
	}
}

// --------------------------------------------------------------------- os --

func TestTheOSNameIsResolvedBySubstringMatch(t *testing.T) {
	_, p := setup(t)
	if id, err := p.OSID(ctx, "Ubuntu 24.04"); err != nil || id != 2284 {
		t.Errorf("id = %d, err = %v", id, err)
	}
	if id, err := p.OSID(ctx, ""); err != nil || id != 2284 {
		t.Errorf("default: id = %d, err = %v", id, err)
	}
}

func TestNoOSMatchNamesTheImage(t *testing.T) {
	_, p := setup(t)
	_, err := p.OSID(ctx, "Plan 9")
	if err == nil || !strings.Contains(err.Error(), "Plan 9") {
		t.Errorf("err = %v, want one naming the image", err)
	}
}

// ----------------------------------------------------------------- create --

func TestCreateSendsWhatVultrNeeds(t *testing.T) {
	api, p := setup(t)
	inst, err := create(t, p, "vc2-2c-4gb")
	if err != nil {
		t.Fatal(err)
	}
	if inst.ID == "" || inst.Name != "cpu-dryrun-abc12" || inst.Plan != "vc2-2c-4gb" || inst.Region != "ewr" {
		t.Errorf("instance = %+v", inst)
	}
	post := api.Posts()[0]

	// The name is the machine's identity everywhere. Renamed, truncated or
	// lowercased, every teardown path breaks.
	if post["label"] != "cpu-dryrun-abc12" || post["hostname"] != "cpu-dryrun-abc12" {
		t.Errorf("label = %v, hostname = %v", post["label"], post["hostname"])
	}
	// Base64, or cloud-init sees garbage and the machine boots into nothing.
	raw, err := base64.StdEncoding.DecodeString(post["user_data"].(string))
	if err != nil || string(raw) != "#cloud-config\n" {
		t.Errorf("user_data is not the base64 of the document")
	}
	// The API's strings, not booleans: false would be neither value and the
	// account default, which is +20% per instance, would apply.
	if post["backups"] != "disabled" {
		t.Errorf("backups = %v", post["backups"])
	}
	if post["enable_ipv6"] != false {
		t.Errorf("enable_ipv6 = %v", post["enable_ipv6"])
	}
	if tags, _ := post["tags"].([]any); len(tags) != 1 || tags[0] != "byon-cluster-hub" {
		t.Errorf("tags = %v; List finds our machines by this", post["tags"])
	}
}

func TestNoStockIsACapacityError(t *testing.T) {
	api, p := setup(t)
	api.Refuse["vc2-2c-4gb"] = fake.Refusal{Status: http.StatusBadRequest, Message: "Server add failed: plan is not available in the selected region"}
	_, err := create(t, p, "vc2-2c-4gb")
	if !vultr.IsCapacityError(err) {
		t.Errorf("err = %v, want a capacity error", err)
	}
	// Vultr's own text is the diagnosis; it must survive.
	if err == nil || !strings.Contains(err.Error(), "not available in the selected region") {
		t.Errorf("Vultr's message was lost: %v", err)
	}
}

func TestA503IsAShortage(t *testing.T) {
	api, p := setup(t)
	api.Refuse["vc2-2c-4gb"] = fake.Refusal{Status: http.StatusServiceUnavailable, Message: "try again later"}
	if _, err := create(t, p, "vc2-2c-4gb"); !vultr.IsCapacityError(err) {
		t.Errorf("err = %v, want a capacity error", err)
	}
}

// 400 also covers a genuinely bad request, which must not be mistaken for a
// market condition.
func TestARealFaultIsNotMistakenForAShortage(t *testing.T) {
	api, p := setup(t)
	for _, refusal := range []fake.Refusal{
		{Status: http.StatusBadRequest, Message: "Invalid os_id."},
		{Status: http.StatusBadRequest, Message: "Server add failed: One or more block devices are required."},
		{Status: http.StatusUnauthorized, Message: "Invalid API token."},
		{Status: http.StatusForbidden, Message: "Please open a support request for access to this product."},
	} {
		api.Refuse["vc2-2c-4gb"] = refusal
		_, err := create(t, p, "vc2-2c-4gb")
		if err == nil || vultr.IsCapacityError(err) {
			t.Errorf("%q: err = %v, want a non-capacity error", refusal.Message, err)
		}
	}
}

func TestAnUnreachableAPIIsAnErrorNotAShortage(t *testing.T) {
	api, p := setup(t)
	api.Close()
	_, err := create(t, p, "vc2-2c-4gb")
	if err == nil || vultr.IsCapacityError(err) {
		t.Errorf("err = %v, want a plain error", err)
	}
}

// ------------------------------------------------------- get, list, delete --

func TestAPendingInstanceHasNoAddressRatherThan0000(t *testing.T) {
	_, p := setup(t)
	inst, _ := create(t, p, "vc2-2c-4gb")
	got, err := p.Get(ctx, inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.IP != "" {
		t.Errorf("IP = %q; 0.0.0.0 in a kubeconfig is a peering that fails on connect", got.IP)
	}
	if got.Status != "pending/none" {
		t.Errorf("status = %q, want both fields", got.Status)
	}
}

func TestAnAssignedAddressAndCreationTimeAreReturned(t *testing.T) {
	api, p := setup(t)
	api.Instances = []fake.Instance{{"id": "i-1", "label": "a", "main_ip": "203.0.113.7", "status": "active", "server_status": "ok",
		"date_created": "2026-07-01T10:20:30+00:00", "tags": []string{"byon-cluster-hub"}}}
	got, err := p.Get(ctx, "i-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.IP != "203.0.113.7" {
		t.Errorf("IP = %q", got.IP)
	}
	// UTC, whatever the pod's timezone: a shifted age moves every deadline.
	if want := time.Date(2026, 7, 1, 10, 20, 30, 0, time.UTC); !got.Created.Equal(want) {
		t.Errorf("created = %v, want %v", got.Created, want)
	}
}

func TestGetOfAMissingInstanceIsNotFound(t *testing.T) {
	_, p := setup(t)
	if _, err := p.Get(ctx, "gone"); !vultr.IsNotFound(err) {
		t.Errorf("err = %v, want not found", err)
	}
}

// The result drives deletion. Somebody else's machine in a shared account,
// or another cluster's, must never be in it.
func TestListReturnsOnlyThisClustersInstances(t *testing.T) {
	api, p := setup(t)
	api.Instances = []fake.Instance{
		{"id": "ours", "label": "cpu-dryrun-abc12", "tags": []string{"byon-cluster-hub"}},
		{"id": "other-cluster", "label": "cpu-dryrun-zzzzz", "tags": []string{"byon-cluster-staging"}},
		{"id": "by-hand", "label": "someones-vm", "tags": []string{}},
		{"id": "untagged", "label": "cpu-dryrun-abc12"},
	}
	got, err := p.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "ours" || got[0].Name != "cpu-dryrun-abc12" {
		t.Errorf("list = %+v", got)
	}
}

// An account with more than one page of instances would otherwise hide the
// rest, leaving machines running and billing with nothing tracking them.
func TestEveryPageIsFollowed(t *testing.T) {
	api, p := setup(t)
	api.PageSize = 2
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		api.Instances = append(api.Instances, fake.Instance{"id": id, "label": id, "tags": []string{"byon-cluster-hub"}})
	}
	got, err := p.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Errorf("listed %d of 5 instances", len(got))
	}
	var cursors int
	for _, r := range api.Requests() {
		if strings.Contains(r, "cursor=") {
			cursors++
		}
	}
	if cursors != 2 {
		t.Errorf("%d follow-up requests carried a cursor, want 2", cursors)
	}
}

func TestDeleteUsesTheProviderIDAndToleratesAlreadyGone(t *testing.T) {
	api, p := setup(t)
	inst, _ := create(t, p, "vc2-2c-4gb")
	if err := p.Delete(ctx, inst.ID); err != nil {
		t.Fatal(err)
	}
	if len(api.Live()) != 0 {
		t.Error("the instance is still there")
	}
	// The caller's job is to reach a state, not to be the one that got there.
	if err := p.Delete(ctx, inst.ID); err != nil {
		t.Errorf("deleting an absent instance: %v", err)
	}
	if got := api.Deletes(); len(got) != 2 || got[0] != inst.ID {
		t.Errorf("deletes = %v", got)
	}
}

func TestAnyOtherDeleteFailureIsAnError(t *testing.T) {
	api, _ := setup(t)
	// No token: the fake answers 401, as Vultr does for a revoked key.
	p := vultr.New(api.URL, "", "hub")
	if err := p.Delete(ctx, "i-1"); err == nil {
		t.Error("a 401 on delete was swallowed; the machine would keep billing")
	}
}
