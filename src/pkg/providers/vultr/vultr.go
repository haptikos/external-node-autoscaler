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
	// DefaultOSName is used when a NodeClass names no OS.
	DefaultOSName = "Ubuntu 24.04"

	// unassignedIP is Vultr's "no address yet"; it must never reach a
	// kubeconfig.
	unassignedIP = "0.0.0.0"

	// `gpu_brand` is on every plan; this value means no GPU.
	noGPU = "none"

	// Only NVIDIA is supported by provision.sh.
	nvidia = "nvidia"

	// A plan with no local disk needs a separately managed block volume:
	// not supported.
	blockOnly = "block_storage"

	// Plans change rarely; stock is tracked separately by the caller.
	catalogTTL = 30 * time.Minute
)

// gpuPerFlavor overrides the API's GPU count; `vdm` plans report none. A GPU
// plan with no count and no entry is offered without a GPU.
var gpuPerFlavor = map[string]int{
	// Unconfirmed: one 16 GB GPU of an A16 board, by the name.
	"vcg-a16-6c-60g-16vram": 1,
}

// Flavor is one machine type that can be rented in a region.
type Flavor struct {
	Name     string
	CPU      int
	MemoryMB int64
	// GPUs Kubernetes will see; 0 when this provider cannot drive or size it.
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
	// A string, fractional for shared GPUs ("1/4"), sometimes absent.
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
	// tag marks this cluster's instances; List returns only those.
	tag string
	// identity is a fingerprint of the API key.
	identity string

	mu        sync.Mutex
	plans     []plan
	plansRead time.Time
	osIDs     map[string]int64
}

// New returns a provider for token's account. clusterName marks this
// cluster's machines.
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

// gpuCount is whole devices, else 0. A vGPU fraction is 0: the stock driver
// cannot drive vGPU.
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

// needsBlockStorage is true when the plan cannot boot without a block volume.
func (p *plan) needsBlockStorage() bool {
	return strings.ToLower(strings.TrimSpace(p.StorageType)) == blockOnly
}

func (p *plan) hourlyPrice() float64 {
	if p.HourlyCost > 0 {
		return p.HourlyCost
	}
	// Approximate; only the order matters to Karpenter.
	return p.MonthlyCost / 730
}

func (p *Provider) catalog(ctx context.Context) ([]plan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.plans != nil && time.Since(p.plansRead) < catalogTTL {
		return p.plans, nil
	}
	var plans []plan
	// Without type=all whole families, including GPU plans, are missing.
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
		// A stale catalog beats none.
		if p.plans != nil {
			log.FromContext(ctx).Error(err, "refreshing the Vultr plan catalog failed; using the previous one")
			return p.plans, nil
		}
		return nil, fmt.Errorf("reading the Vultr plan catalog, %w", err)
	}
	p.plans, p.plansRead = plans, time.Now()
	return plans, nil
}

// Flavors returns what can be rented in region; without gpu a GPU plan is
// offered with no GPU. Plans that cannot boot here are left out.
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
		// AMD and fractional vGPUs never finish booting.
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

// HasRegion reports whether any plan is sold in region.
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

// OSID resolves an OS name to Vultr's id by substring match, cached.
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
		// Ambiguous: the first match may be the wrong image.
		log.FromContext(ctx).Info("image matches more than one Vultr OS; using the first. Make the name more specific to pin one",
			"image", name, "matches", len(matches), "using", matches[0].Name)
	}
	p.osIDs[name] = matches[0].ID
	return matches[0].ID, nil
}

// CreateInput is one machine to rent.
type CreateInput struct {
	// Name is used verbatim as label and hostname; teardown relies on it.
	Name   string
	Plan   string
	Region string
	OSID   int64
	// UserData is the raw cloud-config document.
	UserData string
}

// Create rents one machine. Out of stock satisfies IsCapacityError.
func (p *Provider) Create(ctx context.Context, in CreateInput) (*Instance, error) {
	payload := map[string]any{
		"region":   in.Region,
		"plan":     in.Plan,
		"os_id":    in.OSID,
		"label":    in.Name,
		"hostname": in.Name,
		"tags":     []string{p.tag},
		// Vultr wants base64.
		"user_data": base64.StdEncoding.EncodeToString([]byte(in.UserData)),
		// Backups cost +20% and are useless here. The API wants strings.
		"backups":     "disabled",
		"enable_ipv6": false,
		// SSH keys are in the cloud-config.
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

// List returns this cluster's instances, filtered on the tag here too: the
// result drives deletion.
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

// Delete releases the machine. Already gone is not an error.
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
		// status=active with server_status=none is still installing.
		Status:  i.Status + "/" + i.ServerStatus,
		IP:      publicIPv4(i.MainIP),
		Created: created(i.DateCreated),
	}
}

// publicIPv4 is the address the hub dials, or "" while unassigned.
func publicIPv4(mainIP string) string {
	addr := strings.TrimSpace(mainIP)
	if addr == unassignedIP {
		return ""
	}
	return addr
}

// created parses Vultr's timestamp; unknown reads as "now", the safe side
// for timeouts.
func created(stamp string) time.Time {
	t, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return time.Now()
	}
	return t
}
