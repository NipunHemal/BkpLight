//go:build linux

package backup

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"bkplight.local/bkplight/internal/archive"
	"bkplight.local/bkplight/internal/config"
	"bkplight.local/bkplight/internal/process"
	"bkplight.local/bkplight/internal/safeerr"
	"bkplight.local/bkplight/internal/state"
	"filippo.io/age"
)

type serviceStore struct {
	mu        sync.Mutex
	job       state.JobRevision
	run       state.Run
	intents   map[string]state.ArtifactIntent
	staged    []state.ArtifactStage
	outcomes  map[string]string
	cancels   map[string]string
	finishErr error
	beginErr  error
	moveToErr string
}

func (f *serviceStore) Jobs(context.Context) ([]state.JobRevision, error) {
	return []state.JobRevision{f.job}, nil
}
func (f *serviceStore) BeginRun(_ context.Context, b state.Begin) (state.Run, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.run.ID != "" {
		if f.run.RequestID == b.RequestID && f.run.JobRevisionID == b.JobRevisionID {
			return f.run, true, nil
		}
		return state.Run{}, false, &safeerr.Error{Code: safeerr.Conflict}
	}
	f.run = state.Run{ID: b.ID, JobRevisionID: b.JobRevisionID, RequestID: b.RequestID, PayloadHash: b.PayloadHash, State: "queued", Version: 1}
	return f.run, false, nil
}
func (f *serviceStore) Move(_ context.Context, t state.Transition) (state.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.To == f.moveToErr {
		return state.Run{}, errors.New("injected move failure")
	}
	if f.run.State != t.From || f.run.Version != t.Version {
		return state.Run{}, &safeerr.Error{Code: safeerr.Conflict}
	}
	f.run.State = t.To
	f.run.Version++
	f.run.ErrorCode = t.ErrorCode
	return f.run, nil
}
func (f *serviceStore) GetRun(_ context.Context, id string) (state.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != f.run.ID {
		return state.Run{}, &safeerr.Error{Code: safeerr.NotFound}
	}
	return f.run, nil
}
func (f *serviceStore) LookupRunRequest(_ context.Context, requestID string) (state.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.run.RequestID == requestID {
		return f.run, nil
	}
	return state.Run{}, &safeerr.Error{Code: safeerr.NotFound}
}
func (f *serviceStore) Cancel(_ context.Context, id, requestID string) (state.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != f.run.ID {
		return state.Run{}, &safeerr.Error{Code: safeerr.NotFound}
	}
	if prior, ok := f.cancels[requestID]; ok {
		if prior != id {
			return state.Run{}, &safeerr.Error{Code: safeerr.Conflict}
		}
		return f.run, nil
	}
	if f.run.State == "staged" || f.run.State == "failed" {
		return state.Run{}, &safeerr.Error{Code: safeerr.Conflict}
	}
	f.cancels[requestID] = id
	f.run.State = "cancelled"
	f.run.Version++
	return f.run, nil
}
func (f *serviceStore) BeginArtifact(_ context.Context, a state.ArtifactIntent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.beginErr != nil {
		return f.beginErr
	}
	f.intents[a.ID] = a
	return nil
}
func (f *serviceStore) StageArtifact(_ context.Context, a state.ArtifactStage, v state.ArtifactVerifier) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := v.Verify(a.RelativePath, a.CiphertextSize, a.CiphertextSHA256); err != nil {
		return err
	}
	if f.run.State != "dumping" || a.Manifest.ToolVersion != f.intents[a.ID].ToolVersion {
		return errors.New("version mismatch")
	}
	f.staged = append(f.staged, a)
	return nil
}
func (f *serviceStore) FinishArtifact(_ context.Context, id, outcome string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.finishErr != nil {
		return f.finishErr
	}
	if _, ok := f.intents[id]; !ok {
		return &safeerr.Error{Code: safeerr.NotFound}
	}
	f.outcomes[id] = outcome
	return nil
}

type serviceRunner struct {
	fail          string
	entered       chan struct{}
	block         bool
	blockDump     bool
	changeVersion bool
	failVersion   bool
	once          sync.Once
	mu            sync.Mutex
	versionCalls  int
}

