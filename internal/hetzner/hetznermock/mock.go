// Package hetznermock is a small HTTP mock of the Hetzner Cloud API. It implements just enough for
// hcloud-fip-ha: listing Floating IPs and servers, assigning a Floating IP and polling the resulting action.
//
// It is used by the tests of the real client and by the end-to-end tests in kind. It never talks to Hetzner.
package hetznermock

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FloatingIP is a Floating IP in the mock.
type FloatingIP struct {
	ID     int64             `json:"id"`
	Name   string            `json:"name"`
	IP     string            `json:"ip"`
	Type   string            `json:"type"`
	Labels map[string]string `json:"labels"`
	Server *int64            `json:"server"`
}

// Assignment is one finished assignment, for assertions in tests.
type Assignment struct {
	FloatingIP int64     `json:"floating_ip"`
	Server     int64     `json:"server"`
	Time       time.Time `json:"time"`
}

type action struct {
	ID         int64
	FloatingIP int64
	Server     int64
	Started    time.Time
	Finished   time.Time
}

// Server is the mock. Create it with New and serve it with any http.Server.
type Server struct {
	mu          sync.Mutex
	token       string
	actionDelay time.Duration
	servers     map[string]int64
	// publicNet has an entry only for servers that lack a public address.
	publicNet  map[int64][2]bool
	ips        []*FloatingIP
	actions    map[int64]*action
	nextAction int64
	history    []Assignment
	failAssign int
	requests   int
	// actionRequests counts the requests to action endpoints, which have a rate limit of their own.
	actionRequests int
	rateLimit      int
	now            func() time.Time
}

// New returns a mock that accepts the given token. An empty token disables the check.
func New(token string) *Server {
	return &Server{
		token:      token,
		servers:    map[string]int64{},
		publicNet:  map[int64][2]bool{},
		actions:    map[int64]*action{},
		nextAction: 1,
		rateLimit:  3600,
		now:        time.Now,
	}
}

// AddServer adds a server.
func (s *Server) AddServer(name string, id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.servers[name] = id
}

// SetPublicNet sets which public primary addresses a server has. Without it a server has both.
func (s *Server) SetPublicNet(id int64, ipv4, ipv6 bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publicNet[id] = [2]bool{ipv4, ipv6}
}

// hasPublic reports whether a server has a public primary address of the given family ("ipv4" or "ipv6").
func (s *Server) hasPublic(id int64, family string) bool {
	publicNet, ok := s.publicNet[id]
	if !ok {
		return true
	}
	if family == "ipv6" {
		return publicNet[1]
	}
	return publicNet[0]
}

// AddFloatingIP adds a Floating IP. server 0 means unassigned. Like the real API, an IPv6 Floating IP is a network
// in CIDR notation, e.g. "2001:db8:1234::/64".
func (s *Server) AddFloatingIP(id int64, name, ip string, labels map[string]string, server int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := &FloatingIP{ID: id, Name: name, IP: ip, Type: "ipv4", Labels: labels}
	if strings.Contains(ip, ":") {
		f.Type = "ipv6"
	}
	if f.Labels == nil {
		f.Labels = map[string]string{}
	}
	if server != 0 {
		f.Server = &server
	}
	s.ips = append(s.ips, f)
}

// SetActionDelay sets how long an assignment stays in the state "running".
func (s *Server) SetActionDelay(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.actionDelay = d
}

// FailNextAssigns makes the next n assign requests fail with the error code "locked".
func (s *Server) FailNextAssigns(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failAssign = n
}

// SetToken changes the accepted token.
func (s *Server) SetToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
}

// ServerOf returns the server a Floating IP is assigned to, or 0.
func (s *Server) ServerOf(floatingIP int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	for _, f := range s.ips {
		if f.ID == floatingIP && f.Server != nil {
			return *f.Server
		}
	}
	return 0
}

