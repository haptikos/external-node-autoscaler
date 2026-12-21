// Package hetzner rents servers from one Hetzner Cloud project, through the
// Hetzner Cloud REST API. An API token belongs to exactly one project.
package hetzner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/haptikos/external-node-autoscaler/src/pkg/providers"
)

// Type is the ProviderAccount type this package serves.
const Type = "hetzner"

const (
	// ClusterLabel marks this cluster's servers; List returns only those.
	ClusterLabel = "byon.haptikos.io/cluster"

	// MaxUserData is Hetzner's limit on user_data, in bytes.
	MaxUserData = 32 * 1024

	// provision.sh installs amd64 binaries; Arm (CAX) types cannot boot it.
	x86 = "x86"

	// Server types and locations change rarely; stock is tracked by the caller.
	catalogTTL = 30 * time.Minute
)

// Error codes that mean "not right now" rather than "never". Hetzner returns
// resource_limit_exceeded as a 403, so the code decides, not the status.
var capacityCodes = map[string]bool{
	"resource_unavailable":    true,
	"resource_limit_exceeded": true,
	"placement_error":         true,
	"unavailable":             true,
}

// Codes that mean the token is wrong; no other server type would do better.
var authCodes = map[string]bool{
	"unauthorized":   true,
	"forbidden":      true,
	"token_readonly": true,
}

type deprecation struct {
	UnavailableAfter string `json:"unavailable_after"`
}

// gone reports whether the deprecation has taken effect, so nothing can be
// created any more. An unparseable date reads as gone: the safe side.
func (d *deprecation) gone(now time.Time) bool {
	if d == nil {
		return false
	}
	after, err := time.Parse(time.RFC3339, d.UnavailableAfter)
	return err != nil || now.After(after)
}

type serverType struct {
	ID           int64        `json:"id"`
	Name         string       `json:"name"`
	Cores        int          `json:"cores"`
	Memory       float64      `json:"memory"`
	Architecture string       `json:"architecture"`
	Deprecation  *deprecation `json:"deprecation"`
	Prices       []struct {
		Location    string `json:"location"`
		PriceHourly struct {
			// Decimal strings, in EUR. Net matches what OVH and Vultr quote.
			Net string `json:"net"`
		} `json:"price_hourly"`
	} `json:"prices"`
	// Where the type is sold, with a per-location deprecation. Absent from
	// older API responses, in which case prices alone decide.
	Locations []struct {
		Name        string       `json:"name"`
		Deprecation *deprecation `json:"deprecation"`
	} `json:"locations"`
}

// hourly is the net hourly price in location, and whether it is sold there.
func (t *serverType) hourly(location string, now time.Time) (float64, bool) {
	if t.Deprecation.gone(now) {
		return 0, false
	}
	if t.Locations != nil {
		sold := false
		for _, l := range t.Locations {
			if l.Name == location && !l.Deprecation.gone(now) {
				sold = true
			}
		}
		if !sold {
			return 0, false
		}
	}
	for _, p := range t.Prices {
		if p.Location != location {
			continue
		}
		price, err := strconv.ParseFloat(p.PriceHourly.Net, 64)
		// Unpriced types cannot be ranked (zero would always win).
		return price, err == nil && price > 0
	}
	return 0, false
}

type server struct {
	ID        int64             `json:"id"`
	Name      string            `json:"name"`
	Status    string            `json:"status"`
	Created   string            `json:"created"`
	Labels    map[string]string `json:"labels"`
	PublicNet struct {
		IPv4 *struct {
			IP string `json:"ip"`
		} `json:"ipv4"`
	} `json:"public_net"`
	ServerType struct {
		Name string `json:"name"`
	} `json:"server_type"`
	// Hetzner is moving the location from under datacenter to the top level;
	// both are read.
	Location *struct {
		Name string `json:"name"`
	} `json:"location"`
	Datacenter *struct {
		Location struct {
			Name string `json:"name"`
		} `json:"location"`
	} `json:"datacenter"`
}