func (f *serviceRunner) Run(ctx context.Context, spec process.Spec) (process.Result, error) {
	if len(spec.Args) == 1 && spec.Args[0] == "--version" {
		if f.failVersion {
			return process.Result{ExitCode: 1}, errors.New("version unavailable")
		}
		f.mu.Lock()
		f.versionCalls++
		calls := f.versionCalls
		f.mu.Unlock()
		if f.entered != nil {
			f.once.Do(func() { close(f.entered) })
		}
		if f.block {
			<-ctx.Done()
			return process.Result{Cancelled: true}, ctx.Err()
		}
		version := "pg_dump (PostgreSQL) 16.16\n"
		if f.changeVersion && calls > 1 {
			version = "pg_dump (PostgreSQL) 15.0\n"
		}
		_, err := io.WriteString(spec.Stdout, version)
		return process.Result{}, err
	}
	if f.blockDump {
		if f.entered != nil {
			f.once.Do(func() { close(f.entered) })
		}
		<-ctx.Done()
		return process.Result{Cancelled: true}, ctx.Err()
	}
	for _, arg := range spec.Args {
		if strings.HasSuffix(arg, "="+f.fail) && f.fail != "" {
			return process.Result{ExitCode: 1}, errors.New("fixture failure")
		}
	}
	_, err := io.WriteString(spec.Stdout, "PGDMPfixture")
	return process.Result{}, err
}

func setupService(t *testing.T, databases []string, runner *serviceRunner) (*Service, *serviceStore) {
	t.Helper()
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	stager, err := archive.OpenStager(archive.Options{Directory: filepath.Join(root, "staging"), MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stager.Close() })
	job := config.Job{Source: "pg", DeliveryMode: "local_only"}
	snapshot, _ := json.Marshal(job)
	f := &serviceStore{job: state.JobRevision{ID: strings.Repeat("a", 64), JobID: "daily", SourceID: "pg", Snapshot: snapshot}, intents: map[string]state.ArtifactIntent{}, outcomes: map[string]string{}, cancels: map[string]string{}}
	cfg := config.Config{Service: config.Service{StateDir: root, MaxHeavyOperations: 1}, Sources: map[string]config.Source{"pg": {Type: "postgres", ToolPath: "/usr/bin/true", Host: "localhost", Port: 5432, Username: "backup", CredentialsFile: "/private/pass", Databases: databases}}, Encryption: config.Encryption{Recipients: []string{identity.Recipient().String()}}}
	s, err := NewService(cfg, f, stager, runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	return s, f
}

func awaitRun(t *testing.T, f *serviceStore, id string) state.Run {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		r, _ := f.GetRun(context.Background(), id)
		if r.State == "staged" || r.State == "failed" || r.State == "cancelled" {
			return r
		}
		select {
		case <-deadline:
			t.Fatal("worker did not finish")
		default:
			time.Sleep(time.Millisecond)
		}
	}
}

func TestServiceStagesEachDatabaseAndReplays(t *testing.T) {
	s, f := setupService(t, []string{"one", "two"}, &serviceRunner{})
	r, err := s.Start(context.Background(), "daily", "request-one")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.Start(context.Background(), "daily", "request-one")
	if err != nil || replay.ID != r.ID {
		t.Fatalf("replay: %+v %v", replay, err)
	}
	end := awaitRun(t, f, r.ID)
	if end.State != "staged" {
		t.Fatalf("run: %+v", end)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.intents) != 2 || len(f.staged) != 2 {
		t.Fatalf("intents=%d staged=%d", len(f.intents), len(f.staged))
	}
	for _, a := range f.staged {
		if a.Manifest.ArtifactID != a.ID || a.Manifest.Archive.RelativePath != a.RelativePath || a.Manifest.RunID != r.ID {
			t.Fatalf("bad manifest: %+v", a.Manifest)
		}
	}
}

func TestServiceRetainsSuccessfulSibling(t *testing.T) {
	s, f := setupService(t, []string{"one", "two"}, &serviceRunner{fail: "two"})
	r, err := s.Start(context.Background(), "daily", "request-two")
	if err != nil {
		t.Fatal(err)
	}
	end := awaitRun(t, f, r.ID)
	if end.State != "failed" || end.ErrorCode != string(safeerr.Unavailable) {
		t.Fatalf("run: %+v", end)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.staged) != 1 || f.staged[0].Manifest.DatabaseScope != "one" || len(f.outcomes) != 1 {
		t.Fatalf("staged: %+v", f.staged)
	}
}

