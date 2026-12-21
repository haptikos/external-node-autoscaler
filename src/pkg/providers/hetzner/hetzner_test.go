package hetzner

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/haptikos/external-node-autoscaler/src/pkg/apis/v1alpha1"
	"github.com/haptikos/external-node-autoscaler/src/pkg/providers"
	"github.com/haptikos/external-node-autoscaler/src/pkg/providers/hetzner/fake"
)

var ctx = context.Background()

// The interface is what the rest of the controller sees.
var _ providers.Provider = (*Provider)(nil)

func setup(t *testing.T) (*fake.API, *Provider) {
	t.Helper()
	api := fake.New()
	t.Cleanup(api.Close)
	p, err := New(api.URL, fake.Token, "hub")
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

func byName(t *testing.T, p *Provider, region string) map[string]providers.Flavor {
	t.Helper()
	flavors, err := p.Flavors(ctx, region, true)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]providers.Flavor{}
	for _, f := range flavors {
		out[f.Name] = f
	}
	return out
}

func TestNewRefusesWhatCannotWork(t *testing.T) {
	for name, tc := range map[string]struct{ token, cluster, want string }{
		"no token":            {"", "hub", "HCLOUD_TOKEN"},
		"no cluster":          {"t", "", "cluster name"},
		"not a label value":   {"t", "hub/east", "label value"},
		"longer than a label": {"t", strings.Repeat("a", 64), "label value"},
	} {
		_, err := New("", tc.token, tc.cluster)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tc.want)
		}
	}
}

func TestIdentityIsTheTokenNotTheCluster(t *testing.T) {
	a, _ := New("", "token-a", "hub")
	b, _ := New("", "token-a", "other")
	c, _ := New("", "token-b", "hub")
	if a.Identity() != b.Identity() || a.Identity() == c.Identity() {
		t.Errorf("identities: %s %s %s", a.Identity(), b.Identity(), c.Identity())
	}
	if strings.Contains(a.Identity(), "token-a") {
		t.Errorf("identity %q reveals the token", a.Identity())
	}
}

func TestFlavorsAreTheLocationsX86TypesWithNetPrices(t *testing.T) {
	_, p := setup(t)
	got := byName(t, p, "fsn1")
	cx := got["cx22"]
	if cx.CPU != 2 || cx.MemoryBytes != 4_000_000_000 || cx.HourlyPrice != 0.006 || cx.GPUs != 0 {
		t.Errorf("cx22 = %+v", cx)
	}
	for _, absent := range []string{"cax11", "cx11"} {
		if _, ok := got[absent]; ok {
			t.Errorf("%s is offered; Arm and retired types must not be", absent)
		}
	}
	if len(got) != 3 {
		t.Errorf("fsn1 offers %v", got)
	}
	if ash := byName(t, p, "ash"); len(ash) != 1 || ash["cpx31"].HourlyPrice != 0.027 {
		t.Errorf("ash offers %v, want only cpx31 at its own price", ash)
	}
}

func TestEveryPageIsRead(t *testing.T) {
	api, p := setup(t)
	api.PerPage = 1
	if got := byName(t, p, "fsn1"); len(got) != 3 {
		t.Errorf("fsn1 offers %v across pages", got)
	}
	for _, name := range []string{"a", "b", "c"} {
		if _, err := p.Create(ctx, rent("fsn1", name, "cx22", "x")); err != nil {
			t.Fatal(err)
		}
	}
	machines, err := p.List(ctx)
	if err != nil || len(machines) != 3 {
		t.Errorf("list = %d machines, %v", len(machines), err)
	}
}

