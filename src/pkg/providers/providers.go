// Package providers is the interface between the CloudProvider and a cloud.
// Everything provider-specific stays behind it.
package providers

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is returned by Get once the machine is gone.
var ErrNotFound = errors.New("the provider has no such machine")

// Flavor is one machine type as Kubernetes will see it.
type Flavor struct {
	Name        string
	CPU         int
	MemoryBytes int64
	// GPUs Kubernetes will see: 0 without the NVIDIA driver.
	GPUs int
	// HourlyPrice in the provider's currency, unconverted, so comparing
	// providers is approximate.
	HourlyPrice float64
}

// Machine is one rented machine.
type Machine struct {
	ID string
	// Name is the NodeClaim's name, whatever the provider calls the instance.
	Name   string
	Flavor string
	Region string
	// IP is the address the hub dials. Empty is normal for a fresh machine.
	IP      string
	Created time.Time
	// Failed is the provider's reason the machine will never boot. It still
	// has to be deleted.
	Failed string
}

// RefusalKind says why a provider said no, as far as the caller needs to know.
type RefusalKind int

const (
	// Fault: this flavor will not rent, for a reason someone has to read.
	Fault RefusalKind = iota
	// Capacity: no stock, or a quota. A market condition, not an error.
	Capacity
	// Auth: credentials rejected; no other flavor would do better.
	Auth
)

// Refusal is the provider saying no. Any other Create error means it could
// not be reached.
type Refusal struct {
	Kind RefusalKind
	Err  error
}

func (r *Refusal) Error() string { return r.Err.Error() }
func (r *Refusal) Unwrap() error { return r.Err }

// Place is where to rent and what to boot: one rentFrom entry of a NodeClass.
type Place struct {
	Region string
	// Image is matched by name against what the provider offers there.
	Image string
}

// CreateInput is one machine to rent.
type CreateInput struct {
	// Name is the machine's identity everywhere.
	Name   string
	Flavor string
	Place
	// UserData is a raw cloud-config document.
	UserData string
}

// Provider is one account at one cloud.
type Provider interface {
	// Type is the kind of provider ("vultr", "ovh", "hetzner").
	Type() string
	// Identity names the real account without revealing credentials. Two
	// Providers with one identity would take each other's machines.
	Identity() string
	// Validate checks a place against the provider's API.
	Validate(ctx context.Context, place Place) error
	// Flavors is what can be rented in region. Without gpu (the NVIDIA
	// driver) no flavor reports a GPU.
	Flavors(ctx context.Context, region string, gpu bool) ([]Flavor, error)
	// Create rents one machine and boots it into in.UserData.
	Create(ctx context.Context, in CreateInput) (*Machine, error)
	// Get returns ErrNotFound once the machine is gone.
	Get(ctx context.Context, id string) (*Machine, error)
	// List returns only this cluster's machines; accounts can be shared.
	List(ctx context.Context) ([]*Machine, error)
	// Delete releases a machine. One that is already gone is not an error.
	Delete(ctx context.Context, id string) error
}
