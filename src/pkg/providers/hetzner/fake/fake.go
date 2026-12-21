// Package fake is a stand-in for the parts of the Hetzner Cloud API the
// provider calls. It keeps servers in memory and never boots anything.
//
// Shapes follow the public API reference (docs.hetzner.cloud): errors as
// {"error": {"code", "message"}}, prices as decimal strings, page-numbered
// pagination under meta.pagination.
package fake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"
)

const Token = "test-token"

// ServerType is one row of /server_types.
type ServerType struct {
	Name         string
	Cores        int
	MemoryGB     float64
	Architecture string
	// Hourly net price by location; a location missing here is not sold.
	Hourly map[string]string
	// UnavailableAfter, if set, deprecates the type from then on.
	UnavailableAfter string
}

var AllServerTypes = []ServerType{
	{Name: "cx22", Cores: 2, MemoryGB: 4, Architecture: "x86", Hourly: map[string]string{"fsn1": "0.0060000000", "nbg1": "0.0060000000", "hel1": "0.0060000000"}},
	{Name: "cpx31", Cores: 4, MemoryGB: 8, Architecture: "x86", Hourly: map[string]string{"fsn1": "0.0230000000", "ash": "0.0270000000"}},
	{Name: "ccx13", Cores: 2, MemoryGB: 8, Architecture: "x86", Hourly: map[string]string{"fsn1": "0.0230000000"}},
	// Arm: provision.sh cannot run on it.
	{Name: "cax11", Cores: 2, MemoryGB: 4, Architecture: "arm", Hourly: map[string]string{"fsn1": "0.0060000000"}},
	// Past its deprecation date: no longer orderable.
	{Name: "cx11", Cores: 1, MemoryGB: 2, Architecture: "x86", Hourly: map[string]string{"fsn1": "0.0050000000"}, UnavailableAfter: "2024-09-01T00:00:00Z"},
}

var Locations = []string{"fsn1", "nbg1", "hel1", "ash", "hil", "sin"}

type Server struct {
	ID                               int64
	Name, Status, Location, Type, IP string
	Labels                           map[string]string
	Created                          time.Time
}

// Refusal is what a create for one server type gets.
type Refusal struct {
	Status        int
	Code, Message string
}

type API struct {
	*httptest.Server

	mu          sync.Mutex
	ServerTypes []ServerType
	Servers     []Server
	Refuse      map[string]Refusal
	// PerPage overrides the page size, to exercise pagination.
	PerPage int
	posts   []map[string]any
	next    int64
}

func New() *API {
	a := &API{ServerTypes: AllServerTypes, Refuse: map[string]Refusal{}, PerPage: 50}
	a.Server = httptest.NewServer(http.HandlerFunc(a.serve))
	return a
}

func (a *API) Posts() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]map[string]any(nil), a.posts...)
}

func (a *API) Live() []Server {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Server(nil), a.Servers...)
}

func (a *API) SetIP(id, ip string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.Servers {
		if strconv.FormatInt(a.Servers[i].ID, 10) == id {
			a.Servers[i].IP = ip
		}
	}
}

// Add puts a server in the project as if someone else had created it.
func (a *API) Add(s Server) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.next++
	if s.ID == 0 {
		s.ID = 1000 + a.next
	}
	a.Servers = append(a.Servers, s)
}

func fail(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": message, "details": nil}})
}

