// Package bmctest is a fake Redfish service for tests: one or more
// ComputerSystems with a power state, EthernetInterfaces and the Reset
// action.
package bmctest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

// System is one fake ComputerSystem.
type System struct {
	ID         string
	UUID       string
	PowerState string
	MACs       []string
	// AllowedResets is the ResetType@Redfish.AllowableValues list; nil
	// leaves the annotation out.
	AllowedResets []string
	// OffAfterReads keeps the power state On for this many reads after a
	// ForceOff, as a slow BMC does.
	OffAfterReads int
	// IgnoreReset accepts a ForceOff and keeps the power on.
	IgnoreReset bool
	// EthernetLink replaces the link to the EthernetInterfaces collection.
	EthernetLink string
	Resets       []string
	pendingOff   int
}

// Server is the fake Redfish service.
type Server struct {
	*httptest.Server
	Username string
	Password string

	mu       sync.Mutex
	systems  map[string]*System
	order    []string
	failures []int
	requests []string
}

// New starts a fake BMC with the given systems. tls selects https.
func New(tls bool, systems ...*System) *Server {
	s := &Server{Username: "admin", Password: "secret", systems: map[string]*System{}}
	for _, system := range systems {
		if system.PowerState == "" {
			system.PowerState = "On"
		}
		s.systems[system.ID] = system
		s.order = append(s.order, system.ID)
	}
	handler := http.HandlerFunc(s.serve)
	if tls {
		s.Server = httptest.NewTLSServer(handler)
	} else {
		s.Server = httptest.NewServer(handler)
	}
	return s
}

// FailNext answers the next requests with these HTTP status codes.
func (s *Server) FailNext(codes ...int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = append(s.failures, codes...)
}

// Requests lists "METHOD path" of every request so far.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

// SystemState returns a copy of a system.
func (s *Server) SystemState(id string) System {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.systems[id]
}

// SetPower changes the power state, as a person at the console would.
func (s *Server) SetPower(id, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.systems[id].PowerState = state
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r.Method+" "+r.URL.Path)
	user, password, ok := r.BasicAuth()
	if !ok || user != s.Username || password != s.Password {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if len(s.failures) > 0 {
		code := s.failures[0]
		s.failures = s.failures[1:]
		http.Error(w, fmt.Sprintf(`{"error":"injected %d"}`, code), code)
		return
	}
	path := strings.TrimSuffix(r.URL.Path, "/")
	parts := strings.Split(strings.TrimPrefix(path, "/redfish/v1/Systems"), "/")
	switch {
	case path == "/redfish/v1/Systems" && r.Method == http.MethodGet:
		var members []map[string]string
		for _, id := range s.order {
			members = append(members, map[string]string{"@odata.id": "/redfish/v1/Systems/" + id})
		}
		writeJSON(w, map[string]any{"Members": members, "Members@odata.count": len(members)})
	case !strings.HasPrefix(path, "/redfish/v1/Systems/") || len(parts) < 2:
		http.NotFound(w, r)
	default:
		system, found := s.systems[parts[1]]
		if !found {
			http.NotFound(w, r)
			return
		}
		s.serveSystem(w, r, system, parts[2:])
	}
}

func (s *Server) serveSystem(w http.ResponseWriter, r *http.Request, system *System, rest []string) {
	base := "/redfish/v1/Systems/" + system.ID
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		if system.pendingOff > 0 {
			system.pendingOff--
			if system.pendingOff == 0 {
				system.PowerState = "Off"
			}
		}
		ethernet := base + "/EthernetInterfaces"
		if system.EthernetLink != "" {
			ethernet = system.EthernetLink
		}
		reset := map[string]any{"target": base + "/Actions/ComputerSystem.Reset"}
		if system.AllowedResets != nil {
			reset["ResetType@Redfish.AllowableValues"] = system.AllowedResets
		}
		writeJSON(w, map[string]any{
			"@odata.id": base, "Id": system.ID, "UUID": system.UUID, "PowerState": system.PowerState,
			"EthernetInterfaces": map[string]string{"@odata.id": ethernet},
			"Actions":            map[string]any{"#ComputerSystem.Reset": reset},
		})
	case len(rest) == 1 && rest[0] == "EthernetInterfaces" && r.Method == http.MethodGet:
		var members []map[string]string
		for i := range system.MACs {
			members = append(members, map[string]string{"@odata.id": fmt.Sprintf("%s/EthernetInterfaces/%d", base, i)})
		}
		writeJSON(w, map[string]any{"Members": members})
	case len(rest) == 2 && rest[0] == "EthernetInterfaces" && r.Method == http.MethodGet:
		var index int
		if _, err := fmt.Sscanf(rest[1], "%d", &index); err != nil || index < 0 || index >= len(system.MACs) {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, map[string]any{"Id": rest[1], "MACAddress": system.MACs[index]})
	case len(rest) == 2 && rest[0] == "Actions" && rest[1] == "ComputerSystem.Reset" && r.Method == http.MethodPost:
		var body struct {
			ResetType string `json:"ResetType"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ResetType == "" {
			http.Error(w, `{"error":"ResetType missing"}`, http.StatusBadRequest)
			return
		}
		system.Resets = append(system.Resets, body.ResetType)
		if body.ResetType == "ForceOff" && !system.IgnoreReset {
			if system.OffAfterReads > 0 {
				system.pendingOff = system.OffAfterReads
			} else {
				system.PowerState = "Off"
			}
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
