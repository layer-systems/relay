package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/jmoiron/sqlx"
)

func testPostgres(t *testing.T) *postgresStore {
	t.Helper()
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("set TEST_DATABASE_URL to a PostgreSQL test database URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("postgres", raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("relay_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	pool, err := sqlx.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	db := &postgresStore{pool, 1}
	if err := db.init(); err != nil {
		t.Fatal(err)
	}
	if err := initManagementDB(pool.DB); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestPostgresGiftWrapVisibility(t *testing.T) {
	db := testPostgres(t)
	tr := serve(t, newRelay(db))
	bob, alice := newKeypair(t), newKeypair(t)
	now := nostr.Now()
	note := signedEvent(t, alice, 1, nostr.Tags{}, now-3)
	mine := signedEvent(t, alice, KindGiftWrap, nostr.Tags{{"p", bob.pk, "wss://example.org"}}, now-2)
	hidden := signedEvent(t, alice, KindGiftWrap, nostr.Tags{{"p", alice.pk}, {"e", bob.pk}}, now-1)
	for _, event := range []*nostr.Event{note, mine, hidden} {
		if err := db.save(t.Context(), *event); err != nil {
			t.Fatal(err)
		}
	}
	conn := tr.connectAs(t, bob)
	for _, f := range []nostr.Filter{
		{Kinds: []nostr.Kind{KindGiftWrap}, Limit: 1},
		{Kinds: []nostr.Kind{1, KindGiftWrap}},
		{Tags: nostr.TagMap{"p": {bob.pk}}},
	} {
		ids, _ := collect(t, conn, f)
		assertIDs(t, "visible before limit", ids, mine.ID.Hex())
	}
	ids, _ := collect(t, tr.connect(t), nostr.Filter{Limit: 1})
	assertIDs(t, "anonymous", ids, note.ID.Hex())
	if n := count(t, conn, nostr.Filter{Kinds: []nostr.Kind{KindGiftWrap}}); n != 1 {
		t.Errorf("wrap count %d, want 1", n)
	}
	if n := count(t, conn, nostr.Filter{}); n != 2 {
		t.Errorf("mixed count %d, want 2", n)
	}
}

func TestModeration(t *testing.T) {
	db := testPostgres(t).DB.DB
	if err := initManagementDB(db); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	event := nostr.Event{PubKey: nostr.Generate().Public()}
	check := rejectBanned(db)
	for _, ban := range []bool{true, false, true} {
		if err := setModeration(ctx, db, event.PubKey.Hex(), "reason", ban); err != nil {
			t.Fatal(err)
		}
		if rejected, _ := check(ctx, event); rejected != ban {
			t.Errorf("rejected=%v, want %v", rejected, ban)
		}
		var n int
		if err := db.QueryRow("SELECT (SELECT count(*) FROM allowed_pubkeys)+(SELECT count(*) FROM banned_pubkeys)").Scan(&n); err != nil || n != 1 {
			t.Fatalf("moderation rows %d, err %v", n, err)
		}
	}
}

func TestBanCheckUnavailable(t *testing.T) {
	db, err := sql.Open("postgres", "")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if reject, msg := rejectBanned(db)(context.Background(), nostr.Event{}); !reject || !strings.HasPrefix(msg, "error:") {
		t.Fatalf("reject=%v message=%q", reject, msg)
	}
}
