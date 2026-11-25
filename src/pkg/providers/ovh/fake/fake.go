// Package fake is a stand-in for the parts of the OVH API the provider calls.
// It keeps instances in memory and never boots anything.
//
// The response shapes are the ones the Python operator's provider consumed,
// plus the public price catalog as fetched from the real API. What OVH does
// that this does not is listed under Step 5 in the migration plan.
package fake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

const Project = "0123456789abcdef0123456789abcdef"

// Flavor is one row of the flavor list plus what the price catalog says.
type Flavor struct {
	Name      string
	VCPUs     int
	RAMGB     int64
	Available bool
	// Hourly is in currency units; 0 leaves the flavor out of the catalog.
	Hourly float64
	GPUs   int
	// Regions the flavor is offered in.
	Regions []string
}

var AllFlavors = []Flavor{
	{Name: "d2-4", VCPUs: 2, RAMGB: 4, Available: true, Hourly: 0.0206, Regions: []string{"GRA11", "SBG5"}},
	{Name: "b3-8", VCPUs: 2, RAMGB: 8, Available: true, Hourly: 0.0512, Regions: []string{"GRA11"}},
	{Name: "a10-45", VCPUs: 30, RAMGB: 42, Available: true, Hourly: 0.76, GPUs: 1, Regions: []string{"GRA11"}},
	// In the fallback table but with no GPU in the catalog.
	{Name: "t1-45", VCPUs: 8, RAMGB: 45, Available: true, Hourly: 1.4, Regions: []string{"GRA11"}},
	{Name: "b3-16", VCPUs: 4, RAMGB: 16, Available: false, Hourly: 0.1, Regions: []string{"GRA11"}},
	{Name: "unpriced-1", VCPUs: 1, RAMGB: 2, Available: true, Regions: []string{"GRA11"}},
}

type Instance struct {
	ID, Name, Status, Region, FlavorID, IP string
	Created                                time.Time
}

// Refusal is what a create for one flavor gets.
type Refusal struct {
	Status  int
	Message string
}

type API struct {
	*httptest.Server

	mu        sync.Mutex
	Flavors   []Flavor
	Instances []Instance
	Refuse    map[string]Refusal
	// Unauthorized makes every authenticated call fail the way an
	// unvalidated consumer key does.
	Unauthorized bool
	posts        []map[string]any
	next         int
}

func New() *API {
	a := &API{Flavors: AllFlavors, Refuse: map[string]Refusal{}}
	a.Server = httptest.NewServer(http.HandlerFunc(a.serve))
	return a
}

func (a *API) Posts() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]map[string]any(nil), a.posts...)
}

func (a *API) Live() []Instance {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Instance(nil), a.Instances...)
}

func (a *API) SetIP(id, ip string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.Instances {
		if a.Instances[i].ID == id {
			a.Instances[i].IP = ip
		}
	}
}

// SetStatus moves an instance to another state, as OVH does to ERROR when it
// cannot place one it accepted.
func (a *API) SetStatus(id, status string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.Instances {
		if a.Instances[i].ID == id {
			a.Instances[i].Status = status
		}
	}
}

func flavorID(name, region string) string { return "flv-" + name + "-" + region }

func fail(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
}

