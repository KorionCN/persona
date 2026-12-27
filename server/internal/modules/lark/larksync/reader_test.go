package larksync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/nwverse/persona/server/extensions/lark/syncread"
	"github.com/nwverse/persona/server/extensions/lark/syncread/syncreadtest"
	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/larksyncwire"
)

// fill sets every field of v to a value of its own, so a field the conversion forgets shows.
func fill(v reflect.Value, n *int) {
	*n++
	switch v.Kind() {
	case reflect.String:
		v.SetString(fmt.Sprintf("v%d", *n))
	case reflect.Int, reflect.Int64:
		v.SetInt(int64(*n))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0), n)
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(k, n)
		fill(e, n)
		v.SetMapIndex(k, e)
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			v.Set(reflect.ValueOf(time.Unix(int64(*n), 0).UTC()))
			return
		}
		for i := range v.NumField() {
			fill(v.Field(i), n)
		}
	default:
		panic("reader_test: " + v.Kind().String())
	}
}

func filled[T any]() T {
	var v T
	n := 0
	fill(reflect.ValueOf(&v).Elem(), &n)
	return v
}

// What the reader found reaches the hub whole, and an index record comes back as it went.
func TestReaderConversionsLoseNothing(t *testing.T) {
	res := filled[syncread.Result]()
	if got, want := fmt.Sprintf("%+v", hubResult(res)), fmt.Sprintf("%+v", res); got != want {
		t.Errorf("result\n got %s\nwant %s", got, want)
	}
	if reflect.TypeFor[syncread.Result]().NumField() != reflect.TypeFor[larksyncwire.Result]().NumField() {
		t.Error("the two Result types differ")
	}
	rec := filled[larksyncwire.IndexRecord]()
	if got := hubRecord(readerRecord(rec)); !reflect.DeepEqual(got, rec) {
		t.Errorf("record %+v, want %+v", got, rec)
	}
	if got := hubResult(syncread.Result{}); !reflect.DeepEqual(got, larksyncwire.Result{}) {
		t.Errorf("an empty result became %+v", got)
	}
}

// Both sides decide alike whether content is new, whatever the index holds.
func TestReaderDecidesAsTheHub(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		hash := rapid.SampledFrom([]string{"", "a", "b"})
		old := larksyncwire.IndexRecord{Revision: rapid.Int64Range(0, 3).Draw(t, "old"), BodyHash: hash.Draw(t, "oldHash")}
		ok, rev, h := rapid.Bool().Draw(t, "ok"), rapid.Int64Range(0, 3).Draw(t, "rev"), hash.Draw(t, "hash")
		if got, want := syncread.Decide(readerRecord(old), ok, rev, h), larksyncwire.Decide(old, ok, rev, h); got != want {
			t.Fatalf("reader %s, hub %s", got, want)
		}
	})
}

// A token that cannot be had stops the run with the hub's kind of error, so the binding is asked to authorize again
// rather than counted as failing. A platform's refusal and an attachment over the limit keep theirs too.
func TestReaderErrorsStayTheHubs(t *testing.T) {
	t.Setenv("PERSONA_TEST_LARKSYNC_UNTHROTTLED", "1")
	clk := syncreadtest.NewClock()
	f := syncreadtest.NewOpen(t, clk)
	syncreadtest.EmptyDocs(f)
	s := NewSyncer(nil, clk.Now)
	b := larksyncwire.Binding{Key: "k", BotID: larksyncwire.PrimaryBot, AccountID: "feishu:t1:ou_a", Tier: larksyncwire.TierDocs,
		App: larksyncwire.App{AppID: "cli_a", Domain: f.URL}}
	lost := &larksyncwire.Error{Kind: larksyncwire.ErrKindInvalidGrant, Op: "token", Msg: "authorize again"}
	_, err := s.Run(t.Context(), b, func(context.Context) (string, error) { return "", fmt.Errorf("token: %w", lost) }, nil, &runStagingIndex{store: newMemSyncStore(clk.Now)})
	var e *larksyncwire.Error
	if !errors.As(err, &e) || e.Kind != larksyncwire.ErrKindInvalidGrant {
		t.Fatalf("a lost grant: %v", err)
	}

	f.Handle("/open-apis/im/v1/messages/om_1/resources/img_1", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, 100)) })
	token := func(context.Context) (string, error) { return "tok", nil }
	if _, _, err := s.Media(t.Context(), b, token, "k|om_1|img_1|image", 10); !errors.Is(err, botcard.ErrTooLarge) {
		t.Fatalf("too large: %v", err)
	}
	f.Handle("/open-apis/im/v1/messages/om_1/resources/img_1", func(w http.ResponseWriter, _ *http.Request) {
		syncreadtest.WriteCode(w, http.StatusUnauthorized, 99991668, "bad token")
	})
	if _, _, err := s.Media(t.Context(), b, token, "k|om_1|img_1|image", 1000); !errors.As(err, &e) || e.Kind != larksyncwire.ErrKindAuth {
		t.Fatalf("a refused token: %v", err)
	}
}
