package db

import (
	"database/sql"
	"fmt"
)

// Node secrets are stored as SHA-256 hashes (HashToken), never as
// replayable plaintext (audit B1/C5). The plaintext is shown exactly
// once — in the create / reset-token response — and can never be read
// back afterwards; the install command is built from that one-time
// reveal, or from a fresh reset.
//
// Legacy rows (secret_hashed=0, plaintext at rest) are converted in
// place by HashNodeSecrets at Open: the token VALUE does not change,
// only its stored form, so already-deployed agents keep connecting.

// hashNodeSecretValue returns the at-rest form of a node secret.
func hashNodeSecretValue(plaintext string) string { return HashToken(plaintext) }

// HashNodeSecrets converts every plaintext node secret to its hash, in
// one transaction, and then installs the UNIQUE index on nodes.secret
// (audit C5: two nodes sharing one secret used to authenticate as the
// same node — lookup matched the first row).
//
// Duplicate plaintext secrets are resolved before hashing: the first
// node (lowest id) keeps the shared value; every later duplicate gets
// a fresh random secret whose plaintext is NOT recoverable — those
// agents were already authenticating as the first node, so nothing
// working is broken; the operator must reset those nodes' tokens to
// learn the new values. The affected node ids are returned so the
// caller can log/audit them.
//
// The UNIQUE index is created here rather than in a SQL migration
// because migrations run before this pass: an un-deduped legacy table
// would make index creation fail and wedge startup.
func HashNodeSecrets(d *sql.DB) (deduped []int64, err error) {
	tx, err := d.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT id, secret FROM nodes WHERE secret_hashed=0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	type legacy struct {
		id     int64
		secret string
	}
	var pending []legacy
	for rows.Next() {
		var l legacy
		if err := rows.Scan(&l.id, &l.secret); err != nil {
			rows.Close()
			return nil, err
		}
		pending = append(pending, l)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	seen := map[string]int64{}
	for _, l := range pending {
		plain := l.secret
		if _, dup := seen[plain]; dup {
			plain = RandToken(32)
			deduped = append(deduped, l.id)
		}
		seen[plain] = l.id
		if _, err := tx.Exec(`UPDATE nodes SET secret = ?, secret_hashed=1 WHERE id=?`,
			hashNodeSecretValue(plain), l.id); err != nil {
			return nil, err
		}
	}
	// Any pre-existing hashed rows could still collide with a converted
	// one only if someone hand-set them; the unique index below is the
	// enforcement point and fails loudly in that case.
	if _, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_nodes_secret_unique ON nodes(secret)`); err != nil {
		return nil, fmt.Errorf("nodes.secret 唯一索引创建失败（存在重复的节点 Token，需先处理）: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return deduped, nil
}
