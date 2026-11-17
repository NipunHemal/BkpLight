//go:build linux

package backup

import (
	"bytes"
	"context"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"bkplight.local/bkplight/internal/process"
	"bkplight.local/bkplight/internal/safeerr"
)

const (
	MongoLiveNotGuaranteed  = "mongo_live_not_guaranteed"
	MongoTopologyStandalone = "standalone"
	mongoVersionLimit       = 4096
	minimumGzipBytes        = 18
)

type mongoVersionWriter struct{ bytes.Buffer }

func (w *mongoVersionWriter) Write(p []byte) (int, error) {
	if len(p) > mongoVersionLimit-w.Len() {
		return 0, mongoError(safeerr.Unavailable, "mongo.version")
	}
	return w.Buffer.Write(p)
}

type MongoRunner interface {
	Run(ctx context.Context, spec process.Spec) (process.Result, error)
}

type MongoRequest struct {
	ToolPath        string
	WorkDir         string
	Host            string
	Port            int
	Database        string
	Username        string
	AuthDatabase    string
	CredentialsFile string
	Topology        string
	TLSEnabled      bool
	Output          io.Writer
}

type MongoResult struct {
	ToolVersion    string
	Consistency    string
	CapturedFrom   time.Time
	CapturedTo     time.Time
	PlaintextBytes int64
}

func mongoError(code safeerr.Code, field string) error {
	return &safeerr.Error{Code: code, Field: field}
}

func validateMongoRequest(runner MongoRunner, req MongoRequest) error {
	if runner == nil {
		return mongoError(safeerr.Invalid, "mongo.runner")
	}
	if req.Output == nil {
		return mongoError(safeerr.Invalid, "mongo.output")
	}
	if req.Topology != MongoTopologyStandalone {
		return mongoError(safeerr.Invalid, "mongo.topology")
	}
	if req.TLSEnabled {
		return mongoError(safeerr.Invalid, "mongo.tls")
	}
	if !mongoCanonicalPath(req.ToolPath) {
		return mongoError(safeerr.Invalid, "mongo.tool_path")
	}
	if !mongoCanonicalPath(req.WorkDir) {
		return mongoError(safeerr.Invalid, "mongo.work_dir")
	}
	if !mongoValidHost(req.Host) {
		return mongoError(safeerr.Invalid, "mongo.host")
	}
	if req.Port < 1 || req.Port > 65535 {
		return mongoError(safeerr.Invalid, "mongo.port")
	}
	if !isValidMongoDatabase(req.Database) {
		return mongoError(safeerr.Invalid, "mongo.database")
	}
	if !isValidIdentifier(req.Username) {
		return mongoError(safeerr.Invalid, "mongo.username")
	}
	if !isValidMongoDatabase(req.AuthDatabase) {
		return mongoError(safeerr.Invalid, "mongo.auth_database")
	}
	if !mongoCanonicalPath(req.CredentialsFile) {
		return mongoError(safeerr.Invalid, "mongo.credentials_file")
	}
	return nil
}

func mongoCanonicalPath(p string) bool {
	if p == "" || !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.ContainsRune(p, 0) {
		return false
	}
	return true
}

func mongoValidHost(h string) bool {
	if h == "" || strings.ContainsAny(h, "/@?#\\, \t\r\n\x00") || strings.ContainsFunc(h, unicode.IsSpace) {
		return false
	}
	if strings.Contains(h, ":") && net.ParseIP(h) == nil {
		return false
	}
	return true
}

func isValidMongoDatabase(db string) bool {
	if db == "" || len(db) > 64 {
		return false
	}
	if strings.ContainsAny(db, "/\\. \"$*<>:|?,\x00\t\r\n") || strings.ContainsFunc(db, unicode.IsSpace) || strings.ContainsFunc(db, unicode.IsControl) {
		return false
	}
	return true
}

func isValidIdentifier(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	if strings.ContainsRune(s, 0) || strings.ContainsFunc(s, unicode.IsControl) {
		return false
	}
	return true
}

// ParseMongoVersion extracts the tool version from mongodump --version output.
func ParseMongoVersion(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", mongoError(safeerr.Unavailable, "mongo.version")
	}
	line := raw
	if idx := strings.IndexAny(line, "\r\n"); idx != -1 {
		line = line[:idx]
	}
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "mongodump version") {
		return "", mongoError(safeerr.Unavailable, "mongo.version")
	}
	line = strings.TrimSpace(strings.TrimPrefix(line, "mongodump version"))
	line = strings.TrimSpace(strings.TrimPrefix(line, ":"))
	if line == "" || len(line) > 128 || line[0] < '0' || line[0] > '9' || strings.ContainsFunc(line, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '.' || r == '-' || r == '+')
	}) {
		return "", mongoError(safeerr.Unavailable, "mongo.version")
	}
	return line, nil
}

type gzipValidatorWriter struct {
	out           io.Writer
	headerBuf     [2]byte
	headerLen     int
	headerChecked bool
	totalBytes    int64
	formatErr     error
	outputErr     error
}

func newGzipValidatorWriter(out io.Writer) *gzipValidatorWriter {
	return &gzipValidatorWriter{out: out}
}

