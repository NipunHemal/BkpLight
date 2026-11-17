//go:build linux

package backup

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"bkplight.local/bkplight/internal/process"
	"bkplight.local/bkplight/internal/safeerr"
)

const (
	PostgresConsistencyPerDatabase = "postgres_per_database"
	pgDumpMagic                    = "PGDMP"
)

type PostgresRunner interface {
	Run(ctx context.Context, spec process.Spec) (process.Result, error)
}

type PostgresRequest struct {
	ToolPath        string
	WorkDir         string
	Host            string
	Port            int
	Database        string
	Username        string
	CredentialsFile string
	TLSEnabled      bool
	Output          io.Writer
}

type PostgresResult struct {
	ToolVersion    string
	Consistency    string
	CapturedFrom   time.Time
	CapturedTo     time.Time
	PlaintextBytes int64
}

type pgDumpWriter struct {
	target   io.Writer
	header   []byte
	verified bool
	written  int64
	err      error
}

type pgVersionWriter struct{ bytes.Buffer }

func (w *pgVersionWriter) Write(p []byte) (int, error) {
	if len(p) > 256-w.Len() {
		return 0, &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.version"}
	}
	return w.Buffer.Write(p)
}

func (w *pgDumpWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if !w.verified {
		needed := len(pgDumpMagic) - len(w.header)
		if len(p) < needed {
			w.header = append(w.header, p...)
			if !strings.HasPrefix(pgDumpMagic, string(w.header)) {
				w.err = &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.format"}
				return 0, w.err
			}
			return len(p), nil
		}
		w.header = append(w.header, p[:needed]...)
		if string(w.header) != pgDumpMagic {
			w.err = &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.format"}
			return 0, w.err
		}
		w.verified = true
		n, err := w.target.Write(w.header)
		w.written += int64(n)
		if err != nil || n < len(w.header) {
			w.err = &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.output"}
			return 0, w.err
		}
		remainder := p[needed:]
		if len(remainder) > 0 {
			n, err := w.target.Write(remainder)
			w.written += int64(n)
			if err != nil || n < len(remainder) {
				w.err = &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.output"}
				return 0, w.err
			}
		}
		return len(p), nil
	}
	n, err := w.target.Write(p)
	w.written += int64(n)
	if err != nil || n < len(p) {
		w.err = &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.output"}
		return n, w.err
	}
	return n, nil
}

func ExportPostgres(ctx context.Context, runner PostgresRunner, request PostgresRequest) (PostgresResult, error) {
	if err := validateRequest(runner, request); err != nil {
		return PostgresResult{}, err
	}
	if ctx.Err() != nil {
		return PostgresResult{}, &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.context"}
	}

	// 1. Version preflight
	var versionBuf pgVersionWriter
	vSpec := process.Spec{
		Executable:  request.ToolPath,
		Args:        []string{"--version"},
		Env:         []string{},
		Dir:         request.WorkDir,
		Stdout:      &versionBuf,
		StderrLimit: 65536,
		Grace:       time.Second,
	}

	vRes, err := runner.Run(ctx, vSpec)
	if ctx.Err() != nil || vRes.Cancelled {
		return PostgresResult{}, &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.context"}
	}
	if err != nil || vRes.ExitCode != 0 {
		return PostgresResult{}, &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.version"}
	}

	toolVersion, err := parsePostgresVersion(versionBuf.String())
	if err != nil {
		return PostgresResult{}, err
	}

	if ctx.Err() != nil {
		return PostgresResult{}, &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.context"}
	}

	// 2. Dump execution
	capturedFrom := time.Now().UTC()
	pw := &pgDumpWriter{target: request.Output}

	dumpArgs := []string{
		fmt.Sprintf("--host=%s", request.Host),
		fmt.Sprintf("--port=%d", request.Port),
		fmt.Sprintf("--username=%s", request.Username),
		fmt.Sprintf("--dbname=%s", request.Database),
		"--format=custom",
		"--no-password",
	}

	dumpEnv := []string{
		"PGPASSFILE=" + request.CredentialsFile,
		"PGSSLMODE=disable",
	}

	dSpec := process.Spec{
		Executable:  request.ToolPath,
		Args:        dumpArgs,
		Env:         dumpEnv,
		Dir:         request.WorkDir,
		Stdout:      pw,
		StderrLimit: 65536,
		Grace:       time.Second,
	}

	dRes, err := runner.Run(ctx, dSpec)
	capturedTo := time.Now().UTC()

	if ctx.Err() != nil || dRes.Cancelled {
		return PostgresResult{}, &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.context"}
	}

	if pw.err != nil {
		return PostgresResult{}, pw.err
	}

	if err != nil || dRes.ExitCode != 0 {
		return PostgresResult{}, &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.dump"}
	}

	if !pw.verified {
		return PostgresResult{}, &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.format"}
	}

	if pw.written <= 0 {
		return PostgresResult{}, &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.dump"}
	}

	return PostgresResult{
		ToolVersion:    toolVersion,
		Consistency:    PostgresConsistencyPerDatabase,
		CapturedFrom:   capturedFrom,
		CapturedTo:     capturedTo,
		PlaintextBytes: pw.written,
	}, nil
}

