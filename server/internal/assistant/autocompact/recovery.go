package autocompact

import (
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
)

// Cache prewarms source records only. Checkpoints, live receipts and
// authorization always come from the requesting conversation.
type Cache struct {
	mu      sync.Mutex
	entries map[[2]string]cached
	busy    map[[2]string]inFlight
	nextGen uint64
}
type cached struct {
	data  prompts.CompactRecovery
	at    time.Time
	epoch int64
}
type inFlight struct {
	epoch int64
	gen   uint64
}

func (c *Cache) Prepare(ctx context.Context, key [2]string, epoch int64, read func(context.Context) prompts.CompactRecovery) {
	c.mu.Lock()
	if cur, busy := c.busy[key]; busy && cur.epoch >= epoch {
		c.mu.Unlock()
		return
	}
	if entry, ok := c.entries[key]; ok && entry.epoch > epoch {
		c.mu.Unlock()
		return
	}
	if c.busy == nil {
		c.busy = map[[2]string]inFlight{}
	}
	c.nextGen++
	gen := c.nextGen
	c.busy[key] = inFlight{epoch: epoch, gen: gen}
	c.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		var data prompts.CompactRecovery
		completed := false
		defer func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			cur, busy := c.busy[key]
			superseded := busy && cur.gen != gen
			if busy && cur.gen == gen {
				delete(c.busy, key)
			}
			if !completed || superseded {
				return
			}
			if entry, ok := c.entries[key]; ok && entry.epoch > epoch {
				return
			}
			// A scoped wait lookup has a shorter deadline than the enclosing prewarm.
			if ctx.Err() != nil || data.TimedOut {
				if entry, ok := c.entries[key]; ok && entry.epoch == epoch {
					delete(c.entries, key)
				}
				return
			}
			c.save(key, epoch, data)
		}()
		data = read(ctx)
		completed = true
	}()
}
func (c *Cache) save(key [2]string, epoch int64, data prompts.CompactRecovery) {
	if existing, ok := c.entries[key]; ok && existing.epoch > epoch {
		return
	}
	if c.entries == nil || len(c.entries) >= 512 {
		c.entries = map[[2]string]cached{}
	}
	c.entries[key] = cached{data, time.Now(), epoch}
}
func (c *Cache) Load(key [2]string, epoch int64) (prompts.CompactRecovery, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || entry.epoch != epoch || time.Since(entry.at) >= 2*time.Minute {
		return prompts.CompactRecovery{}, false
	}
	return entry.data, true
}
func (c *Cache) Preparing(key [2]string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.busy[key]
	return ok
}

// AppendLegacy reads only the project path resolved by the knowledge store.
func AppendLegacy(out *prompts.CompactRecovery, slug, path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	info, statErr := f.Stat()
	raw, readErr := io.ReadAll(io.LimitReader(f, 8192))
	if readErr == nil && statErr == nil {
		out.Legacy = append(out.Legacy, prompts.RecoveryEntry{Source: "project/" + slug + "/STATE.md mtime=" + info.ModTime().UTC().Format(time.RFC3339), Text: strings.ToValidUTF8(string(raw), "")})
	}
}
