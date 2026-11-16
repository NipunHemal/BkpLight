//go:build linux

package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bkplight.local/bkplight/internal/process"
	"bkplight.local/bkplight/internal/safeerr"
)

// fakeRunner records invocations and returns configured results.
type fakeRunner struct {
	calls []process.Spec
	onRun func(ctx context.Context, spec process.Spec) (process.Result, error)
}

func (f *fakeRunner) Run(ctx context.Context, spec process.Spec) (process.Result, error) {
	f.calls = append(f.calls, spec)
	if f.onRun != nil {
		return f.onRun(ctx, spec)
	}
	return process.Result{}, nil
}

func validRequest(output io.Writer) PostgresRequest {
	return PostgresRequest{
		ToolPath:        "/usr/bin/pg_dump",
		WorkDir:         "/var/empty",
		Host:            "127.0.0.1",
		Port:            5432,
		Database:        "testdb",
		Username:        "backupuser",
		CredentialsFile: "/etc/bkplight/pgpass",
		TLSEnabled:      false,
		Output:          output,
	}
}

func defaultMockRunner(versionStr string, dumpData []byte) *fakeRunner {
	callCount := 0
	return &fakeRunner{
		onRun: func(ctx context.Context, spec process.Spec) (process.Result, error) {
			callCount++
			if callCount == 1 {
				// Version preflight call
				if spec.Stdout != nil && versionStr != "" {
					_, _ = spec.Stdout.Write([]byte(versionStr))
				}
				return process.Result{ExitCode: 0}, nil
			}
			// Dump call
			if spec.Stdout != nil && len(dumpData) > 0 {
				_, _ = spec.Stdout.Write(dumpData)
			}
			return process.Result{ExitCode: 0}, nil
		},
	}
}

func TestExportPostgres_Success(t *testing.T) {
	var out bytes.Buffer
	dumpContent := append([]byte("PGDMP"), []byte("\x01\x02custom_archive_payload")...)
	runner := defaultMockRunner("pg_dump (PostgreSQL) 16.16\n", dumpContent)
	req := validRequest(&out)

	before := time.Now().UTC()
	res, err := ExportPostgres(context.Background(), runner, req)
	after := time.Now().UTC()

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ToolVersion != "pg_dump (PostgreSQL) 16.16" {
		t.Errorf("got ToolVersion %q, want %q", res.ToolVersion, "pg_dump (PostgreSQL) 16.16")
	}
	if res.Consistency != PostgresConsistencyPerDatabase {
		t.Errorf("got Consistency %q, want %q", res.Consistency, PostgresConsistencyPerDatabase)
	}
	if res.PlaintextBytes != int64(len(dumpContent)) {
		t.Errorf("got PlaintextBytes %d, want %d", res.PlaintextBytes, len(dumpContent))
	}
	if !bytes.Equal(out.Bytes(), dumpContent) {
		t.Errorf("output mismatch: got %q, want %q", out.Bytes(), dumpContent)
	}
	if res.CapturedFrom.Before(before) || res.CapturedTo.After(after) || res.CapturedTo.Before(res.CapturedFrom) {
		t.Errorf("timestamps out of bounds: before=%v from=%v to=%v after=%v", before, res.CapturedFrom, res.CapturedTo, after)
	}
}

