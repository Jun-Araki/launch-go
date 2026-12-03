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
