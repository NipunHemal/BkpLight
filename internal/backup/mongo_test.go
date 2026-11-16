//go:build linux

package backup_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bkplight.local/bkplight/internal/backup"
	"bkplight.local/bkplight/internal/process"
	"bkplight.local/bkplight/internal/safeerr"
)

type mockMongoRunner struct {
	calls []process.Spec
	runFn func(ctx context.Context, spec process.Spec) (process.Result, error)
}

func (m *mockMongoRunner) Run(ctx context.Context, spec process.Spec) (process.Result, error) {
	m.calls = append(m.calls, spec)
	if m.runFn != nil {
		return m.runFn(ctx, spec)
	}
	return process.Result{}, nil
}

func validTestRequest(out io.Writer) backup.MongoRequest {
	return backup.MongoRequest{
		ToolPath:        "/usr/bin/mongodump",
		WorkDir:         "/var/empty",
		Host:            "mongo.local",
		Port:            27017,
		Database:        "testdb",
		Username:        "backup_user",
		AuthDatabase:    "admin",
		CredentialsFile: "/run/secrets/mongo.yaml",
		Topology:        "standalone",
		TLSEnabled:      false,
		Output:          out,
	}
}

// validGzipPayload returns valid gzip bytes containing minimal data.
func validGzipPayload() []byte {
	return []byte{
		0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x03,
		0x03, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
}

func TestMongoRequest_Validation(t *testing.T) {
	runner := &mockMongoRunner{}
	var out bytes.Buffer

	tests := []struct {
		name      string
		modify    func(r *backup.MongoRequest)
		wantField string
	}{
		{
			name: "reject topology other than standalone",
			modify: func(r *backup.MongoRequest) {
				r.Topology = "replica_set"
			},
			wantField: "mongo.topology",
		},
		{
			name: "reject empty topology",
			modify: func(r *backup.MongoRequest) {
				r.Topology = ""
			},
			wantField: "mongo.topology",
		},
		{
			name: "reject TLSEnabled=true before process start",
			modify: func(r *backup.MongoRequest) {
				r.TLSEnabled = true
			},
			wantField: "mongo.tls",
		},
		{
			name: "reject nil output",
			modify: func(r *backup.MongoRequest) {
				r.Output = nil
			},
			wantField: "mongo.output",
		},
		{
			name: "reject relative ToolPath",
			modify: func(r *backup.MongoRequest) {
				r.ToolPath = "mongodump"
			},
			wantField: "mongo.tool_path",
		},
		{
			name: "reject unclean ToolPath",
			modify: func(r *backup.MongoRequest) {
				r.ToolPath = "/usr/bin/../bin/mongodump"
			},
			wantField: "mongo.tool_path",
		},
		{
			name: "reject empty ToolPath",
			modify: func(r *backup.MongoRequest) {
				r.ToolPath = ""
			},
			wantField: "mongo.tool_path",
		},
		{
			name: "reject relative WorkDir",
			modify: func(r *backup.MongoRequest) {
				r.WorkDir = "relative/dir"
			},
			wantField: "mongo.work_dir",
		},
		{
			name: "reject empty WorkDir",
			modify: func(r *backup.MongoRequest) {
				r.WorkDir = ""
			},
			wantField: "mongo.work_dir",
		},
		{
			name: "reject empty Host",
			modify: func(r *backup.MongoRequest) {
				r.Host = ""
			},
			wantField: "mongo.host",
		},
		{
			name: "reject Host with whitespace or slash",
			modify: func(r *backup.MongoRequest) {
				r.Host = "mongo host/invalid"
			},
			wantField: "mongo.host",
		},
		{
			name:      "reject host list syntax",
			modify:    func(r *backup.MongoRequest) { r.Host = "mongo.local,other.local" },
			wantField: "mongo.host",
		},
		{
			name:      "reject non-IP colon host",
			modify:    func(r *backup.MongoRequest) { r.Host = "mongo.local:27017" },
			wantField: "mongo.host",
		},
		{
			name: "reject Port 0",
			modify: func(r *backup.MongoRequest) {
				r.Port = 0
			},
			wantField: "mongo.port",
		},
		{
			name: "reject negative Port",
			modify: func(r *backup.MongoRequest) {
				r.Port = -1
			},
			wantField: "mongo.port",
		},
		{
			name: "reject Port above 65535",
			modify: func(r *backup.MongoRequest) {
				r.Port = 70000
			},
			wantField: "mongo.port",
		},
		{
			name: "reject empty Database",
			modify: func(r *backup.MongoRequest) {
				r.Database = ""
			},
			wantField: "mongo.database",
		},
		{
			name: "reject Database with invalid chars or multiple databases",
			modify: func(r *backup.MongoRequest) {
				r.Database = "db1,db2"
			},
			wantField: "mongo.database",
		},
		{
			name: "reject empty Username",
			modify: func(r *backup.MongoRequest) {
				r.Username = ""
			},
			wantField: "mongo.username",
		},
		{
			name: "reject empty AuthDatabase",
			modify: func(r *backup.MongoRequest) {
				r.AuthDatabase = ""
			},
			wantField: "mongo.auth_database",
		},
		{
			name: "reject relative CredentialsFile",
			modify: func(r *backup.MongoRequest) {
				r.CredentialsFile = "creds.yaml"
			},
			wantField: "mongo.credentials_file",
		},
		{
			name: "reject empty CredentialsFile",
			modify: func(r *backup.MongoRequest) {
				r.CredentialsFile = ""
			},
			wantField: "mongo.credentials_file",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner.calls = nil
			req := validTestRequest(&out)
			tc.modify(&req)

			_, err := backup.ExportMongo(context.Background(), runner, req)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			pe := safeerr.Public(err)
			if pe.Code != safeerr.Invalid {
				t.Errorf("expected code invalid, got %v", pe.Code)
			}
			if pe.Field != tc.wantField {
				t.Errorf("expected field %q, got %q", tc.wantField, pe.Field)
			}
			if len(runner.calls) != 0 {
				t.Errorf("runner must not be called when validation fails, called %d times", len(runner.calls))
			}
		})
	}

	t.Run("reject nil runner", func(t *testing.T) {
		req := validTestRequest(&out)
		_, err := backup.ExportMongo(context.Background(), nil, req)
		if err == nil {
			t.Fatal("expected error for nil runner, got nil")
		}
		pe := safeerr.Public(err)
		if pe.Code != safeerr.Invalid || pe.Field != "mongo.runner" {
			t.Errorf("expected invalid mongo.runner, got %v %q", pe.Code, pe.Field)
		}
	})

	t.Run("reject cancelled context before start", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		runner.calls = nil
		req := validTestRequest(&out)
		_, err := backup.ExportMongo(ctx, runner, req)
		if err == nil {
			t.Fatal("expected error for cancelled context, got nil")
		}
		pe := safeerr.Public(err)
		if pe.Code != safeerr.Unavailable {
			t.Errorf("expected unavailable, got %v", pe.Code)
		}
		if len(runner.calls) != 0 {
			t.Errorf("runner must not be called when context already cancelled")
		}
	})
}