func TestExportPostgres_ExactArgumentsAndEnvironment(t *testing.T) {
	var out bytes.Buffer
	dumpContent := []byte("PGDMPcontent")
	runner := defaultMockRunner("pg_dump (PostgreSQL) 16.16\n", dumpContent)
	req := validRequest(&out)
	req.Host = "pg.internal.corp"
	req.Port = 5433
	req.Username = "pg_backup_bot"
	req.Database = "production_crm"
	req.CredentialsFile = "/var/secrets/pgpass_crm"
	req.WorkDir = "/tmp/backup_work"
	req.ToolPath = "/opt/postgres/bin/pg_dump"

	_, err := ExportPostgres(context.Background(), runner, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 calls, got %d", len(runner.calls))
	}

	// Call 1: version preflight
	vCall := runner.calls[0]
	if vCall.Executable != req.ToolPath {
		t.Errorf("version call Executable = %q, want %q", vCall.Executable, req.ToolPath)
	}
	if vCall.Dir != req.WorkDir {
		t.Errorf("version call Dir = %q, want %q", vCall.Dir, req.WorkDir)
	}
	if len(vCall.Args) != 1 || vCall.Args[0] != "--version" {
		t.Errorf("version call Args = %v, want [--version]", vCall.Args)
	}

	// Call 2: dump
	dCall := runner.calls[1]
	if dCall.Executable != req.ToolPath {
		t.Errorf("dump call Executable = %q, want %q", dCall.Executable, req.ToolPath)
	}
	if dCall.Dir != req.WorkDir {
		t.Errorf("dump call Dir = %q, want %q", dCall.Dir, req.WorkDir)
	}
	expectedArgs := []string{
		"--host=pg.internal.corp",
		"--port=5433",
		"--username=pg_backup_bot",
		"--dbname=production_crm",
		"--format=custom",
		"--no-password",
	}
	if len(dCall.Args) != len(expectedArgs) {
		t.Fatalf("dump call Args len = %d, want %d: %v", len(dCall.Args), len(expectedArgs), dCall.Args)
	}
	for i, arg := range expectedArgs {
		if dCall.Args[i] != arg {
			t.Errorf("dump call Arg[%d] = %q, want %q", i, dCall.Args[i], arg)
		}
	}
	for _, arg := range dCall.Args {
		if strings.Contains(arg, "enable-row-security") {
			t.Errorf("forbidden flag --enable-row-security found in args: %v", dCall.Args)
		}
		if strings.Contains(arg, "password") && arg != "--no-password" {
			t.Errorf("arg contains password reference: %q", arg)
		}
	}

	// Environment: must have PGPASSFILE and no leaks
	if len(dCall.Env) != 2 || dCall.Env[0] != "PGPASSFILE=/var/secrets/pgpass_crm" || dCall.Env[1] != "PGSSLMODE=disable" {
		t.Errorf("dump call Env = %v, want PGPASSFILE and PGSSLMODE=disable", dCall.Env)
	}
}

func TestExportPostgres_SingleDatabaseScope(t *testing.T) {
	invalidDatabases := []string{
		"",
		"db1 db2",
		"db1;db2",
		"db1,db2",
		"host=other.internal",
		"db\nname",
		"db\x00name",
		"-d",
		"--all",
		"all",
		"globals",
		"db'name",
		"db\"name",
		" ",
		"\t",
		strings.Repeat("a", 64), // Postgres identifiers are limited to 63 bytes
	}

	for _, badDB := range invalidDatabases {
		t.Run("db_"+badDB, func(t *testing.T) {
			runner := defaultMockRunner("pg_dump (PostgreSQL) 16.16\n", []byte("PGDMPdata"))
			var out bytes.Buffer
			req := validRequest(&out)
			req.Database = badDB

			_, err := ExportPostgres(context.Background(), runner, req)
			if err == nil {
				t.Fatalf("expected error for database %q, got nil", badDB)
			}
			code := safeerr.Public(err).Code
			if code != safeerr.Invalid {
				t.Errorf("database %q got code %q, want %q", badDB, code, safeerr.Invalid)
			}
			if len(runner.calls) != 0 {
				t.Errorf("runner called %d times for invalid database %q", len(runner.calls), badDB)
			}
		})
	}
}