func reply(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func (a *API) instanceJSON(i Instance, detail bool) map[string]any {
	out := map[string]any{
		"id": i.ID, "name": i.Name, "status": i.Status, "region": i.Region,
		"created": i.Created.UTC().Format(time.RFC3339), "ipAddresses": []any{},
	}
	if i.IP != "" {
		out["ipAddresses"] = []any{
			// Deliberately first: the provider must skip both.
			map[string]any{"ip": "2001:db8::1", "type": "public", "version": 6},
			map[string]any{"ip": "10.0.0.5", "type": "private", "version": 4},
			map[string]any{"ip": i.IP, "type": "public", "version": 4},
		}
	}
	if detail {
		name := strings.TrimSuffix(strings.TrimPrefix(i.FlavorID, "flv-"), "-"+i.Region)
		out["flavor"] = map[string]any{"id": i.FlavorID, "name": name}
	} else {
		out["flavorId"] = i.FlavorID
	}
	return out
}

func (a *API) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	path := r.URL.Path
	switch {
	case path == "/auth/time":
		fmt.Fprint(w, time.Now().Unix())
		return
	case path == "/order/catalog/public/cloud":
		var addons []any
		for _, f := range a.Flavors {
			if f.Hourly == 0 {
				continue
			}
			technical := map[string]any{"memory": map[string]any{"size": f.RAMGB}}
			if f.GPUs > 0 {
				technical["gpu"] = map[string]any{"number": f.GPUs}
			}
			addons = append(addons, map[string]any{
				"planCode": f.Name + ".consumption",
				"pricings": []any{map[string]any{"price": int64(f.Hourly * 1e8), "intervalUnit": "hour", "capacities": []string{"consumption"}}},
				"blobs":    map[string]any{"technical": technical},
			})
			// The real catalog also lists monthly plans for the same flavor.
			addons = append(addons, map[string]any{"planCode": f.Name + ".monthly.postpaid",
				"pricings": []any{map[string]any{"price": int64(f.Hourly * 1e8 * 500), "intervalUnit": "month"}}})
		}
		reply(w, map[string]any{"addons": addons})
		return
	}

	if r.Header.Get("X-Ovh-Application") == "" || r.Header.Get("X-Ovh-Signature") == "" {
		fail(w, http.StatusUnauthorized, "You must login first")
		return
	}
	if a.Unauthorized {
		fail(w, http.StatusForbidden, "This credential is not valid")
		return
	}
	rest, ok := strings.CutPrefix(path, "/cloud/project/"+Project)
	if !ok {
		fail(w, http.StatusNotFound, "This service does not exist")
		return
	}
	region := r.URL.Query().Get("region")
	switch {
	case rest == "/flavor" && r.Method == http.MethodGet:
		out := []any{}
		for _, f := range a.Flavors {
			for _, where := range f.Regions {
				if where != region {
					continue
				}
				out = append(out, map[string]any{"id": flavorID(f.Name, where), "name": f.Name, "vcpus": f.VCPUs,
					"ram": f.RAMGB, "osType": "linux", "available": f.Available, "region": where})
				out = append(out, map[string]any{"id": flavorID("win-"+f.Name, where), "name": "win-" + f.Name, "vcpus": f.VCPUs,
					"ram": f.RAMGB, "osType": "windows", "available": f.Available, "region": where})
			}
		}
		reply(w, out)
	case rest == "/image" && r.Method == http.MethodGet:
		if region != "GRA11" && region != "SBG5" {
			reply(w, []any{})
			return
		}
		reply(w, []any{
			map[string]any{"id": "img-debian-" + region, "name": "Debian 12"},
			map[string]any{"id": "img-ubuntu-" + region, "name": "Ubuntu 24.04"},
		})
	case rest == "/instance" && r.Method == http.MethodGet:
		out := []any{}
		for _, i := range a.Instances {
			if region == "" || i.Region == region {
				out = append(out, a.instanceJSON(i, false))
			}
		}
		reply(w, out)
	case rest == "/instance" && r.Method == http.MethodPost:
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			fail(w, http.StatusBadRequest, "bad body")
			return
		}
		a.posts = append(a.posts, body)
		id, _ := body["flavorId"].(string)
		where, _ := body["region"].(string)
		name := strings.TrimSuffix(strings.TrimPrefix(id, "flv-"), "-"+where)
		if refusal, refused := a.Refuse[name]; refused {
			fail(w, refusal.Status, refusal.Message)
			return
		}
		a.next++
		inst := Instance{ID: fmt.Sprintf("ovh-%d", a.next), Name: body["name"].(string), Status: "BUILD", Region: where, FlavorID: id, Created: time.Now()}
		a.Instances = append(a.Instances, inst)
		reply(w, a.instanceJSON(inst, true))
	case strings.HasPrefix(rest, "/instance/"):
		id := strings.TrimPrefix(rest, "/instance/")
		for idx, i := range a.Instances {
			if i.ID != id {
				continue
			}
			if r.Method == http.MethodDelete {
				a.Instances = append(a.Instances[:idx], a.Instances[idx+1:]...)
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, "null")
				return
			}
			reply(w, a.instanceJSON(i, true))
			return
		}
		fail(w, http.StatusNotFound, "Instance "+id+" does not exist")
	default:
		fail(w, http.StatusNotFound, "no such route "+r.Method+" "+path)
	}
}
