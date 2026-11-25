package vultr

import (
	"context"
	"errors"
	"fmt"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers"
)

// Type is the ProviderAccount type this package serves.
const Type = "vultr"

// Renter is the Vultr account in the shape the CloudProvider rents through.
type Renter struct {
	p *Provider
}

func NewRenter(p *Provider) *Renter { return &Renter{p: p} }

func (r *Renter) Type() string { return Type }

func (r *Renter) Identity() string { return r.p.identity }

func (r *Renter) Validate(ctx context.Context, place providers.Place) error {
	known, err := r.p.HasRegion(ctx, place.Region)
	if err != nil {
		return err
	}
	if !known {
		return fmt.Errorf("region %q: Vultr sells no plan there", place.Region)
	}
	_, err = r.p.OSID(ctx, place.Image)
	return err
}

func (r *Renter) Flavors(ctx context.Context, region string, gpu bool) ([]providers.Flavor, error) {
	flavors, err := r.p.Flavors(ctx, region, gpu)
	if err != nil {
		return nil, err
	}
	out := make([]providers.Flavor, 0, len(flavors))
	for _, f := range flavors {
		out = append(out, providers.Flavor{
			Name: f.Name, CPU: f.CPU, GPUs: f.GPUs, HourlyPrice: f.HourlyPrice,
			// Vultr's "MB" taken as decimal megabytes, as the Python
			// operator does: the smaller reading, and a real machine
			// reports less than its nominal memory anyway.
			MemoryBytes: f.MemoryMB * 1000 * 1000,
		})
	}
	return out, nil
}

func (r *Renter) Create(ctx context.Context, in providers.CreateInput) (*providers.Machine, error) {
	osID, err := r.p.OSID(ctx, in.Image)
	if err != nil {
		return nil, err
	}
	inst, err := r.p.Create(ctx, CreateInput{Name: in.Name, Plan: in.Flavor, Region: in.Region, OSID: osID, UserData: in.UserData})
	if err != nil {
		return nil, refusal(err)
	}
	return machine(inst), nil
}

// refusal sorts a failed create. Vultr's own text is the diagnosis ("open a
// support request for access", "invalid os_id"), so it is always passed on.
func refusal(err error) error {
	var apiErr *APIError
	switch {
	case !errors.As(err, &apiErr):
		return err
	case IsAuthError(err):
		return &providers.Refusal{Kind: providers.Auth, Err: fmt.Errorf("Vultr rejected the API key (check the key and its allowed IP addresses in the Vultr console), %w", err)}
	case IsCapacityError(err):
		return &providers.Refusal{Kind: providers.Capacity, Err: err}
	}
	return &providers.Refusal{Kind: providers.Fault, Err: err}
}

func machine(i *Instance) *providers.Machine {
	return &providers.Machine{ID: i.ID, Name: i.Name, Flavor: i.Plan, Region: i.Region, IP: i.IP, Created: i.Created}
}

func (r *Renter) Get(ctx context.Context, id string) (*providers.Machine, error) {
	inst, err := r.p.Get(ctx, id)
	if IsNotFound(err) {
		return nil, providers.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return machine(inst), nil
}

func (r *Renter) List(ctx context.Context) ([]*providers.Machine, error) {
	instances, err := r.p.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*providers.Machine, 0, len(instances))
	for _, inst := range instances {
		out = append(out, machine(inst))
	}
	return out, nil
}

func (r *Renter) Delete(ctx context.Context, id string) error {
	return r.p.Delete(ctx, id)
}
