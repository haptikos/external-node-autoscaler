package ovh

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/ovh/fake"
)

var ctx = context.Background()

func setup(t *testing.T) (*fake.API, *Provider) {
	t.Helper()
	api := fake.New()
	t.Cleanup(api.Close)
	p, err := New(Config{Endpoint: api.URL, ApplicationKey: "ak", ApplicationSecret: "as", ConsumerKey: "ck", Project: fake.Project, ClusterName: "hub"})
	if err != nil {
		t.Fatal(err)
	}
	return api, p
}

func place(region string) providers.Place {
	return providers.Place{Region: region, Image: v1alpha1.DefaultImage}
}

func rent(region, name, flavor, userData string) providers.CreateInput {
	return providers.CreateInput{Name: name, Flavor: flavor, Place: place(region), UserData: userData}
}

func byName(t *testing.T, p *Provider, region string, gpu bool) map[string]providers.Flavor {
	t.Helper()
	flavors, err := p.Flavors(ctx, region, gpu)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]providers.Flavor{}
	for _, f := range flavors {
		out[f.Name] = f
	}
	return out
}

func TestNewNamesWhatIsMissing(t *testing.T) {
	_, err := New(Config{Endpoint: "ovh-eu", ApplicationKey: "ak"})
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"OVH_APPLICATION_SECRET", "OVH_CONSUMER_KEY", "OVH_PROJECT"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not name %s", err, want)
		}
	}
	if strings.Contains(err.Error(), "OVH_APPLICATION_KEY") {
		t.Errorf("%q names a variable that was set", err)
	}
}

// "a" must never see the machines of "a--b" as its own.
func TestAClusterNameThatCouldShadowAnotherIsRefused(t *testing.T) {
	_, err := New(Config{Endpoint: "ovh-eu", ApplicationKey: "ak", ApplicationSecret: "as", ConsumerKey: "ck", Project: fake.Project, ClusterName: "a--b"})
	if err == nil {
		t.Fatal("want an error")
	}
}

func TestFlavorsCarryCatalogPricesAndSizes(t *testing.T) {
	_, p := setup(t)
	got := byName(t, p, "GRA11", false)
	d2 := got["d2-4"]
	if d2.CPU != 2 || d2.MemoryBytes != 4_000_000_000 {
		t.Errorf("d2-4 = %+v", d2)
	}
	if d2.HourlyPrice < 0.0205 || d2.HourlyPrice > 0.0207 {
		t.Errorf("d2-4 price = %v, want 0.0206", d2.HourlyPrice)
	}
	for _, absent := range []string{"win-d2-4", "unpriced-1"} {
		if _, ok := got[absent]; ok {
			t.Errorf("%s is offered; Windows and unpriced flavors must not be", absent)
		}
	}
	// What OVH marks unavailable is listed like the rest: asking is how to
	// find out.
	if _, ok := got["b3-16"]; !ok {
		t.Error("b3-16, which OVH marks unavailable, is not listed")
	}
}

func TestFlavorsAreTheRegionsOwn(t *testing.T) {
	_, p := setup(t)
	got := byName(t, p, "SBG5", false)
	if len(got) != 1 || got["d2-4"].Name == "" {
		t.Errorf("SBG5 offers %v, want only d2-4", got)
	}
}

func TestGPUsCountOnlyWhenTheDriverIsInstalled(t *testing.T) {
	_, p := setup(t)
	with := byName(t, p, "GRA11", true)
	if with["a10-45"].GPUs != 1 {
		t.Errorf("a10-45 = %+v, want one GPU from the catalog", with["a10-45"])
	}
	if with["t1-45"].GPUs != 1 {
		t.Errorf("t1-45 = %+v, want one GPU from the fallback table", with["t1-45"])
	}
	if with["d2-4"].GPUs != 0 {
		t.Errorf("d2-4 = %+v", with["d2-4"])
	}
	without := byName(t, p, "GRA11", false)
	if without["a10-45"].GPUs != 0 {
		t.Errorf("a10-45 without the driver = %+v", without["a10-45"])
	}
}