func TestServiceCancelReapsAndReplays(t *testing.T) {
	runner := &serviceRunner{entered: make(chan struct{}), block: true}
	s, f := setupService(t, []string{"one"}, runner)
	r, err := s.Start(context.Background(), "daily", "request-three")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("preflight not entered")
	}
	cancelled, err := s.Cancel(context.Background(), r.ID, "cancel-one")
	if err != nil || cancelled.State != "cancelled" {
		t.Fatalf("cancel: %+v %v", cancelled, err)
	}
	replay, err := s.Cancel(context.Background(), r.ID, "cancel-one")
	if err != nil || replay.State != "cancelled" {
		t.Fatalf("replay cancel: %+v %v", replay, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.intents) != 1 || len(f.outcomes) != 1 {
		t.Fatalf("cancelled preflight outcome missing: intents=%d outcomes=%d", len(f.intents), len(f.outcomes))
	}
	for id := range f.intents {
		if f.outcomes[id] != "interrupted" {
			t.Fatalf("cancelled intent outcome=%s", f.outcomes[id])
		}
	}
}

func TestServiceCloseCancelsAndDrainsWorker(t *testing.T) {
	runner := &serviceRunner{entered: make(chan struct{}), block: true}
	s, f := setupService(t, []string{"one"}, runner)
	r, err := s.Start(context.Background(), "daily", "request-close")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("preflight not entered")
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	end, err := f.GetRun(context.Background(), r.ID)
	if err != nil || end.State != "cancelled" {
		t.Fatalf("close outcome: %+v %v", end, err)
	}
	if _, err := s.Start(context.Background(), "daily", "after-close"); safeerr.Public(err).Code != safeerr.Unavailable {
		t.Fatalf("closed service accepted start: %v", err)
	}
}

func TestTrustedToolRequiresStablePrivatePath(t *testing.T) {
	if err := trustedTool("/usr/bin/true"); err != nil {
		t.Fatalf("trusted system tool: %v", err)
	}
	if safeerr.Public(trustedTool("/bin/true")).Code != safeerr.Denied {
		t.Fatal("symlink ancestor accepted")
	}
	if safeerr.Public(trustedTool(filepath.Join(t.TempDir(), "tool"))).Code != safeerr.Denied {
		t.Fatal("missing tool accepted")
	}
}

func TestServiceRejectsUnknownAndRemoteJobs(t *testing.T) {
	s, f := setupService(t, []string{"one"}, &serviceRunner{})
	if _, err := s.Start(context.Background(), "missing", "unknown-job"); safeerr.Public(err).Code != safeerr.NotFound {
		t.Fatalf("unknown job: %v", err)
	}
	job := config.Job{Source: "pg", DeliveryMode: "remote"}
	f.job.Snapshot, _ = json.Marshal(job)
	if _, err := s.Start(context.Background(), "daily", "remote-job"); safeerr.Public(err).Code != safeerr.NotImplemented {
		t.Fatalf("remote job: %v", err)
	}
	no := false
	job.Enabled = &no
	f.job.Snapshot, _ = json.Marshal(job)
	if _, err := s.Start(context.Background(), "daily", "disabled-job"); safeerr.Public(err).Code != safeerr.NotFound {
		t.Fatalf("disabled job: %v", err)
	}
}

func TestServiceVersionChangeDoesNotStage(t *testing.T) {
	s, f := setupService(t, []string{"one"}, &serviceRunner{changeVersion: true})
	r, err := s.Start(context.Background(), "daily", "version-change")
	if err != nil {
		t.Fatal(err)
	}
	end := awaitRun(t, f, r.ID)
	if end.State != "failed" {
		t.Fatalf("run: %+v", end)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.intents) != 1 || len(f.staged) != 0 || len(f.outcomes) != 1 {
		t.Fatalf("intents=%d staged=%d", len(f.intents), len(f.staged))
	}
}