func TestExportMongo_ExactArgumentsAndEnvironment(t *testing.T) {
	runner := &mockMongoRunner{}
	payload := validGzipPayload()

	runner.runFn = func(ctx context.Context, spec process.Spec) (process.Result, error) {
		if len(spec.Args) == 1 && spec.Args[0] == "--version" {
			_, err := spec.Stdout.Write([]byte("mongodump version: 100.18.0\ngit version: deadbeef\n"))
			return process.Result{ExitCode: 0}, err
		}
		// Second call is the actual dump
		_, err := spec.Stdout.Write(payload)
		return process.Result{ExitCode: 0}, err
	}

	var out bytes.Buffer
	req := validTestRequest(&out)
	req.Host = "db.internal"
	req.Port = 27017
	req.Database = "analytics"
	req.Username = "bkp_agent"
	req.AuthDatabase = "admin"
	req.CredentialsFile = "/secrets/mongo-tools.yaml"

	res, err := backup.ExportMongo(context.Background(), runner, req)
	if err != nil {
		t.Fatalf("unexpected ExportMongo error: %v", err)
	}

	if len(runner.calls) != 2 {
		t.Fatalf("expected 2 runner calls (version, dump), got %d", len(runner.calls))
	}

	// 1. Version call
	vCall := runner.calls[0]
	if vCall.Executable != req.ToolPath {
		t.Errorf("version call executable: got %q, want %q", vCall.Executable, req.ToolPath)
	}
	if vCall.Dir != req.WorkDir {
		t.Errorf("version call dir: got %q, want %q", vCall.Dir, req.WorkDir)
	}
	if len(vCall.Args) != 1 || vCall.Args[0] != "--version" {
		t.Errorf("version call args: got %v, want [--version]", vCall.Args)
	}
	if len(vCall.Env) != 0 {
		t.Errorf("version call env should be empty, got %v", vCall.Env)
	}

	// 2. Dump call
	dCall := runner.calls[1]
	if dCall.Executable != req.ToolPath {
		t.Errorf("dump call executable: got %q, want %q", dCall.Executable, req.ToolPath)
	}
	if dCall.Dir != req.WorkDir {
		t.Errorf("dump call dir: got %q, want %q", dCall.Dir, req.WorkDir)
	}
	if len(dCall.Env) != 0 {
		t.Errorf("dump call env should not contain secrets, got %v", dCall.Env)
	}

	// Expected exact arguments:
	expectedArgs := []string{
		"--config=/secrets/mongo-tools.yaml",
		"--host=db.internal:27017",
		"--username=bkp_agent",
		"--authenticationDatabase=admin",
		"--db=analytics",
		"--archive",
		"--gzip",
	}

	if len(dCall.Args) != len(expectedArgs) {
		t.Fatalf("dump call args length mismatch: got %v, want %v", dCall.Args, expectedArgs)
	}
	for i, arg := range dCall.Args {
		if arg != expectedArgs[i] {
			t.Errorf("arg[%d]: got %q, want %q", i, arg, expectedArgs[i])
		}
	}

	// Assert no --oplog
	for _, arg := range dCall.Args {
		if strings.Contains(arg, "oplog") {
			t.Errorf("args must not contain --oplog: found %q", arg)
		}
		if strings.Contains(arg, "password") || strings.Contains(arg, "uri") {
			t.Errorf("args must not contain password or uri: found %q", arg)
		}
	}

	// Check result fields
	if res.ToolVersion != "100.18.0" {
		t.Errorf("expected ToolVersion 100.18.0, got %q", res.ToolVersion)
	}
	if res.Consistency != backup.MongoLiveNotGuaranteed {
		t.Errorf("expected Consistency %q, got %q", backup.MongoLiveNotGuaranteed, res.Consistency)
	}
	if res.PlaintextBytes != int64(len(payload)) {
		t.Errorf("expected PlaintextBytes %d, got %d", len(payload), res.PlaintextBytes)
	}
	if res.CapturedFrom.IsZero() || res.CapturedTo.IsZero() || res.CapturedTo.Before(res.CapturedFrom) {
		t.Errorf("invalid capture timestamps: from=%v to=%v", res.CapturedFrom, res.CapturedTo)
	}
	if !bytes.Equal(out.Bytes(), payload) {
		t.Errorf("output bytes mismatch: got %v, want %v", out.Bytes(), payload)
	}
}

