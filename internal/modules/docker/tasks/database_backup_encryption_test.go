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

func TestRunBackupScript_EncryptionHasItsOwnTimeLimit(t *testing.T) {
	// A hung age must fail on its own limit, with a message that names the
	// step, and must leave the script before the upload.
	script := RunBackupScript(encryptedBackupConfig())

	// --foreground keeps age in the task's process group. Without it, the
	// task being killed on its own limit leaves age running: seen when the
	// generated script was run under `timeout` with an age that hangs.
	if !strings.Contains(script, `if ! timeout --foreground 900s age --encrypt`) {
		t.Errorf("age must run under its own timeout, in the task's process group\n----\n%s", script)
	}
	if backupEncryptTimeoutSeconds >= 3600 {
		t.Errorf("the age limit (%ds) must be shorter than the task's 3600s", backupEncryptTimeoutSeconds)
	}
	failure := strings.Index(script, "encryption failed or did not finish within 900 seconds")
	upload := strings.Index(script, "launch-agent upload")
	if failure < 0 || upload < 0 || failure > upload {
		t.Errorf("the encryption failure exit must come before the upload\n----\n%s", script)
	}
}

func TestRunBackupScript_EncryptsEveryEngine(t *testing.T) {
	// The encryption step is shared, but the archive name is per engine.
	for _, tc := range []struct {
		engine dockertypes.DatabaseEngine
		ext    string
	}{
		{dockertypes.DatabaseEnginePostgres, "sql"},
		{dockertypes.DatabaseEngineMySQL, "sql"},
		{dockertypes.DatabaseEngineMariaDB, "sql"},
		{dockertypes.DatabaseEngineMongo, "bson"},
		{dockertypes.DatabaseEngineRedis, "rdb"},
	} {
		t.Run(string(tc.engine), func(t *testing.T) {
			cfg := encryptedBackupConfig()
			cfg.Engine = tc.engine

			key := composeObjectKey(cfg)
			wantSuffix := "/01HZ." + tc.ext + ".gz.age"
			if !strings.HasSuffix(key, wantSuffix) {
				t.Errorf("object key %q must end with %q", key, wantSuffix)
			}
			if !dockertypes.IsEncryptedBackupObject(key) {
				t.Errorf("object key %q must be recognised as encrypted", key)
			}

			script := RunBackupScript(cfg)
			for _, want := range []string{
				"TMP_FILE=${TMP_DIR}/dump." + tc.ext + ".gz",
				`age --encrypt --recipient ` + testBackupRecipient,
				`launch-agent upload --file "${ENCRYPTED_FILE}"`,
			} {
				if !strings.Contains(script, want) {
					t.Errorf("script missing %q\n----\n%s", want, script)
				}
			}
			if strings.Contains(script, `launch-agent upload --file "${TMP_FILE}"`) {
				t.Errorf("script uploads the plaintext archive\n----\n%s", script)
			}
		})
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
