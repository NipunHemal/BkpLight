//go:build linux

package backup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"bkplight.local/bkplight/internal/archive"
	"bkplight.local/bkplight/internal/config"
	"bkplight.local/bkplight/internal/process"
	"bkplight.local/bkplight/internal/safeerr"
	"bkplight.local/bkplight/internal/state"
)

// Store is the durable contract required by the local backup worker.
type Store interface {
	Jobs(context.Context) ([]state.JobRevision, error)
	BeginRun(context.Context, state.Begin) (state.Run, bool, error)
	Move(context.Context, state.Transition) (state.Run, error)
	GetRun(context.Context, string) (state.Run, error)
	LookupRunRequest(context.Context, string) (state.Run, error)
	Cancel(context.Context, string, string) (state.Run, error)
	BeginArtifact(context.Context, state.ArtifactIntent) error
	FinishArtifact(context.Context, string, string) error
	StageArtifact(context.Context, state.ArtifactStage, state.ArtifactVerifier) error
}

type Runner interface {
	Run(context.Context, process.Spec) (process.Result, error)
}

type worker struct {
	cancel context.CancelFunc
	done   chan struct{}
	source string
	stage  sync.Mutex // serializes durable cancellation with staging commit
}

// Service supervises at most MaxHeavyOperations local backup workers.
type Service struct {
	cfg     config.Config
	store   Store
	stager  *archive.Stager
	runner  Runner
	mu      sync.Mutex
	active  map[string]*worker
	sources map[string]bool
	closed  bool
	fault   error
}

func serviceError(code safeerr.Code, field string) error {
	return &safeerr.Error{Code: code, Field: field}
}

// Fault reports a persistence failure that requires service recovery.
func (s *Service) Fault() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fault
}

func (s *Service) recordFault() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault == nil {
		s.fault = serviceError(safeerr.Unavailable, "backup.persistence")
	}
}

func NewService(cfg config.Config, store Store, stager *archive.Stager, runner Runner) (*Service, error) {
	if store == nil || stager == nil || runner == nil || cfg.Service.MaxHeavyOperations < 1 || cfg.Service.MaxHeavyOperations > 64 || !isCanonicalPath(cfg.Service.StateDir) || len(cfg.Encryption.Recipients) == 0 {
		return nil, serviceError(safeerr.Invalid, "backup.dependencies")
	}
	return &Service{cfg: cfg, store: store, stager: stager, runner: runner, active: make(map[string]*worker), sources: make(map[string]bool)}, nil
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", serviceError(safeerr.Unavailable, "backup.id")
	}
	return hex.EncodeToString(b[:]), nil
}

func sourceKey(src config.Source) string {
	return src.Type + "\x00" + net.JoinHostPort(strings.TrimSuffix(strings.ToLower(src.Host), "."), strconv.Itoa(src.Port))
}

func (s *Service) selected(ctx context.Context, jobID string) (state.JobRevision, config.Job, config.Source, error) {
	jobs, err := s.store.Jobs(ctx)
	if err != nil {
		return state.JobRevision{}, config.Job{}, config.Source{}, err
	}
	for _, j := range jobs {
		if j.JobID != jobID {
			continue
		}
		var job config.Job
		if json.Unmarshal(j.Snapshot, &job) != nil {
			return state.JobRevision{}, config.Job{}, config.Source{}, serviceError(safeerr.Unavailable, "backup.job")
		}
		if job.Enabled != nil && !*job.Enabled {
			break
		}
		if job.DeliveryMode != "local_only" {
			return state.JobRevision{}, config.Job{}, config.Source{}, serviceError(safeerr.NotImplemented, "backup.delivery_mode")
		}
		src, ok := s.cfg.Sources[j.SourceID]
		if !ok || len(src.Databases) == 0 || len(src.Databases) > 200 {
			return state.JobRevision{}, config.Job{}, config.Source{}, serviceError(safeerr.Invalid, "backup.source")
		}
		if src.Globals {
			return state.JobRevision{}, config.Job{}, config.Source{}, serviceError(safeerr.NotImplemented, "backup.globals")
		}
		if src.TLS.Enabled {
			return state.JobRevision{}, config.Job{}, config.Source{}, serviceError(safeerr.NotImplemented, "backup.tls")
		}
		if src.Type != "postgres" && src.Type != "mongodb" {
			return state.JobRevision{}, config.Job{}, config.Source{}, serviceError(safeerr.NotImplemented, "backup.engine")
		}
		if err := trustedTool(src.ToolPath); err != nil {
			return state.JobRevision{}, config.Job{}, config.Source{}, err
		}
		return j, job, src, nil
	}
	return state.JobRevision{}, config.Job{}, config.Source{}, serviceError(safeerr.NotFound, "backup.job")
}

