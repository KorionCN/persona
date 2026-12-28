//persona:layer application
package sessionexec

import (
	"context"

	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
	"github.com/nwverse/persona/server/internal/wireids"
)

// scopedPageItems is how many items one older page of a scoped search reads.
const scopedPageItems = 2000

// HitReader searches one candidate's files. The node supplies the raw prefilter and how a transcript is opened; Scoped
// is a search of one session (SessionsSearchParams.SessionID).
type HitReader struct {
	MayMatch func(ctx context.Context, path string) bool
	Open     func(id, path string) (*transcript.File, []proto.Item, error)
	Scoped   bool
}

// Search searches c's newest file, and (for a continued Codex thread) its older segments, for words; ok is false when
// it has no hit to show at all. hitBytes is the total snippet length added (the caller's own size cap), and partial is
// true when ctx ended before every older segment of a continued Codex thread was searched.
//
// Across sessions it reads what opening the file parses: the end of a large one. Scoped, its answer is about the whole
// session, so it pages back to the file's first line, goes on counting past the hit cap, and is partial when any of the
// session could not be read.
func (r HitReader) Search(ctx context.Context, c SearchCandidate, words []string, includeTools bool) (sess devicewire.SearchSession, hitBytes int, partial bool, ok bool) {
	maxHits := SearchMaxHitsPerSession
	if r.Scoped {
		maxHits = searchMaxHitsScoped
	}
	sess = devicewire.SearchSession{SessionID: wireids.SessionID(c.ID), Harness: c.Harness, Cwd: c.Cwd, Title: c.Title, UpdatedAt: c.Mtime}
	add := func(f *transcript.File, items []proto.Item, older bool) {
		hits, more, n := SearchItemsForHits(f, items, words, includeTools, maxHits-len(sess.Hits))
		if older {
			for i := range hits {
				hits[i].ItemID, hits[i].Seq, hits[i].Segment = "", 0, "older"
			}
		}
		sess.Hits = append(sess.Hits, hits...)
		sess.MoreHits += more
		hitBytes += n
	}
	if c.Path != "" {
		if r.MayMatch(ctx, c.Path) {
			f, items, err := r.Open(c.ID, c.Path)
			if err == nil {
				add(f, items, false)
				if r.Scoped {
					partial = !eachOlderPage(ctx, f, items, func(page []proto.Item) { add(f, page, false) })
				}
			} else if r.Scoped {
				partial = true
			}
		} else if ctx.Err() != nil {
			return devicewire.SearchSession{}, 0, true, false
		}
	}
	for _, old := range c.OlderCodexSegments {
		if err := ctx.Err(); err != nil {
			partial = true
			break
		}
		if !r.Scoped && len(sess.Hits) >= maxHits {
			break
		}
		if !r.MayMatch(ctx, old) {
			if ctx.Err() != nil {
				partial = true
				break
			}
			continue
		}
		of := transcript.NewFile(old)
		items, err := of.Refresh() // a file of its own, read once: every line it has, or the end of a large one
		if err != nil {
			partial = partial || r.Scoped
			continue
		}
		add(of, items, true)
		if r.Scoped && !eachOlderPage(ctx, of, items, func(page []proto.Item) { add(of, page, true) }) {
			partial = true
		}
	}
	if len(sess.Hits) == 0 {
		return devicewire.SearchSession{}, 0, partial, false
	}
	return sess, hitBytes, partial, true
}

// eachOlderPage gives each the pages before items, the newest first, back to the file's first line; false when ctx
// ended or the file changed before that.
func eachOlderPage(ctx context.Context, f *transcript.File, items []proto.Item, each func([]proto.Item)) bool {
	before := 0
	if len(items) > 0 {
		before = items[0].Seq
	}
	for {
		if ctx.Err() != nil {
			return false
		}
		page, more, _ := f.Page(before, scopedPageItems)
		if len(page) > 0 {
			each(page)
			before = page[0].Seq
		}
		if !more {
			return true
		}
		if len(page) == 0 {
			return false
		}
	}
}
