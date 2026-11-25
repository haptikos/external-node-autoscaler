// Package accounts turns ProviderAccount objects into providers that can
// rent. Credentials are read from their Secrets when used, never at startup:
// an account added, fixed or re-keyed takes effect without a restart.
package accounts

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/apis/v1alpha1"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/ovh"
	"github.com/haptikos/external-node-autoscaler/karpenter-external/pkg/providers/vultr"
)

// Source is the accounts machines can be rented from, by ProviderAccount
// name.
type Source interface {
	// Get returns the account's provider, or why it cannot be used.
	Get(ctx context.Context, name string) (providers.Provider, error)
	// Names is every account, usable or not, in a stable order. Cleanup
	// must reach all of them, whatever NodeClasses name today.
	Names(ctx context.Context) ([]string, error)
}

// Static is a fixed set of accounts, for tests.
type Static map[string]providers.Provider

func (s Static) Get(_ context.Context, name string) (providers.Provider, error) {
	if p, ok := s[name]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("there is no ProviderAccount named %q", name)
}

func (s Static) Names(context.Context) ([]string, error) {
	names := make([]string, 0, len(s))
	for name := range s {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// Factory builds the provider for one account from its spec and the contents
// of its Secret.
type Factory func(account *v1alpha1.ProviderAccount, secret map[string][]byte) (providers.Provider, error)

// Factories is one Factory per ProviderAccount type. clusterName separates
// this cluster's machines from any other cluster renting from the same
// account.
func Factories(clusterName string) map[string]Factory {
	value := func(secret map[string][]byte, key string) string { return strings.TrimSpace(string(secret[key])) }
	return map[string]Factory{
		v1alpha1.TypeVultr: func(_ *v1alpha1.ProviderAccount, secret map[string][]byte) (providers.Provider, error) {
			token := value(secret, "VULTR_API_KEY")
			if token == "" {
				return nil, fmt.Errorf("the Secret has no key VULTR_API_KEY")
			}
			return vultr.NewRenter(vultr.New("", token, clusterName)), nil
		},
		v1alpha1.TypeOVH: func(account *v1alpha1.ProviderAccount, secret map[string][]byte) (providers.Provider, error) {
			spec := account.Spec.OVH
			if spec == nil {
				return nil, fmt.Errorf("spec.ovh is not set")
			}
			endpoint := spec.Endpoint
			if endpoint == "" {
				endpoint = "ovh-eu"
			}
			return ovh.New(ovh.Config{
				Endpoint: endpoint, Project: spec.Project, Subsidiary: spec.Subsidiary, ClusterName: clusterName,
				ApplicationKey:    value(secret, "OVH_APPLICATION_KEY"),
				ApplicationSecret: value(secret, "OVH_APPLICATION_SECRET"),
				ConsumerKey:       value(secret, "OVH_CONSUMER_KEY"),
			})
		},
	}
}

// How stale the view of accounts and Secrets may be. Karpenter asks for
// instance types every few seconds; the API server is not asked that often.
const (
	refreshAfter = 30 * time.Second
	// A name nobody has heard of is usually an account created a moment
	// ago, so it is looked for again sooner.
	refreshUnknownAfter = 2 * time.Second
)

type resolved struct {
	provider providers.Provider
	err      error
}

// built is a provider kept across refreshes. Providers cache catalogs, and
// one is only rebuilt when its account or its Secret actually changed.
type built struct {
	fingerprint string
	resolved
}

// Registry is the Source backed by the cluster.
type Registry struct {
	// Accounts may come from a cache. Secrets must not: a cached read of one
	// Secret starts a watch on all of them.
	Accounts  client.Reader
	Secrets   client.Reader
	Namespace string
	Factories map[string]Factory

	mu       sync.Mutex
	built    map[string]built
	snapshot map[string]resolved
	names    []string
	read     time.Time
	now      func() time.Time
}

func (r *Registry) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *Registry) Get(ctx context.Context, name string) (providers.Provider, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, known := r.snapshot[name]; known {
		if err := r.refresh(ctx, refreshAfter); err != nil {
			return nil, err
		}
	} else if err := r.refresh(ctx, refreshUnknownAfter); err != nil {
		return nil, err
	}
	got, ok := r.snapshot[name]
	if !ok {
		return nil, fmt.Errorf("there is no ProviderAccount named %q", name)
	}
	return got.provider, got.err
}

func (r *Registry) Names(ctx context.Context) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.refresh(ctx, refreshAfter); err != nil {
		return nil, err
	}
	return append([]string(nil), r.names...), nil
}

// Refresh drops what is remembered, so the next call reads the cluster. For
// the controller that reports on an account the moment it changes.
func (r *Registry) Refresh() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.read = time.Time{}
}

func (r *Registry) refresh(ctx context.Context, maxAge time.Duration) error {
	if r.snapshot != nil && r.clock().Sub(r.read) < maxAge {
		return nil
	}
	list := &v1alpha1.ProviderAccountList{}
	if err := r.Accounts.List(ctx, list); err != nil {
		return fmt.Errorf("listing provider accounts, %w", err)
	}
	// Oldest first: of two accounts on one real account, the one that was
	// there first keeps working.
	sort.Slice(list.Items, func(i, j int) bool {
		a, b := &list.Items[i], &list.Items[j]
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		return a.Name < b.Name
	})
	snapshot, kept, owner := map[string]resolved{}, map[string]built{}, map[string]string{}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		account := &list.Items[i]
		names = append(names, account.Name)
		b := r.build(ctx, account)
		kept[account.Name] = b
		entry := b.resolved
		if entry.err == nil {
			if first, taken := owner[entry.provider.Identity()]; taken {
				entry = resolved{err: fmt.Errorf("it is the same %s account as ProviderAccount %q; each real account may be configured once", account.Spec.Type, first)}
			} else {
				owner[entry.provider.Identity()] = account.Name
			}
		}
		snapshot[account.Name] = entry
	}
	sort.Strings(names)
	r.snapshot, r.built, r.names, r.read = snapshot, kept, names, r.clock()
	return nil
}

func (r *Registry) build(ctx context.Context, account *v1alpha1.ProviderAccount) built {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: r.Namespace, Name: account.Spec.CredentialsSecret}
	if err := r.Secrets.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			err = fmt.Errorf("there is no Secret %s in namespace %s", key.Name, key.Namespace)
		}
		return built{resolved: resolved{err: err}}
	}
	fingerprint := fmt.Sprintf("%s/%d/%s/%s", account.UID, account.Generation, secret.UID, secret.ResourceVersion)
	if old, ok := r.built[account.Name]; ok && old.fingerprint == fingerprint {
		return old
	}
	factory, ok := r.Factories[account.Spec.Type]
	if !ok {
		return built{fingerprint: fingerprint, resolved: resolved{err: fmt.Errorf("type %q is not one this controller can rent from", account.Spec.Type)}}
	}
	provider, err := factory(account, secret.Data)
	if err != nil {
		err = fmt.Errorf("Secret %s: %w", key.Name, err)
	}
	return built{fingerprint: fingerprint, resolved: resolved{provider: provider, err: err}}
}