func TestExportMongo_VersionParsing(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantVer string
		wantErr bool
	}{
		{
			name:    "standard database tools version output",
			input:   "mongodump version: 100.18.0\ngit version: 52ba5332636\nGo version: go1.21.0\n",
			wantVer: "100.18.0",
		},
		{
			name:    "version without colon",
			input:   "mongodump version 100.18.0\n",
			wantVer: "100.18.0",
		},
		{
			name:    "pure version string",
			input:   "100.18.0\n",
			wantErr: true,
		},
		{name: "wrong binary output", input: "Permission denied\n", wantErr: true},
		{
			name:    "prerelease version",
			input:   "mongodump version: 100.18.0-rc1\n",
			wantVer: "100.18.0-rc1",
		},
		{
			name:    "empty string",
			input:   "",
			wantErr: true,
		},
		{
			name:    "whitespace only",
			input:   "   \n\t  \n",
			wantErr: true,
		},
		{name: "invalid version characters", input: "mongodump version: 100.18.0;error\n", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ver, err := backup.ParseMongoVersion(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got version %q", tc.input, ver)
				}
				pe := safeerr.Public(err)
				if pe.Code != safeerr.Unavailable {
					t.Errorf("expected unavailable code, got %v", pe.Code)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ver != tc.wantVer {
				t.Errorf("got version %q, want %q", ver, tc.wantVer)
			}
		})
	}

	t.Run("runner failure on version query", func(t *testing.T) {
		runner := &mockMongoRunner{
			runFn: func(ctx context.Context, spec process.Spec) (process.Result, error) {
				return process.Result{ExitCode: 1}, errors.New("exec error")
			},
		}
		var out bytes.Buffer
		req := validTestRequest(&out)
		_, err := backup.ExportMongo(context.Background(), runner, req)
		if err == nil {
			t.Fatal("expected error when version query fails, got nil")
		}
		pe := safeerr.Public(err)
		if pe.Code != safeerr.Unavailable || pe.Field != "mongo.version" {
			t.Errorf("expected unavailable mongo.version, got %v %q", pe.Code, pe.Field)
		}
	})
}

