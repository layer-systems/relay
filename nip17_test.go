package main

import (
	"context"
	"encoding/json"
	"iter"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/slicestore"
	"fiatjaf.com/nostr/khatru"
	"github.com/fasthttp/websocket"
)

// These tests talk to a real khatru relay over websockets so that every
// protocol path (REQ, live subscriptions, COUNT, AUTH) is exercised exactly as
// a client would see it.

type keypair struct {
	sk nostr.SecretKey
	pk string
}

func newKeypair(t *testing.T) keypair {
	t.Helper()
	sk := nostr.Generate()
	return keypair{sk, sk.Public().Hex()}
}

func signedEvent(t *testing.T, signer keypair, kind nostr.Kind, tags nostr.Tags, createdAt nostr.Timestamp) *nostr.Event {
	t.Helper()
	evt := &nostr.Event{
		PubKey:    signer.sk.Public(),
		CreatedAt: createdAt,
		Kind:      kind,
		Tags:      tags,
		Content:   "opaque",
	}
	if err := evt.Sign(signer.sk); err != nil {
		t.Fatal(err)
	}
	return evt
}

// giftWrap builds a kind 1059 envelope signed by a random key, as NIP-59 does.
func giftWrap(t *testing.T, createdAt nostr.Timestamp, recipients ...string) *nostr.Event {
	t.Helper()
	tags := nostr.Tags{}
	for _, r := range recipients {
		tags = append(tags, nostr.Tag{"p", r})
	}
	return signedEvent(t, newKeypair(t), KindGiftWrap, tags, createdAt)
}

type testRelay struct {
	url   string
	store func(context.Context, nostr.Event) error
}

func newTestRelay(t *testing.T) *testRelay {
	t.Helper()
	if os.Getenv("TEST_DATABASE_URL") != "" {
		db := testPostgres(t)
		db.limit = 100
		return serve(t, newRelay(db))
	}
	r := khatru.NewRelay()
	store := &slicestore.SliceStore{}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	r.StoreEvent = func(_ context.Context, e nostr.Event) error { return store.SaveEvent(e) }
	r.QueryStored = func(ctx context.Context, f nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			limit := f.Limit
			f.Limit = 0
			n := 0
			for e := range store.QueryEvents(f, 100) {
				if canRead(khatru.GetAllAuthed(ctx), e) {
					n++
					if !yield(e) || n == limit {
						return
					}
				}
			}
		}
	}
	r.Count = func(ctx context.Context, f nostr.Filter) (uint32, error) {
		var n uint32
		f.Limit = 0
		for range r.QueryStored(ctx, f) {
			n++
		}
		return n, nil
	}
	ProtectGiftWraps(r)
	return serve(t, r)
}

func serve(t *testing.T, r *khatru.Relay) *testRelay {
	server := httptest.NewServer(r)
	t.Cleanup(server.Close)
	return &testRelay{url: "ws" + strings.TrimPrefix(server.URL, "http"), store: r.StoreEvent}
}

func (tr *testRelay) seed(t *testing.T, events ...*nostr.Event) {
	for _, e := range events {
		if err := tr.store(t.Context(), *e); err != nil {
			t.Fatal(err)
		}
	}
}

// Exercise multi-filter REQs on the wire, including events a client library
// might otherwise discard locally.
type client struct {
	*websocket.Conn
	challenge string
}

func (tr *testRelay) connect(t *testing.T) *client {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(tr.url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &client{Conn: c}
}

func (c *client) send(t *testing.T, args ...any) {
	t.Helper()
	if err := c.WriteJSON(args); err != nil {
		t.Fatal(err)
	}
}
func (c *client) read(t *testing.T) []json.RawMessage {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		var msg []json.RawMessage
		if err := c.ReadJSON(&msg); err != nil {
			t.Fatal(err)
		}
		switch string(msg[0]) {
		case `"AUTH"`:
			if err := json.Unmarshal(msg[1], &c.challenge); err != nil {
				t.Fatal(err)
			}
		case `"NOTICE"`:
			t.Log(string(msg[1]))
		default:
			return msg
		}
	}
}

func (tr *testRelay) connectAs(t *testing.T, user keypair) *client {
	t.Helper()
	c := tr.connect(t)
	_, closed := collect(t, c, nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}})
	if !strings.HasPrefix(closed, "auth-required:") || c.challenge == "" {
		t.Fatalf("missing AUTH challenge: %s", closed)
	}
	c.authenticate(t, tr.url, user)
	return c
}