func TestExportPostgres_InvalidInputs(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(*PostgresRequest, *PostgresRunner)
		wantField string
	}{
		{
			name: "nil runner",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				*pr = nil
			},
			wantField: "postgres.runner",
		},
		{
			name: "nil output",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.Output = nil
			},
			wantField: "postgres.output",
		},
		{
			name: "empty tool path",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.ToolPath = ""
			},
			wantField: "postgres.tool_path",
		},
		{
			name: "relative tool path",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.ToolPath = "bin/pg_dump"
			},
			wantField: "postgres.tool_path",
		},
		{
			name: "empty work dir",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.WorkDir = ""
			},
			wantField: "postgres.work_dir",
		},
		{
			name: "relative work dir",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.WorkDir = "./tmp"
			},
			wantField: "postgres.work_dir",
		},
		{
			name: "empty host",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.Host = ""
			},
			wantField: "postgres.host",
		},
		{
			name: "invalid host characters",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.Host = "host/with/slash"
			},
			wantField: "postgres.host",
		},
		{
			name: "host with space",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.Host = "host name"
			},
			wantField: "postgres.host",
		},
		{
			name: "port zero",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.Port = 0
			},
			wantField: "postgres.port",
		},
		{
			name: "port negative",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.Port = -1
			},
			wantField: "postgres.port",
		},
		{
			name: "port too high",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.Port = 65536
			},
			wantField: "postgres.port",
		},
		{
			name: "empty username",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.Username = ""
			},
			wantField: "postgres.username",
		},
		{
			name: "username with space",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.Username = "user name"
			},
			wantField: "postgres.username",
		},
		{
			name: "username with colon",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.Username = "user:pass"
			},
			wantField: "postgres.username",
		},
		{
			name: "empty credentials file",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.CredentialsFile = ""
			},
			wantField: "postgres.credentials_file",
		},
		{
			name: "relative credentials file",
			mutate: func(r *PostgresRequest, pr *PostgresRunner) {
				r.CredentialsFile = "secrets/pgpass"
			},
			wantField: "postgres.credentials_file",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			req := validRequest(&out)
			var runner PostgresRunner = defaultMockRunner("pg_dump (PostgreSQL) 16.16\n", []byte("PGDMPdata"))
			tc.mutate(&req, &runner)

			_, err := ExportPostgres(context.Background(), runner, req)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			pub := safeerr.Public(err)
			if pub.Code != safeerr.Invalid {
				t.Errorf("got code %q, want %q", pub.Code, safeerr.Invalid)
			}
			if tc.wantField != "" && pub.Field != tc.wantField {
				t.Errorf("got field %q, want %q", pub.Field, tc.wantField)
			}
		})
	}
}

func TestExportPostgres_RejectTLS(t *testing.T) {
	var out bytes.Buffer
	runner := defaultMockRunner("pg_dump (PostgreSQL) 16.16\n", []byte("PGDMPdata"))
	req := validRequest(&out)
	req.TLSEnabled = true

	_, err := ExportPostgres(context.Background(), runner, req)
	if err == nil {
		t.Fatal("expected error for TLSEnabled=true, got nil")
	}
	pub := safeerr.Public(err)
	if pub.Code != safeerr.NotImplemented {
		t.Errorf("got code %q, want %q", pub.Code, safeerr.NotImplemented)
	}
	if pub.Field != "postgres.tls" {
		t.Errorf("got field %q, want %q", pub.Field, "postgres.tls")
	}
	if len(runner.calls) != 0 {
		t.Errorf("runner must not be called when TLS is rejected, got %d calls", len(runner.calls))
	}
}

