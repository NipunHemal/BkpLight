package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bkplight.local/bkplight/internal/archive"
	"bkplight.local/bkplight/internal/config"
	"bkplight.local/bkplight/internal/safeerr"
	"bkplight.local/bkplight/internal/state"
	"filippo.io/age"
	"go.yaml.in/yaml/v3"
)

type backupFaultFixture struct{ err error }

type acceptedReceipt struct{}

func (acceptedReceipt) Verify(string, int64, string) error { return nil }

func (f backupFaultFixture) Fault() error { return f.err }
func (f backupFaultFixture) Start(context.Context, string, string) (state.Run, error) {
	return state.Run{}, f.err
}
func (f backupFaultFixture) Cancel(context.Context, string, string) (state.Run, error) {
	return state.Run{}, nil
}

func TestHealthRejectsBackupPersistenceFault(t *testing.T) {
	b, _ := backendFixture(t)
	b.backup = backupFaultFixture{}
	if h := b.Health(context.Background()); !h.Ready || h.BackupEngine != "ready" {
		t.Fatalf("healthy backup runtime: %+v", h)
	}
	b.backup = backupFaultFixture{err: &safeerr.Error{Code: safeerr.Unavailable}}
	if h := b.Health(context.Background()); h.Ready || h.BackupEngine != "unavailable" {
		t.Fatalf("faulty backup runtime reported ready: %+v", h)
	}
}