// The flavor API has been seen answering in GB where it documents MB.
func TestMemoryIsReadInEitherUnit(t *testing.T) {
	for name, tc := range map[string]struct {
		f     flavor
		price listed
		want  int64
	}{
		"catalog wins": {flavor{RAM: 7000}, listed{memoryGB: 8}, 8_000_000_000},
		"api in GB":    {flavor{RAM: 4}, listed{}, 4_000_000_000},
		"api in MB":    {flavor{RAM: 7000}, listed{}, 7_000_000_000},
	} {
		if got := memoryBytes(tc.f, tc.price); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
}

func TestCreateRentsUnderTheClustersPrefixAndAnswersToTheMachinesName(t *testing.T) {
	api, p := setup(t)
	m, err := p.Create(ctx, rent("GRA11", "cpu-abc12", "d2-4", "#cloud-config\n"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "cpu-abc12" || m.Flavor != "d2-4" || m.Region != "GRA11" || m.ID == "" {
		t.Errorf("machine = %+v", m)
	}
	post := api.Posts()[0]
	if post["name"] != "byon-hub--cpu-abc12" {
		t.Errorf("instance name = %v", post["name"])
	}
	if post["imageId"] != "img-ubuntu-GRA11" || post["flavorId"] != "flv-d2-4-GRA11" || post["region"] != "GRA11" {
		t.Errorf("post = %v", post)
	}
	// Raw, not base64: the opposite of Vultr.
	if post["userData"] != "#cloud-config\n" {
		t.Errorf("userData = %q", post["userData"])
	}
	if post["monthlyBilling"] != false {
		t.Errorf("monthlyBilling = %v", post["monthlyBilling"])
	}
}

func TestCreateSortsRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		refusal fake.Refusal
		want    providers.RefusalKind
	}{
		"quota":    {fake.Refusal{Status: http.StatusForbidden + 57, Message: "Quota exceeded for cores"}, providers.Capacity},
		"no stock": {fake.Refusal{Status: http.StatusConflict, Message: "Not enough resources available"}, providers.Capacity},
		"auth":     {fake.Refusal{Status: http.StatusForbidden, Message: "This credential is not valid"}, providers.Auth},
		"fault":    {fake.Refusal{Status: http.StatusBadRequest, Message: "Invalid image"}, providers.Fault},
	} {
		api, p := setup(t)
		api.Refuse["d2-4"] = tc.refusal
		_, err := p.Create(ctx, rent("GRA11", "cpu-abc12", "d2-4", "x"))
		var refusal *providers.Refusal
		if !errors.As(err, &refusal) || refusal.Kind != tc.want {
			t.Errorf("%s: err = %v, want refusal kind %d", name, err, tc.want)
			continue
		}
		if !strings.Contains(err.Error(), tc.refusal.Message) {
			t.Errorf("%s: OVH's message was lost: %v", name, err)
		}
	}
}

func TestAnUnreachableAPIIsNotARefusal(t *testing.T) {
	api, p := setup(t)
	if _, err := p.Flavors(ctx, "GRA11", false); err != nil {
		t.Fatal(err)
	}
	if _, err := p.imageID(ctx, "GRA11", v1alpha1.DefaultImage); err != nil {
		t.Fatal(err)
	}
	api.Close()
	_, err := p.Create(ctx, rent("GRA11", "cpu-abc12", "d2-4", "x"))
	var refusal *providers.Refusal
	if err == nil || errors.As(err, &refusal) {
		t.Errorf("err = %v, want a plain error", err)
	}
}

func TestListReturnsOnlyThisClustersMachines(t *testing.T) {
	api, p := setup(t)
	if _, err := p.Create(ctx, rent("GRA11", "cpu-abc12", "d2-4", "x")); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(ctx, rent("SBG5", "cpu-def34", "d2-4", "x")); err != nil {
		t.Fatal(err)
	}
	api.Instances = append(api.Instances,
		fake.Instance{ID: "other-1", Name: "somebody-elses-vm", Status: "ACTIVE", Region: "GRA11", Created: time.Now()},
		fake.Instance{ID: "other-2", Name: "byon-hub-east--cpu-zzz99", Status: "ACTIVE", Region: "GRA11", Created: time.Now()},
		fake.Instance{ID: "dead-1", Name: "byon-hub--cpu-old00", Status: "DELETED", Region: "GRA11", Created: time.Now()},
	)
	machines, err := p.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range machines {
		names = append(names, m.Name+"@"+m.Region+"/"+m.Flavor)
	}
	// Both regions, in one call, with the flavor resolved from its id.
	if got := strings.Join(names, " "); got != "cpu-abc12@GRA11/d2-4 cpu-def34@SBG5/d2-4" {
		t.Errorf("list = %q", got)
	}
}

func TestGetPicksThePublicIPv4AndParsesTheAge(t *testing.T) {
	api, p := setup(t)
	m, err := p.Create(ctx, rent("GRA11", "cpu-abc12", "d2-4", "x"))
	if err != nil {
		t.Fatal(err)
	}
	if m.IP != "" {
		t.Errorf("a fresh machine has address %q", m.IP)
	}
	api.SetIP(m.ID, "203.0.113.20")
	got, err := p.Get(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.IP != "203.0.113.20" || got.Name != "cpu-abc12" || got.Flavor != "d2-4" {
		t.Errorf("machine = %+v", got)
	}
	if age := time.Since(got.Created); age < 0 || age > time.Minute {
		t.Errorf("created = %v", got.Created)
	}
}

func TestDeleteThenGetIsNotFoundAndDeleteAgainIsFine(t *testing.T) {
	_, p := setup(t)
	m, err := p.Create(ctx, rent("GRA11", "cpu-abc12", "d2-4", "x"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := p.Delete(ctx, m.ID); err != nil {
			t.Fatalf("delete %d: %v", i, err)
		}
	}
	if _, err := p.Get(ctx, m.ID); !errors.Is(err, providers.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestValidate(t *testing.T) {
	debian, plan9 := "debian", "Plan 9"
	for name, tc := range map[string]struct {
		place providers.Place
		want  string
	}{
		"valid":          {place("GRA11"), ""},
		"other image":    {providers.Place{Region: "GRA11", Image: debian}, ""},
		"unknown image":  {providers.Place{Region: "GRA11", Image: plan9}, "Plan 9"},
		"unknown region": {place("MARS1"), "MARS1"},
	} {
		_, p := setup(t)
		err := p.Validate(ctx, tc.place)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v, want it to name %q", name, err, tc.want)
		}
	}
}

// A consumer key nobody validated fails exactly like a wrong one, and the
// place to say so is the NodeClass, before anything is rented.
func TestValidateSurfacesRejectedCredentials(t *testing.T) {
	api, p := setup(t)
	api.Unauthorized = true
	err := p.Validate(ctx, place("GRA11"))
	if err == nil || !strings.Contains(err.Error(), "not valid") {
		t.Errorf("err = %v", err)
	}
}