func TestExportPostgres_VersionHandling(t *testing.T) {
	t.Run("oversized version output", func(t *testing.T) {
		calls := 0
		runner := &fakeRunner{onRun: func(_ context.Context, spec process.Spec) (process.Result, error) {
			calls++
			if calls == 1 {
				payload := append([]byte("pg_dump (PostgreSQL) 16.16\n"), bytes.Repeat([]byte("x"), 4096)...)
				_, err := spec.Stdout.Write(payload)
				return process.Result{ExitCode: 0}, err
			}
			_, err := spec.Stdout.Write([]byte("PGDMPpayload"))
			return process.Result{ExitCode: 0}, err
		}}
		var out bytes.Buffer
		_, err := ExportPostgres(context.Background(), runner, validRequest(&out))
		if err == nil || safeerr.Public(err).Code != safeerr.Unavailable {
			t.Fatalf("expected safe unavailable for unbounded version output, got %v", err)
		}
		if len(runner.calls) != 1 {
			t.Fatalf("dump must not start after oversized version: %d calls", len(runner.calls))
		}
	})

	t.Run("version runner error", func(t *testing.T) {
		runner := &fakeRunner{
			onRun: func(ctx context.Context, spec process.Spec) (process.Result, error) {
				return process.Result{ExitCode: 1}, errors.New("exec error")
			},
		}
		var out bytes.Buffer
		_, err := ExportPostgres(context.Background(), runner, validRequest(&out))
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if safeerr.Public(err).Code != safeerr.Unavailable {
			t.Errorf("got code %q, want %q", safeerr.Public(err).Code, safeerr.Unavailable)
		}
	})

	t.Run("empty version output", func(t *testing.T) {
		runner := defaultMockRunner("", []byte("PGDMPdata"))
		var out bytes.Buffer
		_, err := ExportPostgres(context.Background(), runner, validRequest(&out))
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if safeerr.Public(err).Code != safeerr.Unavailable {
			t.Errorf("got code %q, want %q", safeerr.Public(err).Code, safeerr.Unavailable)
		}
	})

	t.Run("invalid version prefix", func(t *testing.T) {
		runner := defaultMockRunner("mysql dump 8.0\n", []byte("PGDMPdata"))
		var out bytes.Buffer
		_, err := ExportPostgres(context.Background(), runner, validRequest(&out))
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if safeerr.Public(err).Code != safeerr.Unavailable {
			t.Errorf("got code %q, want %q", safeerr.Public(err).Code, safeerr.Unavailable)
		}
	})

	t.Run("version with no digits", func(t *testing.T) {
		runner := defaultMockRunner("pg_dump unknown\n", []byte("PGDMPdata"))
		var out bytes.Buffer
		_, err := ExportPostgres(context.Background(), runner, validRequest(&out))
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if safeerr.Public(err).Code != safeerr.Unavailable {
			t.Errorf("got code %q, want %q", safeerr.Public(err).Code, safeerr.Unavailable)
		}
	})

	t.Run("version too long", func(t *testing.T) {
		runner := defaultMockRunner("pg_dump "+strings.Repeat("9", 130)+"\n", []byte("PGDMPdata"))
		var out bytes.Buffer
		_, err := ExportPostgres(context.Background(), runner, validRequest(&out))
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if safeerr.Public(err).Code != safeerr.Unavailable {
			t.Errorf("got code %q, want %q", safeerr.Public(err).Code, safeerr.Unavailable)
		}
	})

	t.Run("valid multi-line version takes first line", func(t *testing.T) {
		runner := defaultMockRunner("pg_dump (PostgreSQL) 16.16\nExtra build info line\n", []byte("PGDMPdata"))
		var out bytes.Buffer
		res, err := ExportPostgres(context.Background(), runner, validRequest(&out))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.ToolVersion != "pg_dump (PostgreSQL) 16.16" {
			t.Errorf("got ToolVersion %q, want %q", res.ToolVersion, "pg_dump (PostgreSQL) 16.16")
		}
	})
}

func TestExportPostgres_HeaderValidation(t *testing.T) {
	t.Run("wrong magic header", func(t *testing.T) {
		var out bytes.Buffer
		runner := defaultMockRunner("pg_dump 16.16\n", []byte("NOTPGDMPsome data"))
		_, err := ExportPostgres(context.Background(), runner, validRequest(&out))
		if err == nil {
			t.Fatal("expected error for wrong magic header, got nil")
		}
		if safeerr.Public(err).Code != safeerr.Unavailable {
			t.Errorf("got code %q, want %q", safeerr.Public(err).Code, safeerr.Unavailable)
		}
		if out.Len() != 0 {
			t.Errorf("output must not be written to when header is invalid, got %d bytes: %q", out.Len(), out.Bytes())
		}
	})

	t.Run("truncated header fewer than 5 bytes", func(t *testing.T) {
		var out bytes.Buffer
		runner := defaultMockRunner("pg_dump 16.16\n", []byte("PGD"))
		_, err := ExportPostgres(context.Background(), runner, validRequest(&out))
		if err == nil {
			t.Fatal("expected error for truncated header, got nil")
		}
		if safeerr.Public(err).Code != safeerr.Unavailable {
			t.Errorf("got code %q, want %q", safeerr.Public(err).Code, safeerr.Unavailable)
		}
		if out.Len() != 0 {
			t.Errorf("output must not be written to for truncated header, got %d bytes", out.Len())
		}
	})

	t.Run("empty dump stream", func(t *testing.T) {
		var out bytes.Buffer
		runner := defaultMockRunner("pg_dump 16.16\n", []byte(""))
		_, err := ExportPostgres(context.Background(), runner, validRequest(&out))
		if err == nil {
			t.Fatal("expected error for empty dump, got nil")
		}
		if safeerr.Public(err).Code != safeerr.Unavailable {
			t.Errorf("got code %q, want %q", safeerr.Public(err).Code, safeerr.Unavailable)
		}
		if out.Len() != 0 {
			t.Errorf("output must be empty, got %d bytes", out.Len())
		}
	})

	t.Run("chunked header delivery", func(t *testing.T) {
		var out bytes.Buffer
		callCount := 0
		runner := &fakeRunner{
			onRun: func(ctx context.Context, spec process.Spec) (process.Result, error) {
				callCount++
				if callCount == 1 {
					_, _ = spec.Stdout.Write([]byte("pg_dump 16.16\n"))
					return process.Result{ExitCode: 0}, nil
				}
				// Deliver header in 2-byte and 3-byte chunks, then payload
				_, _ = spec.Stdout.Write([]byte("PG"))
				_, _ = spec.Stdout.Write([]byte("DMP"))
				_, _ = spec.Stdout.Write([]byte("payload-bytes"))
				return process.Result{ExitCode: 0}, nil
			},
		}

		res, err := ExportPostgres(context.Background(), runner, validRequest(&out))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		expected := []byte("PGDMPpayload-bytes")
		if !bytes.Equal(out.Bytes(), expected) {
			t.Errorf("output = %q, want %q", out.Bytes(), expected)
		}
		if res.PlaintextBytes != int64(len(expected)) {
			t.Errorf("PlaintextBytes = %d, want %d", res.PlaintextBytes, len(expected))
		}
	})
}

