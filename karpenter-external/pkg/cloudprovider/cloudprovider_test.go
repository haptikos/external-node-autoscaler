package cloudprovider

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/accounts"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/pki"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/vultr"
	vultrfake "github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/vultr/fake"
)

var ctx = context.Background()

const (
	cpu2 = "vc2-2c-4gb"
	cpu4 = "vc2-4c-8gb"
	gpu1 = "vcg-l40s-16c-180g-48vram"
)

type env struct {
	api      *vultrfake.API
	provider *CloudProvider
	kube     client.Client
}

func nodeClass(name string, ready bool, spec v1alpha1.ExternalNodeClassSpec) *v1alpha1.ExternalNodeClass {
	nc := &v1alpha1.ExternalNodeClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
	if ready {
		nc.StatusConditions().SetTrue(v1alpha1.ConditionValidated)
	} else {
		nc.StatusConditions().SetFalse(v1alpha1.ConditionValidated, "Invalid", "the region does not exist")
	}
	return nc
}

// unusable is accounts that exist and cannot be used, each with its reason.
type unusable map[string]string

func (u unusable) Get(_ context.Context, name string) (providers.Provider, error) {
	return nil, errors.New(u[name])
}

func (u unusable) Names(context.Context) ([]string, error) { return nil, nil }

func quantity(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

func setup(t *testing.T) *env {
	t.Helper()
	api := vultrfake.New()
	t.Cleanup(api.Close)
	kube := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(
		nodeClass("cpu", true, v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "ewr"}}, SSHPublicKeys: []string{"ssh-ed25519 AAAA dev"}}),
		nodeClass("gpu", true, v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "ewr"}}, GPU: true}),
		nodeClass("lean", true, v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "ewr"}}, Reserved: &v1alpha1.Reserved{CPU: quantity("250m")}}),
		nodeClass("broken", false, v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "mars"}}}),
	).Build()
	provider := New(kube, kube, accounts.Static{"vultr": vultr.NewRenter(vultr.New(api.URL, "test-token", "hub"))}, nil, Config{
		Namespace: "karpenter-external", LiqoVersion: "v1.2.0", HubEgressIPs: []string{"203.0.113.10"},
		StockLimit: stockLimit,
	})
	return &env{api: api, provider: provider, kube: kube}
}

func claim(name, class string, instanceTypes ...string) *v1.NodeClaim {
	return &v1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), Labels: map[string]string{v1.NodePoolLabelKey: "cpu-dryrun"}},
		Spec: v1.NodeClaimSpec{
			NodeClassRef: &v1.NodeClassReference{Group: v1alpha1.Group, Kind: "ExternalNodeClass", Name: class},
			Requirements: []v1.NodeSelectorRequirementWithMinValues{{
				Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: instanceTypes,
			}},
		},
	}
}

func plansPosted(api *vultrfake.API) []string {
	var out []string
	for _, p := range api.Posts() {
		out = append(out, p["plan"].(string))
	}
	return out
}

// ------------------------------------------------------------------ create --

func TestCreateRentsTheCheapestCandidate(t *testing.T) {
	e := setup(t)
	got, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu4, cpu2, gpu1))
	if err != nil {
		t.Fatal(err)
	}
	if posted := plansPosted(e.api); len(posted) != 1 || posted[0] != cpu2 {
		t.Fatalf("rented %v, want only the cheapest candidate", posted)
	}
	// The joiner writes this exact string to the Node; a mismatch means the
	// NodeClaim never registers and is deleted at the 15 minute deadline.
	if got.Status.ProviderID != "byon://vultr/inst-1" {
		t.Errorf("providerID = %q", got.Status.ProviderID)
	}
	if got.Labels[corev1.LabelInstanceTypeStable] != cpu2 || got.Labels[corev1.LabelTopologyZone] != "ewr" ||
		got.Labels[v1.CapacityTypeLabelKey] != v1.CapacityTypeOnDemand {
		t.Errorf("labels = %v", got.Labels)
	}
	// Allocatable is capacity minus the reserve: 2 CPU - 700m.
	// Capacity says the same: it is what the virtual node will report.
	if cpu := got.Status.Capacity[corev1.ResourceCPU]; cpu.MilliValue() != 1300 {
		t.Errorf("capacity cpu = %v, want it equal to allocatable", cpu.String())
	}
	if cpu := got.Status.Allocatable[corev1.ResourceCPU]; cpu.MilliValue() != 1300 {
		t.Errorf("allocatable cpu = %s, want 1300m", cpu.String())
	}
}

