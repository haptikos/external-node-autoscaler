// Package fake is a stand-in for the Vultr API, holding real state, for tests
// that need the provider's actual HTTP path exercised.
package fake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
)

// The plans are ABRIDGED FROM THE LIVE /v2/plans RESPONSE, not invented. They
// keep the real field names and the real value shapes, including gpu_count
// arriving as a STRING, and as a FRACTION.
var (
	// `gpu_brand: "none"` is on every non-GPU plan, which is why it cannot
	// be used as a truthiness test.
	PlanCPU  = Plan{"id": "vc2-2c-4gb", "vcpu_count": 2, "ram": 4096, "monthly_cost": 20, "hourly_cost": 0.03, "type": "vc2", "gpu_brand": "none", "locations": []string{"ewr", "lax"}}
	PlanCPU4 = Plan{"id": "vc2-4c-8gb", "vcpu_count": 4, "ram": 8192, "monthly_cost": 40, "hourly_cost": 0.06, "type": "vc2", "gpu_brand": "none", "locations": []string{"ewr", "lax"}}
	// vcg: Cloud GPU. Carries a count, and it is a whole one here.
	PlanGPU = Plan{"id": "vcg-l40s-16c-180g-48vram", "vcpu_count": 16, "ram": 184320, "monthly_cost": 1220, "type": "vcg", "gpu_brand": "NVIDIA", "gpu_type": "NVIDIA_L40S", "gpu_vram_gb": 48, "gpu_count": "1", "locations": []string{"ewr"}}
	// vcg fractional: a quarter of an A40. gpu_count is "1/4".
	PlanFractional = Plan{"id": "vcg-a40-6c-30g-12vram", "vcpu_count": 6, "ram": 30720, "monthly_cost": 300, "type": "vcg", "gpu_brand": "NVIDIA", "gpu_type": "NVIDIA_A40", "gpu_vram_gb": 12, "gpu_count": "1/4", "locations": []string{"ewr"}}
	// vdm: dedicated metal, a whole card, and NO count field at all.
	PlanMetal = Plan{"id": "vcg-a40-24c-120g-48vram", "vcpu_count": 24, "ram": 122880, "monthly_cost": 1400, "type": "vdm", "gpu_brand": "NVIDIA", "locations": []string{"lhr"}}
	// vdm, AMD. provision.sh installs the NVIDIA stack, so this cannot work.
	// As Vultr lists it: a brand, and no count at all.
	PlanA16       = Plan{"id": "vcg-a16-6c-60g-16vram", "vcpu_count": 6, "ram": 61440, "monthly_cost": 344, "hourly_cost": 0.471, "type": "vcg", "gpu_brand": "NVIDIA", "gpu_count": nil, "storage_type": "local_storage", "locations": []string{"fra"}}
	PlanAMD       = Plan{"id": "vcg-mi325x-252c-2872g-1536vram", "vcpu_count": 252, "ram": 2940928, "monthly_cost": 9000, "type": "vdm", "gpu_brand": "AMD", "locations": []string{"ewr"}}
	PlanElsewhere = Plan{"id": "vc2-8c-32gb", "vcpu_count": 8, "ram": 32768, "monthly_cost": 160, "type": "vc2", "gpu_brand": "none", "locations": []string{"lax"}}
	// vx1: no local disk. Vultr refuses the plain payload with "One or more
	// block devices are required."
	PlanBlockOnly = Plan{"id": "vx1-g-2c-8g", "vcpu_count": 2, "ram": 8192, "monthly_cost": 30, "type": "vx1", "gpu_brand": "none", "storage_type": "block_storage", "locations": []string{"ewr"}}
	// The other half of the vx1 family HAS a local disk and is fine.
	PlanLocalAndBlock = Plan{"id": "vx1-l-2c-8g", "vcpu_count": 2, "ram": 8192, "monthly_cost": 35, "type": "vx1", "gpu_brand": "none", "storage_type": "local_and_block_storage", "locations": []string{"ewr"}}

	AllPlans = []Plan{PlanCPU, PlanCPU4, PlanGPU, PlanFractional, PlanMetal, PlanA16, PlanAMD, PlanElsewhere, PlanBlockOnly, PlanLocalAndBlock}
)

type (
	Plan     = map[string]any
	Instance = map[string]any
)

// Refusal is an error response for one plan.
type Refusal struct {
	Status  int
	Message string
}

