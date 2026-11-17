package state

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"bkplight.local/bkplight/internal/archive"
	"bkplight.local/bkplight/internal/safeerr"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type ArtifactIntent struct {
	ID, RunID, SourceID, DatabaseScope, ScopeKind string
	Engine, ToolVersion, Consistency, KeyID       string
	CapturedFrom                                  time.Time
}

type ArtifactStage struct {
	ID, RelativePath, CiphertextSHA256, ManifestRef, ManifestSHA256 string
	CiphertextSize, ManifestSize                                    int64
	CapturedTo                                                      time.Time
	// Manifest is the trusted in-process value passed to archive.WriteManifest.
	// T07 verifies its encrypted on-disk plaintext by isolated decryption.
	Manifest archive.Manifest
}

type Artifact struct {
	ArtifactIntent
	RelativePath, CiphertextSHA256, ManifestRef, ManifestSHA256 string
	CiphertextSize, ManifestSize                                int64
	CapturedTo                                                  time.Time
	State                                                       string
}

const artifactColumns = "id,run_id,source_id,database_scope,scope_kind,engine,tool_version,consistency,key_id,captured_from,captured_to,state,relative_path,ciphertext_size,ciphertext_sha256,manifest_ref,manifest_size,manifest_sha256"

type ArtifactVerifier interface {
	Verify(name string, size int64, digest string) error
}

func validArtifactIntent(a ArtifactIntent) bool {
	if !validHex(a.ID, 32) || !validHex(a.RunID, 32) || a.SourceID == "" || len(a.SourceID) > 128 || a.DatabaseScope == "" || len(a.DatabaseScope) > 256 || a.KeyID == "" || len(a.KeyID) > 128 || strings.TrimSpace(a.ToolVersion) == "" || len(a.ToolVersion) > 128 || a.CapturedFrom.IsZero() {
		return false
	}
	if a.ScopeKind != "database" && a.ScopeKind != "globals" {
		return false
	}
	if a.Engine == "postgres" {
		return a.Consistency == "postgres_per_database"
	}
	return a.Engine == "mongo" && a.ScopeKind == "database" && a.Consistency == "mongo_live_not_guaranteed"
}