func TestServicePreflightFailureRecordsDatabaseOutcome(t *testing.T) {
	s, f := setupService(t, []string{"one"}, &serviceRunner{failVersion: true})
	r, err := s.Start(context.Background(), "daily", "preflight-fail")
	if err != nil {
		t.Fatal(err)
	}
	end := awaitRun(t, f, r.ID)
	if end.State != "failed" {
		t.Fatalf("run: %+v", end)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.intents) != 1 || len(f.outcomes) != 1 {
		t.Fatalf("missing failed database record: intents=%d outcomes=%d", len(f.intents), len(f.outcomes))
	}
	for id, intent := range f.intents {
		if intent.ToolVersion != "unknown" || f.outcomes[id] != "failed" {
			t.Fatalf("failed intent: %+v outcome=%s", intent, f.outcomes[id])
		}
	}
}

func TestServiceCancelDuringDump(t *testing.T) {
	runner := &serviceRunner{entered: make(chan struct{}), blockDump: true}
	s, f := setupService(t, []string{"one"}, runner)
	r, err := s.Start(context.Background(), "daily", "cancel-dump")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("dump not entered")
	}
	end, err := s.Cancel(context.Background(), r.ID, "cancel-dump-command")
	if err != nil || end.State != "cancelled" {
		t.Fatalf("cancel: %+v %v", end, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.staged) != 0 {
		t.Fatal("cancelled dump staged")
	}
}