func TestExportMongo_GzipHeaderAndStreamValidation(t *testing.T) {
	t.Run("non-gzip format rejected without forwarding bytes", func(t *testing.T) {
		runner := &mockMongoRunner{
			runFn: func(ctx context.Context, spec process.Spec) (process.Result, error) {
				if len(spec.Args) == 1 && spec.Args[0] == "--version" {
					_, _ = spec.Stdout.Write([]byte("mongodump version: 100.18.0\n"))
					return process.Result{ExitCode: 0}, nil
				}
				// Output error message instead of gzip
				_, err := spec.Stdout.Write([]byte("error connecting to host: connection refused\n"))
				return process.Result{ExitCode: 0}, err
			},
		}
		var out bytes.Buffer
		req := validTestRequest(&out)
		_, err := backup.ExportMongo(context.Background(), runner, req)
		if err == nil {
			t.Fatal("expected error on non-gzip stream, got nil")
		}
		pe := safeerr.Public(err)
		if pe.Code != safeerr.Unavailable || pe.Field != "mongo.format" {
			t.Errorf("expected unavailable mongo.format, got %v %q", pe.Code, pe.Field)
		}
		if out.Len() != 0 {
			t.Errorf("must not forward any bytes to output on wrong format, wrote %d bytes", out.Len())
		}
	})

	t.Run("first byte 0x1f but second byte non-0x8b rejected", func(t *testing.T) {
		runner := &mockMongoRunner{
			runFn: func(ctx context.Context, spec process.Spec) (process.Result, error) {
				if len(spec.Args) == 1 && spec.Args[0] == "--version" {
					_, _ = spec.Stdout.Write([]byte("mongodump version: 100.18.0\n"))
					return process.Result{ExitCode: 0}, nil
				}
				_, err := spec.Stdout.Write([]byte{0x1f, 0x00, 0x00, 0x00})
				return process.Result{ExitCode: 0}, err
			},
		}
		var out bytes.Buffer
		req := validTestRequest(&out)
		_, err := backup.ExportMongo(context.Background(), runner, req)
		if err == nil {
			t.Fatal("expected error on invalid magic byte, got nil")
		}
		pe := safeerr.Public(err)
		if pe.Code != safeerr.Unavailable || pe.Field != "mongo.format" {
			t.Errorf("expected unavailable mongo.format, got %v %q", pe.Code, pe.Field)
		}
		if out.Len() != 0 {
			t.Errorf("must not forward any bytes on invalid magic byte, wrote %d bytes", out.Len())
		}
	})

	t.Run("single byte 0x1f followed by EOF rejected", func(t *testing.T) {
		runner := &mockMongoRunner{
			runFn: func(ctx context.Context, spec process.Spec) (process.Result, error) {
				if len(spec.Args) == 1 && spec.Args[0] == "--version" {
					_, _ = spec.Stdout.Write([]byte("mongodump version: 100.18.0\n"))
					return process.Result{ExitCode: 0}, nil
				}
				_, err := spec.Stdout.Write([]byte{0x1f})
				return process.Result{ExitCode: 0}, err
			},
		}
		var out bytes.Buffer
		req := validTestRequest(&out)
		_, err := backup.ExportMongo(context.Background(), runner, req)
		if err == nil {
			t.Fatal("expected error on truncated header, got nil")
		}
		pe := safeerr.Public(err)
		if pe.Code != safeerr.Unavailable {
			t.Errorf("expected unavailable code, got %v", pe.Code)
		}
		if out.Len() != 0 {
			t.Errorf("must not forward any bytes on truncated header, wrote %d bytes", out.Len())
		}
	})

	t.Run("empty dump rejected even with exit 0", func(t *testing.T) {
		runner := &mockMongoRunner{
			runFn: func(ctx context.Context, spec process.Spec) (process.Result, error) {
				if len(spec.Args) == 1 && spec.Args[0] == "--version" {
					_, _ = spec.Stdout.Write([]byte("mongodump version: 100.18.0\n"))
					return process.Result{ExitCode: 0}, nil
				}
				// 0 bytes written
				return process.Result{ExitCode: 0}, nil
			},
		}
		var out bytes.Buffer
		req := validTestRequest(&out)
		_, err := backup.ExportMongo(context.Background(), runner, req)
		if err == nil {
			t.Fatal("expected error on empty dump, got nil")
		}
		pe := safeerr.Public(err)
		if pe.Code != safeerr.Unavailable || pe.Field != "mongo.dump" {
			t.Errorf("expected unavailable mongo.dump, got %v %q", pe.Code, pe.Field)
		}
	})

	t.Run("two byte gzip magic rejected even with exit 0", func(t *testing.T) {
		runner := &mockMongoRunner{runFn: func(_ context.Context, spec process.Spec) (process.Result, error) {
			if len(spec.Args) == 1 && spec.Args[0] == "--version" {
				_, _ = spec.Stdout.Write([]byte("mongodump version: 100.18.0\n"))
				return process.Result{ExitCode: 0}, nil
			}
			_, _ = spec.Stdout.Write([]byte{0x1f, 0x8b})
			return process.Result{ExitCode: 0}, nil
		}}
		var out bytes.Buffer
		_, err := backup.ExportMongo(context.Background(), runner, validTestRequest(&out))
		if pe := safeerr.Public(err); pe.Code != safeerr.Unavailable || pe.Field != "mongo.dump" {
			t.Fatalf("expected unavailable mongo.dump, got %v %q", pe.Code, pe.Field)
		}
	})

	t.Run("nonzero exit code rejected even if data written", func(t *testing.T) {
		payload := validGzipPayload()
		runner := &mockMongoRunner{
			runFn: func(ctx context.Context, spec process.Spec) (process.Result, error) {
				if len(spec.Args) == 1 && spec.Args[0] == "--version" {
					_, _ = spec.Stdout.Write([]byte("mongodump version: 100.18.0\n"))
					return process.Result{ExitCode: 0}, nil
				}
				_, _ = spec.Stdout.Write(payload)
				return process.Result{ExitCode: 1}, errors.New("process exited 1")
			},
		}
		var out bytes.Buffer
		req := validTestRequest(&out)
		_, err := backup.ExportMongo(context.Background(), runner, req)
		if err == nil {
			t.Fatal("expected error on nonzero exit code, got nil")
		}
		pe := safeerr.Public(err)
		if pe.Code != safeerr.Unavailable || pe.Field != "mongo.dump" {
			t.Errorf("expected unavailable mongo.dump, got %v %q", pe.Code, pe.Field)
		}
	})

	t.Run("chunked write with header split across 1-byte writes", func(t *testing.T) {
		runner := &mockMongoRunner{
			runFn: func(ctx context.Context, spec process.Spec) (process.Result, error) {
				if len(spec.Args) == 1 && spec.Args[0] == "--version" {
					_, _ = spec.Stdout.Write([]byte("mongodump version: 100.18.0\n"))
					return process.Result{ExitCode: 0}, nil
				}
				// Write 0x1f in write 1
				if _, err := spec.Stdout.Write([]byte{0x1f}); err != nil {
					return process.Result{ExitCode: -1}, err
				}
				// Write 0x8b and rest in write 2
				rest := validGzipPayload()[1:]
				if _, err := spec.Stdout.Write(rest); err != nil {
					return process.Result{ExitCode: -1}, err
				}
				return process.Result{ExitCode: 0}, nil
			},
		}
		var out bytes.Buffer
		req := validTestRequest(&out)
		res, err := backup.ExportMongo(context.Background(), runner, req)
		if err != nil {
			t.Fatalf("unexpected error on chunked header write: %v", err)
		}
		if res.PlaintextBytes != int64(len(validGzipPayload())) {
			t.Errorf("expected %d bytes, got %d", len(validGzipPayload()), res.PlaintextBytes)
		}
		expected := validGzipPayload()
		if !bytes.Equal(out.Bytes(), expected) {
			t.Errorf("expected %v, got %v", expected, out.Bytes())
		}
	})
}

