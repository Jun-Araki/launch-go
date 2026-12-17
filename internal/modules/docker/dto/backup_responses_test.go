package dto

import (
	"testing"

	"github.com/kkz6/launch-go/internal/modules/docker/models"
)

func TestToBackupRunResponse_EncryptedFollowsObjectKey(t *testing.T) {
	encrypted := "acme/2026-12-03/01HZ.sql.gz.age"
	plain := "acme/2026-12-03/01HZ.sql.gz"
	cases := []struct {
		name string
		key  *string
		want bool
	}{
		{"encrypted object", &encrypted, true},
		{"plain object", &plain, false},
		{"no object yet", nil, false},
	}
	for _, c := range cases {
		got := ToBackupRunResponse(&models.DatabaseBackupRun{ObjectKey: c.key})
		if got.Encrypted != c.want {
			t.Errorf("%s: Encrypted = %v, want %v", c.name, got.Encrypted, c.want)
		}
	}
}

func TestToBackupRunResponse_ReturnsTheKeyTheRunWasEncryptedTo(t *testing.T) {
	key := "age13qat0skylk0wc7pt3njqxhratxaundvul7wfkuhy82crhlj7s30q5wfqj2"
	objectKey := "acme/2026-12-17/01HZ.sql.gz.age"

	got := ToBackupRunResponse(&models.DatabaseBackupRun{ObjectKey: &objectKey, EncryptionPublicKey: &key})
	if got.EncryptionPublicKey == nil || *got.EncryptionPublicKey != key {
		t.Errorf("EncryptionPublicKey = %v, want %q", got.EncryptionPublicKey, key)
	}

	// An encrypted run from before the key was stored per run: still
	// reported as encrypted, with no key to show.
	legacy := ToBackupRunResponse(&models.DatabaseBackupRun{ObjectKey: &objectKey})
	if !legacy.Encrypted || legacy.EncryptionPublicKey != nil {
		t.Errorf("legacy encrypted run: Encrypted = %v, key = %v", legacy.Encrypted, legacy.EncryptionPublicKey)
	}

	plain := "acme/2026-12-17/01HZ.sql.gz"
	if ToBackupRunResponse(&models.DatabaseBackupRun{ObjectKey: &plain}).EncryptionPublicKey != nil {
		t.Errorf("an unencrypted run must not report a key")
	}
}

func TestToBackupResponse_ReturnsEncryptionPublicKey(t *testing.T) {
	key := "age13qat0skylk0wc7pt3njqxhratxaundvul7wfkuhy82crhlj7s30q5wfqj2"
	got := ToBackupResponse(&models.DatabaseBackup{EncryptionPublicKey: &key})
	if got.EncryptionPublicKey == nil || *got.EncryptionPublicKey != key {
		t.Errorf("EncryptionPublicKey = %v, want %q", got.EncryptionPublicKey, key)
	}
	if ToBackupResponse(&models.DatabaseBackup{}).EncryptionPublicKey != nil {
		t.Errorf("a backup without a key must not report one")
	}
}