// Start durably records a queued request before returning; replay never starts another worker.
func (s *Service) Start(ctx context.Context, jobID, requestID string) (state.Run, error) {
	if ctx == nil {
		return state.Run{}, serviceError(safeerr.Invalid, "backup.context")
	}
	s.mu.Lock()
	closed := s.closed || s.fault != nil
	s.mu.Unlock()
	if closed {
		return state.Run{}, serviceError(safeerr.Unavailable, "backup.closed")
	}
	hash := sha256.Sum256([]byte("backup-start-v1\x00" + jobID))
	expectedHash := hex.EncodeToString(hash[:])
	previous, lookupErr := s.store.LookupRunRequest(ctx, requestID)
	if lookupErr == nil {
		if previous.PayloadHash != expectedHash {
			return state.Run{}, serviceError(safeerr.Conflict, "backup.request_id")
		}
		return previous, nil
	}
	if safeerr.Public(lookupErr).Code != safeerr.NotFound {
		return state.Run{}, lookupErr
	}
	j, _, src, err := s.selected(ctx, jobID)
	if err != nil {
		return state.Run{}, err
	}
	id, err := newID()
	if err != nil {
		return state.Run{}, err
	}
	s.mu.Lock()
	key := sourceKey(src)
	// Recheck after acquiring the admission lock so a concurrent identical
	// request can replay even while its worker owns the slot.
	previous, lookupErr = s.store.LookupRunRequest(ctx, requestID)
	if lookupErr == nil {
		s.mu.Unlock()
		if previous.PayloadHash != expectedHash {
			return state.Run{}, serviceError(safeerr.Conflict, "backup.request_id")
		}
		return previous, nil
	}
	if safeerr.Public(lookupErr).Code != safeerr.NotFound {
		s.mu.Unlock()
		return state.Run{}, lookupErr
	}
	if s.closed || s.fault != nil || s.sources[key] || len(s.active) >= s.cfg.Service.MaxHeavyOperations {
		s.mu.Unlock()
		return state.Run{}, serviceError(safeerr.Busy, "backup.capacity")
	}
	r, replayed, err := s.store.BeginRun(ctx, state.Begin{ID: id, JobRevisionID: j.ID, RequestID: requestID, PayloadHash: expectedHash})
	if err != nil || replayed {
		s.mu.Unlock()
		return r, err
	}
	workerCtx, cancel := context.WithCancel(context.Background())
	w := &worker{cancel: cancel, done: make(chan struct{}), source: key}
	s.active[r.ID] = w
	s.sources[key] = true
	s.mu.Unlock()
	go s.run(workerCtx, r, j.SourceID, src, w)
	return r, nil
}

