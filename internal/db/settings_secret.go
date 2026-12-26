package db

import (
	"database/sql"
	"strings"
)

// Settings that carry secrets are encrypted at rest with the same
// AES-256-GCM instance key that protects subscription tokens (audit
// B2). Before v0.25.16 the settings table held them in plaintext —
// Cloudflare API token, Telegram bot token, Po0 whitelist tokens, the
// ACME account private key, per-node certificate private keys and the
// cellgw config documents (which embed full exit share links) — so any
// copy of panel.db was a full credential bundle.
//
// The stored form carries the "senc1:" prefix; readers accept legacy
// plaintext transparently, and EncryptPlainSettings (run at Open)
// converts leftover plaintext rows in place.

const settingEncPrefix = "senc1:"

// secretSettingExact lists settings keys that always hold secrets.
var secretSettingExact = map[string]bool{
	"cf_api_token":             true,
	"alert_telegram_bot_token": true,
	"po0_fw_tokens":            true,
	"cellgw_acme_account_key":  true,
}

// secretSettingPrefixes lists key prefixes whose values hold secrets:
// per-node ACME certificate private keys and cellgw config documents.
var secretSettingPrefixes = []string{
	"cellgw.acme.key.",
	"cellgw.config.",
}

// IsSecretSettingKey reports whether a settings key holds a secret and
// must be stored encrypted.
func IsSecretSettingKey(key string) bool {
	if secretSettingExact[key] {
		return true
	}
	for _, p := range secretSettingPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// encryptSettingValue seals a settings value for storage.
func encryptSettingValue(d *sql.DB, plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	key, err := subKey(d)
	if err != nil {
		return "", err
	}
	enc, err := encryptSubToken(key, plain)
	if err != nil {
		return "", err
	}
	return settingEncPrefix + strings.TrimPrefix(enc, subTokenEncPrefix), nil
}

// decryptSettingValue opens a stored settings value. Values without
// the encryption prefix are legacy plaintext and pass through.
func decryptSettingValue(d *sql.DB, stored string) (string, error) {
	if !strings.HasPrefix(stored, settingEncPrefix) {
		return stored, nil
	}
	key, err := subKey(d)
	if err != nil {
		return "", err
	}
	return decryptSubToken(key, subTokenEncPrefix+strings.TrimPrefix(stored, settingEncPrefix))
}

// SetSettingSecret stores a secret settings value encrypted.
func SetSettingSecret(d *sql.DB, key, value string) error {
	enc, err := encryptSettingValue(d, value)
	if err != nil {
		return err
	}
	return SetSetting(d, key, enc)
}

// GetSettingSecret reads a secret settings value, decrypting as needed.
// A decryption failure returns an error rather than the ciphertext, so
// a caller can never end up using ciphertext as a credential.
func GetSettingSecret(d *sql.DB, key string) (string, error) {
	v, err := GetSetting(d, key)
	if err != nil {
		return "", err
	}
	return decryptSettingValue(d, v)
}

// EncryptPlainSettings converts leftover plaintext secret settings to
// the encrypted form, in place. Idempotent: already-encrypted values
// are skipped. Runs at Open, after InitSubTokenKey.
func EncryptPlainSettings(d *sql.DB) error {
	rows, err := d.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return err
	}
	type kv struct{ k, v string }
	var pending []kv
	for rows.Next() {
		var r kv
		if err := rows.Scan(&r.k, &r.v); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range pending {
		if r.v == "" || strings.HasPrefix(r.v, settingEncPrefix) || !IsSecretSettingKey(r.k) {
			continue
		}
		enc, err := encryptSettingValue(d, r.v)
		if err != nil {
			return err
		}
		if _, err := d.Exec(`UPDATE settings SET value=? WHERE key=?`, enc, r.k); err != nil {
			return err
		}
	}
	return nil
}
