// Package ovh rents machines from one OVH Public Cloud project.
//
// OpenStack underneath, with a REST API of OVH's own on top; everything here
// hangs off /cloud/project/<id>. A port of the Python operator's provider,
// which is the one the pilot ran on: the comments marked "bitten" are things
// that provider learned the hard way.
package ovh

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	goovh "github.com/ovh/go-ovh/ovh"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers"
)

// Type is the ProviderAccount type this package serves.
const Type = "ovh"

const (
	// Flavors and prices move rarely; the price catalog is 8 MB.
	catalogTTL = 6 * time.Hour
	flavorTTL  = 30 * time.Minute
)

// Substrings that make an OVH error mean "not right now". Matched on prose
// because quota comes back as a bare error with no code of its own. (bitten)
var capacityHints = []string{"quota", "not enough resources", "no capacity", "out of stock", "no valid host"}

// gpuPerFlavor is the fallback when the price catalog does not say: the
// flavor API reports vcpus and ram but NOT the GPU count. Names encode it,
// <card>-<ram>, the count scaling with the size. (bitten)
var gpuPerFlavor = map[string]int{
	"a10-45": 1, "a10-90": 2, "a10-180": 4,
	"a100-180": 1, "a100-360": 2, "a100-720": 4,
	"h100-380": 1, "h100-760": 2, "h100-1520": 4,
	"l4-90": 1, "l4-180": 2, "l4-360": 4,
	"l40s-90": 1, "l40s-180": 2, "l40s-360": 4,
	"rtx5000-28": 1, "rtx5000-56": 2, "rtx5000-112": 4,
	"t1-45": 1, "t1-90": 2, "t1-180": 4,
	"t2-45": 1, "t2-90": 2, "t2-180": 4,
}

// subsidiaries maps an API endpoint to the price list it bills from.
var subsidiaries = map[string]string{"ovh-eu": "FR", "ovh-ca": "CA", "ovh-us": "US"}

// Config is one OVH project and the credentials for it.
type Config struct {
	// Endpoint is an OVH endpoint name ("ovh-eu") or a full API URL.
	Endpoint          string
	ApplicationKey    string
	ApplicationSecret string
	ConsumerKey       string
	// Project is the 32 character hex id of the Public Cloud project.
	Project string
	// ClusterName separates this cluster's machines from everything else in
	// the project.
	ClusterName string
	// Subsidiary selects the price list. Empty derives it from Endpoint.
	Subsidiary string
}

type flavor struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	VCPUs  int    `json:"vcpus"`
	RAM    int64  `json:"ram"`
	OSType string `json:"osType"`
}