func TestATypeTheNodeClaimDidNotListIsNeverRented(t *testing.T) {
	e := setup(t)
	// The 2-CPU box is cheaper and in stock, but Karpenter decided the pods
	// need more: renting it would produce a node they do not fit.
	if _, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu4)); err != nil {
		t.Fatal(err)
	}
	if posted := plansPosted(e.api); len(posted) != 1 || posted[0] != cpu4 {
		t.Errorf("rented %v, want %s", posted, cpu4)
	}
}

func TestCreateBootsTheMachineIntoItsOwnBootstrap(t *testing.T) {
	e := setup(t)
	if _, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu2)); err != nil {
		t.Fatal(err)
	}
	post := e.api.Posts()[0]
	// The NodeClaim's name is the machine's identity everywhere: k3s node
	// name, Liqo cluster id, tenant namespace suffix, virtual node name.
	if post["label"] != "cpu-dryrun-abc12" {
		t.Errorf("label = %v", post["label"])
	}
	raw, err := base64.StdEncoding.DecodeString(post["user_data"].(string))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		WriteFiles []struct {
			Path    string `yaml:"path"`
			Content string `yaml:"content"`
		} `yaml:"write_files"`
		SSHAuthorizedKeys []string `yaml:"ssh_authorized_keys"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("user data is not YAML: %v", err)
	}
	written := map[string]string{}
	for _, w := range doc.WriteFiles {
		written[w.Path] = w.Content
	}
	env := written["/root/provision.env"]
	for _, want := range []string{"NAME=cpu-dryrun-abc12", "GPU=false", "LIQO_VERSION=v1.2.0", "HUB_EGRESS_IPS=203.0.113.10"} {
		if !strings.Contains(env, want) {
			t.Errorf("env file lacks %q:\n%s", want, env)
		}
	}
	if !strings.Contains(written["/etc/rancher/k3s/config.yaml"], "byon/pool=cpu-dryrun") {
		t.Error("the pool did not reach the machine")
	}
	if len(doc.SSHAuthorizedKeys) != 1 {
		t.Errorf("ssh keys = %v, want the NodeClass's", doc.SSHAuthorizedKeys)
	}

	// The credentials kept on the hub must belong to THIS machine's CAs, or
	// the joiner gets a bare 401 from a box that is otherwise healthy.
	secret := &corev1.Secret{}
	if err := e.kube.Get(ctx, client.ObjectKey{Namespace: "karpenter-external", Name: SecretName("cpu-dryrun-abc12")}, secret); err != nil {
		t.Fatal(err)
	}
	shipped, _ := base64.StdEncoding.DecodeString(written[pki.K3sTLSDir+"/server-ca.crt"])
	if string(shipped) == "" || string(shipped) != string(secret.Data[SecretServerCA]) {
		t.Error("the server CA in the Secret is not the one shipped to the machine")
	}
	if len(secret.Data[SecretClientCert]) == 0 || len(secret.Data[SecretClientKey]) == 0 {
		t.Error("the Secret holds no client credential")
	}
	// Owned by the NodeClaim, so Kubernetes removes it with the NodeClaim.
	if len(secret.OwnerReferences) != 1 || secret.OwnerReferences[0].Kind != "NodeClaim" ||
		secret.OwnerReferences[0].UID != "uid-cpu-dryrun-abc12" {
		t.Errorf("owner references = %+v", secret.OwnerReferences)
	}
}

func TestAGPUNodeClassInstallsTheDriverAndAdvertisesTheCard(t *testing.T) {
	e := setup(t)
	got, err := e.provider.Create(ctx, claim("gpu-abc12", "gpu", gpu1))
	if err != nil {
		t.Fatal(err)
	}
	if gpus := got.Status.Capacity[gpuResource]; gpus.Value() != 1 {
		t.Errorf("capacity = %v, want one GPU", got.Status.Capacity)
	}
	raw, _ := base64.StdEncoding.DecodeString(e.api.Posts()[0]["user_data"].(string))
	if !strings.Contains(string(raw), "GPU=true") {
		t.Error("the machine was not told to install the NVIDIA stack")
	}
}

// Karpenter retries Create when it fails to record the first answer. Renting
// again would leave two machines with one name and only one tracked.
func TestCreateTwiceForOneNodeClaimRentsOnce(t *testing.T) {
	e := setup(t)
	first, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu2))
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu2))
	if err != nil {
		t.Fatal(err)
	}
	if len(e.api.Posts()) != 1 {
		t.Fatalf("%d machines rented for one nodeclaim", len(e.api.Posts()))
	}
	if second.Status.ProviderID != first.Status.ProviderID || second.Labels[corev1.LabelInstanceTypeStable] != cpu2 {
		t.Errorf("second create returned %q / %v", second.Status.ProviderID, second.Labels)
	}
	if cpu := second.Status.Allocatable[corev1.ResourceCPU]; cpu.MilliValue() != 1300 {
		t.Errorf("adopted machine has allocatable cpu %s", cpu.String())
	}
}

// ---------------------------------------------------------------- shortage --

var noStock = vultrfake.Refusal{Status: http.StatusBadRequest, Message: "Server add failed: plan is not available in the selected region"}

func TestAShortageFallsThroughToTheNextFlavor(t *testing.T) {
	e := setup(t)
	e.api.Refuse[cpu2] = noStock
	got, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu2, cpu4))
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels[corev1.LabelInstanceTypeStable] != cpu4 {
		t.Errorf("rented %q, want the fallback", got.Labels[corev1.LabelInstanceTypeStable])
	}
}

// Stock runs out routinely. It must reach Karpenter as "no capacity", which
// it answers by trying something else, not as a failure it retries in place.
func TestNoStockAnywhereIsInsufficientCapacity(t *testing.T) {
	e := setup(t)
	e.api.Refuse[cpu2], e.api.Refuse[cpu4] = noStock, noStock
	_, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu2, cpu4))
	if !cloudprovider.IsInsufficientCapacityError(err) {
		t.Fatalf("err = %v, want InsufficientCapacityError", err)
	}
}

// Karpenter core does not remember a failed launch. Without this it would
// pick the same sold-out flavor on every attempt.
func TestASoldOutFlavorIsOfferedAsUnavailableForAWhile(t *testing.T) {
	e := setup(t)
	now := time.Now()
	e.provider.soldOut.now = func() time.Time { return now }
	e.api.Refuse[cpu2] = noStock
	if _, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu2, cpu4)); err != nil {
		t.Fatal(err)
	}

	available := func() map[string]bool {
		pool := &v1.NodePool{}
		pool.Spec.Template.Spec.NodeClassRef = &v1.NodeClassReference{Name: "cpu"}
		its, err := e.provider.GetInstanceTypes(ctx, pool)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, it := range its {
			out[it.Name] = it.Offerings[0].Available
		}
		return out
	}
	if got := available(); got[cpu2] || !got[cpu4] {
		t.Errorf("availability = %v, want only %s unavailable", got, cpu2)
	}

	// And the next NodeClaim does not waste a call asking for it again.
	if _, err := e.provider.Create(ctx, claim("cpu-dryrun-def34", "cpu", cpu2, cpu4)); err != nil {
		t.Fatal(err)
	}
	if posted := plansPosted(e.api); len(posted) != 3 || posted[2] != cpu4 {
		t.Errorf("posts = %v, want the third to skip the sold-out flavor", posted)
	}

	now = now.Add(soldOutFirst + time.Second)
	if got := available(); !got[cpu2] {
		t.Error("the flavor is still unavailable after the wait; stock comes back")
	}
}

const stockLimit = 9 * time.Minute

// A spending limit or a quota is not the provider running out, and whoever
// waits for the machine has to be told which: only one passes by itself.
func TestAnAccountLimitIsNotCalledOutOfStock(t *testing.T) {
	for text, want := range map[string]string{
		"HTTP 400: Server add failed: You have reached the maximum monthly fee limit for this account.": whyLimit,
		"Quota exceeded for cores":                      whyLimit,
		"flavor a10-45 is out of stock on region GRA11": whyNoStock,
	} {
		if got := whyCapacity(errors.New(text)); got != want {
			t.Errorf("%q is %q, want %q", text, got, want)
		}
	}
}

// With no wait after "no stock" a flavor that just had none is asked for
// again by the very next attempt.
func TestWithNoWaitASoldOutFlavorIsAskedForEveryTime(t *testing.T) {
	e := setup(t)
	e.provider.cfg.StockLimit = 0
	e.api.Refuse[cpu2] = noStock
	for _, name := range []string{"cpu-dryrun-abc12", "cpu-dryrun-def34"} {
		if _, err := e.provider.Create(ctx, claim(name, "cpu", cpu2, cpu4)); err != nil {
			t.Fatal(err)
		}
	}
	if posted := plansPosted(e.api); len(posted) != 4 || posted[2] != cpu2 {
		t.Errorf("posts = %v, want the sold-out flavor asked for again", posted)
	}
	pool := &v1.NodePool{}
	pool.Spec.Template.Spec.NodeClassRef = &v1.NodeClassReference{Name: "cpu"}
	its, err := e.provider.GetInstanceTypes(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range its {
		if it.Name == cpu2 && len(it.Offerings.Available()) == 0 {
			t.Error("the flavor is offered as unavailable although nothing is waited for")
		}
	}
}

// One refusal is a moment's shortage. Several in a row is a flavor that does
// not work there, and asking every 3 minutes costs a failed launch each time.
func TestTheWaitGrowsWithEveryRefusalInARow(t *testing.T) {
	now := time.Now()
	s := newSoldOut()
	s.now = func() time.Time { return now }
	fail := func(limit time.Duration) time.Duration {
		wait := s.mark("ovh", "GRA11", "d2-4", limit, whyRefused)
		// Tried again as soon as it is offered again.
		now = now.Add(wait + time.Second)
		return wait
	}
	var got []time.Duration
	for i := 0; i < 8; i++ {
		got = append(got, fail(DefaultFaultLimit))
	}
	want := []time.Duration{3 * time.Minute, 9 * time.Minute, 27 * time.Minute, 81 * time.Minute, 243 * time.Minute, 729 * time.Minute, 24 * time.Hour, 24 * time.Hour}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("waits = %v, want %v", got, want)
		}
	}

	// "No stock" never waits longer than its own limit, however often.
	if wait := fail(stockLimit); wait != stockLimit {
		t.Errorf("no stock after many refusals: %v, want %v", wait, stockLimit)
	}

	// Elsewhere is not affected.
	if wait := s.mark("ovh", "SBG5", "d2-4", DefaultFaultLimit, whyRefused); wait != soldOutFirst {
		t.Errorf("another region: %v", wait)
	}

	// It rented: whatever was wrong is over.
	s.rented("ovh", "GRA11", "d2-4")
	if s.has("ovh", "GRA11", "d2-4") {
		t.Error("still avoided after it rented")
	}
	if wait := fail(DefaultFaultLimit); wait != soldOutFirst {
		t.Errorf("first refusal after a success: %v", wait)
	}

	// And a refusal long after the last one starts over too.
	now = now.Add(3*soldOutFirst + time.Minute)
	if wait := fail(DefaultFaultLimit); wait != soldOutFirst {
		t.Errorf("a refusal long after the last: %v", wait)
	}
}

// A real fault must not read like a shortage: someone has to fix it, and
// Vultr's own text says what.
func TestARealFaultIsAnErrorCarryingVultrsMessage(t *testing.T) {
	e := setup(t)
	e.api.Refuse[cpu2] = vultrfake.Refusal{Status: http.StatusForbidden, Message: "Please open a support request for access to this product."}
	_, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu2))
	if err == nil || cloudprovider.IsInsufficientCapacityError(err) {
		t.Fatalf("err = %v, want a plain error", err)
	}
	if !strings.Contains(err.Error(), "open a support request") {
		t.Errorf("Vultr's message was lost: %v", err)
	}
}

// Seen on the first live run: a key restricted to other addresses lists
// instances but may not create them. That is not about any flavor, so no
// flavor is tried after it or remembered as sold out, and the next attempt
// says the same thing instead of "no stock".
func TestARejectedKeyStopsAtOnceAndBlamesNoFlavor(t *testing.T) {
	e := setup(t)
	e.api.Refuse[cpu2] = vultrfake.Refusal{Status: http.StatusUnauthorized, Message: "Unauthorized IP address: 203.0.113.7"}
	for attempt := 0; attempt < 2; attempt++ {
		_, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu2, cpu4))
		if err == nil || cloudprovider.IsInsufficientCapacityError(err) {
			t.Fatalf("attempt %d: err = %v, want a plain error", attempt, err)
		}
		if !strings.Contains(err.Error(), "Unauthorized IP address") {
			t.Errorf("attempt %d: Vultr's message was lost: %v", attempt, err)
		}
	}
	if n := len(e.api.Posts()); n != 2 {
		t.Errorf("%d create calls, want one per attempt", n)
	}
}

func TestAFaultOnOneFlavorStillReachesTheNext(t *testing.T) {
	e := setup(t)
	e.api.Refuse[cpu2] = vultrfake.Refusal{Status: http.StatusForbidden, Message: "Please open a support request for access to this product."}
	got, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu2, cpu4))
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels[corev1.LabelInstanceTypeStable] != cpu4 {
		t.Errorf("rented %q", got.Labels[corev1.LabelInstanceTypeStable])
	}
}

func TestANodeClassThatIsNotReadyRentsNothing(t *testing.T) {
	e := setup(t)
	for _, class := range []string{"broken", "missing"} {
		_, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", class, cpu2))
		if !cloudprovider.IsNodeClassNotReadyError(err) {
			t.Errorf("%s: err = %v, want NodeClassNotReadyError", class, err)
		}
	}
	if len(e.api.Posts()) != 0 {
		t.Error("a machine was rented from a NodeClass that is not ready")
	}
}

func TestWithoutCredentialsNothingIsRented(t *testing.T) {
	e := setup(t)
	bare := New(e.kube, e.kube, accounts.Static{}, nil, Config{Namespace: "karpenter-external"})
	if _, err := bare.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu2)); !cloudprovider.IsNodeClassNotReadyError(err) {
		t.Errorf("err = %v, want NodeClassNotReadyError", err)
	}
	if list, err := bare.List(ctx); err != nil || len(list) != 0 {
		t.Errorf("list = %v, %v", list, err)
	}
}

// ------------------------------------------------------- get, list, delete --

func TestDeleteReleasesTheMachineAndThenReportsItGone(t *testing.T) {
	e := setup(t)
	nc, err := e.provider.Create(ctx, claim("cpu-dryrun-abc12", "cpu", cpu2))
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.provider.Get(ctx, nc.Status.ProviderID)
	if err != nil || got.Labels[corev1.LabelInstanceTypeStable] != cpu2 {
		t.Fatalf("get = %+v, %v", got, err)
	}

	if err := e.provider.Delete(ctx, nc); err != nil {
		t.Fatalf("first delete: %v", err)
	}
	if deletes := e.api.Deletes(); len(deletes) != 1 || deletes[0] != "inst-1" {
		t.Errorf("deletes = %v", deletes)
	}
	// Karpenter keeps calling until it hears this, and only then lets the
	// NodeClaim go.
	if err := e.provider.Delete(ctx, nc); !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Errorf("second delete: err = %v, want NodeClaimNotFoundError", err)
	}
	if _, err := e.provider.Get(ctx, nc.Status.ProviderID); !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Errorf("get after delete: err = %v, want NodeClaimNotFoundError", err)
	}
}

func TestListReportsEveryRentedMachineWithItsProviderID(t *testing.T) {
	e := setup(t)
	for _, name := range []string{"cpu-dryrun-abc12", "cpu-dryrun-def34"} {
		if _, err := e.provider.Create(ctx, claim(name, "cpu", cpu2)); err != nil {
			t.Fatal(err)
		}
	}
	list, err := e.provider.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Status.ProviderID != "byon://vultr/inst-1" || list[1].Status.ProviderID != "byon://vultr/inst-2" {
		t.Errorf("list = %+v", list)
	}
}

func TestParseProviderID(t *testing.T) {
	if p, id, err := parseProviderID("byon://vultr/abc-123"); err != nil || p != "vultr" || id != "abc-123" {
		t.Errorf("got %q %q %v", p, id, err)
	}
	for _, bad := range []string{"", "aws:///us-east-1a/i-1", "byon://vultr", "byon://vultr/", "byon:///x"} {
		if _, _, err := parseProviderID(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

// ---------------------------------------------------------- instance types --

func TestInstanceTypesDescribeTheMachineHonestly(t *testing.T) {
	e := setup(t)
	pool := &v1.NodePool{}
	pool.Spec.Template.Spec.NodeClassRef = &v1.NodeClassReference{Name: "gpu"}
	its, err := e.provider.GetInstanceTypes(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*cloudprovider.InstanceType{}
	for _, it := range its {
		byName[it.Name] = it
	}
	// 4096 "MB" is about four gigabytes, not four thousand.
	mem := byName[cpu2].Capacity[corev1.ResourceMemory]
	if gb := float64(mem.Value()) / 1e9; gb < 3.9 || gb > 4.4 {
		t.Errorf("memory = %s", mem.String())
	}
	if pods := byName[cpu2].Capacity[corev1.ResourcePods]; pods.Value() != maxPodsPerMachine {
		t.Errorf("pods = %s", pods.String())
	}
	if gpus := byName[gpu1].Capacity[gpuResource]; gpus.Value() != 1 {
		t.Errorf("gpu capacity = %v", byName[gpu1].Capacity)
	}
	if _, ok := byName[cpu2].Capacity[gpuResource]; ok {
		t.Error("a CPU flavor advertises a GPU")
	}
	// Plans this provider cannot boot must not be offered at all.
	for _, name := range []string{"vx1-g-2c-8g", "vcg-a40-6c-30g-12vram", "vcg-mi325x-252c-2872g-1536vram", "vc2-8c-32gb"} {
		if _, ok := byName[name]; ok {
			t.Errorf("%s is offered", name)
		}
	}
}

func TestTheReserveIsTheNodeClasssOrTheDefault(t *testing.T) {
	e := setup(t)
	allocatable := func(class string) corev1.ResourceList {
		pool := &v1.NodePool{}
		pool.Spec.Template.Spec.NodeClassRef = &v1.NodeClassReference{Name: class}
		its, err := e.provider.GetInstanceTypes(ctx, pool)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range its {
			if it.Name == cpu2 {
				return it.Allocatable()
			}
		}
		t.Fatalf("%s is not offered by %s", cpu2, class)
		return nil
	}
	def, lean := allocatable("cpu"), allocatable("lean")
	if cpu := def[corev1.ResourceCPU]; cpu.MilliValue() != 1300 {
		t.Errorf("default: cpu = %s, want 2 - 700m", cpu.String())
	}
	if cpu := lean[corev1.ResourceCPU]; cpu.MilliValue() != 1750 {
		t.Errorf("reserved.cpu 250m: cpu = %s, want 1750m", cpu.String())
	}
	// Memory was left out, so it keeps its default.
	if a, b := def[corev1.ResourceMemory], lean[corev1.ResourceMemory]; a.Cmp(b) != 0 {
		t.Errorf("memory = %s, want the default's %s", b.String(), a.String())
	}
}

func TestANodePoolWithNoNodeClassHasNoInstanceTypes(t *testing.T) {
	e := setup(t)
	pool := &v1.NodePool{}
	pool.Spec.Template.Spec.NodeClassRef = &v1.NodeClassReference{Name: "missing"}
	if its, err := e.provider.GetInstanceTypes(ctx, pool); err != nil || len(its) != 0 {
		t.Errorf("got %d instance types, err %v", len(its), err)
	}
}

// ---------------------------------------------------------------- validate --

func TestValidate(t *testing.T) {
	e := setup(t)
	older, plan9 := "Ubuntu 22.04", "Plan 9"
	for name, tc := range map[string]struct {
		provider *CloudProvider
		spec     v1alpha1.ExternalNodeClassSpec
		wantErr  string
	}{
		"valid":            {e.provider, v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "ewr"}}}, ""},
		"other image":      {e.provider, v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "ewr", Image: &older}}}, ""},
		"nowhere":          {e.provider, v1alpha1.ExternalNodeClassSpec{}, "spec.rentFrom"},
		"unknown region":   {e.provider, v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "mars"}}}, "mars"},
		"unknown image":    {e.provider, v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "ewr", Image: &plan9}}}, "Plan 9"},
		"unknown account":  {e.provider, v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "nobody", Region: "ewr"}}}, "nobody"},
		"lean reserve":     {e.provider, v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "ewr"}}, Reserved: &v1alpha1.Reserved{Memory: quantity("1Gi")}}, ""},
		"negative":         {e.provider, v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "ewr"}}, Reserved: &v1alpha1.Reserved{CPU: quantity("-1")}}, "spec.reserved.cpu"},
		"unusable account": {New(e.kube, e.kube, unusable{"vultr": "the Secret has no key VULTR_API_KEY"}, nil, Config{}), v1alpha1.ExternalNodeClassSpec{RentFrom: []v1alpha1.RentFrom{{Account: "vultr", Region: "ewr"}}}, "VULTR_API_KEY"},
	} {
		err := tc.provider.Validate(ctx, &v1alpha1.ExternalNodeClass{Spec: tc.spec})
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: err = %v", name, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: err = %v, want one naming %q", name, err, tc.wantErr)
		}
	}
}
