package accounts

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/haptikos/external-node-autoscaler/src/pkg/apis/v1alpha1"
	"github.com/haptikos/external-node-autoscaler/src/pkg/providers"
)

var ctx = context.Background()

const namespace = "external-node-autoscaler"

// stub is a provider that is nothing but the key it was built from.
type stub struct {
	providers.Provider
	key string
}

func (s *stub) Identity() string { return "stub:" + s.key }

func account(name, secret string, age time.Duration) *v1alpha1.ProviderAccount {
	return &v1alpha1.ProviderAccount{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(time.Unix(1_700_000_000, 0).Add(-age))},
		Spec:       v1alpha1.ProviderAccountSpec{Type: v1alpha1.TypeVultr, CredentialsSecret: secret},
	}
}

func secret(name, key string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Data: map[string][]byte{"VULTR_API_KEY": []byte(key)}}
}

func registry(objects ...client.Object) (*Registry, client.Client, *time.Time) {
	kube := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objects...).Build()
	now := time.Unix(1_700_000_000, 0)
	return &Registry{
		Accounts: kube, Secrets: kube, Namespace: namespace, now: func() time.Time { return now },
		Factories: map[string]Factory{v1alpha1.TypeVultr: func(_ *v1alpha1.ProviderAccount, data map[string][]byte) (providers.Provider, error) {
			return &stub{key: string(data["VULTR_API_KEY"])}, nil
		}},
	}, kube, &now
}

func TestAnAccountIsBuiltFromItsSecret(t *testing.T) {
	r, _, _ := registry(account("main", "main-key", 0), secret("main-key", "k1"))
	p, err := r.Get(ctx, "main")
	if err != nil || p.(*stub).key != "k1" {
		t.Fatalf("provider = %v, err = %v", p, err)
	}
	if names, _ := r.Names(ctx); len(names) != 1 || names[0] != "main" {
		t.Errorf("names = %v", names)
	}
}

func TestAnUnknownAccountAndAMissingSecretSayWhatIsMissing(t *testing.T) {
	r, _, _ := registry(account("main", "main-key", 0))
	if _, err := r.Get(ctx, "other"); err == nil || !strings.Contains(err.Error(), `"other"`) {
		t.Errorf("unknown account: err = %v", err)
	}
	if _, err := r.Get(ctx, "main"); err == nil || !strings.Contains(err.Error(), "no Secret main-key in namespace "+namespace) {
		t.Errorf("missing secret: err = %v", err)
	}
	// Still listed: cleanup must know the account exists even when it
	// cannot be used.
	if names, _ := r.Names(ctx); len(names) != 1 {
		t.Errorf("names = %v", names)
	}
}

// The reason credentials are not read at startup: fixing a Secret must be
// enough.
func TestASecretAddedOrChangedLaterTakesEffectWithoutARestart(t *testing.T) {
	r, kube, now := registry(account("main", "main-key", 0))
	if _, err := r.Get(ctx, "main"); err == nil {
		t.Fatal("usable without its Secret")
	}
	if err := kube.Create(ctx, secret("main-key", "k1")); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(refreshAfter + time.Second)
	first, err := r.Get(ctx, "main")
	if err != nil {
		t.Fatalf("after the Secret was created: %v", err)
	}

	// Unchanged: the same provider, with whatever it has cached.
	*now = now.Add(refreshAfter + time.Second)
	if again, _ := r.Get(ctx, "main"); again != first {
		t.Error("the provider was rebuilt though nothing changed")
	}

	changed := &corev1.Secret{}
	if err := kube.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "main-key"}, changed); err != nil {
		t.Fatal(err)
	}
	changed.Data["VULTR_API_KEY"] = []byte("k2")
	if err := kube.Update(ctx, changed); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(refreshAfter + time.Second)
	if p, _ := r.Get(ctx, "main"); p.(*stub).key != "k2" {
		t.Errorf("still using key %q", p.(*stub).key)
	}
}

// Two accounts on one real account would each list the other's machines as
// its own.
func TestTheSameRealAccountTwiceIsRefusedForTheNewerOne(t *testing.T) {
	r, _, _ := registry(
		account("newer", "key-b", time.Minute), account("older", "key-a", time.Hour),
		secret("key-a", "same"), secret("key-b", "same"),
	)
	if _, err := r.Get(ctx, "older"); err != nil {
		t.Errorf("older: %v", err)
	}
	if _, err := r.Get(ctx, "newer"); err == nil || !strings.Contains(err.Error(), `"older"`) {
		t.Errorf("newer: err = %v, want it to name the account it duplicates", err)
	}
}

func TestTheRealFactoriesNameAMissingKey(t *testing.T) {
	factories := Factories("hub")
	if _, err := factories[v1alpha1.TypeVultr](account("v", "s", 0), map[string][]byte{}); err == nil || !strings.Contains(err.Error(), "VULTR_API_KEY") {
		t.Errorf("vultr: err = %v", err)
	}
	ovhAccount := account("o", "s", 0)
	ovhAccount.Spec.Type = v1alpha1.TypeOVH
	ovhAccount.Spec.OVH = &v1alpha1.OVHAccount{Project: "0123"}
	_, err := factories[v1alpha1.TypeOVH](ovhAccount, map[string][]byte{"OVH_APPLICATION_KEY": []byte("ak")})
	if err == nil || !strings.Contains(err.Error(), "OVH_CONSUMER_KEY") || strings.Contains(err.Error(), "OVH_PROJECT") {
		t.Errorf("ovh: err = %v, want the missing keys and not the project, which is set", err)
	}
	p, err := factories[v1alpha1.TypeOVH](ovhAccount, map[string][]byte{
		"OVH_APPLICATION_KEY": []byte("ak"), "OVH_APPLICATION_SECRET": []byte("as"), "OVH_CONSUMER_KEY": []byte("ck\n"),
	})
	if err != nil || p.Type() != v1alpha1.TypeOVH || p.Identity() != "ovh:ovh-eu/0123" {
		t.Errorf("ovh: provider = %v, err = %v", p, err)
	}
	hetznerAccount := account("h", "s", 0)
	hetznerAccount.Spec.Type = v1alpha1.TypeHetzner
	if _, err := factories[v1alpha1.TypeHetzner](hetznerAccount, map[string][]byte{}); err == nil || !strings.Contains(err.Error(), "HCLOUD_TOKEN") {
		t.Errorf("hetzner: err = %v", err)
	}
	p, err = factories[v1alpha1.TypeHetzner](hetznerAccount, map[string][]byte{"HCLOUD_TOKEN": []byte("token\n")})
	if err != nil || p.Type() != v1alpha1.TypeHetzner || !strings.HasPrefix(p.Identity(), "hetzner:") {
		t.Errorf("hetzner: provider = %v, err = %v", p, err)
	}
}
