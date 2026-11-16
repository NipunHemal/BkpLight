package state

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestV2UpgradePreservesDependentRowsAndForeignKeys(t *testing.T) {
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms[:2] {
		if _, err := db.Exec(string(m.sql)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO schema_migrations VALUES(?,?,1)", m.version, fmt.Sprintf("%x", sha256.Sum256(m.sql))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("PRAGMA user_version=2"); err != nil {
		t.Fatal(err)
	}
	configID, jobID, runID, artifactID := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 32), strings.Repeat("d", 32)
	for _, statement := range []string{
		"INSERT INTO config_revisions VALUES('" + configID + "',x'7b7d',1)",
		"INSERT INTO job_revisions VALUES('" + jobID + "','job','pg','" + configID + "',x'7b7d')",
		"INSERT INTO runs(id,job_revision_id,request_id,payload_hash,state,version,started_at) VALUES('" + runID + "','" + jobID + "','request','" + strings.Repeat("e", 64) + "','dumping',3,1)",
		"INSERT INTO events(run_id,sequence,event_type,payload,occurred_at) VALUES('" + runID + "',1,'operation.transition',x'7b7d',1)",
		"INSERT INTO run_commands VALUES('cancel-request','" + runID + "','cancel','" + strings.Repeat("f", 64) + "',2)",
		"INSERT INTO artifacts(id,run_id,source_id,database_scope,scope_kind,engine,tool_version,consistency,key_id,captured_from,state) VALUES('" + artifactID + "','" + runID + "','pg','app','database','postgres','pg_dump 17.1','postgres_per_database','key',1,'writing')",
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(context.Background(), Options{Directory: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version, n int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 3 {
		t.Fatalf("version=%d %v", version, err)
	}
	if err := s.db.QueryRow("PRAGMA foreign_keys").Scan(&n); err != nil || n != 1 {
		t.Fatalf("foreign keys disabled after upgrade: %d %v", n, err)
	}
	for _, table := range []string{"runs", "events", "run_commands", "artifacts"} {
		if err := s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s rows=%d %v", table, n, err)
		}
	}
	rows, err := s.db.Query("PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("foreign keys invalid: %v", rows.Err())
	}
	if _, err := s.Move(context.Background(), Transition{RunID: runID, From: "dumping", To: "staged", Version: 3}); err != nil {
		t.Fatal(err)
	}
}

func TestFoundationSchema(t *testing.T) {
	s := openTestStore(t)
	var version, count int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 3 {
		t.Fatalf("schema version %d: %v", version, err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM schema_migrations WHERE version=1 AND length(checksum)=64").Scan(&count); err != nil || count != 1 {
		t.Fatalf("ledger: %d %v", count, err)
	}
	for _, table := range []string{"config_revisions", "active_config", "job_revisions", "runs", "run_commands", "events", "channel_revisions", "deliveries", "health_probe", "artifacts"} {
		if _, err := s.db.Exec("SELECT * FROM " + table + " LIMIT 0"); err != nil {
			t.Errorf("missing %s: %v", table, err)
		}
	}
}

func TestExistingV1StateUpgradesToArtifactSchema(t *testing.T) {
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	path := filepath.Join(directory, "state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(ms[0].sql)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO schema_migrations(version,checksum,applied_at) VALUES(1,?,1)", fmt.Sprintf("%x", sha256.Sum256(ms[0].sql))); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	const sentinel = 73
	if _, err := db.Exec("UPDATE health_probe SET tick=? WHERE singleton=1", sentinel); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(context.Background(), Options{Directory: directory})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var version int
	if err := store.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 3 {
		t.Fatalf("upgraded version %d: %v", version, err)
	}
	if _, err := store.db.Exec("SELECT * FROM artifacts LIMIT 0"); err != nil {
		t.Fatal(err)
	}
	backups, err := filepath.Glob(filepath.Join(directory, "backup-*.db"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("missing pre-upgrade state backup: %v %v", backups, err)
	}
	checkMigrationBackup(t, backups[0], 1, sentinel, "artifacts")
}

func TestNewerSchemaRejected(t *testing.T) { rejectMutatedDatabase(t, "PRAGMA user_version=99") }
func TestMigrationChecksumMismatch(t *testing.T) {
	rejectMutatedDatabase(t, "UPDATE schema_migrations SET checksum='changed'")
}
func TestMissingMigrationLedgerRejected(t *testing.T) {
	rejectMutatedDatabase(t, "DROP TABLE schema_migrations")
}
func TestLedgerVersionMismatchRejected(t *testing.T) {
	rejectMutatedDatabase(t, "UPDATE schema_migrations SET version=4 WHERE version=3")
}
func TestZeroVersionNonemptyRejected(t *testing.T) { rejectMutatedDatabase(t, "PRAGMA user_version=0") }

func rejectMutatedDatabase(t *testing.T, statement string) {
	t.Helper()
	s := openTestStore(t)
	directory := s.directory.Name()
	if _, err := s.db.Exec(statement); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(context.Background(), Options{Directory: directory})
	if err == nil {
		reopened.Close()
		t.Fatal("incompatible database accepted")
	}
}

func TestUnknownExistingDatabaseRejected(t *testing.T) {
	for _, table := range []string{"unknown", "sqliteXapplication"} {
		t.Run(table, func(t *testing.T) {
			directory := t.TempDir()
			db, err := sql.Open("sqlite", filepath.Join(directory, "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec("CREATE TABLE " + table + "(value TEXT); INSERT INTO " + table + " VALUES('preserve')"); err != nil {
				t.Fatal(err)
			}
			db.Close()
			os.Chmod(filepath.Join(directory, "state.db"), 0600)
			s, err := Open(context.Background(), Options{Directory: directory})
			if err == nil {
				s.Close()
				t.Fatal("unrecognized database accepted")
			}
		})
	}
}

func upgrades(t *testing.T, sql string) []migration {
	t.Helper()
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	return append(ms, migration{version: len(ms) + 1, sql: []byte(sql)})
}

func TestMigrationBackupRestore(t *testing.T) {
	s := openTestStore(t)
	if _, err := s.db.Exec("UPDATE health_probe SET tick=73"); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(context.Background(), upgrades(t, "CREATE TABLE second(value INTEGER);")); err != nil {
		t.Fatal(err)
	}
	var version int
	s.db.QueryRow("PRAGMA user_version").Scan(&version)
	if version != 4 {
		t.Fatalf("version=%d", version)
	}
	files, err := filepath.Glob(filepath.Join(s.directory.Name(), "backup-*.db"))
	if err != nil || len(files) != 1 {
		t.Fatalf("backup files %v: %v", files, err)
	}
	checkMigrationBackup(t, files[0], 3, 73, "second")
}

func checkMigrationBackup(t *testing.T, backup string, wantVersion, wantTick int, newTable string) {
	t.Helper()
	info, err := os.Stat(backup)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("backup not private", err)
	}
	// Restore the completed backup into a separate isolated directory.
	restored := filepath.Join(t.TempDir(), "state.db")
	data, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(restored, data, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", restored)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version, tick int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != wantVersion {
		t.Fatalf("restored version %d: %v", version, err)
	}
	if err = db.QueryRow("SELECT tick FROM health_probe").Scan(&tick); err != nil || tick != wantTick {
		t.Fatalf("restored tick %d: %v", tick, err)
	}
	var tables int
	if err = db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table' AND name=?", newTable).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("restored schema unexpectedly contains %s: count=%d err=%v", newTable, tables, err)
	}
}

func TestMigrationRollback(t *testing.T) {
	s := openTestStore(t)
	err := s.migrate(context.Background(), upgrades(t, "CREATE TABLE partial(value TEXT); INSERT INTO missing_table VALUES(1);"))
	if err == nil {
		t.Fatal("invalid migration succeeded")
	}
	var version, count int
	s.db.QueryRow("PRAGMA user_version").Scan(&version)
	s.db.QueryRow("SELECT count(*) FROM schema_migrations").Scan(&count)
	if version != 3 || count != 3 {
		t.Fatalf("partial migration persisted: version %d ledger %d", version, count)
	}
	if _, err = s.db.Exec("SELECT * FROM partial"); err == nil {
		t.Fatal("partial table survived rollback")
	}
	files, _ := filepath.Glob(filepath.Join(s.directory.Name(), "backup-*.db"))
	if len(files) != 1 {
		t.Fatal("rollback lost backup")
	}
}

func TestMigrationBackupFailure(t *testing.T) {
	s := openTestStore(t)
	if err := s.directory.Chmod(0500); err != nil {
		t.Fatal(err)
	}
	defer s.directory.Chmod(0700)
	err := s.migrate(context.Background(), upgrades(t, "CREATE TABLE second(value TEXT);"))
	if err == nil {
		t.Fatal("migration continued without backup")
	}
	var version int
	s.db.QueryRow("PRAGMA user_version").Scan(&version)
	if version != 3 {
		t.Fatal("version changed after backup failure")
	}
	if _, err = s.db.Exec("SELECT * FROM second"); err == nil {
		t.Fatal("schema changed after backup failure")
	}
}

func TestMigrationTimestamp(t *testing.T) {
	when := time.Date(2026, 10, 25, 8, 0, 0, 123456000, time.UTC)
	s, err := Open(context.Background(), Options{Directory: t.TempDir(), Now: func() time.Time { return when }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var got int64
	if err = s.db.QueryRow("SELECT applied_at FROM schema_migrations WHERE version=1").Scan(&got); err != nil || got != when.UnixMicro() {
		t.Fatalf("timestamp %d: %v", got, err)
	}
}
