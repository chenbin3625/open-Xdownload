package storage

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

func TestUpgradeRequiresAccountSetupAndPreservesData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgrade.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "existing archive")
	if err != nil {
		t.Fatal(err)
	}
	// Reproduce the previous version's database without the local account table.
	if _, err := store.db.Exec(`DROP TABLE app_account`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`PRAGMA user_version = 5`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	account, err := store.GetAccount(ctx)
	if err != nil || account != nil {
		t.Fatalf("upgrade should require setup: %+v %v", account, err)
	}
	existing, err := store.GetJob(ctx, job.ID)
	if err != nil || existing.Title != job.Title {
		t.Fatalf("upgrade lost existing job: %+v %v", existing, err)
	}
	var version int
	if err := store.db.Get(&version, `PRAGMA user_version`); err != nil || version != schemaVersion {
		t.Fatalf("schema version = %d: %v", version, err)
	}
}

func TestAccountCreateConflictAndPasswordCAS(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "account-cas.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	initialKey := []byte("session-key-v1")
	if err := store.CreateAccount(ctx, Account{
		Username:     "admin",
		PasswordHash: []byte("hash-v1"),
		SessionKey:   initialKey,
	}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Duplicate CreateAccount must return 409 Conflict without overwriting.
	err = store.CreateAccount(ctx, Account{
		Username:     "other",
		PasswordHash: []byte("hash-other"),
		SessionKey:   []byte("other-key"),
	})
	var uf *UserFacingError
	if !errors.As(err, &uf) || uf.Status != http.StatusConflict {
		t.Fatalf("duplicate CreateAccount err = %v, want 409 Conflict", err)
	}

	now := time.Now().UTC()
	if err := store.CreateSession(ctx, "tok-1", now); err != nil {
		t.Fatal(err)
	}

	// CAS failure with stale oldKey must return 401 and keep existing sessions & password intact.
	err = store.UpdateAccountPassword(ctx, []byte("wrong-key"), []byte("hash-v2"), []byte("session-key-v2"))
	if !errors.As(err, &uf) || uf.Status != http.StatusUnauthorized {
		t.Fatalf("wrong-key UpdateAccountPassword err = %v, want 401", err)
	}
	if valid, err := store.SessionValid(ctx, "tok-1", now.Add(time.Minute)); err != nil || !valid {
		t.Fatalf("session invalidated on failed CAS: valid=%v err=%v", valid, err)
	}

	// CAS success updates hash + key and revokes all active sessions atomically.
	newKey := []byte("session-key-v2")
	if err := store.UpdateAccountPassword(ctx, initialKey, []byte("hash-v2"), newKey); err != nil {
		t.Fatalf("UpdateAccountPassword: %v", err)
	}
	got, err := store.GetAccount(ctx)
	if err != nil || got == nil || !bytes.Equal(got.PasswordHash, []byte("hash-v2")) || !bytes.Equal(got.SessionKey, newKey) {
		t.Fatalf("GetAccount after CAS = %+v err=%v", got, err)
	}
	if valid, err := store.SessionValid(ctx, "tok-1", now.Add(time.Minute)); err != nil || valid {
		t.Fatalf("session still valid after password rotation: valid=%v err=%v", valid, err)
	}
}