func TestExportPostgres_NonzeroExitAndStderrRedaction(t *testing.T) {
	var out bytes.Buffer
	sensitiveStderr := "pg_dump: error: password=secret_password authentication failed for user fixture_backup"
	callCount := 0
	runner := &fakeRunner{
		onRun: func(ctx context.Context, spec process.Spec) (process.Result, error) {
			callCount++
			if callCount == 1 {
				_, _ = spec.Stdout.Write([]byte("pg_dump 16.16\n"))
				return process.Result{ExitCode: 0}, nil
			}
			// Dump call exits nonzero (e.g. permission or auth error)
			return process.Result{
				ExitCode:    1,
				StderrBytes: int64(len(sensitiveStderr)),
			}, errors.New("process.exit")
		},
	}

	_, err := ExportPostgres(context.Background(), runner, validRequest(&out))
	if err == nil {
		t.Fatal("expected error on nonzero exit, got nil")
	}
	pub := safeerr.Public(err)
	if pub.Code != safeerr.Unavailable {
		t.Errorf("got code %q, want %q", pub.Code, safeerr.Unavailable)
	}
	errStr := err.Error()
	if strings.Contains(errStr, "secret_password") || strings.Contains(errStr, "authentication") {
		t.Errorf("error leaked sensitive stderr: %q", errStr)
	}
}

func TestExportPostgres_Cancellation(t *testing.T) {
	t.Run("context cancelled before start", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var out bytes.Buffer
		runner := defaultMockRunner("pg_dump 16.16\n", []byte("PGDMPdata"))
		_, err := ExportPostgres(ctx, runner, validRequest(&out))
		if err == nil {
			t.Fatal("expected error on cancelled context, got nil")
		}
		if safeerr.Public(err).Code != safeerr.Unavailable {
			t.Errorf("got code %q, want %q", safeerr.Public(err).Code, safeerr.Unavailable)
		}
		if len(runner.calls) != 0 {
			t.Errorf("runner must not be called when context is already cancelled, got %d calls", len(runner.calls))
		}
	})

	t.Run("context cancelled during dump", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		callCount := 0
		runner := &fakeRunner{
			onRun: func(c context.Context, spec process.Spec) (process.Result, error) {
				callCount++
				if callCount == 1 {
					_, _ = spec.Stdout.Write([]byte("pg_dump 16.16\n"))
					return process.Result{ExitCode: 0}, nil
				}
				cancel()
				return process.Result{ExitCode: -1, Cancelled: true}, errors.New("process.context")
			},
		}

		var out bytes.Buffer
		_, err := ExportPostgres(ctx, runner, validRequest(&out))
		if err == nil {
			t.Fatal("expected error on cancelled dump, got nil")
		}
		if safeerr.Public(err).Code != safeerr.Unavailable {
			t.Errorf("got code %q, want %q", safeerr.Public(err).Code, safeerr.Unavailable)
		}
	})
}