// Requests returns the number of API requests seen so far.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// settle applies all actions whose delay has passed. The caller holds the lock.
func (s *Server) settle() {
	now := s.now()
	ids := make([]int64, 0, len(s.actions))
	for id := range s.actions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		a := s.actions[id]
		if !a.Finished.IsZero() || now.Before(a.Started.Add(s.actionDelay)) {
			continue
		}
		a.Finished = now
		for _, f := range s.ips {
			if f.ID == a.FloatingIP {
				server := a.Server
				f.Server = &server
			}
		}
		s.history = append(s.history, Assignment{FloatingIP: a.FloatingIP, Server: a.Server, Time: now})
	}
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1")
	if path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()

	// State for tests, outside the Hetzner API and without authentication.
	if path == "/_state" {
		writeJSON(w, http.StatusOK, map[string]any{"floating_ips": s.ips, "history": s.history, "requests": s.requests})
		return
	}

	// Moves a Floating IP like a manual change in the Hetzner console would, for the drift test.
	if path == "/_assign" {
		id, _ := strconv.ParseInt(r.URL.Query().Get("floating_ip"), 10, 64)
		server, _ := strconv.ParseInt(r.URL.Query().Get("server"), 10, 64)
		for _, f := range s.ips {
			if f.ID == id {
				f.Server = &server
				s.history = append(s.history, Assignment{FloatingIP: id, Server: server, Time: s.now()})
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"floating_ips": s.ips})
		return
	}

	s.requests++
	// Like the real API: everything under ".../actions" is counted against a limit of its own, twice as large.
	limit, used := s.rateLimit, s.requests-s.actionRequests
	if strings.Contains(path, "/actions") {
		s.actionRequests++
		limit, used = 2*s.rateLimit, s.actionRequests
	}
	w.Header().Set("RateLimit-Limit", strconv.Itoa(limit))
	w.Header().Set("RateLimit-Remaining", strconv.Itoa(max(limit-used, 0)))
	w.Header().Set("RateLimit-Reset", strconv.FormatInt(s.now().Add(time.Hour).Unix(), 10))

	if s.token != "" && r.Header.Get("Authorization") != "Bearer "+s.token {
		writeError(w, http.StatusUnauthorized, "unauthorized", "unable to authenticate")
		return
	}

	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && path == "/floating_ips":
		s.listFloatingIPs(w, r)
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "floating_ips":
		s.getFloatingIP(w, parts[1])
	case r.Method == http.MethodPost && len(parts) == 4 && parts[0] == "floating_ips" && parts[2] == "actions" && parts[3] == "assign":
		s.assign(w, r, parts[1])
	case r.Method == http.MethodGet && path == "/actions":
		s.listActions(w, r)
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "actions":
		s.getAction(w, parts[1])
	case r.Method == http.MethodGet && path == "/servers":
		s.listServers(w, r)
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "servers":
		s.getServer(w, parts[1])
	default:
		writeError(w, http.StatusNotFound, "not_found", "not implemented in the mock: "+r.Method+" "+path)
	}
}

func (s *Server) listFloatingIPs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	matching := []*FloatingIP{}
	for _, f := range s.ips {
		if name := q.Get("name"); name != "" && f.Name != name {
			continue
		}
		if !matchLabels(q.Get("label_selector"), f.Labels) {
			continue
		}
		matching = append(matching, f)
	}
	page, perPage := pageParams(r)
	start := min((page-1)*perPage, len(matching))
	end := min(start+perPage, len(matching))
	writeJSON(w, http.StatusOK, map[string]any{
		"floating_ips": matching[start:end],
		"meta":         paginationMeta(page, perPage, len(matching)),
	})
}

func (s *Server) getFloatingIP(w http.ResponseWriter, idText string) {
	id, _ := strconv.ParseInt(idText, 10, 64)
	for _, f := range s.ips {
		if f.ID == id {
			writeJSON(w, http.StatusOK, map[string]any{"floating_ip": f})
			return
		}
	}
	writeError(w, http.StatusNotFound, "not_found", "floating IP not found")
}