func (w *gzipValidatorWriter) Write(p []byte) (int, error) {
	if w.formatErr != nil {
		return 0, w.formatErr
	}
	if w.outputErr != nil {
		return 0, w.outputErr
	}
	if !w.headerChecked {
		if w.headerLen == 0 {
			if len(p) == 0 {
				return 0, nil
			}
			if len(p) == 1 {
				if p[0] != 0x1f {
					w.formatErr = mongoError(safeerr.Unavailable, "mongo.format")
					return 0, w.formatErr
				}
				w.headerBuf[0] = p[0]
				w.headerLen = 1
				return 1, nil
			}
			// len(p) >= 2
			if p[0] != 0x1f || p[1] != 0x8b {
				w.formatErr = mongoError(safeerr.Unavailable, "mongo.format")
				return 0, w.formatErr
			}
			w.headerChecked = true
			n, err := w.out.Write(p)
			w.totalBytes += int64(n)
			if err == nil && n < len(p) {
				err = io.ErrShortWrite
			}
			if err != nil {
				w.outputErr = err
				return n, err
			}
			return n, nil
		}
		// w.headerLen == 1
		if len(p) == 0 {
			return 0, nil
		}
		if p[0] != 0x8b {
			w.formatErr = mongoError(safeerr.Unavailable, "mongo.format")
			return 0, w.formatErr
		}
		w.headerBuf[1] = p[0]
		w.headerChecked = true
		n1, err := w.out.Write(w.headerBuf[:1])
		w.totalBytes += int64(n1)
		if err == nil && n1 < 1 {
			err = io.ErrShortWrite
		}
		if err != nil {
			w.outputErr = err
			return 0, err
		}
		n2, err := w.out.Write(p)
		w.totalBytes += int64(n2)
		if err == nil && n2 < len(p) {
			err = io.ErrShortWrite
		}
		if err != nil {
			w.outputErr = err
			return n2, err
		}
		return len(p), nil
	}

	n, err := w.out.Write(p)
	w.totalBytes += int64(n)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.outputErr = err
		return n, err
	}
	return n, nil
}

// ExportMongo streams a single database mongodump archive to request.Output.
func ExportMongo(ctx context.Context, runner MongoRunner, req MongoRequest) (MongoResult, error) {
	if err := validateMongoRequest(runner, req); err != nil {
		return MongoResult{}, err
	}
	if ctx.Err() != nil {
		return MongoResult{}, mongoError(safeerr.Unavailable, "mongo.context")
	}

	// 1. Query mongodump --version
	var versionBuf mongoVersionWriter
	versionSpec := process.Spec{
		Executable:  req.ToolPath,
		Args:        []string{"--version"},
		Env:         []string{},
		Dir:         req.WorkDir,
		Stdout:      &versionBuf,
		StderrLimit: 4096,
		Grace:       50 * time.Millisecond,
	}

	vRes, err := runner.Run(ctx, versionSpec)
	if ctx.Err() != nil || vRes.Cancelled {
		return MongoResult{}, mongoError(safeerr.Unavailable, "mongo.context")
	}
	if err != nil || vRes.ExitCode != 0 {
		return MongoResult{}, mongoError(safeerr.Unavailable, "mongo.version")
	}

	toolVersion, err := ParseMongoVersion(versionBuf.String())
	if err != nil {
		return MongoResult{}, err
	}

	if ctx.Err() != nil {
		return MongoResult{}, mongoError(safeerr.Unavailable, "mongo.context")
	}

	// 2. Execute mongodump for the selected database
	capturedFrom := time.Now().UTC()
	validator := newGzipValidatorWriter(req.Output)
	hostPort := net.JoinHostPort(req.Host, strconv.Itoa(req.Port))

	dumpArgs := []string{
		"--config=" + req.CredentialsFile,
		"--host=" + hostPort,
		"--username=" + req.Username,
		"--authenticationDatabase=" + req.AuthDatabase,
		"--db=" + req.Database,
		"--archive",
		"--gzip",
	}

	dumpSpec := process.Spec{
		Executable:  req.ToolPath,
		Args:        dumpArgs,
		Env:         []string{},
		Dir:         req.WorkDir,
		Stdout:      validator,
		StderrLimit: 65536,
		Grace:       100 * time.Millisecond,
	}

	dumpRes, err := runner.Run(ctx, dumpSpec)
	capturedTo := time.Now().UTC()

	if ctx.Err() != nil || dumpRes.Cancelled {
		return MongoResult{}, mongoError(safeerr.Unavailable, "mongo.context")
	}
	if validator.formatErr != nil {
		return MongoResult{}, validator.formatErr
	}
	if validator.outputErr != nil {
		return MongoResult{}, mongoError(safeerr.Unavailable, "mongo.output")
	}
	if dumpRes.ExitCode != 0 || err != nil {
		return MongoResult{}, mongoError(safeerr.Unavailable, "mongo.dump")
	}
	if !validator.headerChecked || validator.totalBytes < minimumGzipBytes {
		return MongoResult{}, mongoError(safeerr.Unavailable, "mongo.dump")
	}

	return MongoResult{
		ToolVersion:    toolVersion,
		Consistency:    MongoLiveNotGuaranteed,
		CapturedFrom:   capturedFrom,
		CapturedTo:     capturedTo,
		PlaintextBytes: validator.totalBytes,
	}, nil
}

// PreflightMongoVersion obtains bounded producer metadata before catalog intent.
func PreflightMongoVersion(ctx context.Context, runner MongoRunner, toolPath, workDir string) (string, error) {
	if err := trustedTool(toolPath); err != nil {
		return "", err
	}
	if runner == nil || !mongoCanonicalPath(workDir) {
		return "", mongoError(safeerr.Invalid, "mongo.preflight")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var output mongoVersionWriter
	result, err := runner.Run(ctx, process.Spec{Executable: toolPath, Args: []string{"--version"}, Env: []string{}, Dir: workDir, Stdout: &output, StderrLimit: 4096, Grace: time.Second})
	if ctx.Err() != nil || err != nil || result.Cancelled || result.ExitCode != 0 {
		return "", mongoError(safeerr.Unavailable, "mongo.version")
	}
	return ParseMongoVersion(output.String())
}