type failWriter struct {
	failAfter int
	written   int
}

type shortMongoWriter struct{ writes int }

func (w *shortMongoWriter) Write(p []byte) (int, error) {
	w.writes++
	return 0, nil
}

func TestExportMongo_ShortOutputWrite(t *testing.T) {
	for _, splitHeader := range []bool{false, true} {
		t.Run(map[bool]string{false: "single write", true: "split header"}[splitHeader], func(t *testing.T) {
			runner := &mockMongoRunner{runFn: func(_ context.Context, spec process.Spec) (process.Result, error) {
				if len(spec.Args) == 1 && spec.Args[0] == "--version" {
					_, _ = spec.Stdout.Write([]byte("mongodump version: 100.18.0\n"))
					return process.Result{ExitCode: 0}, nil
				}
				payload := validGzipPayload()
				if splitHeader {
					_, _ = spec.Stdout.Write(payload[:1])
					_, _ = spec.Stdout.Write(payload[1:])
				} else {
					_, _ = spec.Stdout.Write(payload)
				}
				return process.Result{ExitCode: 0}, nil
			}}
			writer := &shortMongoWriter{}
			_, err := backup.ExportMongo(context.Background(), runner, validTestRequest(writer))
			if pe := safeerr.Public(err); pe.Code != safeerr.Unavailable || pe.Field != "mongo.output" {
				t.Fatalf("expected unavailable mongo.output, got %v %q", pe.Code, pe.Field)
			}
			if splitHeader && writer.writes != 1 {
				t.Fatalf("expected output to stop after short header write, got %d writes", writer.writes)
			}
		})
	}
}

