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

func TestRunBackupJobWithoutEncryptionKeyUploadsPlainArchive(t *testing.T) {
	fixture := newBackupExecutionFixture(t, true)

	require.NoError(t, fixture.job.Handle(context.Background()))

	require.Len(t, fixture.dispatcher.Executions, 1)
	script := fixture.dispatcher.Executions[0].Script
	require.NotContains(t, script, "age --encrypt")
	require.Contains(t, script, `launch-agent upload --file "${TMP_FILE}"`)
	require.NotContains(t, script, ".gz.age")
}
