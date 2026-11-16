package state

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bkplight.local/bkplight/internal/archive"
	"bkplight.local/bkplight/internal/safeerr"
	"filippo.io/age"
)

func fixtureArtifact(runID, id, scopeKind, scope string) ArtifactIntent {
	return ArtifactIntent{
		ID: id, RunID: runID, SourceID: "pg", ScopeKind: scopeKind,
		DatabaseScope: scope, Engine: "postgres", ToolVersion: "pg_dump 17.1",
		Consistency: "postgres_per_database", KeyID: "fixture-key",
		CapturedFrom: time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC),
	}
}

func TestArtifactIntentAndStageRequireManifest(t *testing.T) {
	testArtifactStage(t, "")
}

func TestStageArtifactRejectsWrongManifest(t *testing.T) {
	for _, receipt := range []string{"archive", "other manifest"} {
		t.Run(receipt, func(t *testing.T) { testArtifactStage(t, receipt) })
	}
}

func TestReconcileArtifactsRejectsWrongManifest(t *testing.T) {
	testArtifactStage(t, "stored wrong manifest")
}

func testArtifactStage(t *testing.T, wrongReceipt string) {
	t.Helper()
	s, job := newFixture(t)
	run := beginFixture(t, s, job, 101)
	intent := fixtureArtifact(run.ID, strings.Repeat("a", 32), "database", "app")
	if err := s.BeginArtifact(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	stagingDir := filepath.Join(t.TempDir(), "staging")
	stager, err := archive.OpenStager(archive.Options{Directory: stagingDir, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer stager.Close()
	archiveSession, err := stager.Begin(context.Background(), intent.ID, []string{identity.Recipient().String()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archiveSession.Write([]byte("fixture dump")); err != nil {
		t.Fatal(err)
	}
	archiveFile, err := archiveSession.Finalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageArtifact(context.Background(), ArtifactStage{ID: intent.ID, RelativePath: archiveFile.RelativePath, CiphertextSize: archiveFile.CiphertextSize, CiphertextSHA256: archiveFile.CiphertextSHA256}, stager); err == nil {
		t.Fatal("staged artifact accepted without completed manifest")
	}
	manifestFile, err := archive.WriteManifest(context.Background(), stager, []string{identity.Recipient().String()}, archive.Manifest{
		Version: 1, ArtifactID: intent.ID, RunID: intent.RunID, SourceID: intent.SourceID,
		DatabaseScope: intent.DatabaseScope, ScopeKind: intent.ScopeKind, Engine: intent.Engine,
		ToolVersion: intent.ToolVersion, Consistency: intent.Consistency, KeyID: intent.KeyID,
		CapturedFrom: intent.CapturedFrom, CapturedTo: intent.CapturedFrom.Add(time.Second), Archive: archiveFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	stage := ArtifactStage{
		ID: intent.ID, RelativePath: archiveFile.RelativePath, CiphertextSize: archiveFile.CiphertextSize,
		CiphertextSHA256: archiveFile.CiphertextSHA256, ManifestRef: manifestFile.RelativePath,
		ManifestSize: manifestFile.CiphertextSize, ManifestSHA256: manifestFile.CiphertextSHA256,
		CapturedTo: intent.CapturedFrom.Add(time.Second),
		Manifest:   archive.Manifest{Version: 1, ArtifactID: intent.ID, RunID: intent.RunID, SourceID: intent.SourceID, DatabaseScope: intent.DatabaseScope, ScopeKind: intent.ScopeKind, Engine: intent.Engine, ToolVersion: intent.ToolVersion, Consistency: intent.Consistency, KeyID: intent.KeyID, CapturedFrom: intent.CapturedFrom, CapturedTo: intent.CapturedFrom.Add(time.Second), Archive: archiveFile},
	}
	if wrongReceipt == "archive" || wrongReceipt == "other manifest" {
		wrong := archiveFile
		if wrongReceipt == "other manifest" {
			otherID := strings.Repeat("b", 32)
			session, err := stager.Begin(context.Background(), otherID, []string{identity.Recipient().String()}, 0)
			if err != nil {
				t.Fatal(err)
			}
			otherArchive, err := session.Finalize()
			if err != nil {
				t.Fatal(err)
			}
			wrong, err = archive.WriteManifest(context.Background(), stager, []string{identity.Recipient().String()}, archive.Manifest{
				Version: 1, ArtifactID: otherID, RunID: intent.RunID, SourceID: intent.SourceID,
				DatabaseScope: "other", ScopeKind: intent.ScopeKind, Engine: intent.Engine,
				ToolVersion: intent.ToolVersion, Consistency: intent.Consistency, KeyID: intent.KeyID,
				CapturedFrom: intent.CapturedFrom, CapturedTo: stage.CapturedTo, Archive: otherArchive,
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		stage.ManifestRef = wrong.RelativePath
		stage.ManifestSize = wrong.CiphertextSize
		stage.ManifestSHA256 = wrong.CiphertextSHA256
		err := s.StageArtifact(context.Background(), stage, stager)
		if err == nil || safeerr.Public(err).Code != safeerr.Invalid {
			t.Fatalf("wrong manifest receipt must be invalid, got %v", err)
		}
		got, err := s.GetArtifact(context.Background(), intent.ID)
		if err != nil || got.State != "writing" {
			t.Fatalf("rejected receipt changed artifact state: %s %v", got.State, err)
		}
		return
	}
	if err := s.StageArtifact(context.Background(), stage, stager); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetArtifact(context.Background(), intent.ID)
	if err != nil || got.State != "staged" || got.Consistency != "postgres_per_database" || got.ManifestRef != manifestFile.RelativePath {
		t.Fatalf("staged artifact mismatch: %+v %v", got, err)
	}
	known, err := s.KnownArtifactFiles(context.Background())
	if err != nil || !known[intent.ID] || !known[strings.TrimSuffix(manifestFile.RelativePath, ".age")] {
		t.Fatalf("staged artifact not known: %+v %v", known, err)
	}
	if err := s.StageArtifact(context.Background(), stage, stager); err == nil {
		t.Fatal("duplicate stage accepted")
	}
	if wrongReceipt == "stored wrong manifest" {
		if _, err := s.db.Exec("UPDATE artifacts SET manifest_ref=?, manifest_size=?, manifest_sha256=? WHERE id=?", archiveFile.RelativePath, archiveFile.CiphertextSize, archiveFile.CiphertextSHA256, intent.ID); err != nil {
			t.Fatal(err)
		}
	} else if err := os.WriteFile(filepath.Join(stagingDir, archiveFile.RelativePath), []byte("tampered"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileArtifacts(context.Background(), stager); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetArtifact(context.Background(), intent.ID)
	if err != nil || got.State != "interrupted" {
		t.Fatalf("invalid staged artifact still eligible: %+v %v", got, err)
	}
}

func TestArtifactStageRefusesManifestMetadataMismatch(t *testing.T) {
	s, job := newFixture(t)
	run := beginFixture(t, s, job, 212)
	intent := fixtureArtifact(run.ID, strings.Repeat("e", 32), "database", "app")
	if err := s.BeginArtifact(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	// The intent is durable before producer completion; no receipt exists yet.
	got, err := s.GetArtifact(context.Background(), intent.ID)
	if err != nil || got.State != "writing" || got.ToolVersion != intent.ToolVersion {
		t.Fatalf("intent: %+v %v", got, err)
	}
	stage := ArtifactStage{ID: intent.ID, RelativePath: intent.ID + ".age", CiphertextSize: 1, CiphertextSHA256: strings.Repeat("a", 64), ManifestRef: archive.ManifestFilename(intent.ID), ManifestSize: 1, ManifestSHA256: strings.Repeat("b", 64), CapturedTo: intent.CapturedFrom.Add(time.Second), Manifest: archive.Manifest{Version: 1, ArtifactID: intent.ID, RunID: intent.RunID, SourceID: intent.SourceID, DatabaseScope: intent.DatabaseScope, ScopeKind: intent.ScopeKind, Engine: intent.Engine, ToolVersion: "mismatched", Consistency: intent.Consistency, KeyID: intent.KeyID, CapturedFrom: intent.CapturedFrom, CapturedTo: intent.CapturedFrom.Add(time.Second), Archive: archive.ArtifactFile{RelativePath: intent.ID + ".age", CiphertextSize: 1, CiphertextSHA256: strings.Repeat("a", 64)}}}
	requireCode(t, s.StageArtifact(context.Background(), stage, receiptVerifier{}), safeerr.Invalid)
	got, err = s.GetArtifact(context.Background(), intent.ID)
	if err != nil || got.State != "writing" {
		t.Fatalf("mismatch staged: %+v %v", got, err)
	}
}

type receiptVerifier struct{}

func (receiptVerifier) Verify(string, int64, string) error { return nil }

func TestArtifactsByRunAreBoundedOrderedAndIsolated(t *testing.T) {
	s, job := newFixture(t)
	a := beginFixture(t, s, job, 213)
	b := beginFixture(t, s, job, 214)
	for i := 3; i >= 1; i-- {
		intent := fixtureArtifact(a.ID, strings.Repeat(string(rune('a'+i)), 32), "database", string(rune('a'+i)))
		if err := s.BeginArtifact(context.Background(), intent); err != nil {
			t.Fatal(err)
		}
	}
	other := fixtureArtifact(b.ID, strings.Repeat("f", 32), "database", "other")
	if err := s.BeginArtifact(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	items, err := s.ListArtifactsByRun(context.Background(), a.ID)
	if err != nil || len(items) != 3 || items[0].ID >= items[1].ID || items[1].ID >= items[2].ID {
		t.Fatalf("list: %+v %v", items, err)
	}
	if items[0].RunID != a.ID || items[2].RunID != a.ID {
		t.Fatal("cross-run artifact")
	}
	_, err = s.ListArtifactsByRun(context.Background(), "bad")
	requireCode(t, err, safeerr.Invalid)
	known, err := s.KnownArtifactFiles(context.Background())
	if err != nil || len(known) != 0 {
		t.Fatalf("known: %+v %v", known, err)
	}
}

func TestArtifactsByRunRejectsTruncatedHistory(t *testing.T) {
	s, job := newFixture(t)
	run := beginFixture(t, s, job, 215)
	for i := 0; i < 201; i++ {
		intent := fixtureArtifact(run.ID, fmt.Sprintf("%032x", i+1), "database", fmt.Sprintf("db-%d", i))
		if err := s.BeginArtifact(context.Background(), intent); err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.ListArtifactsByRun(context.Background(), run.ID)
	requireCode(t, err, safeerr.Unavailable)
}

func TestWritingIntentFinalFileIsQuarantined(t *testing.T) {
	s, job := newFixture(t)
	run := beginFixture(t, s, job, 216)
	intent := fixtureArtifact(run.ID, strings.Repeat("9", 32), "database", "app")
	if err := s.BeginArtifact(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "staging")
	stager, err := archive.OpenStager(archive.Options{Directory: dir, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer stager.Close()
	session, err := stager.Begin(context.Background(), intent.ID, []string{identity.Recipient().String()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.Write([]byte("durable but uncataloged")); err != nil {
		t.Fatal(err)
	}
	file, err := session.Finalize()
	if err != nil {
		t.Fatal(err)
	}
	known, err := s.KnownArtifactFiles(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := stager.QuarantineUncataloged(known); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, file.RelativePath)); !os.IsNotExist(err) {
		t.Fatalf("uncataloged final file remained canonical: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, intent.ID+".orphan")); err != nil {
		t.Fatalf("lost recovery evidence: %v", err)
	}
}

func TestArtifactScopeIsUniquePerRun(t *testing.T) {
	s, job := newFixture(t)
	run := beginFixture(t, s, job, 102)
	first := fixtureArtifact(run.ID, strings.Repeat("a", 32), "database", "app")
	if err := s.BeginArtifact(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	duplicate := fixtureArtifact(run.ID, strings.Repeat("b", 32), "database", "app")
	if err := s.BeginArtifact(context.Background(), duplicate); err == nil {
		t.Fatal("duplicate database scope accepted")
	}
	globals := fixtureArtifact(run.ID, strings.Repeat("c", 32), "globals", "app")
	if err := s.BeginArtifact(context.Background(), globals); err != nil {
		t.Fatal(err)
	}
}

func TestArtifactWritingInterruptedOnRecovery(t *testing.T) {
	s, job := newFixture(t)
	run := beginFixture(t, s, job, 103)
	intent := fixtureArtifact(run.ID, strings.Repeat("d", 32), "database", "app")
	if err := s.BeginArtifact(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	if err := s.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetArtifact(context.Background(), intent.ID)
	if err != nil || got.State != "interrupted" {
		t.Fatalf("writing artifact survived recovery: %+v %v", got, err)
	}
}

func TestArtifactIntentDatabaseFailureIsNotAConflict(t *testing.T) {
	s, job := newFixture(t)
	run := beginFixture(t, s, job, 104)
	if _, err := s.db.Exec(`CREATE TRIGGER deny_artifact BEFORE INSERT ON artifacts BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`); err != nil {
		t.Fatal(err)
	}
	intent := fixtureArtifact(run.ID, strings.Repeat("f", 32), "database", "app")
	if err := s.BeginArtifact(context.Background(), intent); err == nil || safeerr.Public(err).Code != safeerr.Unavailable {
		t.Fatalf("database failure must be unavailable, got %v", err)
	}
	countRows(t, s, "artifacts", 0)
}