func TestExportMongo_BoundedVersionOutput(t *testing.T) {
	var versionWriteBytes int
	var versionWriteErr error
	runner := &mockMongoRunner{runFn: func(_ context.Context, spec process.Spec) (process.Result, error) {
		n, err := spec.Stdout.Write([]byte("mongodump version: " + strings.Repeat("a", 10000)))
		versionWriteBytes, versionWriteErr = n, err
		return process.Result{ExitCode: 0}, err
	}}
	var out bytes.Buffer
	_, err := backup.ExportMongo(context.Background(), runner, validTestRequest(&out))
	if pe := safeerr.Public(err); pe.Code != safeerr.Unavailable || pe.Field != "mongo.version" {
		t.Fatalf("expected unavailable mongo.version, got %v %q", pe.Code, pe.Field)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("oversized version output must stop before dump, got %d calls", len(runner.calls))
	}
	if versionWriteErr == nil || versionWriteBytes > 4096 {
		t.Fatalf("version writer must stop at 4096 bytes, wrote %d with error %v", versionWriteBytes, versionWriteErr)
	}
}

func (f *failWriter) Write(p []byte) (int, error) {
	if f.written+len(p) > f.failAfter {
		return 0, errors.New("disk full / write error")
	}
	f.written += len(p)
	return len(p), nil
}

