package types

import "testing"

// TestDatabaseDataPath pins the in-container data directory per engine
// and version. The named volume is bind-mounted here, so a wrong path
// either loses data on the next recreate or, for PostgreSQL 18+, stops
// the container from starting at all.
func TestDatabaseDataPath(t *testing.T) {
	cases := []struct {
		name    string
		engine  DatabaseEngine
		version string
		want    string
	}{
		{"postgres 14 keeps the legacy path", DatabaseEnginePostgres, "14", "/var/lib/postgresql/data"},
		{"postgres 16 keeps the legacy path", DatabaseEnginePostgres, "16", "/var/lib/postgresql/data"},
		{"postgres 17 keeps the legacy path", DatabaseEnginePostgres, "17", "/var/lib/postgresql/data"},
		{"postgres 18 uses the versioned layout", DatabaseEnginePostgres, "18", "/var/lib/postgresql"},
		{"postgres 18 minor uses the versioned layout", DatabaseEnginePostgres, "18.6", "/var/lib/postgresql"},
		{"postgres 19 uses the versioned layout", DatabaseEnginePostgres, "19", "/var/lib/postgresql"},
		{"postgres with an unparseable version falls back", DatabaseEnginePostgres, "latest", "/var/lib/postgresql/data"},
		{"postgres with an empty version falls back", DatabaseEnginePostgres, "", "/var/lib/postgresql/data"},
		{"mysql", DatabaseEngineMySQL, "8.4", "/var/lib/mysql"},
		{"mariadb", DatabaseEngineMariaDB, "11", "/var/lib/mysql"},
		{"redis 7", DatabaseEngineRedis, "7", "/data"},
		{"redis 8.2", DatabaseEngineRedis, "8.2", "/data"},
		{"mongo", DatabaseEngineMongo, "7", "/data/db"},
		{"unknown engine", DatabaseEngine("cockroach"), "24", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DatabaseDataPath(tc.engine, tc.version); got != tc.want {
				t.Errorf("DatabaseDataPath(%q, %q) = %q, want %q", tc.engine, tc.version, got, tc.want)
			}
		})
	}
}
