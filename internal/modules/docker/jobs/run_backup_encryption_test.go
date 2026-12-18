package jobs

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	dockermodels "github.com/kkz6/launch-go/internal/modules/docker/models"
)

// A throwaway age recipient generated for these tests. It is a public key;
// the matching identity was discarded.
const testBackupRecipient = "age13qat0skylk0wc7pt3njqxhratxaundvul7wfkuhy82crhlj7s30q5wfqj2"

func TestRunBackupJobPassesStoredEncryptionKeyToScript(t *testing.T) {
	// The key lives on the backup row; the job is the only thing that
	// carries it into the script. If this wiring is dropped the run still
	// succeeds, but uploads the plain archive.
	fixture := newBackupExecutionFixture(t, true)
	require.NoError(t, fixture.db.Model(&dockermodels.DatabaseBackup{}).
		Where("id = ?", fixture.backupID).
		Update("encryption_public_key", testBackupRecipient).Error)

	require.NoError(t, fixture.job.Handle(context.Background()))

	require.Len(t, fixture.dispatcher.Executions, 1)
	script := fixture.dispatcher.Executions[0].Script
	require.Contains(t, script, "age --encrypt --recipient "+testBackupRecipient)
	require.Contains(t, script, `launch-agent upload --file "${ENCRYPTED_FILE}"`)
	require.Contains(t, script, fixture.runID+".sql.gz.age")
	require.NotContains(t, script, `launch-agent upload --file "${TMP_FILE}"`)
}

func setBackupEncryptionKey(t *testing.T, fixture backupExecutionFixture, key string) {
	t.Helper()
	require.NoError(t, fixture.db.Model(&dockermodels.DatabaseBackup{}).
		Where("id = ?", fixture.backupID).
		Update("encryption_public_key", key).Error)
}

func runEncryptionKey(t *testing.T, fixture backupExecutionFixture, runID string) *string {
	t.Helper()
	var run dockermodels.DatabaseBackupRun
	require.NoError(t, fixture.db.First(&run, "id = ?", runID).Error)
	require.Equal(t, "success", run.Status)
	return run.EncryptionPublicKey
}

func TestRunBackupJobRecordsTheKeyOnTheRun(t *testing.T) {
	fixture := newBackupExecutionFixture(t, true)
	setBackupEncryptionKey(t, fixture, testBackupRecipient)
	fixture.dispatcher.DefaultResult.Output = "::LAUNCH::object_key::customers/run.sql.gz.age\n::LAUNCH::size_bytes::2048"

	require.NoError(t, fixture.job.Handle(context.Background()))

	recorded := runEncryptionKey(t, fixture, fixture.runID)
	require.NotNil(t, recorded)
	require.Equal(t, testBackupRecipient, *recorded)
}

func TestRunBackupJobLeavesRunKeyNullWithoutEncryption(t *testing.T) {
	fixture := newBackupExecutionFixture(t, true)
	fixture.dispatcher.DefaultResult.Output = "::LAUNCH::object_key::customers/run.sql.gz\n::LAUNCH::size_bytes::2048"

	require.NoError(t, fixture.job.Handle(context.Background()))

	require.Nil(t, runEncryptionKey(t, fixture, fixture.runID))
}

func TestRunBackupJobRecordsNoKeyWhenTheRunFails(t *testing.T) {
	fixture := newBackupExecutionFixture(t, true)
	setBackupEncryptionKey(t, fixture, testBackupRecipient)
	fixture.dispatcher.SetDefaultFailure(1, "encryption failed or did not finish within 900 seconds")

	require.NoError(t, fixture.job.Handle(context.Background()))

	var run dockermodels.DatabaseBackupRun
	require.NoError(t, fixture.db.First(&run, "id = ?", fixture.runID).Error)
	require.Equal(t, "failed", run.Status)
	require.Nil(t, run.EncryptionPublicKey, "a failed run uploaded nothing, so it names no key")
}

func TestRunBackupJobRecordsNoKeyWithoutAnEncryptedObject(t *testing.T) {
	// The key is a claim about the uploaded object. When the script's
	// markers are missing, or name an object that is not encrypted, the run
	// must not say which key opens it.
	for name, output := range map[string]string{
		"no object key marker": "::LAUNCH::size_bytes::2048",
		"plain object key":     "::LAUNCH::object_key::customers/run.sql.gz\n::LAUNCH::size_bytes::2048",
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newBackupExecutionFixture(t, true)
			setBackupEncryptionKey(t, fixture, testBackupRecipient)
			fixture.dispatcher.DefaultResult.Output = output

			require.NoError(t, fixture.job.Handle(context.Background()))

			require.Nil(t, runEncryptionKey(t, fixture, fixture.runID))
		})
	}
}

func TestRunBackupJobKeepsEachRunsKeyWhenTheConfiguredKeyChanges(t *testing.T) {
	// The configuration holds only the current key. A run made under the
	// old key must keep naming the old key, or its object cannot be matched
	// to the private key that opens it.
	const (
		rotatedRecipient = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"
		secondRunID      = "backuprun000000000000000002"
	)
	fixture := newBackupExecutionFixture(t, true)
	fixture.dispatcher.DefaultResult.Output = "::LAUNCH::object_key::customers/run.sql.gz.age\n::LAUNCH::size_bytes::2048"
	setBackupEncryptionKey(t, fixture, testBackupRecipient)
	require.NoError(t, fixture.job.Handle(context.Background()))

	setBackupEncryptionKey(t, fixture, rotatedRecipient)
	secondRun := &dockermodels.DatabaseBackupRun{BackupID: fixture.backupID, Status: "triggered"}
	secondRun.ID = secondRunID
	require.NoError(t, fixture.db.Create(secondRun).Error)
	secondPayload := fixture.job.Payload
	secondPayload.RunID = secondRunID
	secondJob := &RunBackupJob{Deps: fixture.job.Deps, Payload: secondPayload}
	require.NoError(t, secondJob.Handle(context.Background()))

	first := runEncryptionKey(t, fixture, fixture.runID)
	require.NotNil(t, first)
	require.Equal(t, testBackupRecipient, *first, "the earlier run must keep the key it was encrypted to")
	second := runEncryptionKey(t, fixture, secondRunID)
	require.NotNil(t, second)
	require.Equal(t, rotatedRecipient, *second)

	// Removing the key afterwards changes neither.
	require.NoError(t, fixture.db.Model(&dockermodels.DatabaseBackup{}).
		Where("id = ?", fixture.backupID).
		Update("encryption_public_key", nil).Error)
	require.Equal(t, testBackupRecipient, *runEncryptionKey(t, fixture, fixture.runID))
	require.Equal(t, rotatedRecipient, *runEncryptionKey(t, fixture, secondRunID))
}

func TestRunBackupJobWithoutEncryptionKeyUploadsPlainArchive(t *testing.T) {
	fixture := newBackupExecutionFixture(t, true)

	require.NoError(t, fixture.job.Handle(context.Background()))

	require.Len(t, fixture.dispatcher.Executions, 1)
	script := fixture.dispatcher.Executions[0].Script
	require.NotContains(t, script, "age --encrypt")
	require.Contains(t, script, `launch-agent upload --file "${TMP_FILE}"`)
	require.NotContains(t, script, ".gz.age")
}