func (c *client) authenticate(t *testing.T, url string, user keypair) {
	e := signedEvent(t, user, 22242, nostr.Tags{{"relay", url}, {"challenge", c.challenge}}, nostr.Now())
	c.send(t, "AUTH", e)
	if msg := c.read(t); string(msg[0]) != `"OK"` || string(msg[2]) != "true" {
		t.Fatalf("AUTH: %s", msg)
	}
}

func (c *client) publish(t *testing.T, e *nostr.Event, want bool) {
	t.Helper()
	c.send(t, "EVENT", e)
	msg := c.read(t)
	if string(msg[0]) != `"OK"` || (string(msg[2]) == "true") != want {
		t.Fatalf("publish kind %d: %s", e.Kind, msg)
	}
}

func collect(t *testing.T, c *client, filters ...nostr.Filter) (ids []string, closed string) {
	t.Helper()
	args := []any{"REQ", "test"}
	for _, f := range filters {
		args = append(args, f)
	}
	c.send(t, args...)
	for {
		msg := c.read(t)
		switch string(msg[0]) {
		case `"EVENT"`:
			ids = append(ids, eventID(t, msg))
		case `"EOSE"`:
			return ids, ""
		case `"CLOSED"`:
			if err := json.Unmarshal(msg[2], &closed); err != nil {
				t.Fatal(err)
			}
			return ids, closed
		default:
			t.Fatalf("unexpected message: %s", msg)
		}
	}
}

func eventID(t *testing.T, msg []json.RawMessage) string {
	var e nostr.Event
	if string(msg[0]) != `"EVENT"` || json.Unmarshal(msg[2], &e) != nil || !e.CheckID() || !e.VerifySignature() {
		t.Fatalf("invalid event: %s", msg)
	}
	return e.ID.Hex()
}

func count(t *testing.T, c *client, f nostr.Filter) int64 {
	c.send(t, "COUNT", "count", f)
	msg := c.read(t)
	var body struct{ Count int64 }
	if string(msg[0]) != `"COUNT"` || json.Unmarshal(msg[2], &body) != nil {
		t.Fatalf("COUNT: %s", msg)
	}
	return body.Count
}

func assertIDs(t *testing.T, name string, got []string, want ...string) {
	t.Helper()
	slices.Sort(got)
	want = slices.Clone(want)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s: got %v, want %v", name, got, want)
	}
}

type fixture struct {
	alice, bob, carol keypair
	aliceWrap         *nostr.Event // addressed to alice
	bobWrap           *nostr.Event // addressed to bob
	sharedWrap        *nostr.Event // p-tagged alice and carol
	note              *nostr.Event // public kind 1 by carol mentioning alice
}

func newFixture(t *testing.T, tr *testRelay) fixture {
	t.Helper()
	now := nostr.Now()
	f := fixture{alice: newKeypair(t), bob: newKeypair(t), carol: newKeypair(t)}
	f.aliceWrap = giftWrap(t, now-30, f.alice.pk)
	f.bobWrap = giftWrap(t, now-20, f.bob.pk)
	f.sharedWrap = giftWrap(t, now-10, f.alice.pk, f.carol.pk)
	f.note = signedEvent(t, f.carol, 1, nostr.Tags{{"p", f.alice.pk}}, now-5)
	tr.seed(t, f.aliceWrap, f.bobWrap, f.sharedWrap, f.note)
	return f
}

func TestGiftWrapStoredUnauthenticated(t *testing.T) {
	tr := newTestRelay(t)
	f := newFixture(t, tr)
	conn := tr.connect(t)

	allIDs := []nostr.ID{f.aliceWrap.ID, f.bobWrap.ID, f.sharedWrap.ID, f.note.ID}

	ids, closed := collect(t, conn, nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}, Tags: nostr.TagMap{"p": {f.alice.pk}}})
	if !strings.HasPrefix(closed, "auth-required:") || len(ids) != 0 {
		t.Fatalf("explicit gift wrap query: closed=%q ids=%v", closed, ids)
	}

	cases := []struct {
		name    string
		filters []nostr.Filter
		want    []string
	}{
		{"omitted kinds", []nostr.Filter{{}}, []string{f.note.ID.Hex()}},
		{"omitted kinds with #p", []nostr.Filter{{Tags: nostr.TagMap{"p": {f.alice.pk}}}}, []string{f.note.ID.Hex()}},
		{"ID-only", []nostr.Filter{{IDs: allIDs}}, []string{f.note.ID.Hex()}},
		{"author of wrap", []nostr.Filter{{Authors: []nostr.PubKey{f.aliceWrap.PubKey}}}, nil},
		{"multiple filters", []nostr.Filter{{IDs: []nostr.ID{f.aliceWrap.ID}}, {Kinds: []nostr.Kind{1}}}, []string{f.note.ID.Hex()}},
		{"public kind", []nostr.Filter{{Kinds: []nostr.Kind{1}}}, []string{f.note.ID.Hex()}},
	}
	for _, tc := range cases {
		ids, closed := collect(t, conn, tc.filters...)
		if closed != "" {
			t.Errorf("%s: unexpected CLOSED %q", tc.name, closed)
		}
		assertIDs(t, tc.name, ids, tc.want...)
	}
}

