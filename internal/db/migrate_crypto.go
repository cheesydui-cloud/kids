package db

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// Passphrase encryption for migration archives (audit B3).
//
// A migration archive contains the whole database snapshot plus the
// subscription-token key file — with the settings-secret encryption of
// B2 keyed by that same file, one archive still unlocks EVERYTHING
// (CF token, ACME keys, cellgw exit links, node credentials). Before
// v0.25.16 it was a plain gzip tar: anyone who obtained the file owned
// the panel. The web export therefore requires a passphrase; the
// archive is sealed with AES-256-GCM under a key derived from the
// passphrase via PBKDF2-HMAC-SHA256 (600k iterations).
//
// Container layout (all integers big-endian):
//
//	magic "KIDSMENC1" (9 bytes)
//	salt  16 bytes
//	nonce 12 bytes
//	ciphertext = AES-256-GCM(key, nonce).Seal(archive bytes)
//
// Legacy plain archives (no magic) still import without a passphrase,
// so packages exported by older versions keep working.

var migrateEncMagic = []byte("KIDSMENC1")

const (
	migratePBKDF2Iterations = 600_000
	migrateSaltLen          = 16
)

// IsEncryptedMigrateArchive reports whether data is a sealed archive.
func IsEncryptedMigrateArchive(data []byte) bool {
	return bytes.HasPrefix(data, migrateEncMagic)
}

// pbkdf2SHA256 is PBKDF2 (RFC 2898) with HMAC-SHA256, implemented on
// the standard library only (the repo avoids an x/crypto dependency
// for this single use).
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hashLen := prf.Size()
	numBlocks := (keyLen + hashLen - 1) / hashLen
	var dk []byte
	for block := 1; block <= numBlocks; block++ {
		prf.Reset()
		prf.Write(salt)
		var blockNum [4]byte
		binary.BigEndian.PutUint32(blockNum[:], uint32(block))
		prf.Write(blockNum[:])
		u := prf.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)
		for i := 1; i < iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

// SealMigrateArchive encrypts a plain archive with a passphrase.
func SealMigrateArchive(plain []byte, passphrase string) ([]byte, error) {
	if passphrase == "" {
		return nil, errors.New("导出密码不能为空")
	}
	salt := make([]byte, migrateSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	key := pbkdf2SHA256([]byte(passphrase), salt, migratePBKDF2Iterations, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(migrateEncMagic)+len(salt)+len(nonce)+len(plain)+gcm.Overhead())
	out = append(out, migrateEncMagic...)
	out = append(out, salt...)
	out = append(out, nonce...)
	out = gcm.Seal(out, nonce, plain, nil)
	return out, nil
}

// OpenMigrateArchive reverses SealMigrateArchive. A wrong passphrase
// fails the GCM tag check and is reported as such.
func OpenMigrateArchive(data []byte, passphrase string) ([]byte, error) {
	if !IsEncryptedMigrateArchive(data) {
		return data, nil
	}
	if passphrase == "" {
		return nil, errors.New("这是一个加密的搬家包，请输入导出时设置的密码")
	}
	rest := data[len(migrateEncMagic):]
	if len(rest) < migrateSaltLen+12 {
		return nil, fmt.Errorf("加密搬家包已损坏（头部不完整）")
	}
	salt := rest[:migrateSaltLen]
	nonce := rest[migrateSaltLen : migrateSaltLen+12]
	ct := rest[migrateSaltLen+12:]
	key := pbkdf2SHA256([]byte(passphrase), salt, migratePBKDF2Iterations, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, errors.New("搬家包密码不正确或文件已损坏")
	}
	return plain, nil
}
