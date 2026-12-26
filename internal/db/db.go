package db

import (
	"database/sql"
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"nft/internal/landing"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

func Open(path string) (*sql.DB, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		// best-effort; if MkdirAll fails the Open below surfaces a real error
		_ = ensureDir(dir)
	}
	// synchronous=NORMAL is the recommended durability level under WAL: safe
	// across application crashes, only the last transaction is at risk on OS
	// power loss. It avoids an fsync per commit, which matters here because the
	// hot counters path commits frequently. MaxOpenConns is kept modest: WAL
	// allows readers to proceed concurrently with a writer, but writes still
	// serialize; a small pool prevents churn while letting API/WebSocket/counter
	// traffic share the database without queueing behind a single connection.
	d, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	// In-memory databases are per-connection in SQLite. A connection pool larger
	// than 1 would give each goroutine a different empty database, breaking tests
	// that use :memory:. Keep the pool at 1 for in-memory mode; file databases
	// can use a larger pool.
	if path == ":memory:" {
		d.SetMaxOpenConns(1)
		d.SetMaxIdleConns(1)
	} else {
		d.SetMaxOpenConns(8)
		d.SetMaxIdleConns(8)
	}
	if err := d.Ping(); err != nil {
		return nil, err
	}
	if err := migrate(d); err != nil {
		d.Close()
		return nil, err
	}
	if err := InitSubTokenKey(d, path); err != nil {
		d.Close()
		return nil, err
	}
	if err := MigratePlainSubTokens(d); err != nil {
		d.Close()
		return nil, err
	}
	// The database holds credential material (audit B2/S1): tighten the
	// file (and its WAL sidecars) to owner-only on every open. Best
	// effort — a read-only filesystem must not wedge startup.
	if path != ":memory:" {
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			_ = os.Chmod(p, 0o600)
		}
	}
	// Settings secrets (CF token, ACME keys, cellgw configs, …) are
	// encrypted at rest with the subscription key (audit B2); convert
	// any leftover plaintext rows now that the key is bound.
	if err := EncryptPlainSettings(d); err != nil {
		d.Close()
		return nil, err
	}
	if err := hashLegacyAPITokens(d); err != nil {
		d.Close()
		return nil, err
	}
	// Node secrets: convert plaintext rows to hashes (values unchanged,
	// agents keep working), dedupe shared secrets, and install the
	// UNIQUE index (audit B1/C5). Deduped nodes get an audit trail —
	// their credential changed under them and the operator must reset
	// those tokens to learn the new values.
	deduped, err := HashNodeSecrets(d)
	if err != nil {
		d.Close()
		return nil, err
	}
	for _, nodeID := range deduped {
		_ = WriteAudit(d, 0, "system.node_secret_dedupe",
			strconv.FormatInt(nodeID, 10),
			"节点 Token 与其他节点重复，已自动换新；请对该节点执行重置 Token 以获取新值")
	}
	// User requests: close duplicate open rows, then install the
	// partial unique index behind the check-then-insert (audit C2).
	if err := DedupeOpenUserRequests(d); err != nil {
		d.Close()
		return nil, err
	}
	if err := stripLegacyExitNameSuffixes(d); err != nil {
		d.Close()
		return nil, err
	}
	// Promote legacy free-text group_name labels into folder rows + group_id.
	if err := MigrateLegacyGroupNames(d); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// stripLegacyExitNameSuffixes removes the "^~2~^"-style panel dedup counters
// from landing-exit names materialized before parsing started stripping them.
// The counter regex can't run inside modernc SQLite, so the rewrite happens in
// Go; stripped names no longer match the prefilter, so re-opens are no-ops.
func stripLegacyExitNameSuffixes(d *sql.DB) error {
	rows, err := d.Query(`SELECT user_id, host, port, name FROM user_landing_exits WHERE name LIKE '%~^'`)
	if err != nil {
		return err
	}
	type exitRow struct {
		userID int64
		host   string
		port   int
		name   string
	}
	var pending []exitRow
	for rows.Next() {
		var e exitRow
		if err := rows.Scan(&e.userID, &e.host, &e.port, &e.name); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, e := range pending {
		clean := landing.StripDedupSuffix(e.name)
		if clean == e.name {
			continue
		}
		if _, err := d.Exec(`UPDATE user_landing_exits SET name=? WHERE user_id=? AND host=? AND port=?`,
			clean, e.userID, e.host, e.port); err != nil {
			return err
		}
	}
	return nil
}

// hashLegacyAPITokens converts pre-0025 plaintext api_tokens rows to the
// hash-at-rest form in place, preserving each token so existing integrations
// keep working. token_prefix=” marks a not-yet-migrated row; after conversion
// the prefix is set, so this is idempotent and a no-op on already-hashed DBs.
// SHA-256 can't be computed in modernc SQLite, so the backfill runs in Go.
func hashLegacyAPITokens(d *sql.DB) error {
	rows, err := d.Query(`SELECT id, token FROM api_tokens WHERE token_prefix = ''`)
	if err != nil {
		return err
	}
	type legacy struct {
		id    int64
		token string
	}
	var pending []legacy
	for rows.Next() {
		var l legacy
		if err := rows.Scan(&l.id, &l.token); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, l)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, l := range pending {
		if _, err := d.Exec(`UPDATE api_tokens SET token=?, token_prefix=? WHERE id=?`,
			HashToken(l.token), tokenPrefix(l.token), l.id); err != nil {
			return err
		}
	}
	return nil
}

func migrate(d *sql.DB) error {
	if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		var dummy string
		if err := d.QueryRow(`SELECT version FROM schema_migrations WHERE version = ?`, name).Scan(&dummy); err == nil {
			continue
		} else if err != sql.ErrNoRows {
			return err
		}
		if err := applyMigration(d, name); err != nil {
			return err
		}
	}
	if err := BackfillNodeRepoMachines(d); err != nil {
		return err
	}
	return nil
}

// applyMigration runs a single migration file inside a transaction.
// Extracted so defer tx.Rollback() scopes to one migration, not the outer loop.
func applyMigration(d *sql.DB, name string) error {
	body, err := migrations.ReadFile("migrations/" + name)
	if err != nil {
		return err
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(string(body)); err != nil {
		return fmt.Errorf("migration %s: %w", name, err)
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES (?, strftime('%s','now'))`, name); err != nil {
		return err
	}
	return tx.Commit()
}