type image struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Deprecated  string `json:"deprecated"`
}

// Provider is one Hetzner Cloud project.
type Provider struct {
	client  *client
	cluster string
	// identity is a fingerprint of the token, which names one project.
	identity string

	mu        sync.Mutex
	types     []serverType
	typesRead time.Time
	locations map[string]bool
	locsRead  time.Time
	images    map[string]string
	now       func() time.Time
}

// New returns a provider for token's project. clusterName marks this
// cluster's servers with a label, so it must be a valid label value.
func New(apiURL, token, clusterName string) (*Provider, error) {
	if token == "" {
		return nil, fmt.Errorf("missing HCLOUD_TOKEN")
	}
	if clusterName == "" {
		return nil, fmt.Errorf("the cluster name is empty; it labels this cluster's Hetzner servers")
	}
	if errs := validation.IsValidLabelValue(clusterName); len(errs) > 0 {
		return nil, fmt.Errorf("cluster name %q cannot be a Hetzner label value: %s", clusterName, strings.Join(errs, "; "))
	}
	sum := sha256.Sum256([]byte(apiURL + "\x00" + token))
	return &Provider{
		client: newClient(apiURL, token), cluster: clusterName,
		identity: "hetzner:" + hex.EncodeToString(sum[:8]),
		images:   map[string]string{}, now: time.Now,
	}, nil
}

func (p *Provider) Type() string { return Type }

func (p *Provider) Identity() string { return p.identity }

func (p *Provider) serverTypes(ctx context.Context) ([]serverType, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.types != nil && p.now().Sub(p.typesRead) < catalogTTL {
		return p.types, nil
	}
	var types []serverType
	err := p.client.getAll(ctx, "/server_types", nil, func(page []byte) error {
		var body struct {
			ServerTypes []serverType `json:"server_types"`
		}
		if err := json.Unmarshal(page, &body); err != nil {
			return err
		}
		types = append(types, body.ServerTypes...)
		return nil
	})
	if err != nil {
		// A stale catalog beats none.
		if p.types != nil {
			log.FromContext(ctx).Error(err, "refreshing the Hetzner server types failed; using the previous list")
			return p.types, nil
		}
		return nil, fmt.Errorf("listing Hetzner server types, %w", err)
	}
	p.types, p.typesRead = types, p.now()
	return types, nil
}

