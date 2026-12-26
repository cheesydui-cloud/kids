package db

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

// TestPBKDF2SHA256Vector pins the hand-rolled PBKDF2 to the published
// HMAC-SHA256 test vector (password / salt / 1 iteration / 32 bytes).
func TestPBKDF2SHA256Vector(t *testing.T) {
	got := pbkdf2SHA256([]byte("password"), []byte("salt"), 1, 32)
	want, _ := hex.DecodeString("120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b")
	if !bytes.Equal(got, want) {
		t.Fatalf("pbkdf2 = %x, want %x", got, want)
	}
	// Two-block output (keyLen > hashLen) must extend, not repeat.
	got64 := pbkdf2SHA256([]byte("password"), []byte("salt"), 1, 64)
	if !bytes.Equal(got64[:32], want) || bytes.Equal(got64[32:], want) {
		t.Fatal("pbkdf2 multi-block derivation is wrong")
	}
}

// TestSealOpenMigrateArchive covers the B3 sealed-archive round trip:
// right passphrase opens, wrong passphrase and missing passphrase fail
// with operator-readable errors, legacy plain archives pass through.
func TestSealOpenMigrateArchive(t *testing.T) {
	plain := []byte("fake-gzip-archive-bytes")
	sealed, err := SealMigrateArchive(plain, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !IsEncryptedMigrateArchive(sealed) {
		t.Fatal("sealed archive not recognized")
	}
	if bytes.Contains(sealed, plain) {
		t.Fatal("sealed archive leaks plaintext")
	}
	back, err := OpenMigrateArchive(sealed, "correct horse battery")
	if err != nil || !bytes.Equal(back, plain) {
		t.Fatalf("round trip: %v", err)
	}
	if _, err := OpenMigrateArchive(sealed, "wrong passphrase"); err == nil || !strings.Contains(err.Error(), "密码不正确") {
		t.Fatalf("wrong passphrase: %v", err)
	}
	if _, err := OpenMigrateArchive(sealed, ""); err == nil || !strings.Contains(err.Error(), "请输入") {
		t.Fatalf("missing passphrase: %v", err)
	}
	if _, err := SealMigrateArchive(plain, ""); err == nil {
		t.Fatal("empty passphrase must not seal")
	}
	// Legacy plain archive: passes through untouched.
	back, err = OpenMigrateArchive(plain, "")
	if err != nil || !bytes.Equal(back, plain) {
		t.Fatalf("legacy passthrough: %v", err)
	}
}

// TestExtractSealedArchive exercises the full archive path with a real
// database: build → seal → extract with passphrase; wrong passphrase is
// refused before anything is staged.
func TestExtractSealedArchive(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(dir + "/panel.db")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CreateUser(d, "admin", "x", "admin"); err != nil {
		t.Fatal(err)
	}
	plain, man, err := BuildMigrateArchive(d, "", "", "v-test")
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	sealed, err := SealMigrateArchive(plain, "round-trip-pass")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir() + "/extract"
	m2, err := ExtractMigrateArchiveWithPassphrase(bytes.NewReader(sealed), out, "round-trip-pass")
	if err != nil {
		t.Fatalf("extract sealed: %v", err)
	}
	if m2.Users != man.Users {
		t.Fatalf("users %d vs %d", m2.Users, man.Users)
	}
	if _, err := ExtractMigrateArchiveWithPassphrase(bytes.NewReader(sealed), t.TempDir()+"/x", "nope-nope"); err == nil {
		t.Fatal("extract with wrong passphrase must fail")
	}
	// The no-passphrase entry point refuses sealed archives too.
	if _, err := ExtractMigrateArchive(bytes.NewReader(sealed), t.TempDir()+"/y"); err == nil {
		t.Fatal("extract without passphrase must fail on sealed archives")
	}
}