func TestExportMongo_WriterFailure(t *testing.T) {
	payload := validGzipPayload()
	runner := &mockMongoRunner{
		runFn: func(ctx context.Context, spec process.Spec) (process.Result, error) {
			if len(spec.Args) == 1 && spec.Args[0] == "--version" {
				_, _ = spec.Stdout.Write([]byte("mongodump version: 100.18.0\n"))
				return process.Result{ExitCode: 0}, nil
			}
			_, err := spec.Stdout.Write(payload)
			if err != nil {
				return process.Result{ExitCode: -1}, err
			}
			return process.Result{ExitCode: 0}, nil
		},
	}

	fw := &failWriter{failAfter: 0}
	req := validTestRequest(fw)
	_, err := backup.ExportMongo(context.Background(), runner, req)
	if err == nil {
		t.Fatal("expected error when output writer fails, got nil")
	}
	pe := safeerr.Public(err)
	if pe.Code != safeerr.Unavailable || pe.Field != "mongo.output" {
		t.Errorf("expected unavailable mongo.output, got %v %q", pe.Code, pe.Field)
	}
}

func TestExportMongo_Cancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	runner := &mockMongoRunner{
		runFn: func(c context.Context, spec process.Spec) (process.Result, error) {
			if len(spec.Args) == 1 && spec.Args[0] == "--version" {
				_, _ = spec.Stdout.Write([]byte("mongodump version: 100.18.0\n"))
				return process.Result{ExitCode: 0}, nil
			}
			cancel()
			return process.Result{ExitCode: -1, Cancelled: true}, context.Canceled
		},
	}

	var out bytes.Buffer
	req := validTestRequest(&out)
	_, err := backup.ExportMongo(ctx, runner, req)
	if err == nil {
		t.Fatal("expected error on cancelled dump, got nil")
	}
	pe := safeerr.Public(err)
	if pe.Code != safeerr.Unavailable || pe.Field != "mongo.context" {
		t.Errorf("expected unavailable mongo.context, got %v %q", pe.Code, pe.Field)
	}
}

func TestExportMongo_StderrRedaction(t *testing.T) {
	sensitiveStderr := "sensitive secret uri: mongodb://admin:P@ssword123@mongo:27017/admin?authSource=admin"
	runner := &mockMongoRunner{
		runFn: func(ctx context.Context, spec process.Spec) (process.Result, error) {
			if len(spec.Args) == 1 && spec.Args[0] == "--version" {
				_, _ = spec.Stdout.Write([]byte("mongodump version: 100.18.0\n"))
				return process.Result{ExitCode: 0}, nil
			}
			return process.Result{ExitCode: 1, StderrBytes: int64(len(sensitiveStderr))}, errors.New(sensitiveStderr)
		},
	}

	var out bytes.Buffer
	req := validTestRequest(&out)
	_, err := backup.ExportMongo(context.Background(), runner, req)
	if err == nil {
		t.Fatal("expected error on failure, got nil")
	}
	// Assert error string never contains the sensitive text
	errStr := err.Error()
	if strings.Contains(errStr, "P@ssword123") || strings.Contains(errStr, "mongodb://") || strings.Contains(errStr, "sensitive") {
		t.Fatalf("sensitive stderr leaked in error string: %q", errStr)
	}
	pe := safeerr.Public(err)
	if pe.Code != safeerr.Unavailable {
		t.Errorf("expected unavailable safe code, got %v", pe.Code)
	}
}