func (s *Service) run(ctx context.Context, r state.Run, sourceID string, src config.Source, w *worker) {
	defer func() { s.mu.Lock(); delete(s.active, r.ID); delete(s.sources, w.source); s.mu.Unlock(); close(w.done) }()
	move := func(to, code string) error {
		next, err := s.store.Move(context.Background(), state.Transition{RunID: r.ID, From: r.State, To: to, Version: r.Version, ErrorCode: code})
		if err == nil {
			r = next
		} else {
			// A concurrent durable cancellation legitimately wins this race.
			current, lookupErr := s.store.GetRun(context.Background(), r.ID)
			if safeerr.Public(err).Code != safeerr.Conflict || lookupErr != nil || current.State != "cancelled" {
				s.recordFault()
			}
		}
		return err
	}
	if ctx.Err() != nil {
		_ = move("cancelled", "")
		return
	}
	if err := move("preflight", ""); err != nil {
		return
	}
	if err := trustedTool(src.ToolPath); err != nil {
		_ = move("failed", string(safeerr.Public(err).Code))
		return
	}
	if ctx.Err() != nil {
		_ = move("cancelled", "")
		return
	}
	if err := move("dumping", ""); err != nil {
		return
	}
	failed := false
	for _, database := range src.Databases {
		if ctx.Err() != nil {
			_ = move("cancelled", "")
			return
		}
		if err := s.stageOne(ctx, r.ID, sourceID, database, src, w); err != nil {
			failed = true
			// A catalog write failure leaves an unresolved writing intent.
			// Recovery must settle it before this run gets a terminal result.
			if s.Fault() != nil {
				return
			}
			if ctx.Err() != nil {
				_ = move("cancelled", "")
				return
			}
		}
	}
	if failed {
		_ = move("failed", string(safeerr.Unavailable))
		return
	}
	_ = move("staged", "")
}

func (s *Service) stageOne(ctx context.Context, runID, sourceID, database string, src config.Source, w *worker) (retErr error) {
	var version, engine, consistency string
	var err error
	id, err := newID()
	if err != nil {
		return err
	}
	capturedFrom := time.Now().UTC()
	if src.Type == "postgres" {
		engine = "postgres"
		consistency = PostgresConsistencyPerDatabase
		version, err = PreflightPostgresVersion(ctx, s.runner, src.ToolPath, s.cfg.Service.StateDir)
	} else {
		engine = "mongo"
		consistency = MongoLiveNotGuaranteed
		version, err = PreflightMongoVersion(ctx, s.runner, src.ToolPath, s.cfg.Service.StateDir)
	}
	preflightErr := err
	if preflightErr != nil {
		version = "unknown"
	}
	keyHash := sha256.Sum256([]byte(s.cfg.Encryption.Recipients[0]))
	intent := state.ArtifactIntent{ID: id, RunID: runID, SourceID: sourceID, DatabaseScope: database, ScopeKind: "database", Engine: engine, ToolVersion: version, Consistency: consistency, KeyID: hex.EncodeToString(keyHash[:16]), CapturedFrom: capturedFrom}
	if err := s.store.BeginArtifact(context.Background(), intent); err != nil {
		s.recordFault()
		return err
	}
	completed := false
	defer func() {
		if !completed {
			outcome := "failed"
			if ctx.Err() != nil {
				outcome = "interrupted"
			}
			if err := s.store.FinishArtifact(context.Background(), id, outcome); err != nil {
				s.recordFault()
				retErr = serviceError(safeerr.Unavailable, "backup.persistence")
			}
		}
	}()
	if preflightErr != nil {
		return preflightErr
	}
	if ctx.Err() != nil {
		return serviceError(safeerr.Unavailable, "backup.context")
	}
	session, err := s.stager.Begin(ctx, id, s.cfg.Encryption.Recipients, 0)
	if err != nil {
		return err
	}
	defer session.Abort()
	var actualVersion string
	var capturedTo time.Time
	if engine == "postgres" {
		result, e := ExportPostgres(ctx, s.runner, PostgresRequest{ToolPath: src.ToolPath, WorkDir: s.cfg.Service.StateDir, Host: src.Host, Port: src.Port, Database: database, Username: src.Username, CredentialsFile: src.CredentialsFile, TLSEnabled: src.TLS.Enabled, Output: session})
		if e != nil {
			return e
		}
		actualVersion = result.ToolVersion
		capturedTo = result.CapturedTo
	} else {
		result, e := ExportMongo(ctx, s.runner, MongoRequest{ToolPath: src.ToolPath, WorkDir: s.cfg.Service.StateDir, Host: src.Host, Port: src.Port, Database: database, Username: src.Username, AuthDatabase: src.AuthDatabase, CredentialsFile: src.CredentialsFile, Topology: MongoTopologyStandalone, TLSEnabled: src.TLS.Enabled, Output: session})
		if e != nil {
			return e
		}
		actualVersion = result.ToolVersion
		capturedTo = result.CapturedTo
	}
	if actualVersion != version {
		return serviceError(safeerr.Unavailable, "backup.version_changed")
	}
	file, err := session.Finalize()
	if err != nil {
		return err
	}
	manifest := archive.Manifest{Version: 1, ArtifactID: id, RunID: runID, SourceID: sourceID, DatabaseScope: database, ScopeKind: "database", Engine: engine, ToolVersion: version, Consistency: consistency, KeyID: intent.KeyID, CapturedFrom: intent.CapturedFrom, CapturedTo: capturedTo, Archive: file}
	manifestFile, err := archive.WriteManifest(ctx, s.stager, s.cfg.Encryption.Recipients, manifest)
	if err != nil {
		return err
	}
	// Cancellation after file finalization leaves encrypted recovery evidence,
	// but must not publish another staged catalog record.
	w.stage.Lock()
	defer w.stage.Unlock()
	if ctx.Err() != nil {
		return serviceError(safeerr.Unavailable, "backup.context")
	}
	if err := s.store.StageArtifact(context.Background(), state.ArtifactStage{ID: id, RelativePath: file.RelativePath, CiphertextSize: file.CiphertextSize, CiphertextSHA256: file.CiphertextSHA256, ManifestRef: manifestFile.RelativePath, ManifestSize: manifestFile.CiphertextSize, ManifestSHA256: manifestFile.CiphertextSHA256, CapturedTo: capturedTo, Manifest: manifest}, s.stager); err != nil {
		return err
	}
	completed = true
	return nil
}

