package larksync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/extensions/lark/syncalgo"
	"github.com/nwverse/persona/server/extensions/lark/syncread"
	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/kbwire"
	"github.com/nwverse/persona/server/internal/larksyncwire"
)

// The reader is shared with the Lark extension (server/extensions/lark/syncread). This file is where the built-in sync
// calls it: the hub's contract types in, the reader's out, and back.

const (
	chatResourceStem = syncread.ChatResourceStem
	scopeGapResource = syncread.ScopeGapResource
)

type docSearchProgress = syncread.DocSearchProgress

func isScopeGap(e larksyncwire.ResourceError) bool {
	return syncread.IsScopeGap(syncread.ResourceError(e))
}

// Syncer reads one binding with the shared reader. One Syncer per binding: its rate limits are its own.
type Syncer struct{ r *syncread.Syncer }

var (
	_ larksyncwire.Syncer                = (*Syncer)(nil)
	_ larksyncwire.NameResolver          = (*Syncer)(nil)
	_ larksyncwire.ChatNameResolver      = (*Syncer)(nil)
	_ larksyncwire.PendingLinkBackfiller = (*Syncer)(nil)
)

// NewSyncer is a binding's reader. httpClient nil uses a client with a 60 s timeout; now nil is time.Now.
func NewSyncer(httpClient *http.Client, now func() time.Time) *Syncer {
	return &Syncer{syncread.NewSyncer(httpClient, now)}
}

type tokenFunc = func(ctx context.Context) (string, error)

func (s *Syncer) Run(ctx context.Context, b larksyncwire.Binding, token tokenFunc, cursors map[string]string, idx larksyncwire.Index) (larksyncwire.Result, error) {
	res, err := s.r.Run(ctx, readerBinding(b), readerToken(token), cursors, indexAdapter{idx})
	return hubResult(res), hubError(err)
}

func (s *Syncer) Media(ctx context.Context, b larksyncwire.Binding, token tokenFunc, ref string, limit int64) ([]byte, string, error) {
	data, mime, err := s.r.Media(ctx, readerBinding(b), readerToken(token), ref, limit)
	return data, mime, hubError(err)
}

func (s *Syncer) ResolveUserNames(ctx context.Context, b larksyncwire.Binding, token tokenFunc, openIDs []string) (map[string]string, error) {
	names, err := s.r.ResolveUserNames(ctx, readerBinding(b), readerToken(token), openIDs)
	return names, hubError(err)
}

func (s *Syncer) ResolveNamesWithFallback(ctx context.Context, b larksyncwire.Binding, token tokenFunc, req larksyncwire.NameResolveRequest) (larksyncwire.NameResolveResult, error) {
	res, err := s.r.ResolveNamesWithFallback(ctx, readerBinding(b), readerToken(token), syncread.NameResolveRequest{
		OpenIDs:        each(req.OpenIDs, func(id larksyncwire.OpenID) syncread.OpenID { return syncread.OpenID(id) }),
		ChatSenders:    req.ChatSenders,
		P2PChatIDs:     each(req.P2PChatIDs, func(id larksyncwire.ChatID) syncread.ChatID { return syncread.ChatID(id) }),
		SampleMessages: req.SampleMessages, SampleTimes: req.SampleTimes, SampleChats: req.SampleChats,
		NameBook: req.NameBook, Progress: req.Progress,
	})
	return larksyncwire.NameResolveResult(res), hubError(err)
}

func (s *Syncer) ExtractDocLinks(text string) []larksyncwire.PendingLinkCandidate {
	return each(s.r.ExtractDocLinks(text), func(c syncread.PendingLinkCandidate) larksyncwire.PendingLinkCandidate {
		return larksyncwire.PendingLinkCandidate{Token: c.Token, ObjType: larksyncwire.LinkObjType(c.ObjType), URL: c.URL, MessageAt: c.MessageAt}
	})
}

func (s *Syncer) MergePendingLinks(existingCursor string, add []larksyncwire.PendingLinkCandidate) (string, int) {
	return s.r.MergePendingLinks(existingCursor, each(add, func(c larksyncwire.PendingLinkCandidate) syncread.PendingLinkCandidate {
		return syncread.PendingLinkCandidate{Token: c.Token, ObjType: syncread.LinkObjType(c.ObjType), URL: c.URL, MessageAt: c.MessageAt}
	}))
}

// each converts a slice, keeping nil nil.
func each[A, B any](in []A, f func(A) B) []B {
	if in == nil {
		return nil
	}
	out := make([]B, len(in))
	for i, v := range in {
		out[i] = f(v)
	}
	return out
}

func readerBinding(b larksyncwire.Binding) syncread.Binding {
	return syncread.Binding{Key: b.Key, BotID: b.BotID, AccountID: b.AccountID, Label: b.Label, Tier: b.Tier, Mode: b.Mode,
		App: syncread.App{AppID: b.App.AppID, Domain: b.App.Domain}, Backfill: b.Backfill, Budget: b.Budget,
		AuthorizedAt: b.AuthorizedAt, GrantedScopes: b.GrantedScopes}
}

// readerToken hands the reader the hub's token failures as its own kind of error: it stops a run by their kind.
func readerToken(token tokenFunc) tokenFunc {
	return func(ctx context.Context) (string, error) {
		tok, err := token(ctx)
		var e *larksyncwire.Error
		if errors.As(err, &e) && e != nil {
			own := syncread.Error(*e)
			err = &own
		}
		return tok, err
	}
}

