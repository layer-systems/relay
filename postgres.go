package main

import (
	"context"
	"log"
	"strings"

	"github.com/fiatjaf/eventstore/postgresql"
	"github.com/fiatjaf/khatru"
	"github.com/lib/pq"
	"github.com/nbd-wtf/go-nostr"
)

// Register after ProtectGiftWraps. These reads enforce visibility in SQL, so
// neither the backend cap nor the client limit can discard visible rows.
func registerPostgresReads(relay *khatru.Relay, db *postgresql.PostgresBackend) {
	reads := postgresReads{db}
	relay.QueryEvents = append(relay.QueryEvents, guardGiftWrapQuery(reads.query, true))
	relay.CountEvents = append(relay.CountEvents, reads.count)
}

type postgresReads struct{ *postgresql.PostgresBackend }

// eventstore's tagvalues index loses the tag name. Use it to narrow candidates,
// then verify the name and value on the same tag, including tags with hints.
const matchTag = `EXISTS (SELECT FROM jsonb_array_elements(tags) AS tag
 WHERE tag->>0 = ? AND tag->>1 = ANY(?))`

func (db postgresReads) where(f nostr.Filter, user string) (string, []any, error) {
	if len(f.IDs) > db.QueryIDsLimit {
		return "", nil, postgresql.TooManyIDs
	}
	if len(f.Authors) > db.QueryAuthorsLimit {
		return "", nil, postgresql.TooManyAuthors
	}
	if len(f.Kinds) > db.QueryKindsLimit {
		return "", nil, postgresql.TooManyKinds
	}
	var clauses []string
	var args []any
	add := func(sql string, values ...any) {
		clauses = append(clauses, sql)
		args = append(args, values...)
	}
	if len(f.IDs) > 0 {
		add("id = ANY(?)", pq.Array(f.IDs))
	}
	if len(f.Authors) > 0 {
		add("pubkey = ANY(?)", pq.Array(f.Authors))
	}
	if len(f.Kinds) > 0 {
		add("kind = ANY(?)", pq.Array(f.Kinds))
	}
	if f.Since != nil {
		add("created_at >= ?", *f.Since)
	}
	if f.Until != nil {
		add("created_at <= ?", *f.Until)
	}
	if f.Search != "" {
		add("to_tsvector('simple', content) @@ plainto_tsquery('simple', ?)", f.Search)
	}
	total := 0
	for name, values := range f.Tags {
		if len(values) == 0 {
			return "", nil, postgresql.EmptyTagSet
		}
		total += len(values)
		if total > db.QueryTagsLimit {
			return "", nil, postgresql.TooManyTagValues
		}
		add("tagvalues && ? AND "+matchTag, pq.Array(values), name, pq.Array(values))
	}
	if user == "" {
		add("kind <> ?", KindGiftWrap)
	} else if len(f.Kinds) == 1 && f.Kinds[0] == KindGiftWrap {
		recipients := pq.Array([]string{user})
		add("tagvalues && ? AND "+matchTag, recipients, "p", recipients)
	} else {
		add("(kind <> ? OR "+matchTag+")", KindGiftWrap, "p", pq.Array([]string{user}))
	}
	return " FROM event WHERE " + strings.Join(clauses, " AND "), args, nil
}

func (db postgresReads) count(ctx context.Context, f nostr.Filter) (int64, error) {
	if khatru.IsInternalCall(ctx) || !filterMayMatchGiftWraps(f) {
		return db.CountEvents(ctx, f)
	}
	where, args, err := db.where(f, khatru.GetAuthed(ctx))
	if err != nil {
		return 0, err
	}
	var n int64
	err = db.QueryRowContext(ctx, db.Rebind("SELECT count(*)"+where), args...).Scan(&n)
	return n, err
}

func (db postgresReads) query(ctx context.Context, f nostr.Filter) (chan *nostr.Event, error) {
	if khatru.IsInternalCall(ctx) || !filterMayMatchGiftWraps(f) {
		return db.QueryEvents(ctx, f)
	}
	where, args, err := db.where(f, khatru.GetAuthed(ctx))
	if err != nil {
		return nil, err
	}
	limit := db.QueryLimit
	if f.LimitZero || (f.Limit > 0 && f.Limit < limit) {
		limit = f.Limit
	}
	query := db.Rebind("SELECT id, pubkey, created_at, kind, tags, content, sig" + where + " ORDER BY created_at DESC, id LIMIT ?")
	rows, err := db.QueryContext(ctx, query, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	out := make(chan *nostr.Event)
	go func() {
		defer close(out)
		defer rows.Close()
		for rows.Next() {
			var e nostr.Event
			if err := rows.Scan(&e.ID, &e.PubKey, &e.CreatedAt, &e.Kind, &e.Tags, &e.Content, &e.Sig); err != nil {
				log.Printf("reading event: %v", err)
				return
			}
			select {
			case out <- &e:
			case <-ctx.Done():
				return
			}
		}
		if err := rows.Err(); err != nil && ctx.Err() == nil {
			log.Printf("querying events: %v", err)
		}
	}()
	return out, nil
}