func (s *Store) BeginArtifact(ctx context.Context, a ArtifactIntent) error {
	if !validArtifactIntent(a) {
		return invalid("artifact")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO artifacts(id,run_id,source_id,database_scope,scope_kind,engine,tool_version,consistency,key_id,captured_from,state) VALUES(?,?,?,?,?,?,?,?,?,?,'writing')`, a.ID, a.RunID, a.SourceID, a.DatabaseScope, a.ScopeKind, a.Engine, a.ToolVersion, a.Consistency, a.KeyID, a.CapturedFrom.UTC().UnixMicro())
	if err != nil {
		var databaseErr *sqlite.Error
		if errors.As(err, &databaseErr) && (databaseErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE || databaseErr.Code() == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY) {
			return conflict()
		}
		return unavailable()
	}
	return nil
}

// FinishArtifact records a failed or interrupted attempt without making any
// ciphertext eligible. A retry of the same database requires a new run.
func (s *Store) FinishArtifact(ctx context.Context, id, outcome string) error {
	if !validHex(id, 32) || (outcome != "failed" && outcome != "interrupted") {
		return invalid("artifact_outcome")
	}
	result, err := s.db.ExecContext(ctx, "UPDATE artifacts SET state=? WHERE id=? AND state='writing'", outcome, id)
	if err != nil {
		return unavailable()
	}
	n, err := result.RowsAffected()
	if err != nil {
		return unavailable()
	}
	if n != 1 {
		return conflict()
	}
	return nil
}

func (s *Store) StageArtifact(ctx context.Context, a ArtifactStage, files ArtifactVerifier) error {
	if files == nil || !validHex(a.ID, 32) || a.RelativePath != a.ID+".age" || a.CiphertextSize <= 0 || !validHex(a.CiphertextSHA256, 64) || a.ManifestRef != archive.ManifestFilename(a.ID) || a.ManifestSize <= 0 || !validHex(a.ManifestSHA256, 64) || a.CapturedTo.IsZero() {
		return invalid("artifact_stage")
	}
	if err := files.Verify(a.RelativePath, a.CiphertextSize, a.CiphertextSHA256); err != nil {
		return unavailable()
	}
	if err := files.Verify(a.ManifestRef, a.ManifestSize, a.ManifestSHA256); err != nil {
		return unavailable()
	}
	intent, err := s.GetArtifact(ctx, a.ID)
	if err != nil {
		return err
	}
	m := a.Manifest
	if strings.EqualFold(strings.TrimSpace(intent.ToolVersion), "unknown") || m.Version != 1 || m.ArtifactID != intent.ID || m.RunID != intent.RunID || m.SourceID != intent.SourceID || m.DatabaseScope != intent.DatabaseScope || m.ScopeKind != intent.ScopeKind || m.Engine != intent.Engine || m.ToolVersion != intent.ToolVersion || m.Consistency != intent.Consistency || m.KeyID != intent.KeyID || m.CapturedFrom.UnixMicro() != intent.CapturedFrom.UnixMicro() || m.CapturedTo.UnixMicro() != a.CapturedTo.UnixMicro() || m.Archive.RelativePath != a.RelativePath || m.Archive.CiphertextSize != a.CiphertextSize || m.Archive.CiphertextSHA256 != a.CiphertextSHA256 {
		return invalid("artifact_stage")
	}
	result, err := s.db.ExecContext(ctx, `UPDATE artifacts SET state='staged',captured_to=?,relative_path=?,ciphertext_size=?,ciphertext_sha256=?,manifest_ref=?,manifest_size=?,manifest_sha256=? WHERE id=? AND state='writing' AND captured_from<=? AND EXISTS (SELECT 1 FROM runs WHERE id=artifacts.run_id AND state='dumping')`, a.CapturedTo.UTC().UnixMicro(), a.RelativePath, a.CiphertextSize, a.CiphertextSHA256, a.ManifestRef, a.ManifestSize, a.ManifestSHA256, a.ID, a.CapturedTo.UTC().UnixMicro())
	if err != nil {
		return unavailable()
	}
	n, err := result.RowsAffected()
	if err != nil {
		return unavailable()
	}
	if n != 1 {
		return conflict()
	}
	return nil
}

// ListArtifactsByRun returns at most 200 records in stable artifact-ID order.
// An oversized run is rejected rather than silently hidden from the operator.
func (s *Store) ListArtifactsByRun(ctx context.Context, runID string) ([]Artifact, error) {
	if !validHex(runID, 32) {
		return nil, invalid("run_id")
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+artifactColumns+" FROM artifacts WHERE run_id=? ORDER BY id LIMIT 201", runID)
	if err != nil {
		return nil, unavailable()
	}
	items := make([]Artifact, 0)
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, a)
	}
	rowErr, closeErr := rows.Err(), rows.Close()
	if rowErr != nil || closeErr != nil {
		return nil, unavailable()
	}
	if len(items) > 200 {
		return nil, unavailable()
	}
	return items, nil
}

// KnownArtifactFiles returns final-file IDs only for staged records. Finalized
// bytes belonging to writing or interrupted intents must be quarantined as
// orphan recovery evidence. Refuse an unbounded catalog rather than silently
// omitting staged files.
func (s *Store) KnownArtifactFiles(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM artifacts WHERE state='staged' ORDER BY id LIMIT 10001")
	if err != nil {
		return nil, unavailable()
	}
	known := make(map[string]bool)
	count := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, unavailable()
		}
		count++
		if count > 10000 {
			rows.Close()
			return nil, unavailable()
		}
		known[id] = true
		known[archive.ManifestFilename(id)[:32]] = true
	}
	rowErr, closeErr := rows.Err(), rows.Close()
	if rowErr != nil || closeErr != nil {
		return nil, unavailable()
	}
	return known, nil
}

func (s *Store) GetArtifact(ctx context.Context, id string) (Artifact, error) {
	if !validHex(id, 32) {
		return Artifact{}, invalid("artifact_id")
	}
	return scanArtifact(s.db.QueryRowContext(ctx, "SELECT "+artifactColumns+" FROM artifacts WHERE id=?", id))
}

func scanArtifact(row scanner) (Artifact, error) {
	var a Artifact
	var from int64
	var to sql.NullInt64
	var path, hash, manifest, manifestHash sql.NullString
	var size, manifestSize sql.NullInt64
	err := row.Scan(&a.ID, &a.RunID, &a.SourceID, &a.DatabaseScope, &a.ScopeKind, &a.Engine, &a.ToolVersion, &a.Consistency, &a.KeyID, &from, &to, &a.State, &path, &size, &hash, &manifest, &manifestSize, &manifestHash)
	if errors.Is(err, sql.ErrNoRows) {
		return Artifact{}, &safeerr.Error{Code: safeerr.NotFound}
	}
	if err != nil {
		return Artifact{}, unavailable()
	}
	a.CapturedFrom = time.UnixMicro(from).UTC()
	if to.Valid {
		a.CapturedTo = time.UnixMicro(to.Int64).UTC()
	}
	a.RelativePath, a.CiphertextSHA256, a.ManifestRef, a.ManifestSHA256 = path.String, hash.String, manifest.String, manifestHash.String
	a.CiphertextSize = size.Int64
	a.ManifestSize = manifestSize.Int64
	return a, nil
}

// ReconcileArtifacts removes staged eligibility when either encrypted file no
// longer matches its receipt or the manifest filename belongs to a different
// artifact. It leaves bytes for operator diagnosis.
func (s *Store) ReconcileArtifacts(ctx context.Context, files ArtifactVerifier) error {
	if files == nil {
		return invalid("artifact_verifier")
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM artifacts WHERE state='staged' ORDER BY id")
	if err != nil {
		return unavailable()
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return unavailable()
		}
		ids = append(ids, id)
	}
	rowErr := rows.Err()
	closeErr := rows.Close()
	if rowErr != nil || closeErr != nil {
		return unavailable()
	}
	for _, id := range ids {
		a, err := s.GetArtifact(ctx, id)
		if err != nil {
			return err
		}
		if a.ManifestRef == archive.ManifestFilename(a.ID) &&
			files.Verify(a.RelativePath, a.CiphertextSize, a.CiphertextSHA256) == nil &&
			files.Verify(a.ManifestRef, a.ManifestSize, a.ManifestSHA256) == nil {
			continue
		}
		result, err := s.db.ExecContext(ctx, "UPDATE artifacts SET state='interrupted' WHERE id=? AND state='staged'", id)
		if err != nil {
			return unavailable()
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			return unavailable()
		}
	}
	return nil
}