func (s *Server) assign(w http.ResponseWriter, r *http.Request, idText string) {
	id, _ := strconv.ParseInt(idText, 10, 64)
	var body struct {
		Server int64 `json:"server"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Server == 0 {
		writeError(w, http.StatusUnprocessableEntity, "invalid_input", "invalid input in field 'server'")
		return
	}
	at := slices.IndexFunc(s.ips, func(f *FloatingIP) bool { return f.ID == id })
	if at < 0 {
		writeError(w, http.StatusNotFound, "not_found", "floating IP not found")
		return
	}
	known := false
	for _, serverID := range s.servers {
		known = known || serverID == body.Server
	}
	if !known {
		writeError(w, http.StatusNotFound, "not_found", "server not found")
		return
	}
	if !s.hasPublic(body.Server, s.ips[at].Type) {
		// What the real API answers for an IPv6 Floating IP and a server without a primary IPv6 address.
		writeError(w, http.StatusUnprocessableEntity, "unsupported_error",
			"cannot assign Floating IP because Server has no public network interface")
		return
	}
	if s.failAssign > 0 {
		s.failAssign--
		writeError(w, http.StatusLocked, "locked", "floating IP is locked")
		return
	}
	a := &action{ID: s.nextAction, FloatingIP: id, Server: body.Server, Started: s.now()}
	s.nextAction++
	s.actions[a.ID] = a
	s.settle()
	writeJSON(w, http.StatusCreated, map[string]any{"action": actionJSON(a)})
}

func (s *Server) listActions(w http.ResponseWriter, r *http.Request) {
	wanted := r.URL.Query()["id"]
	list := []map[string]any{}
	ids := make([]int64, 0, len(s.actions))
	for id := range s.actions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if len(wanted) == 0 || slices.Contains(wanted, strconv.FormatInt(id, 10)) {
			list = append(list, actionJSON(s.actions[id]))
		}
	}
	page, perPage := pageParams(r)
	start := min((page-1)*perPage, len(list))
	end := min(start+perPage, len(list))
	writeJSON(w, http.StatusOK, map[string]any{"actions": list[start:end], "meta": paginationMeta(page, perPage, len(list))})
}

func (s *Server) getAction(w http.ResponseWriter, idText string) {
	id, _ := strconv.ParseInt(idText, 10, 64)
	a, ok := s.actions[id]
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "action not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"action": actionJSON(a)})
}

func (s *Server) listServers(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	names := make([]string, 0, len(s.servers))
	for n := range s.servers {
		if name == "" || n == name {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	list := []map[string]any{}
	for _, n := range names {
		list = append(list, s.serverJSON(n))
	}
	page, perPage := pageParams(r)
	start := min((page-1)*perPage, len(list))
	end := min(start+perPage, len(list))
	writeJSON(w, http.StatusOK, map[string]any{"servers": list[start:end], "meta": paginationMeta(page, perPage, len(list))})
}

func (s *Server) getServer(w http.ResponseWriter, idText string) {
	id, _ := strconv.ParseInt(idText, 10, 64)
	for name, serverID := range s.servers {
		if serverID == id {
			writeJSON(w, http.StatusOK, map[string]any{"server": s.serverJSON(name)})
			return
		}
	}
	writeError(w, http.StatusNotFound, "not_found", "server not found")
}

// serverJSON renders a server. Its primary addresses are made up from documentation ranges and the server ID.
func (s *Server) serverJSON(name string) map[string]any {
	id := s.servers[name]
	publicNet := map[string]any{"ipv4": nil, "ipv6": nil, "floating_ips": []int64{}, "firewalls": []any{}}
	if s.hasPublic(id, "ipv4") {
		publicNet["ipv4"] = map[string]any{
			"id": id, "ip": "198.51.100." + strconv.FormatInt(id%250+1, 10), "blocked": false, "dns_ptr": name + ".example.com",
		}
	}
	if s.hasPublic(id, "ipv6") {
		publicNet["ipv6"] = map[string]any{
			"id": id, "ip": "2001:db8:" + strconv.FormatInt(id%65000+1, 16) + "::/64", "blocked": false, "dns_ptr": []any{},
		}
	}
	return map[string]any{"id": id, "name": name, "status": "running", "public_net": publicNet}
}

func actionJSON(a *action) map[string]any {
	out := map[string]any{
		"id":       a.ID,
		"command":  "assign_floating_ip",
		"status":   "running",
		"progress": 0,
		"started":  a.Started.UTC().Format(time.RFC3339),
		"finished": nil,
		"error":    nil,
		"resources": []map[string]any{
			{"id": a.Server, "type": "server"},
			{"id": a.FloatingIP, "type": "floating_ip"},
		},
	}
	if !a.Finished.IsZero() {
		out["status"] = "success"
		out["progress"] = 100
		out["finished"] = a.Finished.UTC().Format(time.RFC3339)
	}
	return out
}

// matchLabels supports the subset "key=value" and "key", separated by commas.
func matchLabels(selector string, labels map[string]string) bool {
	if selector == "" {
		return true
	}
	for term := range strings.SplitSeq(selector, ",") {
		key, value, hasValue := strings.Cut(strings.TrimSpace(term), "=")
		value = strings.TrimPrefix(value, "=")
		got, ok := labels[key]
		if !ok || (hasValue && got != value) {
			return false
		}
	}
	return true
}

func pageParams(r *http.Request) (page, perPage int) {
	page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	perPage, _ = strconv.Atoi(r.URL.Query().Get("per_page"))
	if page < 1 {
		page = 1
	}
	if perPage < 1 || perPage > 50 {
		perPage = 25
	}
	return page, perPage
}

func paginationMeta(page, perPage, total int) map[string]any {
	last := max((total+perPage-1)/perPage, 1)
	var next, prev any
	if page < last {
		next = page + 1
	}
	if page > 1 {
		prev = page - 1
	}
	return map[string]any{"pagination": map[string]any{
		"page": page, "per_page": perPage, "previous_page": prev, "next_page": next, "last_page": last,
		"total_entries": total,
	}}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": message, "details": nil}})
}
