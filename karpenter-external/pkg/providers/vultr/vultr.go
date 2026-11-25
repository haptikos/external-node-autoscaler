package vultr

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// DefaultOSName is resolved to an os_id by substring match when a
	// NodeClass names neither an OS nor an id.
	DefaultOSName = "Ubuntu 24.04"

	// unassignedIP is Vultr's word for "still provisioning, no address yet".
	// It is NOT an empty string, and a literal 0.0.0.0 reaching a kubeconfig
	// is a peering that fails on connect and reads like a network fault.
	unassignedIP = "0.0.0.0"

	// `gpu_brand` is on EVERY plan, carrying this string when there is no
	// GPU. So it is not a truthiness test.
	noGPU = "none"

	// provision.sh installs the NVIDIA driver, container toolkit and device
	// plugin. An AMD plan needs ROCm and a different plugin, so it cannot
	// advertise nvidia.com/gpu whatever the count says.
	nvidia = "nvidia"

	// A plan with no local disk. Renting one means creating a block volume
	// first, passing it at instance-create, and deleting it afterwards: a
	// second resource with its own lifecycle, which leaks and keeps billing
	// if a teardown misses it. Not supported. `local_and_block_storage` is
	// fine, it has a local disk to boot from.
	blockOnly = "block_storage"

	// Plans change rarely; stock is tracked separately by the caller.
	catalogTTL = 30 * time.Minute
)

// gpuPerFlavor is an OVERRIDE for flavors whose GPU count the API does not
// give. Consulted before the API, so an entry also fixes one it gets wrong.
//
// Vultr's `vcg` plans report `gpu_count`; its `vdm` plans (dedicated metal,
// whole cards) report only `gpu_brand`. A GPU flavor with no count and no
// entry here is offered WITHOUT a GPU, so no GPU pod is ever placed on it.
// Add entries as they are confirmed against a real node's allocatable.
var gpuPerFlavor = map[string]int{
	// NOT YET CONFIRMED on a real node. Vultr's plan list (2026-11-12) gives
	// brand NVIDIA and no count; the name says 16 GB, which is one of the
	// four GPUs of an A16 board. Whether the stock driver can drive it is
	// what the first rented one will show.
	"vcg-a16-6c-60g-16vram": 1,
}

// Flavor is one machine type that can be rented in a region.
type Flavor struct {
	Name     string
	CPU      int
	MemoryMB int64
	// GPUs is NVIDIA devices Kubernetes will see. 0 for a CPU flavor and for
	// a GPU flavor this provider cannot drive or cannot size.
	GPUs        int
	HourlyPrice float64
}

// Instance is one rented machine.
type Instance struct {
	ID     string
	Name   string
	Plan   string
	Region string
	// Status is for logs only; never branch on it.
	Status string
	// IP is the address the hub dials. Empty is normal for a fresh instance.
	IP      string
	Created time.Time
}

type plan struct {
	ID          string   `json:"id"`
	VCPUCount   int      `json:"vcpu_count"`
	RAM         int64    `json:"ram"`
	MonthlyCost float64  `json:"monthly_cost"`
	HourlyCost  float64  `json:"hourly_cost"`
	GPUBrand    string   `json:"gpu_brand"`
	StorageType string   `json:"storage_type"`
	Locations   []string `json:"locations"`
	// A STRING, and a FRACTION for shared GPUs: "1/4" of an A40 is a real
	// value in this field. json.RawMessage because some plans omit it and
	// nothing promises it never arrives as a number.
	GPUCount json.RawMessage `json:"gpu_count"`
}

type instance struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	MainIP       string   `json:"main_ip"`
	Status       string   `json:"status"`
	ServerStatus string   `json:"server_status"`
	DateCreated  string   `json:"date_created"`
	Plan         string   `json:"plan"`
	Region       string   `json:"region"`
	Tags         []string `json:"tags"`
}

// Provider is one Vultr account.
type Provider struct {
	client *client
	// tag marks the instances this cluster's controller created. An account
	// can be shared, and every cleanup path acts on what List returns, so
	// List must never hand back somebody else's machine.
	tag string
	// identity is a fingerprint of the API key: enough to notice two
	// accounts configured with the same one.
	identity string

	mu        sync.Mutex
	plans     []plan
	plansRead time.Time
	osIDs     map[string]int64
}

// New returns a provider for the account `token` belongs to. clusterName
// separates this cluster's machines from any other cluster renting from the
// same account.
func New(apiURL, token, clusterName string) *Provider {
	sum := sha256.Sum256([]byte(apiURL + "\x00" + token))
	return &Provider{client: newClient(apiURL, token), tag: "byon-cluster-" + clusterName, osIDs: map[string]int64{},
		identity: "vultr:" + hex.EncodeToString(sum[:8])}
}

func (p *plan) gpuBrand() string {
	brand := strings.ToLower(strings.TrimSpace(p.GPUBrand))
	if brand == "" || brand == noGPU {
		return ""
	}
	return brand
}

