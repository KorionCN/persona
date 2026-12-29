package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/hub/httpauth"
)

// linkOpenRatePerMinute bounds native open requests per signed-in device and target machine. The endpoint launches a
// process on another computer, so it is rate-limited independently of the broader API traffic.
const linkOpenRatePerMinute = 30

// linkOpenLimiter is a small per-key sliding-window limiter kept in process memory. A restart resets it, which is
// acceptable for a burst guard; the node also dedupes request ids for a short TTL.
type linkOpenLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func newLinkOpenLimiter() *linkOpenLimiter {
	return &linkOpenLimiter{hits: map[string][]time.Time{}}
}

func (l *linkOpenLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-time.Minute)
	kept := l.hits[key][:0]
	for _, t := range l.hits[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= linkOpenRatePerMinute {
		l.hits[key] = kept
		return false
	}
	kept = append(kept, now)
	l.hits[key] = kept
	if len(l.hits) > 4096 {
		// Bound memory: drop the oldest idle keys.
		oldest := ""
		var oldestAt time.Time
		for k, ts := range l.hits {
			if len(ts) == 0 {
				delete(l.hits, k)
				continue
			}
			if oldest == "" || ts[0].Before(oldestAt) {
				oldest, oldestAt = k, ts[0]
			}
		}
		if oldest != "" {
			delete(l.hits, oldest)
		}
	}
	return true
}

// linkMachineAdapter exposes the hub machine to the httpauth route handlers.
type linkMachineAdapter struct{ m *Machine }

func (a linkMachineAdapter) Call(ctx context.Context, method string, params any, out any) error {
	return a.m.call(ctx, method, params, out)
}

func (a linkMachineAdapter) Announces(capability string) bool { return a.m.announces(capability) }

// linkRoutingRoutes mounts browser discovery and native open on the protected app API.
func (h *Hub) linkRoutingRoutes(api *http.ServeMux) {
	limiter := newLinkOpenLimiter()
	deps := &linkRoutingDeps{
		h:       h,
		limiter: limiter,
		withMachine: func(fn func(http.ResponseWriter, *http.Request, httpauth.LinkMachine)) http.HandlerFunc {
			return h.withMachine(func(w http.ResponseWriter, r *http.Request, m *Machine) {
				fn(w, r, linkMachineAdapter{m: m})
			})
		},
	}
	httpauth.RegisterLinkRoutingRoutes(api, deps)
}

// linkRoutingDeps is the unexported hub implementation of httpauth.LinkRouting.
type linkRoutingDeps struct {
	h           *Hub
	limiter     *linkOpenLimiter
	withMachine func(fn func(http.ResponseWriter, *http.Request, httpauth.LinkMachine)) http.HandlerFunc
}

func (d *linkRoutingDeps) WithMachine(fn func(http.ResponseWriter, *http.Request, httpauth.LinkMachine)) http.HandlerFunc {
	return d.withMachine(fn)
}

func (d *linkRoutingDeps) OwnDevice(r *http.Request) bool {
	return userDeviceWrite(principalOf(r.Context()))
}

func (d *linkRoutingDeps) OpenAllowed(r *http.Request, machineID string) bool {
	p := principalOf(r.Context())
	return d.limiter.allow(p.ID+"|"+machineID, time.Now())
}

func (d *linkRoutingDeps) Audit(r *http.Request, machineID, action string, detail map[string]any) {
	raw, err := json.Marshal(detail)
	if err != nil {
		return
	}
	d.h.machineAudit(r.Context(), machineID, action, trustActor(principalOf(r.Context())), raw)
}

func (d *linkRoutingDeps) CallErr(w http.ResponseWriter, r *http.Request, err error) {
	callErr(w, r, err)
}
