package tasks

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMongoRestoreMapsOnlyRecordedSourceToSelectedTarget(t *testing.T) {
	cfg := RestoreBackupConfig{ContainerName: "mongo-test", Username: "user'quoted", Password: "password'quoted", SourceDatabase: "production", Database: "staging"}
	command := mongoRestoreIngestCommand(cfg)
	require.Contains(t, command, "--nsInclude='production.*'")
	require.Contains(t, command, "--nsFrom='production.*'")
	require.Contains(t, command, "--nsTo='staging.*'")
	require.Contains(t, command, "--stopOnError --drop")
	require.Contains(t, command, shellEscapeArg(cfg.Password))
	require.NotContains(t, mongoRestorePreflight(cfg), "--drop")
	require.Contains(t, mongoRestorePreflight(cfg), "--dryRun --verbose")
	for _, invalid := range []string{"", "*", "prod.*", "prod$target", "admin", "config", "local", "prod\nother", strings.Repeat("a", 64)} {
		cfg.SourceDatabase = invalid
		require.Error(t, ValidateMongoRestoreDatabases(cfg.SourceDatabase, cfg.Database), invalid)
		require.NotContains(t, mongoRestorePreflight(cfg), "docker exec", invalid)
	}
	cfg.SourceDatabase = "production"
	cfg.Database = "staging.*"
	require.Error(t, ValidateMongoRestoreDatabases(cfg.SourceDatabase, cfg.Database))
	require.NotContains(t, mongoRestoreIngestCommand(cfg), "docker exec")
}

func TestMongoRestorePreflightRequiresSelectedCollection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		accept  bool
	}{
		{"raw quoted collection", "found collection `production.items` bson to restore to `staging.items`", true},
		{"double quoted collection", "found collection \"production.a`b\" bson to restore to \"staging.a`b\"", true},
		{"other database", "found collection `other.items` bson to restore to `other.items`", false},
		{"database prefix", "found collection `production_extra.items` bson to restore to `production_extra.items`", false},
		{"metadata only", "found collection metadata from `production.items` to restore to `staging.items`", false},
		{"archive prelude only", "archive prelude production.items", false},
		{"excluded collection name", "skipping collection \"other.found collection `production.items\" because it does not match include patterns", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			require.NoError(t, os.Mkdir(bin, 0o700))
			plan := filepath.Join(root, "plan")
			require.NoError(t, os.WriteFile(plan, []byte("2026-12-01T00:00:00.000+0000\t"+tc.message+"\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/usr/bin/env bash\ncat \"$MONGO_PLAN_FIXTURE\"\n"), 0o700))
			dump := filepath.Join(root, "dump")
			require.NoError(t, os.WriteFile(dump, []byte("fixture"), 0o600))

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "bash", "-s")
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMP_DIR="+root, "TMP_UNZIP="+dump, "MONGO_PLAN_FIXTURE="+plan)
			cmd.Stdin = strings.NewReader(mongoRestorePreflight(RestoreBackupConfig{
				ContainerName: "fixture", SourceDatabase: "production", Database: "staging",
			}))
			output, err := cmd.CombinedOutput()
			require.NoError(t, ctx.Err(), string(output))
			if tc.accept {
				require.NoError(t, err, string(output))
			} else {
				require.Error(t, err, string(output))
				require.Contains(t, string(output), "no verified collections")
			}
		})
	}
}