// gpuCount is whole devices, or 0 when the API does not say or says a
// fraction.
//
// A fraction is not rounded to 1. The guest of a working vGPU does see one
// device, but provision.sh installs the stock apt driver, which cannot drive
// vGPU at all, so such a machine would never finish booting.
func (p *plan) gpuCount() int {
	text := strings.Trim(strings.TrimSpace(string(p.GPUCount)), `"`)
	if text == "" || text == "null" || strings.Contains(text, "/") {
		return 0
	}
	count, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || count < 0 {
		return 0
	}
	return count
}

func (p *plan) fractionalGPU() bool {
	return strings.Contains(string(p.GPUCount), "/")
}

// needsBlockStorage is true when the plan cannot boot without a block volume
// supplied. Vultr answers a create for one with "One or more block devices
// are required", a genuinely bad request rather than a shortage.
func (p *plan) needsBlockStorage() bool {
	return strings.ToLower(strings.TrimSpace(p.StorageType)) == blockOnly
}

func (p *plan) hourlyPrice() float64 {
	if p.HourlyCost > 0 {
		return p.HourlyCost
	}
	// Vultr caps a month at 672 billed hours; dividing by the calendar
	// average keeps flavors in the right ORDER, which is all Karpenter needs.
	return p.MonthlyCost / 730
}

func (p *Provider) catalog(ctx context.Context) ([]plan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.plans != nil && time.Since(p.plansRead) < catalogTTL {
		return p.plans, nil
	}
	var plans []plan
	// `type=all` matters: the default response omits whole families, and a
	// GPU plan missing from the catalog looks exactly like one out of stock.
	err := p.client.getAll(ctx, "/plans", url.Values{"type": {"all"}}, func(page []byte) error {
		var body struct {
			Plans []plan `json:"plans"`
		}
		if err := json.Unmarshal(page, &body); err != nil {
			return err
		}
		plans = append(plans, body.Plans...)
		return nil
	})
	if err != nil {
		// A stale catalog beats none: prices and sizes rarely move, and
		// failing here would stop Karpenter scheduling onto machines it
		// already has.
		if p.plans != nil {
			log.FromContext(ctx).Error(err, "refreshing the Vultr plan catalog failed; using the previous one")
			return p.plans, nil
		}
		return nil, fmt.Errorf("reading the Vultr plan catalog, %w", err)
	}
	p.plans, p.plansRead = plans, time.Now()
	return plans, nil
}