func TestGiftWrapStoredWrongRecipient(t *testing.T) {
	tr := newTestRelay(t)
	f := newFixture(t, tr)
	conn := tr.connectAs(t, f.bob)

	// Asking only for someone else's gift wraps is refused outright.
	ids, closed := collect(t, conn, nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}, Tags: nostr.TagMap{"p": {f.alice.pk}}})
	if !strings.HasPrefix(closed, "restricted:") || len(ids) != 0 {
		t.Fatalf("other recipient query: closed=%q ids=%v", closed, ids)
	}

	cases := []struct {
		name    string
		filters []nostr.Filter
		want    []string
	}{
		{"kind 1059 without #p", []nostr.Filter{{Kinds: []nostr.Kind{KindGiftWrap}}}, []string{f.bobWrap.ID.Hex()}},
		{"multiple recipient values", []nostr.Filter{{Kinds: []nostr.Kind{KindGiftWrap}, Tags: nostr.TagMap{"p": {f.bob.pk, f.alice.pk, f.carol.pk}}}}, []string{f.bobWrap.ID.Hex()}},
		{"mixed kinds", []nostr.Filter{{Kinds: []nostr.Kind{1, KindGiftWrap}}}, []string{f.bobWrap.ID.Hex(), f.note.ID.Hex()}},
		{"mixed kinds, other recipient", []nostr.Filter{{Kinds: []nostr.Kind{1, KindGiftWrap}, Tags: nostr.TagMap{"p": {f.alice.pk}}}}, []string{f.note.ID.Hex()}},
		{"omitted kinds", []nostr.Filter{{}}, []string{f.bobWrap.ID.Hex(), f.note.ID.Hex()}},
		{"ID-only for other's wraps", []nostr.Filter{{IDs: []nostr.ID{f.aliceWrap.ID, f.sharedWrap.ID}}}, nil},
		{"multiple filters", []nostr.Filter{{IDs: []nostr.ID{f.aliceWrap.ID}}, {Authors: []nostr.PubKey{f.sharedWrap.PubKey}}, {Kinds: []nostr.Kind{KindGiftWrap}}}, []string{f.bobWrap.ID.Hex()}},
	}
	for _, tc := range cases {
		ids, closed := collect(t, conn, tc.filters...)
		if closed != "" {
			t.Errorf("%s: unexpected CLOSED %q", tc.name, closed)
		}
		assertIDs(t, tc.name, ids, tc.want...)
	}
}

func TestGiftWrapStoredRecipientAccess(t *testing.T) {
	tr := newTestRelay(t)
	f := newFixture(t, tr)
	alice := tr.connectAs(t, f.alice)
	carol := tr.connectAs(t, f.carol)

	ids, closed := collect(t, alice, nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}, Tags: nostr.TagMap{"p": {f.alice.pk}}})
	if closed != "" {
		t.Fatalf("recipient query closed: %q", closed)
	}
	assertIDs(t, "alice #p", ids, f.aliceWrap.ID.Hex(), f.sharedWrap.ID.Hex())

	ids, _ = collect(t, alice, nostr.Filter{IDs: []nostr.ID{f.aliceWrap.ID, f.bobWrap.ID}})
	assertIDs(t, "alice ID-only", ids, f.aliceWrap.ID.Hex())

	// carol is the second p tag of the shared wrap
	ids, _ = collect(t, carol, nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}})
	assertIDs(t, "carol second recipient", ids, f.sharedWrap.ID.Hex())
}

