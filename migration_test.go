package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
)

func TestPostgresLifecycle(t *testing.T) {
	db := testPostgres(t)
	db.limit = 100
	author := newKeypair(t)
	now := nostr.Now()
	old := signedEvent(t, author, 30023, nostr.Tags{{"d", "a"}}, now-3)
	other := signedEvent(t, author, 30023, nostr.Tags{{"d", "b"}}, now-2)
	latest := signedEvent(t, author, 30023, old.Tags, now-1)
	expiredEvent := signedEvent(t, author, 1, nostr.Tags{{"expiration", fmt.Sprint(int64(now) - 1)}}, now-5)
	for _, e := range []*nostr.Event{old, other, expiredEvent} {
		if err := db.save(t.Context(), *e); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.init(); err != nil {
		t.Fatal(err)
	}
	tr := serve(t, newRelay(db))
	writer := tr.connect(t)
	check := func(want ...string) {
		t.Helper()
		reader := tr.connect(t)
		f := nostr.Filter{Kinds: []nostr.Kind{1, 30023}}
		ids, closed := collect(t, reader, f)
		if closed != "" {
			t.Fatal(closed)
		}
		assertIDs(t, "history", ids, want...)
		if n := count(t, reader, f); n != int64(len(want)) {
			t.Fatalf("count %d, want %d", n, len(want))
		}
		reader.Close()
	}
	check(old.ID.Hex(), other.ID.Hex())
	writer.publish(t, expiredEvent, false)
	writer.publish(t, latest, true)
	writer.publish(t, old, true)
	check(latest.ID.Hex(), other.ID.Hex())
	writer.publish(t, signedEvent(t, author, 5, nostr.Tags{{"e", latest.ID.Hex()}}, now), true)
	check(other.ID.Hex())
}

func TestProtectedEvents(t *testing.T) {
	tr := newTestRelay(t)
	author := newKeypair(t)
	e := signedEvent(t, author, 1, nostr.Tags{{"-"}}, nostr.Now())
	tr.connect(t).publish(t, e, false)
	tr.connectAs(t, newKeypair(t)).publish(t, e, false)
	tr.connectAs(t, author).publish(t, e, true)
	ids, _ := collect(t, tr.connect(t), nostr.Filter{IDs: []nostr.ID{e.ID}})
	assertIDs(t, "protected", ids, e.ID.Hex())
}

func TestMultipleAuthenticatedRecipients(t *testing.T) {
	tr := newTestRelay(t)
	f := newFixture(t, tr)
	conn := tr.connectAs(t, f.alice)
	conn.authenticate(t, tr.url, f.bob)
	filter := nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}}
	ids, _ := collect(t, conn, filter)
	assertIDs(t, "both keys", ids, f.aliceWrap.ID.Hex(), f.sharedWrap.ID.Hex(), f.bobWrap.ID.Hex())
	if n := count(t, conn, filter); n != 3 {
		t.Fatalf("count %d", n)
	}
}

func TestManagementAPI(t *testing.T) {
	owner, user := newKeypair(t), newKeypair(t)
	t.Setenv("RELAY_PUBKEY", owner.pk)
	db := testPostgres(t)
	server := httptest.NewServer(newRelay(db))
	defer server.Close()
	tr := testRelay{url: "ws" + strings.TrimPrefix(server.URL, "http")}
	writer := tr.connect(t)
	call := func(signer keypair, method string, params ...string) string {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		auth := nostr.Event{Kind: 27235, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"u", server.URL}, {"method", "POST"}, {"payload", fmt.Sprintf("%x", sha256.Sum256(payload))}}}
		if err := auth.Sign(signer.sk); err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/nostr+json+rpc")
		req.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString([]byte(auth.String())))
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var reply struct {
			Error  string
			Result json.RawMessage
		}
		if err := json.NewDecoder(res.Body).Decode(&reply); err != nil {
			t.Fatal(err)
		}
		if signer == owner && reply.Error != "" {
			t.Fatalf("%s: %s", method, reply.Error)
		}
		if signer != owner && !strings.HasPrefix(reply.Error, "auth-required:") {
			t.Fatalf("non-owner response: %+v", reply)
		}
		return string(reply.Result)
	}
	call(user, "banpubkey", user.pk, "blocked")
	call(owner, "banpubkey", user.pk, "blocked")
	if !strings.Contains(call(owner, "listbannedpubkeys"), user.pk) {
		t.Fatal("ban missing")
	}
	e := signedEvent(t, user, 1, nil, nostr.Now())
	writer.publish(t, e, false)
	call(owner, "allowpubkey", user.pk, "restored")
	if !strings.Contains(call(owner, "listallowedpubkeys"), user.pk) || call(owner, "listbannedpubkeys") != "[]" {
		t.Fatal("inconsistent moderation lists")
	}
	writer.publish(t, e, true)
}

func TestPostgresFollowerCount(t *testing.T) {
	tr := serve(t, newRelay(testPostgres(t)))
	user := newKeypair(t)
	tr.connect(t).publish(t, signedEvent(t, newKeypair(t), 3, nostr.Tags{{"p", user.pk}}, nostr.Now()), true)
	if n := count(t, tr.connect(t), nostr.Filter{Kinds: []nostr.Kind{3}, Tags: nostr.TagMap{"p": {user.pk}}}); n != 1 {
		t.Fatalf("follower count %d", n)
	}
}
