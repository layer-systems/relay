package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/khatru/policies"
	"fiatjaf.com/nostr/nip40"
	"fiatjaf.com/nostr/nip45/hyperloglog"
	"fiatjaf.com/nostr/nip86"
	"github.com/jmoiron/sqlx"
)

func getEnv(key, fallback string) string {
	if value, exists := os.LookupEnv(key); exists {
		return value
	}
	return fallback
}

func initManagementDB(db *sql.DB) error {
	// create allowed_pubkeys table
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS allowed_pubkeys (
			pubkey TEXT PRIMARY KEY,
			reason TEXT NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT NOW()
		)
	`)
	if err != nil {
		return fmt.Errorf("failed to create allowed_pubkeys table: %w", err)
	}

	// create banned_pubkeys table
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS banned_pubkeys (
			pubkey TEXT PRIMARY KEY,
			reason TEXT NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT NOW()
		)
	`)
	if err != nil {
		return fmt.Errorf("failed to create banned_pubkeys table: %w", err)
	}

	return nil
}

func newRelay(db *postgresStore) *khatru.Relay {
	// create the relay instance
	relay := khatru.NewRelay()

	// set up some basic properties (will be returned on the NIP-11 endpoint)
	relay.Info.Name = getEnv("RELAY_NAME", "layer.systems relay")
	owner := nostr.MustPubKeyFromHex(getEnv("RELAY_PUBKEY", "480ec1a7516406090dc042ddf67780ef30f26f3a864e83b417c053a5a611c838"))
	relay.Info.PubKey = &owner
	relay.Info.Description = getEnv("RELAY_DESCRIPTION", "this is a public relay")
	relay.Info.Icon = getEnv("RELAY_ICON", "https://external-content.duckduckgo.com/iu/?u=https%3A%2F%2Fliquipedia.net%2Fcommons%2Fimages%2F3%2F35%2FSCProbe.jpg&f=1&nofb=1&ipt=0cbbfef25bce41da63d910e86c3c343e6c3b9d63194ca9755351bb7c2efa3359&ipo=images")

	relay.Info.Software = "https://github.com/layer-systems/relay"
	relay.Info.Version = "0.1.1"
	relay.Info.SupportedNIPs = []any{1, 11, 17, 40, 42, 46, 70, 86}

	configureRelay(relay, db)
	return relay
}

func main() {
	// Open shared database connection with aggressive pool limits
	managementDB, err := sqlx.Open("postgres", getEnv("DATABASE_URL", "postgresql://postgres:postgres@db:5432/khatru-relay?sslmode=disable"))
	if err != nil {
		panic(err)
	}
	defer managementDB.Close()

	// Configure connection pool to prevent "too many clients" errors
	managementDB.SetMaxOpenConns(10)                  // Maximum number of open connections
	managementDB.SetMaxIdleConns(5)                   // Maximum number of idle connections
	managementDB.SetConnMaxLifetime(3 * time.Minute)  // Maximum lifetime of a connection
	managementDB.SetConnMaxIdleTime(30 * time.Second) // Maximum idle time of a connection

	// Initialize management tables
	if err := initManagementDB(managementDB.DB); err != nil {
		panic(err)
	}

	queryLimit, _ := strconv.Atoi(getEnv("QUERY_LIMIT", "100"))
	db := &postgresStore{managementDB, queryLimit}
	if err := db.init(); err != nil {
		panic(err)
	}
	relay := newRelay(db)
	go db.cleanExpired()
	fmt.Println("running on :3334")
	log.Fatal(http.ListenAndServe(":3334", relay))
}

