package main

import (
	"os"
	"testing"

	"fiatjaf.com/nostr"
)

func TestNIP46Transport(t *testing.T) {
	tr := &testRelay{url: os.Getenv("NIP46_RELAY_URL")}
	local := tr.url == ""
	if local {
		tr = newTestRelay(t)
	}
	sender, receiver := tr.connect(t), tr.connect(t)
	signer := newKeypair(t)
	e := signedEvent(t, newKeypair(t), nostr.KindNostrConnect, nostr.Tags{{"p", signer.pk}}, nostr.Now())
	f := nostr.Filter{Kinds: []nostr.Kind{e.Kind}, Tags: nostr.TagMap{"p": {signer.pk}}, Since: e.CreatedAt, LimitZero: true}
	if _, closed := collect(t, receiver, f); closed != "" {
		t.Fatal(closed)
	}
	sender.publish(t, e, true)
	assertIDs(t, "live", []string{eventID(t, receiver.read(t))}, e.ID.Hex())
	if local {
		ids, closed := collect(t, tr.connect(t), nostr.Filter{IDs: []nostr.ID{e.ID}})
		if closed != "" || len(ids) != 0 {
			t.Fatalf("ephemeral query: %v %s", ids, closed)
		}
	}
}