func TestServiceRealStoreStagesAndDurablyCancels(t *testing.T) {
	ctx := context.Background()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	toolDir, err := os.MkdirTemp(home, ".bkplight-tool-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(toolDir) })
	toolPath := filepath.Join(toolDir, "pg_dump")
	if err := os.WriteFile(toolPath, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Version: 1, Service: config.Service{Timezone: "UTC", StateDir: filepath.Join(root, "state"), StagingDir: filepath.Join(root, "staging"), SocketPath: filepath.Join(root, "run", "control.sock"), SecretRoots: []string{"/run/secrets"}, StagingMaxBytes: 1 << 20, MinFreeBytes: 1, MaxHeavyOperations: 1}, Sources: map[string]config.Source{"pg": {Type: "postgres", Host: "localhost", Port: 5432, Username: "backup", CredentialsFile: "/run/secrets/pg", ToolPath: toolPath, Databases: []string{"one"}}}, Jobs: map[string]config.Job{"daily": {Source: "pg", DeliveryMode: "local_only", Schedule: config.Schedule{Daily: "02:30"}, Retention: config.Retention{KeepLast: 1}}}, Encryption: config.Encryption{Recipients: []string{identity.Recipient().String()}, SigningKeyFile: "/run/secrets/signing"}, Logging: config.Logging{Directory: filepath.Join(root, "log")}}
	store, err := state.Open(ctx, state.Options{Directory: cfg.Service.StateDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Activate(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	stager, err := archive.OpenStager(archive.Options{Directory: cfg.Service.StagingDir, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stager.Close() })
	runner := &serviceRunner{}
	s, err := NewService(cfg, store, stager, runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	r, err := s.Start(ctx, "daily", "real-store-stage")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for {
		current, e := store.GetRun(ctx, r.ID)
		if e != nil {
			t.Fatal(e)
		}
		if current.State == "staged" {
			break
		}
		if current.State == "failed" {
			t.Fatalf("failed: %+v", current)
		}
		select {
		case <-deadline:
			t.Fatal("stage timeout")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	drainDeadline := time.After(5 * time.Second)
	for {
		s.mu.Lock()
		active := len(s.active)
		s.mu.Unlock()
		if active == 0 {
			break
		}
		select {
		case <-drainDeadline:
			t.Fatal("finished worker retained")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	artifacts, err := store.ListArtifactsByRun(ctx, r.ID)
	if err != nil || len(artifacts) != 1 || artifacts[0].State != "staged" {
		t.Fatalf("artifacts: %+v %v", artifacts, err)
	}
	replay, err := s.Start(ctx, "daily", "real-store-stage")
	if err != nil || replay.ID != r.ID {
		t.Fatalf("replay: %+v %v", replay, err)
	}
	runner.mu.Lock()
	runner.blockDump = true
	runner.entered = make(chan struct{})
	runner.once = sync.Once{}
	runner.mu.Unlock()
	second, err := s.Start(ctx, "daily", "real-store-cancel")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("dump not entered")
	}
	if _, err := s.Start(ctx, "daily", "capacity-request"); safeerr.Public(err).Code != safeerr.Busy {
		t.Fatalf("contention: %v", err)
	}
	if _, err := store.LookupRunRequest(ctx, "capacity-request"); safeerr.Public(err).Code != safeerr.NotFound {
		t.Fatalf("rejected capacity request was persisted: %v", err)
	}
	cancelled, err := s.Cancel(ctx, second.ID, "real-cancel-command")
	if err != nil || cancelled.State != "cancelled" {
		t.Fatalf("cancel: %+v %v", cancelled, err)
	}
	cancelReplay, err := s.Cancel(ctx, second.ID, "real-cancel-command")
	if err != nil || cancelReplay.State != "cancelled" {
		t.Fatalf("cancel replay: %+v %v", cancelReplay, err)
	}
	if _, err := s.Cancel(ctx, second.ID, "other-cancel-command"); safeerr.Public(err).Code != safeerr.Conflict {
		t.Fatalf("new cancel command accepted: %v", err)
	}
}

func TestServiceFinishArtifactFailureIsObservable(t *testing.T) {
	s, f := setupService(t, []string{"one"}, &serviceRunner{failVersion: true})
	f.finishErr = errors.New("injected finish failure")
	r, err := s.Start(context.Background(), "daily", "finish-failure")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for {
		s.mu.Lock()
		active := len(s.active)
		s.mu.Unlock()
		if active == 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("worker did not exit")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	got, err := f.GetRun(context.Background(), r.ID)
	if err != nil || got.State != "dumping" {
		t.Fatalf("unresolved artifact persistence was terminalized: %+v %v", got, err)
	}
	if safeerr.Public(s.Fault()).Code != safeerr.Unavailable {
		t.Fatal("artifact persistence fault not visible to readiness")
	}
	if err := s.Close(context.Background()); err == nil {
		t.Fatal("failed artifact outcome was hidden from service shutdown")
	}
}

func TestServiceBeginArtifactFailureLeavesRunForRecovery(t *testing.T) {
	s, f := setupService(t, []string{"one"}, &serviceRunner{})
	f.beginErr = errors.New("injected begin failure")
	r, err := s.Start(context.Background(), "daily", "begin-failure")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for {
		s.mu.Lock()
		active := len(s.active)
		s.mu.Unlock()
		if active == 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("worker did not exit")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	got, err := f.GetRun(context.Background(), r.ID)
	if err != nil || got.State != "dumping" {
		t.Fatalf("missing intent terminalized: %+v %v", got, err)
	}
	if safeerr.Public(s.Fault()).Code != safeerr.Unavailable {
		t.Fatal("begin artifact persistence fault hidden")
	}
	if err := s.Close(context.Background()); err == nil {
		t.Fatal("begin artifact persistence fault hidden from shutdown")
	}
}

func TestServiceTerminalMoveFailureIsObservable(t *testing.T) {
	s, f := setupService(t, []string{"one"}, &serviceRunner{})
	f.moveToErr = "staged"
	r, err := s.Start(context.Background(), "daily", "terminal-failure")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for {
		s.mu.Lock()
		active := len(s.active)
		s.mu.Unlock()
		if active == 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("worker did not exit")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	got, err := f.GetRun(context.Background(), r.ID)
	if err != nil || got.State != "dumping" {
		t.Fatalf("failed move mutated run: %+v %v", got, err)
	}
	if safeerr.Public(s.Fault()).Code != safeerr.Unavailable {
		t.Fatal("transition persistence fault not visible to readiness")
	}
	if err := s.Close(context.Background()); err == nil {
		t.Fatal("terminal move failure was hidden from service shutdown")
	}
}

func TestPreflightRejectsUntrustedTool(t *testing.T) {
	_, err := PreflightPostgresVersion(context.Background(), nil, "/tmp/not-a-tool", "/tmp")
	if safeerr.Public(err).Code != safeerr.Denied {
		t.Fatalf("unexpected code: %v", err)
	}
}