func TestCreateLabelsTheServerAndSendsTheCloudConfigRaw(t *testing.T) {
	api, p := setup(t)
	m, err := p.Create(ctx, rent("fsn1", "cpu-abc12", "cx22", "#cloud-config\n"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "cpu-abc12" || m.Flavor != "cx22" || m.Region != "fsn1" || m.ID == "" || m.IP != "" {
		t.Errorf("machine = %+v", m)
	}
	post := api.Posts()[0]
	if post["name"] != "cpu-abc12" || post["server_type"] != "cx22" || post["location"] != "fsn1" {
		t.Errorf("post = %v", post)
	}
	// The x86 image, by its stable name.
	if post["image"] != "ubuntu-24.04" {
		t.Errorf("image = %v", post["image"])
	}
	if post["user_data"] != "#cloud-config\n" {
		t.Errorf("user_data = %q", post["user_data"])
	}
	if labels, _ := post["labels"].(map[string]any); labels[ClusterLabel] != "hub" {
		t.Errorf("labels = %v", post["labels"])
	}
}

func TestATooLargeCloudConfigIsRefusedBeforeHetznerSeesIt(t *testing.T) {
	api, p := setup(t)
	_, err := p.Create(ctx, rent("fsn1", "cpu-abc12", "cx22", strings.Repeat("x", MaxUserData+1)))
	var refusal *providers.Refusal
	if !errors.As(err, &refusal) || refusal.Kind != providers.Fault {
		t.Errorf("err = %v, want a fault", err)
	}
	if len(api.Posts()) != 0 {
		t.Error("the create was sent")
	}
}

func TestCreateSortsRefusalsByCodeNotStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		refusal fake.Refusal
		want    providers.RefusalKind
	}{
		"no stock":  {fake.Refusal{Status: http.StatusPreconditionFailed, Code: "resource_unavailable", Message: "server type cx22 is unavailable in fsn1"}, providers.Capacity},
		"quota":     {fake.Refusal{Status: http.StatusForbidden, Code: "resource_limit_exceeded", Message: "server limit reached"}, providers.Capacity},
		"placement": {fake.Refusal{Status: http.StatusPreconditionFailed, Code: "placement_error", Message: "error during placement"}, providers.Capacity},
		"forbidden": {fake.Refusal{Status: http.StatusForbidden, Code: "forbidden", Message: "insufficient permissions"}, providers.Auth},
		"read only": {fake.Refusal{Status: http.StatusForbidden, Code: "token_readonly", Message: "the token is read-only"}, providers.Auth},
		"bad input": {fake.Refusal{Status: http.StatusBadRequest, Code: "invalid_input", Message: "invalid input in field 'server_type'"}, providers.Fault},
	} {
		api, p := setup(t)
		api.Refuse["cx22"] = tc.refusal
		_, err := p.Create(ctx, rent("fsn1", "cpu-abc12", "cx22", "x"))
		var refusal *providers.Refusal
		if !errors.As(err, &refusal) || refusal.Kind != tc.want {
			t.Errorf("%s: err = %v, want refusal kind %d", name, err, tc.want)
			continue
		}
		if !strings.Contains(err.Error(), tc.refusal.Message) {
			t.Errorf("%s: Hetzner's message was lost: %v", name, err)
		}
	}
}

func TestARateLimitAndAnUnreachableAPIAreNotRefusals(t *testing.T) {
	api, p := setup(t)
	api.Refuse["cx22"] = fake.Refusal{Status: http.StatusTooManyRequests, Code: "rate_limit_exceeded", Message: "slow down"}
	_, err := p.Create(ctx, rent("fsn1", "cpu-abc12", "cx22", "x"))
	var refusal *providers.Refusal
	if err == nil || errors.As(err, &refusal) {
		t.Errorf("rate limit: err = %v, want a plain error", err)
	}
	api.Close()
	_, err = p.Create(ctx, rent("fsn1", "cpu-abc12", "cpx31", "x"))
	if err == nil || errors.As(err, &refusal) {
		t.Errorf("unreachable: err = %v, want a plain error", err)
	}
}