type instance struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Status   string `json:"status"`
	Region   string `json:"region"`
	Created  string `json:"created"`
	FlavorID string `json:"flavorId"`
	// Only the detail call nests the flavor.
	Flavor *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"flavor"`
	IPAddresses []struct {
		IP      string `json:"ip"`
		Type    string `json:"type"`
		Version int    `json:"version"`
	} `json:"ipAddresses"`
}

// catalog is the public price list, of which only this much is read.
type catalog struct {
	Addons []struct {
		PlanCode string `json:"planCode"`
		Pricings []struct {
			Price        int64    `json:"price"`
			IntervalUnit string   `json:"intervalUnit"`
			Capacities   []string `json:"capacities"`
		} `json:"pricings"`
		Blobs *struct {
			Technical *struct {
				GPU *struct {
					Number int `json:"number"`
				} `json:"gpu"`
				Memory *struct {
					Size int64 `json:"size"`
				} `json:"memory"`
			} `json:"technical"`
		} `json:"blobs"`
	} `json:"addons"`
}

// listed is what the price catalog says about one flavor.
type listed struct {
	hourly   float64
	gpus     int
	memoryGB int64
}

type regionFlavors struct {
	byName map[string]flavor
	read   time.Time
}

// Provider is one OVH project.
type Provider struct {
	client     *goovh.Client
	endpoint   string
	project    string
	subsidiary string
	// prefix marks the instances this cluster's controller created. The
	// instance API has no tags, so the mark is in the name. A project can be
	// shared, and every cleanup path acts on what List returns.
	prefix string

	mu          sync.Mutex
	flavors     map[string]regionFlavors
	flavorNames map[string]string
	images      map[string]string
	prices      map[string]listed
	pricesRead  time.Time
	now         func() time.Time
}

// New returns a provider for the project, or an error naming what is missing.
func New(cfg Config) (*Provider, error) {
	var missing []string
	for name, value := range map[string]string{
		"OVH_ENDPOINT": cfg.Endpoint, "OVH_APPLICATION_KEY": cfg.ApplicationKey,
		"OVH_APPLICATION_SECRET": cfg.ApplicationSecret, "OVH_CONSUMER_KEY": cfg.ConsumerKey, "OVH_PROJECT": cfg.Project,
	} {
		if value == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}
	// "a" and "a--b" would otherwise each see the other's machines as theirs.
	if strings.Contains(cfg.ClusterName, "--") {
		return nil, fmt.Errorf("cluster name %q must not contain \"--\": it separates the cluster from the machine in OVH instance names", cfg.ClusterName)
	}
	client, err := goovh.NewClient(cfg.Endpoint, cfg.ApplicationKey, cfg.ApplicationSecret, cfg.ConsumerKey)
	if err != nil {
		return nil, err
	}
	client.Timeout = 60 * time.Second
	subsidiary := cfg.Subsidiary
	if subsidiary == "" {
		subsidiary = subsidiaries[cfg.Endpoint]
	}
	if subsidiary == "" {
		subsidiary = "FR"
	}
	return &Provider{
		client: client, endpoint: cfg.Endpoint, project: cfg.Project, subsidiary: subsidiary,
		prefix:  "byon-" + cfg.ClusterName + "--",
		flavors: map[string]regionFlavors{}, flavorNames: map[string]string{}, images: map[string]string{},
		now: time.Now,
	}, nil
}

func (p *Provider) Type() string { return Type }

func (p *Provider) Identity() string { return "ovh:" + p.endpoint + "/" + p.project }

func (p *Provider) path(format string, args ...any) string {
	return "/cloud/project/" + url.PathEscape(p.project) + fmt.Sprintf(format, args...)
}

func status(err error) int {
	var value goovh.APIError
	if errors.As(err, &value) {
		return value.Code
	}
	var pointer *goovh.APIError
	if errors.As(err, &pointer) {
		return pointer.Code
	}
	return 0
}

// regionCatalog is the region's Linux flavors by name.
func (p *Provider) regionCatalog(ctx context.Context, region string) (map[string]flavor, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cached, ok := p.flavors[region]; ok && p.now().Sub(cached.read) < flavorTTL {
		return cached.byName, nil
	}
	var all []flavor
	if err := p.client.GetWithContext(ctx, p.path("/flavor?region=%s", url.QueryEscape(region)), &all); err != nil {
		return nil, fmt.Errorf("listing OVH flavors in %s, %w", region, err)
	}
	byName := map[string]flavor{}
	for _, f := range all {
		// The same list carries Windows variants of every flavor.
		if f.OSType != "" && f.OSType != "linux" {
			continue
		}
		byName[f.Name] = f
		p.flavorNames[f.ID] = f.Name
	}
	p.flavors[region] = regionFlavors{byName: byName, read: p.now()}
	return byName, nil
}

// priceList is the public catalog by flavor name. It needs no credentials.
func (p *Provider) priceList(ctx context.Context) (map[string]listed, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.prices != nil && p.now().Sub(p.pricesRead) < catalogTTL {
		return p.prices, nil
	}
	var c catalog
	if err := p.client.GetUnAuthWithContext(ctx, "/order/catalog/public/cloud?ovhSubsidiary="+url.QueryEscape(p.subsidiary), &c); err != nil {
		if p.prices != nil {
			// A stale price beats offering nothing.
			return p.prices, nil
		}
		return nil, fmt.Errorf("reading the OVH price catalog, %w", err)
	}
	prices := map[string]listed{}
	for _, addon := range c.Addons {
		name, ok := strings.CutSuffix(addon.PlanCode, ".consumption")
		if !ok {
			continue
		}
		var entry listed
		for _, pricing := range addon.Pricings {
			if pricing.IntervalUnit == "hour" {
				// Hundred-millionths of the currency unit.
				entry.hourly = float64(pricing.Price) / 1e8
			}
		}
		if addon.Blobs != nil && addon.Blobs.Technical != nil {
			if addon.Blobs.Technical.GPU != nil {
				entry.gpus = addon.Blobs.Technical.GPU.Number
			}
			if addon.Blobs.Technical.Memory != nil {
				entry.memoryGB = addon.Blobs.Technical.Memory.Size
			}
		}
		if entry.hourly > 0 {
			prices[name] = entry
		}
	}
	p.prices, p.pricesRead = prices, p.now()
	return prices, nil
}

// imageID resolves the image by name in one region: the same name is a
// different id in each.
func (p *Provider) imageID(ctx context.Context, region, name string) (string, error) {
	key := region + "/" + name
	p.mu.Lock()
	defer p.mu.Unlock()
	if id, ok := p.images[key]; ok {
		return id, nil
	}
	var images []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := p.client.GetWithContext(ctx, p.path("/image?region=%s&osType=linux", url.QueryEscape(region)), &images); err != nil {
		return "", fmt.Errorf("listing OVH images in %s, %w", region, err)
	}
	for _, image := range images {
		if strings.Contains(strings.ToLower(image.Name), strings.ToLower(name)) {
			p.images[key] = image.ID
			return image.ID, nil
		}
	}
	return "", fmt.Errorf("image %q matches no Linux image in %s", name, region)
}

// Validate resolves the image, which also proves the credentials, the
// project and the region in one authenticated call.
func (p *Provider) Validate(ctx context.Context, place providers.Place) error {
	if _, err := p.imageID(ctx, place.Region, place.Image); err != nil {
		return err
	}
	flavors, err := p.regionCatalog(ctx, place.Region)
	if err != nil {
		return err
	}
	if len(flavors) == 0 {
		return fmt.Errorf("region %q: OVH offers no flavor there", place.Region)
	}
	return nil
}

func (p *Provider) Flavors(ctx context.Context, region string, gpu bool) ([]providers.Flavor, error) {
	byName, err := p.regionCatalog(ctx, region)
	if err != nil {
		return nil, err
	}
	prices, err := p.priceList(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]providers.Flavor, 0, len(byName))
	for name, f := range byName {
		// OVH's `available` flag is not read. A flavor it marks unavailable
		// is listed and asked for like any other: the answer to the request
		// is the truth, and the flag is only re-read with this catalog.
		price, ok := prices[name]
		if !ok {
			// No price means no way to rank it, and a price of zero would
			// win every comparison.
			continue
		}
		gpus := price.gpus
		if gpus == 0 {
			gpus = gpuPerFlavor[name]
		}
		if !gpu {
			// Without the driver Kubernetes sees no device.
			gpus = 0
		}
		out = append(out, providers.Flavor{Name: name, CPU: f.VCPUs, MemoryBytes: memoryBytes(f, price), GPUs: gpus, HourlyPrice: price.hourly})
	}
	return out, nil
}

// memoryBytes prefers the catalog, which is in GB. The flavor API's `ram` has
// been seen in GB (d2-4 reports 4) where its documentation says MB; reading
// it wrong made every machine look smaller than the reserve. (bitten)
func memoryBytes(f flavor, price listed) int64 {
	switch {
	case price.memoryGB > 0:
		return price.memoryGB * 1000 * 1000 * 1000
	case f.RAM >= 1000:
		return f.RAM * 1000 * 1000
	}
	return f.RAM * 1000 * 1000 * 1000
}

func (p *Provider) Create(ctx context.Context, in providers.CreateInput) (*providers.Machine, error) {
	name, flavorName := in.Name, in.Flavor
	byName, err := p.regionCatalog(ctx, in.Region)
	if err != nil {
		return nil, err
	}
	f, ok := byName[flavorName]
	if !ok {
		return nil, &providers.Refusal{Kind: providers.Fault, Err: fmt.Errorf("flavor %s is not offered in %s", flavorName, in.Region)}
	}
	image, err := p.imageID(ctx, in.Region, in.Image)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"flavorId": f.ID,
		"imageId":  image,
		"region":   in.Region,
		// Not the machine's identity: k3s and Liqo are named explicitly in
		// the cloud-config, so the prefix costs nothing but the hostname.
		"name": p.prefix + name,
		// Raw, where Vultr wants base64.
		"userData":       in.UserData,
		"monthlyBilling": false,
	}
	var created instance
	if err := p.client.PostWithContext(ctx, p.path("/instance"), payload, &created); err != nil {
		return nil, refusal(err)
	}
	if created.ID == "" {
		return nil, fmt.Errorf("OVH accepted the create for %s but returned no instance id", name)
	}
	m := p.machine(&created)
	// The create response does not always echo what was asked for.
	m.Name, m.Flavor, m.Region = name, flavorName, in.Region
	return m, nil
}

// refusal sorts a failed create. An error that is not an OVH answer at all is
// returned as it is: the API could not be reached.
func refusal(err error) error {
	code := status(err)
	if code == 0 {
		return err
	}
	if code == http.StatusUnauthorized || code == http.StatusForbidden {
		return &providers.Refusal{Kind: providers.Auth, Err: fmt.Errorf("OVH rejected the credentials (a consumer key must be validated once in a browser before it works), %w", err)}
	}
	message := strings.ToLower(err.Error())
	for _, hint := range capacityHints {
		if strings.Contains(message, hint) {
			return &providers.Refusal{Kind: providers.Capacity, Err: err}
		}
	}
	return &providers.Refusal{Kind: providers.Fault, Err: err}
}

func (p *Provider) machine(i *instance) *providers.Machine {
	m := &providers.Machine{ID: i.ID, Name: strings.TrimPrefix(i.Name, p.prefix), Region: i.Region, IP: publicIPv4(i)}
	// OVH accepts a create it cannot place and reports the failure here,
	// seconds later, with no reason attached; "no host with room for this
	// flavor" is the usual one. The instance never gets an address and
	// never leaves this state. (bitten)
	if strings.EqualFold(i.Status, "ERROR") {
		m.Failed = "OVH reports the instance in status ERROR: it could not be built (usually no capacity for the flavor in the region; OpenStack Horizon shows the fault)"
	}
	if i.Flavor != nil {
		m.Flavor = i.Flavor.Name
	} else {
		p.mu.Lock()
		m.Flavor = p.flavorNames[i.FlavorID]
		p.mu.Unlock()
	}
	// RFC 3339 in UTC. A local-time parse is off by the pod's offset and
	// moves every age-based deadline with it. (bitten)
	if created, err := time.Parse(time.RFC3339, i.Created); err == nil {
		m.Created = created
	}
	return m
}

// publicIPv4 is the address the hub will dial. Filtering on both type and
// version matters: picking blindly can yield a vRack or IPv6 address, either
// of which times out rather than fails. It mirrors is_routable() in
// provision.sh, because the machine puts its own choice in its serving
// certificate. (bitten)
func publicIPv4(i *instance) string {
	for _, address := range i.IPAddresses {
		if address.Version != 4 || address.Type != "public" {
			continue
		}
		ip := net.ParseIP(address.IP).To4()
		if ip == nil || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}
		return address.IP
	}
	return ""
}

func (p *Provider) Get(ctx context.Context, id string) (*providers.Machine, error) {
	var i instance
	err := p.client.GetWithContext(ctx, p.path("/instance/%s", url.PathEscape(id)), &i)
	if status(err) == http.StatusNotFound {
		return nil, providers.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	// OpenStack keeps a deleted server readable for a while.
	if strings.EqualFold(i.Status, "DELETED") {
		return nil, providers.ErrNotFound
	}
	return p.machine(&i), nil
}

// List asks without a region, which is every region of the project: a
// machine rented somewhere a NodeClass no longer names must still be seen.
func (p *Provider) List(ctx context.Context) ([]*providers.Machine, error) {
	var all []instance
	if err := p.client.GetWithContext(ctx, p.path("/instance"), &all); err != nil {
		return nil, fmt.Errorf("listing OVH instances, %w", err)
	}
	var out []*providers.Machine
	for idx := range all {
		i := &all[idx]
		if !strings.HasPrefix(i.Name, p.prefix) || strings.EqualFold(i.Status, "DELETED") {
			continue
		}
		out = append(out, p.machine(i))
	}
	return out, nil
}

func (p *Provider) Delete(ctx context.Context, id string) error {
	err := p.client.DeleteWithContext(ctx, p.path("/instance/%s", url.PathEscape(id)), nil)
	if status(err) == http.StatusNotFound {
		return nil
	}
	return err
}