func TestOpenBackupRuntimeQuarantinesOrphanBeforeReady(t *testing.T) {
	c := appConfig(t)
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	c.Encryption.Recipients = []string{identity.Recipient().String()}
	c.Service.StagingMaxBytes = 1 << 20
	c.Service.MaxHeavyOperations = 1
	if err := os.MkdirAll(c.Service.StagingDir, 0700); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	orphan := filepath.Join(c.Service.StagingDir, id+".age")
	if err := os.WriteFile(orphan, []byte("encrypted-orphan-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	partial := filepath.Join(c.Service.StagingDir, strings.Repeat("c", 32)+".partial")
	if err := os.WriteFile(partial, []byte("incomplete-encrypted-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(context.Background(), state.Options{Directory: c.Service.StateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	stager, worker, err := openBackupRuntime(context.Background(), c, store)
	if err != nil {
		t.Fatal(err)
	}
	defer stager.Close()
	if worker != nil {
		defer worker.Close(context.Background())
	}
	if _, err := os.Lstat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan still eligible: %v", err)
	}
	if _, err := os.Stat(filepath.Join(c.Service.StagingDir, id+".orphan")); err != nil {
		t.Fatalf("orphan not quarantined: %v", err)
	}
	if _, err := os.Lstat(partial); !os.IsNotExist(err) {
		t.Fatalf("interrupted partial remained: %v", err)
	}
	other, err := archive.OpenStager(archive.Options{Directory: c.Service.StagingDir, MaxBytes: c.Service.StagingMaxBytes})
	if err == nil {
		_ = other.Close()
		t.Fatal("staging ownership was released before daemon shutdown")
	}
	if safeerr.Public(err).Code != safeerr.Busy {
		t.Fatalf("unexpected staging ownership result: %v", err)
	}
}

func TestServeRecoversExistingStagingWithoutEnabledLocalJob(t *testing.T) {
	c := appConfig(t)
	c.Service.StagingMaxBytes = 1 << 20
	if err := os.MkdirAll(c.Service.StagingDir, 0700); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("b", 32)
	if err := os.WriteFile(filepath.Join(c.Service.StagingDir, id+".age"), []byte("orphan"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := yaml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(c.Service.StateDir), "backup-config.yaml")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	if err := Serve(ctx, path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(c.Service.StagingDir, id+".orphan")); err != nil {
		t.Fatalf("existing staging was not reconciled: %v", err)
	}
}

func TestOpenBackupRuntimeRefusesUnsafeStagingAndReleasesLock(t *testing.T) {
	c := appConfig(t)
	c.Service.StagingMaxBytes = 1 << 20
	if err := os.MkdirAll(c.Service.StagingDir, 0700); err != nil {
		t.Fatal(err)
	}
	unsafePath := filepath.Join(c.Service.StagingDir, strings.Repeat("d", 32)+".age")
	if err := os.Symlink("/etc/passwd", unsafePath); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(context.Background(), state.Options{Directory: c.Service.StateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if stager, worker, err := openBackupRuntime(context.Background(), c, store); err == nil {
		if worker != nil {
			_ = worker.Close(context.Background())
		}
		_ = stager.Close()
		t.Fatal("unsafe staging was accepted")
	}
	if err := os.Remove(unsafePath); err != nil {
		t.Fatal(err)
	}
	stager, worker, err := openBackupRuntime(context.Background(), c, store)
	if err != nil {
		t.Fatalf("failed startup retained staging lock: %v", err)
	}
	if worker != nil {
		_ = worker.Close(context.Background())
	}
	if err := stager.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenBackupRuntimeInvalidatesMissingStagedCiphertext(t *testing.T) {
	c := appConfig(t)
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	c.Encryption.Recipients = []string{identity.Recipient().String()}
	c.Service.StagingMaxBytes = 1 << 20
	c.Service.MaxHeavyOperations = 1
	c.Service.MinFreeBytes = 1
	c.Encryption.SigningKeyFile = filepath.Join(c.Service.SecretRoots[0], "signing")
	c.Sources["pg"] = config.Source{Type: "postgres", Host: "localhost", Port: 5432, Username: "backup", CredentialsFile: filepath.Join(c.Service.SecretRoots[0], "pg"), ToolPath: "/usr/bin/pg_dump", Databases: []string{"app"}}
	c.Jobs["local"] = config.Job{Source: "pg", DeliveryMode: "local_only", Schedule: config.Schedule{Daily: "02:30"}, Retention: config.Retention{KeepLast: 1}}
	ctx := context.Background()
	store, err := state.Open(ctx, state.Options{Directory: c.Service.StateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Activate(ctx, c); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.Jobs(ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs: %+v %v", jobs, err)
	}
	run, _, err := store.BeginRun(ctx, state.Begin{ID: strings.Repeat("e", 32), JobRevisionID: jobs[0].ID, RequestID: "missing-ciphertext", PayloadHash: strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	for _, next := range []string{"preflight", "dumping"} {
		run, err = store.Move(ctx, state.Transition{RunID: run.ID, From: run.State, To: next, Version: run.Version})
		if err != nil {
			t.Fatal(err)
		}
	}
	artifactID := strings.Repeat("f", 32)
	from := time.Now().UTC().Add(-time.Minute)
	to := from.Add(time.Second)
	intent := state.ArtifactIntent{ID: artifactID, RunID: run.ID, SourceID: "pg", DatabaseScope: "app", ScopeKind: "database", Engine: "postgres", ToolVersion: "pg_dump 16.16", Consistency: "postgres_per_database", KeyID: "fixture-key", CapturedFrom: from}
	if err := store.BeginArtifact(ctx, intent); err != nil {
		t.Fatal(err)
	}
	file := archive.ArtifactFile{RelativePath: artifactID + ".age", CiphertextSize: 42, CiphertextSHA256: strings.Repeat("a", 64)}
	manifest := archive.Manifest{Version: 1, ArtifactID: artifactID, RunID: run.ID, SourceID: "pg", DatabaseScope: "app", ScopeKind: "database", Engine: "postgres", ToolVersion: intent.ToolVersion, Consistency: intent.Consistency, KeyID: intent.KeyID, CapturedFrom: from, CapturedTo: to, Archive: file}
	stage := state.ArtifactStage{ID: artifactID, RelativePath: file.RelativePath, CiphertextSize: file.CiphertextSize, CiphertextSHA256: file.CiphertextSHA256, ManifestRef: archive.ManifestFilename(artifactID), ManifestSize: 42, ManifestSHA256: strings.Repeat("b", 64), CapturedTo: to, Manifest: manifest}
	if err := store.StageArtifact(ctx, stage, acceptedReceipt{}); err != nil {
		t.Fatal(err)
	}
	stager, worker, err := openBackupRuntime(ctx, c, store)
	if err != nil {
		t.Fatal(err)
	}
	defer stager.Close()
	defer worker.Close(ctx)
	got, err := store.GetArtifact(ctx, artifactID)
	if err != nil || got.State != "interrupted" {
		t.Fatalf("missing ciphertext remained eligible: %+v %v", got, err)
	}
}