// hubError is a reader's failure as the hub's error.
func hubError(err error) error {
	var e *syncread.Error
	switch {
	case errors.As(err, &e) && e != nil:
		own := larksyncwire.Error(*e)
		return &own
	case errors.Is(err, syncread.ErrTooLarge):
		return fmt.Errorf("%w%s", botcard.ErrTooLarge, strings.TrimPrefix(err.Error(), syncread.ErrTooLarge.Error()))
	}
	return err
}

func readerSource(r larksyncwire.SourceRef) syncread.SourceRef { return syncread.SourceRef(r) }
func hubSource(r syncread.SourceRef) larksyncwire.SourceRef    { return larksyncwire.SourceRef(r) }

func readerRecord(r larksyncwire.IndexRecord) syncread.IndexRecord {
	return syncread.IndexRecord{Key: r.Key, Kind: r.Kind, Revision: r.Revision, BodyHash: r.BodyHash, Sources: each(r.Sources, readerSource), Updated: r.Updated}
}

func hubRecord(r syncread.IndexRecord) larksyncwire.IndexRecord {
	return larksyncwire.IndexRecord{Key: r.Key, Kind: r.Kind, Revision: r.Revision, BodyHash: r.BodyHash, Sources: each(r.Sources, hubSource), Updated: r.Updated}
}

func hubResult(res syncread.Result) larksyncwire.Result {
	return larksyncwire.Result{
		Messages: each(res.Messages, func(m syncread.Message) larksyncwire.Message {
			return larksyncwire.Message{ID: m.ID, ChatID: m.ChatID, ChatName: m.ChatName, ChatType: m.ChatType, ThreadID: m.ThreadID,
				SenderID: m.SenderID, SenderName: m.SenderName, Mine: m.Mine, Type: m.Type, Text: m.Text, At: m.At,
				Files:   each(m.Files, func(a syncread.Attachment) larksyncwire.Attachment { return larksyncwire.Attachment(a) }),
				Sources: each(m.Sources, hubSource)}
		}),
		Docs: each(res.Docs, func(d syncread.Doc) larksyncwire.Doc {
			return larksyncwire.Doc{Key: d.Key, Kind: d.Kind, ObjToken: d.ObjToken, ObjType: d.ObjType, Aliases: d.Aliases, Revision: d.Revision,
				Title: d.Title, URL: d.URL, Note: d.Note, Body: d.Body, BodyHash: d.BodyHash, At: d.At,
				Sources: each(d.Sources, hubSource), Signals: d.Signals}
		}),
		Cursors:   res.Cursors,
		Errors:    each(res.Errors, func(e syncread.ResourceError) larksyncwire.ResourceError { return larksyncwire.ResourceError(e) }),
		Partial:   res.Partial,
		Completed: res.Completed,
	}
}

// indexAdapter is the run's staging index (service_store.go): a Put there writes nothing before the commit.
type indexAdapter struct{ idx larksyncwire.Index }

func (x indexAdapter) Lookup(ctx context.Context, keys []string) (map[string]syncread.IndexRecord, error) {
	got, err := x.idx.Lookup(ctx, keys)
	if err != nil {
		return nil, err
	}
	out := make(map[string]syncread.IndexRecord, len(got))
	for k, r := range got {
		out[k] = readerRecord(r)
	}
	return out, nil
}

func (x indexAdapter) Put(ctx context.Context, recs []syncread.IndexRecord) error {
	return x.idx.Put(ctx, each(recs, hubRecord))
}

// TokenFromURL returns the document, wiki or minutes token used by the knowledge base.
func TokenFromURL(u string) (kind, token string) { return syncalgo.TokenFromURL(u) }

func docLinkFromURL(u string) (objType, token string, ok bool) {
	typ, token, ok := syncalgo.DocLinkFromURL(u)
	return string(typ), token, ok
}

// MessageFingerprint matches messages across sync and gateway reads.
func MessageFingerprint(chatName, sender string, at time.Time, body string) string {
	return syncalgo.MessageFingerprint(chatName, sender, at, body)
}

// mergeExternalKBLinks merges link-only Feishu / Lark document, wiki, and minutes stubs recorded in the knowledge base
// by other connectors into an existing PendingLinksCursor payload. Existing queued tokens (and resolved wiki aliases)
// keep their status and retry schedule; links seen within recentLinkWindow receive live priority.
func mergeExternalKBLinks(existingCursor string, kbItems []kbwire.Item, haveBody map[string]bool, aliasHasBody map[string]bool, now time.Time) (string, int) {
	refs := make([]syncalgo.LinkReference, len(kbItems))
	for i, it := range kbItems {
		refs[i] = syncalgo.LinkReference{URL: it.URL, At: it.At}
	}
	candidates := slices.DeleteFunc(syncalgo.ExternalLinks(refs), func(c syncalgo.LinkCandidate) bool {
		key := larksyncwire.KeyDoc + c.Token
		if c.ObjType == syncalgo.ObjMinutes {
			key = larksyncwire.KeyMinute + c.Token
		}
		return haveBody[key] || aliasHasBody[c.Token]
	})
	return syncalgo.MergePendingLinks(existingCursor, candidates, now)
}
