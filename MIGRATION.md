# Upgrading the relay

The relay now uses Khatru and Nostr from `fiatjaf.com/nostr` at commit
`8f05cbee13c1`. The module requires Go 1.25 or newer. The existing Go 1.27.5
toolchain in go.mod and Docker satisfies that requirement. CI reads go.mod.

## PostgreSQL compatibility

The pinned module has no PostgreSQL backend. The local store reads and writes
the existing eventstore v0.17.5 schema directly using successor types. IDs,
keys and signatures remain hex strings, tags remain JSONB and the generated
tagvalues column and its indexes stay in place. No data conversion or manual
DDL is required. The allowed and banned key tables are unchanged.

The store shares the ten-connection pool with moderation. QUERY_LIMIT still
defaults to 100 and Compose sets 1000. Recipient checks and expiration apply
before limits and counts. Addressable and replaceable writes use a transaction
and an advisory lock per author and kind. Existing simple full-text matching
remains available. NIP-50 is outside this migration.

## Behavior to check

- RELAY_PUBKEY must be a valid hex public key. It controls owner-only NIP-86
  calls. Verify it before deploying. A failed ban lookup rejects publication.
- Multiple keys can authenticate on one connection. Any authenticated recipient
  can receive a gift wrap. Protected publications require the currently active
  author. Kind 24133 remains live-only.
- The previous IP rate limits, filter complexity check, kind validation,
  base64 media rejection and kind 20001 block are set explicitly.
- Expired events are rejected on publish and excluded from history and counts.
  A database sweep deletes expired rows at startup and hourly. Size the initial
  sweep on a restored copy before deploying to a large database.

## Deploy and roll back

1. Save the running image reference and back up PostgreSQL. Restore into an
   isolated database and start the new image with the same relay settings and
   DATABASE_URL pointing at the copy.
2. Check NIP-11, read a known signed event by ID, verify the moderation lists
   and test authenticated gift-wrap access. For automated checks, set
   TEST_DATABASE_URL to a test database where the role can create schemas and
   run `go test -race -count=1 ./...`. Each test drops its own schema.
3. Build with `docker compose build server`, then replace the server with
   `docker compose up -d --no-deps server`. Keep the existing database volume.
4. To roll back, redeploy the saved image with the same configuration. No
   reverse schema migration is necessary. A rollback does not recover deleted
   or expired events. Use the backup if that data is needed.