func TestGiftWrapCount(t *testing.T) {
	tr := newTestRelay(t)
	f := newFixture(t, tr)
	anon := tr.connect(t)
	bob := tr.connectAs(t, f.bob)
	alice := tr.connectAs(t, f.alice)

	cases := []struct {
		name   string
		conn   *client
		filter nostr.Filter
		want   int64
	}{
		{"anon omitted kinds", anon, nostr.Filter{}, 1},
		{"anon ID-only", anon, nostr.Filter{IDs: []nostr.ID{f.aliceWrap.ID, f.note.ID}}, 1},
		{"anon explicit kind", anon, nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}}, 0},
		{"anon public kind", anon, nostr.Filter{Kinds: []nostr.Kind{1}}, 1},
		{"bob omitted kinds", bob, nostr.Filter{}, 2},
		{"bob kind 1059", bob, nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}}, 1},
		{"bob mixed recipients", bob, nostr.Filter{Kinds: []nostr.Kind{1, KindGiftWrap}, Tags: nostr.TagMap{"p": {f.bob.pk, f.alice.pk}}}, 2},
		{"bob other recipient", bob, nostr.Filter{Tags: nostr.TagMap{"p": {f.alice.pk}}}, 1},
		{"alice kind 1059", alice, nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}}, 2},
		{"alice #p", alice, nostr.Filter{Tags: nostr.TagMap{"p": {f.alice.pk}}}, 3},
	}
	for _, tc := range cases {
		if got := count(t, tc.conn, tc.filter); got != tc.want {
			t.Errorf("%s: count %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestGiftWrapLiveSubscriptions(t *testing.T) {
	tr := newTestRelay(t)
	alice, bob := newKeypair(t), newKeypair(t)

	sender := tr.connect(t)
	since := nostr.Now() - 1
	subscribe := func(c *client, filters ...nostr.Filter) *client {
		if ids, closed := collect(t, c, filters...); closed != "" || len(ids) != 0 {
			t.Fatalf("subscribe: %s %v", closed, ids)
		}
		return c
	}
	subs := map[string]*client{
		"anon omitted kinds":        subscribe(tr.connect(t), nostr.Filter{Since: since}),
		"anon limit 0 kinds 1,1059": subscribe(tr.connect(t), nostr.Filter{Kinds: []nostr.Kind{1, KindGiftWrap}, Since: since, LimitZero: true}),
		"anon kind 1059 limit 0":    subscribe(tr.connect(t), nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}, Since: since, LimitZero: true}, nostr.Filter{Kinds: []nostr.Kind{1}, Since: since}),
		"bob mixed recipients":      subscribe(tr.connectAs(t, bob), nostr.Filter{Kinds: []nostr.Kind{1, KindGiftWrap}, Tags: nostr.TagMap{"p": {bob.pk, alice.pk}}, Since: since}),
		"bob multiple filters":      subscribe(tr.connectAs(t, bob), nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}, Since: since}, nostr.Filter{Kinds: []nostr.Kind{1}, Since: since}),
		"alice recipient":           subscribe(tr.connectAs(t, alice), nostr.Filter{Kinds: []nostr.Kind{1, KindGiftWrap}, Tags: nostr.TagMap{"p": {alice.pk}}, Since: since}),
		"alice omitted kinds":       subscribe(tr.connectAs(t, alice), nostr.Filter{Since: since}),
	}

	wrap := giftWrap(t, nostr.Now(), alice.pk)
	note := signedEvent(t, bob, 1, nostr.Tags{{"p", alice.pk}}, nostr.Now())
	sender.publish(t, wrap, true)
	sender.publish(t, note, true)
	for name, c := range subs {
		want := []string{note.ID.Hex()}
		if strings.HasPrefix(name, "alice") {
			want = append(want, wrap.ID.Hex())
		}
		var got []string
		for range want {
			got = append(got, eventID(t, c.read(t)))
		}
		assertIDs(t, name, got, want...)
	}
}

func TestCanReadGiftWrap(t *testing.T) {
	alice, bob := newKeypair(t), newKeypair(t)
	wrap := giftWrap(t, nostr.Now(), alice.pk)
	if canRead(nil, *wrap) || canRead([]nostr.PubKey{bob.sk.Public()}, *wrap) || !canRead([]nostr.PubKey{alice.sk.Public()}, *wrap) {
		t.Fatal("gift wrap readable by wrong user")
	}
	// a "p" tag key without a value must not match the empty pubkey
	malformed := signedEvent(t, bob, KindGiftWrap, nostr.Tags{{"p"}, {"P", alice.pk}}, nostr.Now())
	if canRead(nil, *malformed) || canRead([]nostr.PubKey{alice.sk.Public()}, *malformed) {
		t.Fatal("malformed gift wrap readable")
	}
	if !canRead(nil, *signedEvent(t, bob, 1, nil, nostr.Now())) {
		t.Fatal("public event not readable")
	}
}

func TestGiftWrapLimit(t *testing.T) {
	tr := newTestRelay(t)
	f := newFixture(t, tr)
	ids, _ := collect(t, tr.connectAs(t, f.bob), nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}, Limit: 1})
	assertIDs(t, "latest visible wrap", ids, f.bobWrap.ID.Hex())
}
