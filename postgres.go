package main

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"iter"
	"log"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore"
	"fiatjaf.com/nostr/khatru"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

type postgresStore struct {
	*sqlx.DB
	limit int
}

// Keep the eventstore v0.17.5 table, generated column and indexes compatible
// with both binaries, including when bootstrapping a fresh database.
func (db *postgresStore) init() error {
	if db.limit <= 0 {
		db.limit = 100
	}
	_, err := db.Exec(`
CREATE OR REPLACE FUNCTION tags_to_tagvalues(jsonb) RETURNS text[]
    AS 'SELECT array_agg(t->>1) FROM (SELECT jsonb_array_elements($1) AS t)s WHERE length(t->>0) = 1;'
    LANGUAGE SQL
    IMMUTABLE
    RETURNS NULL ON NULL INPUT;

CREATE TABLE IF NOT EXISTS event (
  id text NOT NULL,
  pubkey text NOT NULL,
  created_at integer NOT NULL,
  kind integer NOT NULL,
  tags jsonb NOT NULL,
  content text NOT NULL,
  sig text NOT NULL,

  tagvalues text[] GENERATED ALWAYS AS (tags_to_tagvalues(tags)) STORED
);

CREATE UNIQUE INDEX IF NOT EXISTS ididx ON event USING btree (id text_pattern_ops);
CREATE INDEX IF NOT EXISTS pubkeyprefix ON event USING btree (pubkey text_pattern_ops);
CREATE INDEX IF NOT EXISTS timeidx ON event (created_at DESC);
CREATE INDEX IF NOT EXISTS kindidx ON event (kind);
CREATE INDEX IF NOT EXISTS kindtimeidx ON event(kind,created_at DESC);
CREATE INDEX IF NOT EXISTS arbitrarytagvalues ON event USING gin (tagvalues);`)
	return err
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertEvent(ctx context.Context, db executor, e nostr.Event) error {
	tags := e.Tags
	if tags == nil {
		tags = nostr.Tags{}
	}
	raw, err := json.Marshal(tags)
	if err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `INSERT INTO event (id,pubkey,created_at,kind,tags,content,sig)
 VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (id) DO NOTHING`, e.ID.Hex(), e.PubKey.Hex(), e.CreatedAt, e.Kind, string(raw), e.Content, hex.EncodeToString(e.Sig[:]))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return eventstore.ErrDupEvent
	}
	return err
}

func (db *postgresStore) save(ctx context.Context, e nostr.Event) error {
	return insertEvent(ctx, db, e)
}

func (db *postgresStore) delete(ctx context.Context, id nostr.ID) error {
	_, err := db.ExecContext(ctx, "DELETE FROM event WHERE id=$1", id.Hex())
	return err
}

func (db *postgresStore) replace(ctx context.Context, e nostr.Event) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock even when no previous version exists. Serialize by author and kind.
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext($1),$2)", e.PubKey.Hex(), e.Kind); err != nil {
		return err
	}
	scope := "pubkey=$1 AND kind=$2"
	args := []any{e.PubKey.Hex(), e.Kind}
	if e.Kind.IsAddressable() {
		scope += ` AND COALESCE((SELECT tag->>1 FROM jsonb_array_elements(tags) tag
 WHERE tag->>0='d' AND tag->>1 IS NOT NULL LIMIT 1),'')=$3`
		args = append(args, e.Tags.GetD())
	}
	var latest nostr.Timestamp
	var id string
	err = tx.QueryRowContext(ctx, "SELECT created_at,id FROM event WHERE "+scope+" ORDER BY created_at DESC,id LIMIT 1", args...).Scan(&latest, &id)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil {
		if latest > e.CreatedAt || (latest == e.CreatedAt && id <= e.ID.Hex()) {
			return eventstore.ErrDupEvent
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM event WHERE "+scope, args...); err != nil {
			return err
		}
	}
	if err = insertEvent(ctx, tx, e); err != nil {
		return err
	}
	return tx.Commit()
}

// Enforce expiration at read time, even between sweeps and after a restart.
const expired = `EXISTS (SELECT FROM jsonb_array_elements(tags) tag
 WHERE tag->>0='expiration' AND CASE WHEN tag->>1 ~ '^[0-9]{1,19}$'
 THEN (tag->>1)::numeric <= extract(epoch FROM now()) ELSE false END)`