func TestExportMongo_RealProcessRunnerHelper(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "bkp-mongo-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	// Create a fake mongodump script that behaves like mongodump
	scriptPath := filepath.Join(dir, "mongodump")
	scriptContent := `#!/bin/sh
if [ "$1" = "--version" ]; then
    echo "mongodump version: 100.18.0"
    exit 0
fi

# Check for --archive and --gzip
has_archive=0
has_gzip=0
for arg in "$@"; do
    case "$arg" in
        --archive) has_archive=1 ;;
        --gzip) has_gzip=1 ;;
        --oplog) echo "unexpected oplog flag" >&2; exit 2 ;;
    esac
done

if [ "$has_archive" -ne 1 ] || [ "$has_gzip" -ne 1 ]; then
    echo "missing archive or gzip" >&2
    exit 3
fi

# Emit valid gzip bytes
printf '\037\213\010\000\000\000\000\000\000\003\003\000\000\000\000\000\000\000\000\000'
exit 0
`
	if err := os.WriteFile(scriptPath, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}

	realRunner := process.Runner{
		AllowedExecutables: []string{scriptPath},
	}

	credsFile := filepath.Join(dir, "creds.yaml")
	if err := os.WriteFile(credsFile, []byte("password: dummy\n"), 0600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	req := backup.MongoRequest{
		ToolPath:        scriptPath,
		WorkDir:         dir,
		Host:            "127.0.0.1",
		Port:            27017,
		Database:        "testdb",
		Username:        "backup_user",
		AuthDatabase:    "admin",
		CredentialsFile: credsFile,
		Topology:        "standalone",
		TLSEnabled:      false,
		Output:          &out,
	}

	res, err := backup.ExportMongo(context.Background(), realRunner, req)
	if err != nil {
		t.Fatalf("ExportMongo with real process.Runner failed: %v", err)
	}

	if res.ToolVersion != "100.18.0" {
		t.Errorf("expected ToolVersion 100.18.0, got %q", res.ToolVersion)
	}
	if res.Consistency != backup.MongoLiveNotGuaranteed {
		t.Errorf("expected consistency %q, got %q", backup.MongoLiveNotGuaranteed, res.Consistency)
	}
	if res.PlaintextBytes != 20 {
		t.Errorf("expected 20 plaintext bytes, got %d", res.PlaintextBytes)
	}
	if out.Len() != 20 {
		t.Errorf("expected 20 bytes written to output, got %d", out.Len())
	}

	// Test real runner failure when script exits nonzero
	failingScriptPath := filepath.Join(dir, "mongodump_fail")
	failingScript := `#!/bin/sh
if [ "$1" = "--version" ]; then
    echo "mongodump version: 100.18.0"
    exit 0
fi
echo "auth failed: bad secret" >&2
exit 1
`
	if err := os.WriteFile(failingScriptPath, []byte(failingScript), 0755); err != nil {
		t.Fatal(err)
	}

	failRunner := process.Runner{
		AllowedExecutables: []string{failingScriptPath},
	}
	req.ToolPath = failingScriptPath
	var failOut bytes.Buffer
	req.Output = &failOut

	_, err = backup.ExportMongo(context.Background(), failRunner, req)
	if err == nil {
		t.Fatal("expected error with failing real runner, got nil")
	}
	if strings.Contains(err.Error(), "bad secret") {
		t.Fatalf("secret leaked in error: %v", err)
	}
	pe := safeerr.Public(err)
	if pe.Code != safeerr.Unavailable {
		t.Errorf("expected unavailable, got %v", pe.Code)
	}
}