// Flavors returns what can be rented in region. `gpu` says whether machines
// will have the NVIDIA stack installed: without it a GPU plan exposes no
// device, so it is offered with none.
//
// A plan this provider cannot boot is left out rather than offered and
// failed: Karpenter would otherwise pick it, fail the launch, and pick it
// again.
func (p *Provider) Flavors(ctx context.Context, region string, gpu bool) ([]Flavor, error) {
	plans, err := p.catalog(ctx)
	if err != nil {
		return nil, err
	}
	var out []Flavor
	for i := range plans {
		pl := &plans[i]
		if !slices.Contains(pl.Locations, region) || pl.needsBlockStorage() {
			continue
		}
		brand := pl.gpuBrand()
		// Not merely unsized: an AMD card gets no working driver at all, and
		// a fractional vGPU never finishes booting.
		if brand != "" && (brand != nvidia || pl.fractionalGPU()) {
			continue
		}
		f := Flavor{Name: pl.ID, CPU: pl.VCPUCount, MemoryMB: pl.RAM, HourlyPrice: pl.hourlyPrice()}
		if gpu && brand == nvidia {
			if count, ok := gpuPerFlavor[pl.ID]; ok {
				f.GPUs = count
			} else {
				f.GPUs = pl.gpuCount()
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// HasRegion reports whether any plan is sold in region, which is as close as
// the plan catalog gets to "this region exists".
func (p *Provider) HasRegion(ctx context.Context, region string) (bool, error) {
	plans, err := p.catalog(ctx)
	if err != nil {
		return false, err
	}
	for i := range plans {
		if slices.Contains(plans[i].Locations, region) {
			return true, nil
		}
	}
	return false, nil
}

// OSID resolves an operating system name to Vultr's id by substring match.
// The OS list is global, so the answer is cached for the process.
func (p *Provider) OSID(ctx context.Context, name string) (int64, error) {
	if name == "" {
		name = DefaultOSName
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if id, ok := p.osIDs[name]; ok {
		return id, nil
	}
	type osEntry struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	var matches []osEntry
	err := p.client.getAll(ctx, "/os", nil, func(page []byte) error {
		var body struct {
			OS []osEntry `json:"os"`
		}
		if err := json.Unmarshal(page, &body); err != nil {
			return err
		}
		for _, o := range body.OS {
			if strings.Contains(strings.ToLower(o.Name), strings.ToLower(name)) {
				matches = append(matches, o)
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("reading the Vultr OS list, %w", err)
	}
	if len(matches) == 0 {
		return 0, fmt.Errorf("image %q matches no Vultr OS", name)
	}
	if len(matches) > 1 {
		// Ambiguity is worth a line: picking the first is a coin flip
		// between, say, an image with and without cloud-init preloaded.
		log.FromContext(ctx).Info("image matches more than one Vultr OS; using the first. Make the name more specific to pin one",
			"image", name, "matches", len(matches), "using", matches[0].Name)
	}
	p.osIDs[name] = matches[0].ID
	return matches[0].ID, nil
}

// CreateInput is one machine to rent.
type CreateInput struct {
	// Name is applied verbatim as label and hostname. It is the machine's
	// identity everywhere, and a provider that renames it breaks teardown.
	Name   string
	Plan   string
	Region string
	OSID   int64
	// UserData is the raw cloud-config document.
	UserData string
}

// Create rents one machine. A refusal for lack of stock satisfies
// IsCapacityError.
func (p *Provider) Create(ctx context.Context, in CreateInput) (*Instance, error) {
	payload := map[string]any{
		"region":   in.Region,
		"plan":     in.Plan,
		"os_id":    in.OSID,
		"label":    in.Name,
		"hostname": in.Name,
		"tags":     []string{p.tag},
		// Base64, where some providers take the document raw. Wrong,
		// cloud-init sees garbage and the machine boots into nothing, which
		// looks like a broken provision script.
		"user_data": base64.StdEncoding.EncodeToString([]byte(in.UserData)),
		// +20% per instance and Vultr's deploy form offers it by default.
		// Worthless here: a rented machine holds nothing worth restoring.
		// The strings are the API's, not booleans: false would be neither
		// value and the account default would apply.
		"backups":     "disabled",
		"enable_ipv6": false,
		// SSH keys are already in the cloud-config, so Vultr's own sshkey_id
		// mechanism would mean pre-uploading them for no gain.
	}
	var body struct {
		Instance instance `json:"instance"`
	}
	if err := p.client.do(ctx, http.MethodPost, "/instances", nil, payload, &body); err != nil {
		return nil, err
	}
	if body.Instance.ID == "" {
		return nil, fmt.Errorf("Vultr accepted the create for %s but returned no instance id", in.Name)
	}
	// The create response does not always echo what was asked for.
	out := toInstance(&body.Instance)
	out.Name, out.Plan, out.Region = in.Name, in.Plan, in.Region
	return out, nil
}

// Get returns one instance; IsNotFound once Vultr no longer has it.
func (p *Provider) Get(ctx context.Context, id string) (*Instance, error) {
	var body struct {
		Instance instance `json:"instance"`
	}
	if err := p.client.do(ctx, http.MethodGet, "/instances/"+url.PathEscape(id), nil, nil, &body); err != nil {
		return nil, err
	}
	return toInstance(&body.Instance), nil
}

// List returns every instance this cluster's controller created.
//
// Filtered here on the tag, whatever the API was asked: the result drives
// deletion, and somebody else's machine in a shared account must never be in
// it.
func (p *Provider) List(ctx context.Context) ([]*Instance, error) {
	var out []*Instance
	err := p.client.getAll(ctx, "/instances", nil, func(page []byte) error {
		var body struct {
			Instances []instance `json:"instances"`
		}
		if err := json.Unmarshal(page, &body); err != nil {
			return err
		}
		for i := range body.Instances {
			if slices.Contains(body.Instances[i].Tags, p.tag) {
				out = append(out, toInstance(&body.Instances[i]))
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing Vultr instances, %w", err)
	}
	return out, nil
}

// Delete releases the machine. One that is already gone is not an error: the
// caller's job is to reach a state, not to be the one that got there.
func (p *Provider) Delete(ctx context.Context, id string) error {
	err := p.client.do(ctx, http.MethodDelete, "/instances/"+url.PathEscape(id), nil, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

func toInstance(i *instance) *Instance {
	return &Instance{
		ID:     i.ID,
		Name:   i.Label,
		Plan:   i.Plan,
		Region: i.Region,
		// Two fields, because they disagree in the case that matters: an
		// instance can be status=active with server_status=none while it is
		// still installing.
		Status:  i.Status + "/" + i.ServerStatus,
		IP:      publicIPv4(i.MainIP),
		Created: created(i.DateCreated),
	}
}

// publicIPv4 is the address the hub will dial, or "" while Vultr has not
// assigned one. `main_ip` is 0.0.0.0 for a pending instance, not absent.
func publicIPv4(mainIP string) string {
	addr := strings.TrimSpace(mainIP)
	if addr == unassignedIP {
		return ""
	}
	return addr
}

// created parses Vultr's RFC 3339 timestamp. Unknown reads as "just now", so
// anything timing the machine out gives it the full window.
func created(stamp string) time.Time {
	t, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return time.Now()
	}
	return t
}
