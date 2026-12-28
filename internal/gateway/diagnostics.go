package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"
)

// DiagnosticsPath is the read-only route a tenant uses to read back what the gateway did with one of its own requests.
// It sits on the user port, behind the same API key as chat completions, because a chat front end such as Open WebUI holds only that key.
const DiagnosticsPath = "/v1/gpuaas/requests/"

// maxDiagnosticsEntries bounds the ring, so the memory a burst can pin is fixed whatever the request rate.
const maxDiagnosticsEntries = 100000

// maxDiagnosticsIDLen bounds the caller-chosen ids the ring keeps, the request id and the correlation id alike.
// Both can come from the caller, so without it an entry-count bound would not bound memory.
const maxDiagnosticsIDLen = 128

// DiagnosticsEntry is what the gateway knows about one finished request, as the diagnostics route returns it.
//
// FirstContentMs is gateway first content: from the handler's entry to the flush that carried the first non-empty content event.
// It is not the client's time to first token, which adds the network and the client's own parsing.
// A field the request never reached is null rather than zero, so an unanswered request does not read as instant.
type DiagnosticsEntry struct {
	RequestID string `json:"requestId"`
	// Correlation is the body's CorrelationField, which a chat front end can set from a filter that cannot set headers.
	Correlation   string `json:"correlation,omitempty"`
	Tenant        string `json:"tenant"`
	Status        int    `json:"status"`
	RoutingPolicy string `json:"routingPolicy,omitempty"`
	Backend       string `json:"backend,omitempty"`
	RoutingReason string `json:"routingReason,omitempty"`
	RoutingMatch  string `json:"routingMatch,omitempty"`
	RoutingLoad   string `json:"routingLoad,omitempty"`
	// AdmissionWaitMs is the admission decision's own duration, which is the hold a holding admitter imposed.
	AdmissionWaitMs *float64 `json:"admissionWaitMs"`
	FirstContentMs  *float64 `json:"firstContentMs"`
	CutShort        string   `json:"cutShort,omitempty"`
	ResendPhase     string   `json:"resendPhase,omitempty"`
	ResendResult    string   `json:"resendResult,omitempty"`
	TraceID         string   `json:"traceId,omitempty"`
	EndedUnixNanos  int64    `json:"endedUnixNanos"`
}

// diagnosticsRing keeps the last finished requests, indexed by tenant-scoped request id and correlation id.
// A request id is tenant-scoped too, because a caller may choose its own and two tenants may choose the same one.
type diagnosticsRing struct {
	mu      sync.Mutex
	size    int
	entries []DiagnosticsEntry
	// seq is each slot's arrival number, so a lookup that matches two entries can return the newer one.
	seq    []uint64
	added  uint64
	next   int
	byID   map[string]int
	byCorr map[string]int
}

// EnableDiagnostics keeps the last size finished requests readable at DiagnosticsPath.
// Zero, the default, keeps nothing and leaves the route answering 404.
func (s *Server) EnableDiagnostics(size int) error {
	if size < 0 || size > maxDiagnosticsEntries {
		return errors.New("diagnostics size must be between 0 and 100000")
	}
	if size == 0 {
		s.diagnostics = nil
		return nil
	}
	s.diagnostics = &diagnosticsRing{size: size, byID: map[string]int{}, byCorr: map[string]int{}}
	return nil
}

// corrKey scopes an id to its tenant, so one tenant's id can never find or displace another's entry.
func corrKey(tenant, corr string) string { return tenant + "\x00" + corr }