// API is the fake. Fields may be set before use; reads after use should go
// through the accessor methods.
type API struct {
	*httptest.Server

	mu        sync.Mutex
	Plans     []Plan
	Instances []Instance
	// Refuse maps plan id -> the refusal a create for it gets.
	Refuse map[string]Refusal
	// PageSize splits list responses into pages when > 0.
	PageSize int

	posts    []map[string]any
	deletes  []string
	requests []string
	nextID   int
}

func New() *API {
	a := &API{Plans: AllPlans, Refuse: map[string]Refusal{}}
	a.Server = httptest.NewServer(a.Handler())
	return a
}

// Handler is the stand-in API without a test server around it.
func (a *API) Handler() http.Handler {
	if a.Plans == nil {
		a.Plans = AllPlans
	}
	if a.Refuse == nil {
		a.Refuse = map[string]Refusal{}
	}
	return http.HandlerFunc(a.serve)
}

func (a *API) Posts() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]map[string]any(nil), a.posts...)
}

func (a *API) Deletes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.deletes...)
}

// Requests is every request line seen, as "METHOD path?query".
func (a *API) Requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.requests...)
}

func (a *API) Live() []Instance {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Instance(nil), a.Instances...)
}

// SetIP gives an instance an address, as Vultr does a while after renting.
func (a *API) SetIP(id, ip string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, inst := range a.Instances {
		if inst["id"] == id {
			inst["main_ip"] = ip
		}
	}
}

// Remove makes an instance vanish without a delete call, as when someone
// removes it by hand.
func (a *API) Remove(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, inst := range a.Instances {
		if inst["id"] == id {
			a.Instances = append(a.Instances[:i], a.Instances[i+1:]...)
			return
		}
	}
}

func (a *API) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests = append(a.requests, r.Method+" "+r.URL.RequestURI())

	if strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer")) == "" {
		fail(w, http.StatusUnauthorized, "Invalid API token.")
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/plans":
		a.page(w, r, "plans", toAny(a.Plans))
	case r.Method == http.MethodGet && r.URL.Path == "/os":
		a.page(w, r, "os", []any{
			map[string]any{"id": 2284, "name": "Ubuntu 24.04 LTS x64"},
			map[string]any{"id": 1743, "name": "Ubuntu 22.04 x64"},
		})
	case r.Method == http.MethodGet && r.URL.Path == "/instances":
		a.page(w, r, "instances", toAny(a.Instances))
	case r.Method == http.MethodPost && r.URL.Path == "/instances":
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		a.posts = append(a.posts, payload)
		planID, _ := payload["plan"].(string)
		if refusal, ok := a.Refuse[planID]; ok {
			fail(w, refusal.Status, refusal.Message)
			return
		}
		a.nextID++
		inst := Instance{
			"id": fmt.Sprintf("inst-%d", a.nextID), "label": payload["label"], "plan": payload["plan"],
			"region": payload["region"], "tags": payload["tags"],
			// A fresh instance has no address yet, and says so with 0.0.0.0.
			"main_ip": "0.0.0.0", "status": "pending", "server_status": "none",
			"date_created": "2026-11-09T12:00:00+00:00",
		}
		a.Instances = append(a.Instances, inst)
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"instance": inst})
	case strings.HasPrefix(r.URL.Path, "/instances/"):
		id := strings.TrimPrefix(r.URL.Path, "/instances/")
		for i, inst := range a.Instances {
			if inst["id"] != id {
				continue
			}
			if r.Method == http.MethodDelete {
				a.deletes = append(a.deletes, id)
				a.Instances = append(a.Instances[:i], a.Instances[i+1:]...)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"instance": inst})
			return
		}
		if r.Method == http.MethodDelete {
			a.deletes = append(a.deletes, id)
		}
		fail(w, http.StatusNotFound, "Instance not found.")
	default:
		fail(w, http.StatusNotFound, "no such endpoint in the fake: "+r.Method+" "+r.URL.Path)
	}
}

func (a *API) page(w http.ResponseWriter, r *http.Request, key string, items []any) {
	start, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	end, next := len(items), ""
	if a.PageSize > 0 && start+a.PageSize < len(items) {
		end = start + a.PageSize
		next = strconv.Itoa(end)
	}
	if start > len(items) {
		start = len(items)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		key:    items[start:end],
		"meta": map[string]any{"total": len(items), "links": map[string]any{"next": next, "prev": ""}},
	})
}

func fail(w http.ResponseWriter, status int, message string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": message, "status": status})
}

func toAny[T any](in []T) []any {
	out := make([]any, len(in))
	for i := range in {
		out[i] = in[i]
	}
	return out
}