func (p *Provider) knownLocations(ctx context.Context) (map[string]bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.locations != nil && p.now().Sub(p.locsRead) < catalogTTL {
		return p.locations, nil
	}
	known := map[string]bool{}
	err := p.client.getAll(ctx, "/locations", nil, func(page []byte) error {
		var body struct {
			Locations []struct {
				Name string `json:"name"`
			} `json:"locations"`
		}
		if err := json.Unmarshal(page, &body); err != nil {
			return err
		}
		for _, l := range body.Locations {
			known[l.Name] = true
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing Hetzner locations, %w", err)
	}
	p.locations, p.locsRead = known, p.now()
	return known, nil
}

// imageName resolves an image by substring of its description ("Ubuntu
// 24.04") or name ("ubuntu-24.04"), cached. Images are global, not per
// location. The name, not the id, is what Create sends: it is stable.
func (p *Provider) imageName(ctx context.Context, want string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if name, ok := p.images[want]; ok {
		return name, nil
	}
	var matches []image
	query := url.Values{"type": {"system"}, "architecture": {x86}, "status": {"available"}}
	err := p.client.getAll(ctx, "/images", query, func(page []byte) error {
		var body struct {
			Images []image `json:"images"`
		}
		if err := json.Unmarshal(page, &body); err != nil {
			return err
		}
		needle := strings.ToLower(want)
		for _, i := range body.Images {
			if i.Deprecated != "" {
				continue
			}
			if strings.Contains(strings.ToLower(i.Description), needle) || strings.Contains(strings.ToLower(i.Name), needle) {
				matches = append(matches, i)
			}
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("listing Hetzner images, %w", err)
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("image %q matches no Hetzner system image", want)
	}
	chosen := matches[0]
	for _, m := range matches {
		if strings.EqualFold(m.Description, want) || strings.EqualFold(m.Name, want) {
			chosen = m
			break
		}
	}
	if len(matches) > 1 && !strings.EqualFold(chosen.Description, want) && !strings.EqualFold(chosen.Name, want) {
		log.FromContext(ctx).Info("image matches more than one Hetzner image; using the first. Make the name more specific to pin one",
			"image", want, "matches", len(matches), "using", chosen.Name)
	}
	p.images[want] = chosen.Name
	return chosen.Name, nil
}

// Validate checks the location and resolves the image, which also checks
// the token.
func (p *Provider) Validate(ctx context.Context, place providers.Place) error {
	known, err := p.knownLocations(ctx)
	if err != nil {
		return err
	}
	if !known[place.Region] {
		return fmt.Errorf("region %q: Hetzner has no such location (fsn1, nbg1, hel1, ash, hil, sin...)", place.Region)
	}
	if _, err := p.imageName(ctx, place.Image); err != nil {
		return err
	}
	flavors, err := p.Flavors(ctx, place.Region, false)
	if err != nil {
		return err
	}
	if len(flavors) == 0 {
		return fmt.Errorf("region %q: Hetzner sells no x86 server type there", place.Region)
	}
	return nil
}

// Flavors is the x86 server types sold in region. Hetzner Cloud has no GPU
// types, so gpu changes nothing.
func (p *Provider) Flavors(ctx context.Context, region string, _ bool) ([]providers.Flavor, error) {
	types, err := p.serverTypes(ctx)
	if err != nil {
		return nil, err
	}
	now := p.now()
	var out []providers.Flavor
	for i := range types {
		t := &types[i]
		if t.Architecture != x86 {
			continue
		}
		price, ok := t.hourly(region, now)
		if !ok {
			continue
		}
		out = append(out, providers.Flavor{
			Name: t.Name, CPU: t.Cores, HourlyPrice: price,
			// GB as decimal: the smaller, safer reading.
			MemoryBytes: int64(t.Memory * 1000 * 1000 * 1000),
		})
	}
	return out, nil
}

func (p *Provider) Create(ctx context.Context, in providers.CreateInput) (*providers.Machine, error) {
	if len(in.UserData) > MaxUserData {
		return nil, &providers.Refusal{Kind: providers.Fault, Err: fmt.Errorf("the cloud-config for %s is %d bytes; Hetzner accepts at most %d", in.Name, len(in.UserData), MaxUserData)}
	}
	imageName, err := p.imageName(ctx, in.Image)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		// The NodeClaim's name, verbatim: teardown relies on it.
		"name":        in.Name,
		"server_type": in.Flavor,
		"location":    in.Region,
		"image":       imageName,
		// Raw, like OVH; Vultr wants base64.
		"user_data": in.UserData,
		"labels":    map[string]string{ClusterLabel: p.cluster},
		// The hub dials IPv4. SSH keys are in the cloud-config.
		"public_net":         map[string]any{"enable_ipv4": true, "enable_ipv6": false},
		"start_after_create": true,
	}
	var body struct {
		Server server `json:"server"`
	}
	err = p.client.do(ctx, http.MethodPost, "/servers", nil, payload, &body)
	if apiErr := apiError(err); apiErr != nil && apiErr.Code == "uniqueness_error" {
		// Names are unique per project. A retried create whose first attempt
		// went through finds its own server; anything else is a real clash.
		if existing, findErr := p.byName(ctx, in.Name); findErr == nil && existing != nil {
			return existing, nil
		}
	}
	if err != nil {
		return nil, refusal(err)
	}
	if body.Server.ID == 0 {
		return nil, fmt.Errorf("Hetzner accepted the create for %s but returned no server id", in.Name)
	}
	m := p.machine(&body.Server)
	// The create response does not always echo what was asked for.
	m.Name, m.Flavor, m.Region = in.Name, in.Flavor, in.Region
	return m, nil
}

// byName returns this cluster's server called name, or nil.
func (p *Provider) byName(ctx context.Context, name string) (*providers.Machine, error) {
	var body struct {
		Servers []server `json:"servers"`
	}
	if err := p.client.do(ctx, http.MethodGet, "/servers", url.Values{"name": {name}}, nil, &body); err != nil {
		return nil, err
	}
	for i := range body.Servers {
		if body.Servers[i].Name == name && body.Servers[i].Labels[ClusterLabel] == p.cluster {
			return p.machine(&body.Servers[i]), nil
		}
	}
	return nil, nil
}

// refusal sorts a failed create, keeping Hetzner's message. An error that is
// not a Hetzner answer at all, or a rate limit, is returned as it is: try
// again later.
func refusal(err error) error {
	apiErr := apiError(err)
	switch {
	case apiErr == nil, apiErr.Code == "rate_limit_exceeded":
		return err
	case authCodes[apiErr.Code], apiErr.Status == http.StatusUnauthorized:
		return &providers.Refusal{Kind: providers.Auth, Err: fmt.Errorf("Hetzner rejected the API token (it must be a Read & Write token of the project), %w", err)}
	case capacityCodes[apiErr.Code], apiErr.Status == http.StatusServiceUnavailable:
		return &providers.Refusal{Kind: providers.Capacity, Err: err}
	}
	return &providers.Refusal{Kind: providers.Fault, Err: err}
}

func (p *Provider) machine(s *server) *providers.Machine {
	m := &providers.Machine{ID: strconv.FormatInt(s.ID, 10), Name: s.Name, Flavor: s.ServerType.Name}
	switch {
	case s.Location != nil && s.Location.Name != "":
		m.Region = s.Location.Name
	case s.Datacenter != nil:
		m.Region = s.Datacenter.Location.Name
	}
	if s.PublicNet.IPv4 != nil {
		m.IP = publicIPv4(s.PublicNet.IPv4.IP)
	}
	// Unknown reads as "now", the safe side for timeouts.
	m.Created = p.now()
	if created, err := time.Parse(time.RFC3339, s.Created); err == nil {
		m.Created = created
	}
	return m
}

// publicIPv4 is the address the hub dials, or "". Must match is_routable()
// in provision.sh, which puts it in the serving certificate.
func publicIPv4(addr string) string {
	ip := net.ParseIP(strings.TrimSpace(addr)).To4()
	if ip == nil || ip.IsUnspecified() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return ""
	}
	return ip.String()
}

func (p *Provider) Get(ctx context.Context, id string) (*providers.Machine, error) {
	var body struct {
		Server server `json:"server"`
	}
	err := p.client.do(ctx, http.MethodGet, "/servers/"+url.PathEscape(id), nil, nil, &body)
	if isNotFound(err) {
		return nil, providers.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return p.machine(&body.Server), nil
}

// List returns this cluster's servers in every location. The label is
// checked here too: the result drives deletion.
func (p *Provider) List(ctx context.Context) ([]*providers.Machine, error) {
	var out []*providers.Machine
	query := url.Values{"label_selector": {ClusterLabel + "==" + p.cluster}}
	err := p.client.getAll(ctx, "/servers", query, func(page []byte) error {
		var body struct {
			Servers []server `json:"servers"`
		}
		if err := json.Unmarshal(page, &body); err != nil {
			return err
		}
		for i := range body.Servers {
			if body.Servers[i].Labels[ClusterLabel] == p.cluster {
				out = append(out, p.machine(&body.Servers[i]))
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing Hetzner servers, %w", err)
	}
	return out, nil
}

// Delete releases the server. Already gone is not an error.
func (p *Provider) Delete(ctx context.Context, id string) error {
	err := p.client.do(ctx, http.MethodDelete, "/servers/"+url.PathEscape(id), nil, nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}