// Cancel stops the active producer and waits until the worker has reaped it.
func (s *Service) Cancel(ctx context.Context, runID, requestID string) (state.Run, error) {
	if ctx == nil {
		return state.Run{}, serviceError(safeerr.Invalid, "backup.context")
	}
	s.mu.Lock()
	w := s.active[runID]
	s.mu.Unlock()
	if w != nil {
		w.stage.Lock()
	}
	r, err := s.store.Cancel(ctx, runID, requestID)
	if err != nil {
		if w != nil {
			w.stage.Unlock()
		}
		return state.Run{}, err
	}
	if w != nil {
		w.cancel()
		w.stage.Unlock()
	}
	if w != nil {
		select {
		case <-w.done:
		case <-ctx.Done():
			<-w.done
			return state.Run{}, serviceError(safeerr.Unavailable, "backup.cancel")
		}
	}
	return r, nil
}

// Close always drains active workers before callers release the stager or store.
func (s *Service) Close(ctx context.Context) error {
	if ctx == nil {
		return serviceError(safeerr.Invalid, "backup.context")
	}
	s.mu.Lock()
	s.closed = true
	workers := make([]*worker, 0, len(s.active))
	for _, w := range s.active {
		workers = append(workers, w)
	}
	s.mu.Unlock()
	for _, w := range workers {
		w.stage.Lock()
		w.cancel()
		w.stage.Unlock()
	}
	expired := false
	for _, w := range workers {
		select {
		case <-w.done:
		case <-ctx.Done():
			expired = true
			<-w.done
		}
	}
	if expired {
		return serviceError(safeerr.Unavailable, "backup.close")
	}
	return s.Fault()
}

// trustedTool checks path identity and permissions before any child invocation.
func trustedTool(path string) error {
	if !isCanonicalPath(path) {
		return serviceError(safeerr.Denied, "backup.tool_path")
	}
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0022 != 0 {
			return serviceError(safeerr.Denied, "backup.tool_path")
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (stat.Uid != 0 && stat.Uid != uint32(os.Geteuid())) {
			return serviceError(safeerr.Denied, "backup.tool_path")
		}
		if current == path {
			if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
				return serviceError(safeerr.Denied, "backup.tool_path")
			}
		} else if !info.IsDir() {
			return serviceError(safeerr.Denied, "backup.tool_path")
		}
		if current == "/" {
			break
		}
	}
	return nil
}

var _ io.Writer = (*archive.Session)(nil)