func configureRelay(relay *khatru.Relay, db *postgresStore) {
	managementDB := db.DB.DB
	relay.StoreEvent = db.save
	relay.DeleteEvent = db.delete
	relay.ReplaceEvent = db.replace
	relay.QueryStored = db.query
	relay.Count = db.count
	// Khatru routes some tag filters exclusively to CountHLL. Return the
	// exact count without optional HyperLogLog registers.
	relay.CountHLL = func(ctx context.Context, f nostr.Filter, _ int) (uint32, *hyperloglog.HyperLogLog, error) {
		n, err := db.count(ctx, f)
		return n, nil, err
	}
	ProtectGiftWraps(relay)
	request := relay.OnRequest
	limitRequest := policies.FilterIPRateLimiter(20, time.Minute, 100)
	relay.OnRequest = func(ctx context.Context, f nostr.Filter) (bool, string) {
		if reject, msg := request(ctx, f); reject {
			return true, msg
		}
		return limitRequest(ctx, f)
	}
	relay.RejectConnection = policies.ConnectionRateLimiter(1, 5*time.Minute, 100)
	limitEvent := policies.EventIPRateLimiter(2, 3*time.Minute, 10)
	banned := rejectBanned(managementDB)
	relay.OnEvent = func(ctx context.Context, e nostr.Event) (bool, string) {
		if e.Kind == 20001 {
			return true, "kind 20001 events are not allowed"
		}
		if exp := nip40.GetExpiration(e.Tags); exp != -1 && exp <= nostr.Now() {
			return true, "invalid: expired event"
		}
		if reject, msg := policies.ValidateKind(ctx, e); reject {
			return true, msg
		}
		if reject, msg := policies.RejectEventsWithBase64Media(ctx, e); reject {
			return true, msg
		}
		if reject, msg := limitEvent(ctx, e); reject {
			return true, msg
		}
		return banned(ctx, e)
	}
	// management endpoints
	relay.ManagementAPI.OnAPICall = func(ctx context.Context, mp nip86.MethodParams) (bool, string) {
		user, ok := khatru.GetAuthed(ctx)
		if !ok || user != *relay.Info.PubKey {
			return true, "auth-required: only relay owner can access management API"
		}
		return false, ""
	}

	relay.ManagementAPI.AllowPubKey = func(ctx context.Context, pubkey nostr.PubKey, reason string) error {
		return setModeration(ctx, managementDB, pubkey.Hex(), reason, false)
	}
	relay.ManagementAPI.BanPubKey = func(ctx context.Context, pubkey nostr.PubKey, reason string) error {
		return setModeration(ctx, managementDB, pubkey.Hex(), reason, true)
	}

	relay.ManagementAPI.ListAllowedPubKeys = func(ctx context.Context) ([]nip86.PubKeyReason, error) {
		return listKeys(ctx, managementDB, "allowed_pubkeys")
	}
	relay.ManagementAPI.ListBannedPubKeys = func(ctx context.Context) ([]nip86.PubKeyReason, error) {
		return listKeys(ctx, managementDB, "banned_pubkeys")
	}
	mux := relay.Router()
	// set up other http handlers
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/html")
		fmt.Fprintf(w, `Please use a <b>nostr</b> client!`)
	})
}

func listKeys(ctx context.Context, db *sql.DB, table string) ([]nip86.PubKeyReason, error) {
	rows, err := db.QueryContext(ctx, "SELECT pubkey, reason FROM "+table+" ORDER BY created_at DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []nip86.PubKeyReason{}
	for rows.Next() {
		var raw string
		var pk nip86.PubKeyReason
		if err := rows.Scan(&raw, &pk.Reason); err != nil {
			return nil, err
		}
		pk.PubKey, err = nostr.PubKeyFromHex(raw)
		if err != nil {
			return nil, err
		}
		result = append(result, pk)
	}
	return result, rows.Err()
}

func rejectBanned(db *sql.DB) func(context.Context, nostr.Event) (bool, string) {
	return func(ctx context.Context, event nostr.Event) (bool, string) {
		var reason string
		switch err := db.QueryRowContext(ctx, "SELECT reason FROM banned_pubkeys WHERE pubkey = $1", event.PubKey.Hex()).Scan(&reason); err {
		case sql.ErrNoRows:
			return false, ""
		case nil:
			return true, fmt.Sprintf("pubkey %s banned: %s", event.PubKey.Hex(), reason)
		default:
			log.Printf("checking ban status: %v", err)
			return true, "error: unable to verify ban status, please try again later"
		}
	}
}

func setModeration(ctx context.Context, db *sql.DB, pubkey, reason string, ban bool) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Serialize opposite decisions even when neither table has a row to lock.
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", pubkey); err != nil {
		return err
	}
	target, other := "allowed_pubkeys", "banned_pubkeys"
	if ban {
		target, other = other, target
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM "+other+" WHERE pubkey = $1", pubkey); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO "+target+` (pubkey, reason) VALUES ($1, $2)
 ON CONFLICT (pubkey) DO UPDATE SET reason = EXCLUDED.reason, created_at = NOW()`, pubkey, reason); err != nil {
		return err
	}
	return tx.Commit()
}