func (d *diagnosticsRing) add(e DiagnosticsEntry) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var slot int
	d.added++
	if len(d.entries) < d.size {
		d.entries = append(d.entries, e)
		d.seq = append(d.seq, d.added)
		slot = len(d.entries) - 1
	} else {
		slot = d.next
		old := d.entries[slot]
		// An index entry is removed only when it still points at the slot being overwritten, since a later request may have reused the id.
		if d.byID[corrKey(old.Tenant, old.RequestID)] == slot {
			delete(d.byID, corrKey(old.Tenant, old.RequestID))
		}
		if old.Correlation != "" && d.byCorr[corrKey(old.Tenant, old.Correlation)] == slot {
			delete(d.byCorr, corrKey(old.Tenant, old.Correlation))
		}
		d.entries[slot] = e
		d.seq[slot] = d.added
	}
	d.next = (slot + 1) % d.size
	d.byID[corrKey(e.Tenant, e.RequestID)] = slot
	if e.Correlation != "" {
		d.byCorr[corrKey(e.Tenant, e.Correlation)] = slot
	}
}

// stripCorrelation removes CorrelationField from the body the engine will receive and leaves every other field as it came.
func stripCorrelation(r *http.Request) error {
	return rewritePriority(r, func(f map[string]json.RawMessage) { delete(f, CorrelationField) })
}

// lookup finds the tenant's own entry whose correlation id or request id is id.
// When both kinds match, or a caller reused an id within the ring, the newest finished request is returned.
// An entry of another tenant is reported as absent, so the route cannot be used to learn that a request id exists.
func (d *diagnosticsRing) lookup(tenant, id string) (DiagnosticsEntry, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	best := -1
	for _, index := range []map[string]int{d.byCorr, d.byID} {
		if slot, ok := index[corrKey(tenant, id)]; ok && (best < 0 || d.seq[slot] > d.seq[best]) {
			best = slot
		}
	}
	if best < 0 {
		return DiagnosticsEntry{}, false
	}
	return d.entries[best], true
}

// millisBetween is b minus a in milliseconds, or nil when either stage was not reached.
func millisBetween(a, b time.Time) *float64 {
	if a.IsZero() || b.IsZero() {
		return nil
	}
	v := float64(b.Sub(a).Microseconds()) / 1000
	return &v
}

// diagnosticsEntry builds the entry from the trace's stamps and the routing headers already written to the client.
func (tr *requestTrace) diagnosticsEntry(l doneLine, h http.Header) DiagnosticsEntry {
	return DiagnosticsEntry{
		RequestID: l.RequestID, Correlation: tr.correlation, Tenant: l.Tenant, Status: l.Status,
		RoutingPolicy: h.Get(HeaderRoutingPolicy), Backend: h.Get(HeaderRoutingBackend), RoutingReason: h.Get(HeaderRoutingReason),
		RoutingMatch: h.Get(HeaderRoutingMatch), RoutingLoad: h.Get(HeaderRoutingLoad),
		AdmissionWaitMs: millisBetween(tr.t.deciding, tr.t.decided), FirstContentMs: millisBetween(tr.t.entered, tr.t.firstContent),
		CutShort: l.CutShort, ResendPhase: l.ResendPhase, ResendResult: l.ResendResult, TraceID: tr.traceID, EndedUnixNanos: l.EndedUnixNanos,
	}
}

// diagnosticsHandler answers GET DiagnosticsPath{id} for the tenant whose key the request carries.
func (s *Server) diagnosticsHandler(w http.ResponseWriter, r *http.Request) {
	d := s.diagnostics
	if d == nil {
		http.NotFound(w, r)
		return
	}
	tenant, ok, err := s.resolveTenant(r.Context(), r)
	if err != nil {
		writeJSONErrorCode(w, http.StatusServiceUnavailable, "key_store_unavailable", "the api-keys secret could not be read")
		return
	}
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="gateway"`)
		writeJSONErrorCode(w, http.StatusUnauthorized, "unauthorized", "a valid API key is required")
		return
	}
	id := r.PathValue("id")
	e, found := d.lookup(tenant, id)
	if !found {
		writeJSONErrorCode(w, http.StatusNotFound, "not_found", "no finished request of this tenant has that id")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(e)
}