// A create that timed out after Hetzner made the server is retried; the
// retry must find that server, not fail on the duplicate name.
func TestARetriedCreateFindsTheServerItAlreadyMade(t *testing.T) {
	api, p := setup(t)
	first, err := p.Create(ctx, rent("fsn1", "cpu-abc12", "cx22", "x"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := p.Create(ctx, rent("fsn1", "cpu-abc12", "cx22", "x"))
	if err != nil || again.ID != first.ID {
		t.Errorf("retry = %+v, %v; want server %s", again, err, first.ID)
	}
	if len(api.Live()) != 1 {
		t.Errorf("%d servers exist", len(api.Live()))
	}
}

func TestANameTakenBySomeoneElseIsAFault(t *testing.T) {
	api, p := setup(t)
	api.Add(fake.Server{Name: "cpu-abc12", Status: "running", Location: "fsn1", Type: "cx22", Created: time.Now()})
	_, err := p.Create(ctx, rent("fsn1", "cpu-abc12", "cx22", "x"))
	var refusal *providers.Refusal
	if !errors.As(err, &refusal) || refusal.Kind != providers.Fault {
		t.Errorf("err = %v, want a fault", err)
	}
}

func TestListReturnsOnlyThisClustersServers(t *testing.T) {
	api, p := setup(t)
	if _, err := p.Create(ctx, rent("fsn1", "cpu-abc12", "cx22", "x")); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(ctx, rent("ash", "cpu-def34", "cpx31", "x")); err != nil {
		t.Fatal(err)
	}
	api.Add(fake.Server{Name: "somebody-elses-vm", Status: "running", Location: "fsn1", Type: "cx22", Created: time.Now()})
	api.Add(fake.Server{Name: "cpu-zzz99", Status: "running", Location: "fsn1", Type: "cx22", Labels: map[string]string{ClusterLabel: "hub-east"}, Created: time.Now()})
	machines, err := p.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range machines {
		names = append(names, m.Name+"@"+m.Region+"/"+m.Flavor)
	}
	if got := strings.Join(names, " "); got != "cpu-abc12@fsn1/cx22 cpu-def34@ash/cpx31" {
		t.Errorf("list = %q", got)
	}
}

func TestGetReadsThePublicIPv4AndTheAge(t *testing.T) {
	api, p := setup(t)
	m, err := p.Create(ctx, rent("fsn1", "cpu-abc12", "cx22", "x"))
	if err != nil {
		t.Fatal(err)
	}
	api.SetIP(m.ID, "203.0.113.20")
	got, err := p.Get(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.IP != "203.0.113.20" || got.Name != "cpu-abc12" || got.Flavor != "cx22" || got.Region != "fsn1" {
		t.Errorf("machine = %+v", got)
	}
	if age := time.Since(got.Created); age < 0 || age > time.Minute {
		t.Errorf("created = %v", got.Created)
	}
	api.SetIP(m.ID, "10.0.0.5")
	if got, _ := p.Get(ctx, m.ID); got.IP != "" {
		t.Errorf("a private address was offered to the hub: %q", got.IP)
	}
}

func TestDeleteThenGetIsNotFoundAndDeleteAgainIsFine(t *testing.T) {
	_, p := setup(t)
	m, err := p.Create(ctx, rent("fsn1", "cpu-abc12", "cx22", "x"))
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
	for name, tc := range map[string]struct {
		place providers.Place
		want  string
	}{
		"valid":            {place("fsn1"), ""},
		"by image name":    {providers.Place{Region: "fsn1", Image: "debian-12"}, ""},
		"unknown image":    {providers.Place{Region: "fsn1", Image: "Plan 9"}, "Plan 9"},
		"deprecated image": {providers.Place{Region: "fsn1", Image: "Ubuntu 20.04"}, "Ubuntu 20.04"},
		"unknown region":   {place("mars1"), "mars1"},
		"nothing sold":     {place("sin"), "sells no x86"},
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

func TestValidateSurfacesARejectedToken(t *testing.T) {
	api := fake.New()
	t.Cleanup(api.Close)
	p, err := New(api.URL, "wrong", "hub")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(ctx, place("fsn1")); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Errorf("err = %v", err)
	}
}
