// Package providers is the contract between the Karpenter CloudProvider and a
// place machines can be rented. Everything provider-specific stays behind it:
// the CloudProvider picks a flavor on price and stock, and never learns how
// any one provider names a region, an image or an error. Nor does a provider
// learn what a NodeClass looks like: it is handed plain values.
package providers

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is what Get returns once the provider no longer has the
// machine.
var ErrNotFound = errors.New("the provider has no such machine")

// Flavor is one machine type as Kubernetes will see it.
type Flavor struct {
	Name        string
	CPU         int
	MemoryBytes int64
	// GPUs is NVIDIA devices Kubernetes will see. 0 for a CPU flavor, and
	// for a GPU flavor when the NodeClass does not install the driver.
	GPUs int
	// HourlyPrice in the provider's billing currency. Providers bill in
	// different currencies and nothing converts them: the comparison across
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
	// Failed is why the provider says this machine will never boot, in its
	// own words. The instance still exists and still has to be deleted.
	Failed string
}

// RefusalKind says why a provider said no, as far as the caller needs to know.
type RefusalKind int

const (
	// Fault: this flavor will not rent, for a reason someone has to read.
	Fault RefusalKind = iota
	// Capacity: no stock, or a quota. A market condition, not an error.
	Capacity
	// Auth: the credentials were rejected. No other flavor would fare
	// better at this provider.
	Auth
)

// Refusal is the provider answering and saying no. An error from Create that
// is NOT a Refusal means the provider could not be reached at all.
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
	// Type is the kind of provider ("vultr", "ovh").
	Type() string
	// Identity names the real account behind the credentials, without
	// revealing them. Two Providers with one identity see the same
	// machines, which must never be configured: each would take the
	// other's for its own.
	Identity() string
	// Validate is everything about a place that only the provider's API
	// can check.
	Validate(ctx context.Context, place Place) error
	// Flavors is what can be rented in region. gpu says whether the machine
	// will have the NVIDIA driver; without it no flavor reports a GPU.
	Flavors(ctx context.Context, region string, gpu bool) ([]Flavor, error)
	// Create rents one machine and boots it into in.UserData.
	Create(ctx context.Context, in CreateInput) (*Machine, error)
	// Get returns ErrNotFound once the machine is gone.
	Get(ctx context.Context, id string) (*Machine, error)
	// List returns ONLY machines this cluster's controller rented. Every
	// cleanup path acts on it, and an account can be shared.
	List(ctx context.Context) ([]*Machine, error)
	// Delete releases a machine. One that is already gone is not an error.
	Delete(ctx context.Context, id string) error
}