func (db *postgresStore) cleanExpired() {
	for {
		if _, err := db.Exec("DELETE FROM event WHERE " + expired); err != nil {
			log.Printf("expiration sweep: %v", err)
		}
		time.Sleep(time.Hour)
	}
}

// eventstore's tagvalues index loses the tag name. Use it to narrow candidates,
// then verify the name and value on the same tag, including tags with hints.
const matchTag = `EXISTS (SELECT FROM jsonb_array_elements(tags) AS tag
 WHERE tag->>0 = ? AND tag->>1 = ANY(?))`

func (db *postgresStore) where(ctx context.Context, f nostr.Filter) (string, []any, error) {
	if len(f.IDs) > 500 {
		return "", nil, errors.New("too many IDs")
	}
	if len(f.Authors) > 500 {
		return "", nil, errors.New("too many authors")
	}
	if len(f.Kinds) > 10 {
		return "", nil, errors.New("too many kinds")
	}
	var clauses []string
	var args []any
	add := func(sql string, values ...any) {
		clauses = append(clauses, sql)
		args = append(args, values...)
	}
	if f.IDs != nil {
		add("id = ANY(?)", pq.Array(hexValues(f.IDs)))
	}
	if f.Authors != nil {
		add("pubkey = ANY(?)", pq.Array(hexValues(f.Authors)))
	}
	if f.Kinds != nil {
		add("kind = ANY(?)", pq.Array(f.Kinds))
	}
	if f.Since != 0 {
		add("created_at >= ?", f.Since)
	}
	if f.Until != 0 {
		add("created_at <= ?", f.Until)
	}
	if f.Search != "" {
		add("to_tsvector('simple', content) @@ plainto_tsquery('simple', ?)", f.Search)
	}
	total := 0
	for name, values := range f.Tags {
		if len(values) == 0 {
			return "", nil, errors.New("empty tag set")
		}
		total += len(values)
		if total > 100 {
			return "", nil, errors.New("too many tag values")
		}
		add("tagvalues && ? AND "+matchTag, pq.Array(values), name, pq.Array(values))
	}
	add("NOT " + expired)
	if !khatru.IsInternalCall(ctx) {
		keys := khatru.GetAllAuthed(ctx)
		if len(keys) == 0 {
			add("kind <> ?", KindGiftWrap)
		} else if len(f.Kinds) == 1 && f.Kinds[0] == KindGiftWrap {
			recipients := pq.Array(hexValues(keys))
			add("tagvalues && ? AND "+matchTag, recipients, "p", recipients)
		} else {
			add("(kind <> ? OR "+matchTag+")", KindGiftWrap, "p", pq.Array(hexValues(keys)))
		}
	}
	return " FROM event WHERE " + strings.Join(clauses, " AND "), args, nil
}

func (db *postgresStore) count(ctx context.Context, f nostr.Filter) (uint32, error) {
	where, args, err := db.where(ctx, f)
	if err != nil {
		return 0, err
	}
	var n uint32
	err = db.QueryRowContext(ctx, db.Rebind("SELECT count(*)"+where), args...).Scan(&n)
	return n, err
}

func (db *postgresStore) query(ctx context.Context, f nostr.Filter) iter.Seq[nostr.Event] {
	return func(yield func(nostr.Event) bool) {
		where, args, err := db.where(ctx, f)
		if err != nil {
			log.Printf("invalid query: %v", err)
			return
		}
		limit := db.limit
		if f.LimitZero || (f.Limit > 0 && f.Limit < limit) {
			limit = f.Limit
		}
		query := db.Rebind("SELECT row_to_json(e) FROM (SELECT id,pubkey,created_at,kind,tags,content,sig" + where + " ORDER BY created_at DESC,id LIMIT ?) e")
		rows, err := db.QueryContext(ctx, query, append(args, limit)...)
		if err != nil {
			log.Printf("querying events: %v", err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			var e nostr.Event
			if err := rows.Scan(&raw); err != nil {
				log.Printf("reading event: %v", err)
				return
			}
			if err := json.Unmarshal(raw, &e); err != nil {
				log.Printf("decoding event: %v", err)
				continue
			}
			if !yield(e) {
				return
			}
		}
		if err := rows.Err(); err != nil && ctx.Err() == nil {
			log.Printf("querying events: %v", err)
		}
	}
}
