package tasks

import (
	"strings"
	"testing"

	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
)

// A throwaway age recipient generated for these tests. It is a public key;
// the matching identity was discarded.
const testBackupRecipient = "age13qat0skylk0wc7pt3njqxhratxaundvul7wfkuhy82crhlj7s30q5wfqj2"

func encryptedBackupConfig() BackupRunConfig {
	return BackupRunConfig{
		RunID:               "01HZ",
		ContainerName:       "launch-db-x",
		Engine:              dockertypes.DatabaseEnginePostgres,
		Database:            "acme",
		Bucket:              "test-bucket",
		AccessKey:           "AK",
		SecretKey:           "SK",
		EncryptionPublicKey: testBackupRecipient,
	}
}

func TestRunBackupScript_EncryptsBeforeUpload(t *testing.T) {
	script := RunBackupScript(encryptedBackupConfig())

	mustContain := []string{
		`command -v age`,
		`ENCRYPTED_FILE="${TMP_FILE}.age"`,
		`age --encrypt --recipient ` + testBackupRecipient + ` --output "${ENCRYPTED_FILE}" "${TMP_FILE}"`,
		`rm -f "${TMP_FILE}"`,
		`launch-agent upload --file "${ENCRYPTED_FILE}" --key "${OBJECT_KEY}" --bucket test-bucket`,
		`SIZE=$(wc -c <"${ENCRYPTED_FILE}"`,
	}
	for _, want := range mustContain {
		if !strings.Contains(script, want) {
			t.Errorf("encrypted backup script missing %q\n----\n%s", want, script)
		}
	}
	// The plaintext archive must never be what gets uploaded.
	if strings.Contains(script, `launch-agent upload --file "${TMP_FILE}"`) {
		t.Errorf("encrypted backup script uploads the plaintext archive:\n%s", script)
	}
}

func TestRunBackupScript_EncryptionOrder(t *testing.T) {
	// The age check has to come before the dump (fail fast), and the
	// encryption after the gzip integrity check and before the upload.
	script := RunBackupScript(encryptedBackupConfig())
	order := []string{
		`command -v age`,
		`mkdir -p "${TMP_DIR}"`,
		`gzip -t "${TMP_FILE}"`,
		`age --encrypt`,
		`rm -f "${TMP_FILE}"`,
		`launch-agent upload`,
	}
	last := -1
	for _, marker := range order {
		idx := strings.Index(script, marker)
		if idx < 0 {
			t.Fatalf("script missing %q\n----\n%s", marker, script)
		}
		if idx < last {
			t.Fatalf("%q appears out of order\n----\n%s", marker, script)
		}
		last = idx
	}
}

func TestRunBackupScript_NoKeyLeavesAgeOut(t *testing.T) {
	cfg := encryptedBackupConfig()
	cfg.EncryptionPublicKey = ""
	script := RunBackupScript(cfg)
	for _, unwanted := range []string{"command -v age", "age --encrypt", "ENCRYPTED_FILE"} {
		if strings.Contains(script, unwanted) {
			t.Errorf("backup script without a key must not mention %q\n----\n%s", unwanted, script)
		}
	}
	if !strings.Contains(script, `SIZE=$(wc -c <"${TMP_FILE}" | tr -d ' ')`) {
		t.Errorf("backup script without a key must measure the plain archive\n----\n%s", script)
	}
	if !strings.Contains(script, `(gzip-compressed)`) {
		t.Errorf("backup script without a key must keep the original size note\n----\n%s", script)
	}
}

func TestComposeObjectKey_EncryptedSuffix(t *testing.T) {
	cfg := encryptedBackupConfig()
	key := composeObjectKey(cfg)
	if !strings.HasSuffix(key, ".sql.gz.age") {
		t.Errorf("encrypted key %q must end with .sql.gz.age", key)
	}
	if !dockertypes.IsEncryptedBackupObject(key) {
		t.Errorf("encrypted key %q must be recognised as encrypted", key)
	}

	cfg.EncryptionPublicKey = ""
	plain := composeObjectKey(cfg)
	if !strings.HasSuffix(plain, ".sql.gz") || dockertypes.IsEncryptedBackupObject(plain) {
		t.Errorf("plain key %q must keep the .sql.gz suffix", plain)
	}
}