func reply(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// paged answers one page of a list, the way every Hetzner list endpoint does.
func (a *API) paged(w http.ResponseWriter, r *http.Request, key string, items []any) {
	if items == nil {
		items = []any{}
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	size := a.PerPage
	start := min((page-1)*size, len(items))
	end := min(start+size, len(items))
	var next any
	if end < len(items) {
		next = page + 1
	}
	reply(w, map[string]any{key: items[start:end], "meta": map[string]any{"pagination": map[string]any{
		"page": page, "per_page": size, "next_page": next, "total_entries": len(items),
	}}})
}

func serverJSON(s Server) map[string]any {
	out := map[string]any{
		"id": s.ID, "name": s.Name, "status": s.Status, "labels": s.Labels,
		"created":     s.Created.UTC().Format(time.RFC3339),
		"server_type": map[string]any{"name": s.Type},
		// The older place for the location, which the provider must still read.
		"datacenter": map[string]any{"name": s.Location + "-dc14", "location": map[string]any{"name": s.Location}},
		"public_net": map[string]any{"ipv4": nil, "ipv6": nil},
	}
	if s.IP != "" {
		out["public_net"] = map[string]any{"ipv4": map[string]any{"ip": s.IP}, "ipv6": nil}
	}
	return out
}

// matches applies a label_selector of the form key==value.
func matches(selector string, labels map[string]string) bool {
	if selector == "" {
		return true
	}
	key, value, ok := strings.Cut(selector, "==")
	if !ok {
		key, value, _ = strings.Cut(selector, "=")
	}
	return labels[key] == value
}

func (a *API) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+Token {
		fail(w, http.StatusUnauthorized, "unauthorized", "unable to authenticate")
		return
	}
	path, q := r.URL.Path, r.URL.Query()
	switch {
	case path == "/server_types" && r.Method == http.MethodGet:
		var out []any
		for i, t := range a.ServerTypes {
			var prices, locations []any
			for loc, hourly := range t.Hourly {
				prices = append(prices, map[string]any{"location": loc,
					"price_hourly":  map[string]any{"net": hourly, "gross": hourly},
					"price_monthly": map[string]any{"net": "1.0", "gross": "1.0"}})
				locations = append(locations, map[string]any{"id": 1, "name": loc, "deprecation": nil})
			}
			row := map[string]any{"id": i + 1, "name": t.Name, "cores": t.Cores, "memory": t.MemoryGB, "disk": 40,
				"architecture": t.Architecture, "cpu_type": "shared", "storage_type": "local",
				"prices": prices, "locations": locations, "deprecated": false, "deprecation": nil}
			if t.UnavailableAfter != "" {
				row["deprecated"] = true
				row["deprecation"] = map[string]any{"announced": "2024-06-01T00:00:00Z", "unavailable_after": t.UnavailableAfter}
			}
			out = append(out, row)
		}
		a.paged(w, r, "server_types", out)
	case path == "/locations" && r.Method == http.MethodGet:
		var out []any
		for i, l := range Locations {
			out = append(out, map[string]any{"id": i + 1, "name": l})
		}
		a.paged(w, r, "locations", out)
	case path == "/images" && r.Method == http.MethodGet:
		all := []map[string]any{
			{"id": 114690387, "name": "debian-12", "description": "Debian 12", "architecture": "x86", "deprecated": nil},
			{"id": 161547269, "name": "ubuntu-24.04", "description": "Ubuntu 24.04", "architecture": "x86", "deprecated": nil},
			{"id": 103908130, "name": "ubuntu-24.04", "description": "Ubuntu 24.04", "architecture": "arm", "deprecated": nil},
			{"id": 67794396, "name": "ubuntu-22.04", "description": "Ubuntu 22.04", "architecture": "x86", "deprecated": nil},
			{"id": 15512617, "name": "ubuntu-20.04", "description": "Ubuntu 20.04", "architecture": "x86", "deprecated": "2025-05-01T00:00:00Z"},
		}
		var out []any
		for _, img := range all {
			if arch := q.Get("architecture"); arch != "" && img["architecture"] != arch {
				continue
			}
			out = append(out, img)
		}
		a.paged(w, r, "images", out)
	case path == "/servers" && r.Method == http.MethodGet:
		var out []any
		for _, s := range a.Servers {
			if name := q.Get("name"); name != "" && s.Name != name {
				continue
			}
			if matches(q.Get("label_selector"), s.Labels) {
				out = append(out, serverJSON(s))
			}
		}
		a.paged(w, r, "servers", out)
	case path == "/servers" && r.Method == http.MethodPost:
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			fail(w, http.StatusBadRequest, "json_error", "bad body")
			return
		}
		a.posts = append(a.posts, body)
		name, _ := body["name"].(string)
		typ, _ := body["server_type"].(string)
		loc, _ := body["location"].(string)
		if refusal, refused := a.Refuse[typ]; refused {
			fail(w, refusal.Status, refusal.Code, refusal.Message)
			return
		}
		for _, s := range a.Servers {
			if s.Name == name {
				fail(w, http.StatusConflict, "uniqueness_error", "server name is already used")
				return
			}
		}
		labels := map[string]string{}
		if raw, ok := body["labels"].(map[string]any); ok {
			for k, v := range raw {
				labels[k], _ = v.(string)
			}
		}
		a.next++
		s := Server{ID: a.next, Name: name, Status: "initializing", Location: loc, Type: typ, Labels: labels, Created: time.Now()}
		a.Servers = append(a.Servers, s)
		w.WriteHeader(http.StatusCreated)
		reply(w, map[string]any{"server": serverJSON(s), "action": map[string]any{"id": 1, "status": "running"}, "root_password": nil})
	case strings.HasPrefix(path, "/servers/"):
		id := strings.TrimPrefix(path, "/servers/")
		for idx, s := range a.Servers {
			if strconv.FormatInt(s.ID, 10) != id {
				continue
			}
			if r.Method == http.MethodDelete {
				a.Servers = append(a.Servers[:idx], a.Servers[idx+1:]...)
				reply(w, map[string]any{"action": map[string]any{"id": 2, "command": "delete_server", "status": "running"}})
				return
			}
			reply(w, map[string]any{"server": serverJSON(s)})
			return
		}
		fail(w, http.StatusNotFound, "not_found", fmt.Sprintf("server with ID '%s' not found", id))
	default:
		fail(w, http.StatusNotFound, "not_found", "no such route "+r.Method+" "+path)
	}
}