type failingWriter struct {
	failAfter int
	written   int
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.written+len(p) > f.failAfter {
		return 0, errors.New("disk quota exceeded")
	}
	f.written += len(p)
	return len(p), nil
}

func TestExportPostgres_OutputWriterFailure(t *testing.T) {
	fw := &failingWriter{failAfter: 5} // allows PGDMP magic, then fails
	callCount := 0
	runner := &fakeRunner{
		onRun: func(ctx context.Context, spec process.Spec) (process.Result, error) {
			callCount++
			if callCount == 1 {
				_, _ = spec.Stdout.Write([]byte("pg_dump 16.16\n"))
				return process.Result{ExitCode: 0}, nil
			}
			// Attempt to write 100 bytes
			_, writeErr := spec.Stdout.Write([]byte("PGDMP" + strings.Repeat("x", 100)))
			if writeErr != nil {
				return process.Result{ExitCode: -1}, writeErr
			}
			return process.Result{ExitCode: 0}, nil
		},
	}

	req := validRequest(fw)
	_, err := ExportPostgres(context.Background(), runner, req)
	if err == nil {
		t.Fatal("expected error on writer failure, got nil")
	}
	pub := safeerr.Public(err)
	if pub.Code != safeerr.Unavailable {
		t.Errorf("got code %q, want %q", pub.Code, safeerr.Unavailable)
	}
}

// TestExportPostgres_RealProcessRunnerHelper verifies execution using the production process.Runner.

func TestExportPostgres_RealProcessRunnerHelper(t *testing.T) {
	tmpDir := t.TempDir()
	var err error
	tmpDir, err = filepath.EvalSymlinks(tmpDir)
	if err != nil {
		t.Fatalf("EvalSymlinks tmpDir failed: %v", err)
	}

	toolPath := filepath.Join(tmpDir, "fake_pg_dump")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
	echo "pg_dump (PostgreSQL) 16.16"
	exit 0
fi
if [ -z "$PGPASSFILE" ]; then
	exit 97
fi
for arg in "$@"; do
	case "$arg" in
		*enable-row-security*) exit 99 ;;
	esac
done
printf 'PGDMP-real-runner-archive-payload'
exit 0
`
	if err := os.WriteFile(toolPath, []byte(script), 0755); err != nil {
		t.Fatalf("failed to write fake pg_dump: %v", err)
	}

	credFile := filepath.Join(tmpDir, "pgpass")
	if err := os.WriteFile(credFile, []byte("127.0.0.1:5432:testdb:backupuser:secret\n"), 0600); err != nil {
		t.Fatalf("failed to write dummy pgpass: %v", err)
	}

	realRunner := process.Runner{
		AllowedExecutables: []string{toolPath},
	}

	var out bytes.Buffer
	req := PostgresRequest{
		ToolPath:        toolPath,
		WorkDir:         tmpDir,
		Host:            "127.0.0.1",
		Port:            5432,
		Database:        "testdb",
		Username:        "backupuser",
		CredentialsFile: credFile,
		TLSEnabled:      false,
		Output:          &out,
	}

	res, err := ExportPostgres(context.Background(), realRunner, req)
	if err != nil {
		t.Fatalf("ExportPostgres with real process.Runner failed: %v", err)
	}

	if res.ToolVersion != "pg_dump (PostgreSQL) 16.16" {
		t.Errorf("got ToolVersion %q, want %q", res.ToolVersion, "pg_dump (PostgreSQL) 16.16")
	}
	if res.Consistency != PostgresConsistencyPerDatabase {
		t.Errorf("got Consistency %q, want %q", res.Consistency, PostgresConsistencyPerDatabase)
	}
	expectedDump := []byte("PGDMP-real-runner-archive-payload")
	if !bytes.Equal(out.Bytes(), expectedDump) {
		t.Errorf("output = %q, want %q", out.Bytes(), expectedDump)
	}
	if res.PlaintextBytes != int64(len(expectedDump)) {
		t.Errorf("PlaintextBytes = %d, want %d", res.PlaintextBytes, len(expectedDump))
	}
}