// PreflightPostgresVersion obtains bounded producer metadata before catalog intent.
func PreflightPostgresVersion(ctx context.Context, runner PostgresRunner, toolPath, workDir string) (string, error) {
	if err := trustedTool(toolPath); err != nil {
		return "", err
	}
	if runner == nil || !isCanonicalPath(workDir) {
		return "", &safeerr.Error{Code: safeerr.Invalid, Field: "postgres.preflight"}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var output pgVersionWriter
	result, err := runner.Run(ctx, process.Spec{Executable: toolPath, Args: []string{"--version"}, Env: []string{}, Dir: workDir, Stdout: &output, StderrLimit: 4096, Grace: time.Second})
	if ctx.Err() != nil || err != nil || result.Cancelled || result.ExitCode != 0 {
		return "", &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.version"}
	}
	return parsePostgresVersion(output.String())
}

func validateRequest(runner PostgresRunner, req PostgresRequest) error {
	if runner == nil {
		return &safeerr.Error{Code: safeerr.Invalid, Field: "postgres.runner"}
	}
	if req.Output == nil {
		return &safeerr.Error{Code: safeerr.Invalid, Field: "postgres.output"}
	}
	if !isCanonicalPath(req.ToolPath) {
		return &safeerr.Error{Code: safeerr.Invalid, Field: "postgres.tool_path"}
	}
	if !isCanonicalPath(req.WorkDir) {
		return &safeerr.Error{Code: safeerr.Invalid, Field: "postgres.work_dir"}
	}
	if !isValidHost(req.Host) {
		return &safeerr.Error{Code: safeerr.Invalid, Field: "postgres.host"}
	}
	if req.Port < 1 || req.Port > 65535 {
		return &safeerr.Error{Code: safeerr.Invalid, Field: "postgres.port"}
	}
	if !isValidDatabaseName(req.Database) {
		return &safeerr.Error{Code: safeerr.Invalid, Field: "postgres.database"}
	}
	if !isValidUsername(req.Username) {
		return &safeerr.Error{Code: safeerr.Invalid, Field: "postgres.username"}
	}
	if !isCanonicalPath(req.CredentialsFile) {
		return &safeerr.Error{Code: safeerr.Invalid, Field: "postgres.credentials_file"}
	}
	if req.TLSEnabled {
		return &safeerr.Error{Code: safeerr.NotImplemented, Field: "postgres.tls"}
	}
	return nil
}

func isCanonicalPath(p string) bool {
	return p != "" && filepath.IsAbs(p) && filepath.Clean(p) == p && !strings.ContainsRune(p, 0)
}

func isValidHost(h string) bool {
	if h == "" || len(h) > 253 || strings.ContainsFunc(h, unicode.IsSpace) || strings.ContainsAny(h, "/@?#\\") {
		return false
	}
	if net.ParseIP(h) != nil {
		return true
	}
	if strings.Contains(h, ":") {
		return false
	}
	h = strings.TrimSuffix(h, ".")
	if h == "" {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

func isValidDatabaseName(db string) bool {
	if db == "" || len(db) > 63 || strings.HasPrefix(db, "-") || db == "all" || db == "globals" {
		return false
	}
	if strings.ContainsAny(db, " \t\r\n;,'\"/\\*?%#=:\x00") {
		return false
	}
	for _, r := range db {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func isValidUsername(user string) bool {
	if user == "" || len(user) > 63 || strings.HasPrefix(user, "-") {
		return false
	}
	if strings.ContainsAny(user, " \t\r\n;,:\"'/=\\\x00") {
		return false
	}
	for _, r := range user {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func parsePostgresVersion(out string) (string, error) {
	line := strings.TrimSpace(out)
	if idx := strings.IndexByte(line, '\n'); idx != -1 {
		line = strings.TrimSpace(line[:idx])
	}
	if line == "" || len(line) > 128 {
		return "", &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.version"}
	}
	if !strings.HasPrefix(line, "pg_dump") {
		return "", &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.version"}
	}
	hasDigit := false
	for i := 0; i < len(line); i++ {
		if line[i] >= '0' && line[i] <= '9' {
			hasDigit = true
			break
		}
	}
	if !hasDigit {
		return "", &safeerr.Error{Code: safeerr.Unavailable, Field: "postgres.version"}
	}
	return line, nil
}
