//go:build linux

package integration

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

//go:embed backup_acceptance_linux.sh
var backupAcceptanceScript string

var privateRemotePath = regexp.MustCompile(`^/[A-Za-z0-9_./-]+$`)
var uploadName = regexp.MustCompile(`^acceptance-upload\.[A-Za-z0-9]{8}$`)

// TestBackupAcceptance is deliberately separate from the T01 tool matrix. Its
// private server-side directory contains pg.yaml, mongo.yaml, identity,
// and an executable age CLI. Configs mount at /fixture-private and point their
// state, staging, logs and socket into /acceptance. The directory also contains private
// credentials and signing key referenced by each config. It is never copied
// back or printed. The controller prepares it outside the repository.
func TestBackupAcceptance(t *testing.T) {
	sshConfig := os.Getenv("BKPLIGHT_FIXTURE_SSH_CONFIG")
	remoteDir := os.Getenv("BKPLIGHT_ACCEPTANCE_REMOTE_DIR")
	if sshConfig == "" && remoteDir == "" {
		t.Skip("integrated disposable fixture disabled")
	}
	if !filepath.IsAbs(sshConfig) || !privateRemotePath.MatchString(remoteDir) || filepath.Clean(remoteDir) != remoteDir || strings.Contains(remoteDir, "..") || remoteDir == "/" {
		t.Fatal("acceptance requires an absolute SSH config and safe absolute remote directory")
	}
	if info, err := os.Stat(sshConfig); err != nil || !info.Mode().IsRegular() {
		t.Fatal("acceptance SSH config is unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	// TestMain builds the current BkpLight binary in the native Linux workspace.
	ssh := func(remoteCommand string, input *os.File) (string, error) {
		cmd := exec.CommandContext(ctx, "ssh", "-T", "-F", sshConfig, "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=8", "bkl-m02-stage", remoteCommand)
		cmd.Stdin = input
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			// Remote tool stderr can contain connection or credential details.
			return "", fmt.Errorf("acceptance remote step failed: %w", err)
		}
		return strings.TrimSpace(stdout.String()), nil
	}
	// The remote host verifies ownership before creating a unique test-owned
	// upload directory. Never overwrite a fixed fixture path.
	uploadDir, err := ssh("umask 077; test -d "+remoteDir+" && test ! -L "+remoteDir+" && test -O "+remoteDir+" && test \"$(stat -c %a "+remoteDir+")\" = 700 && mktemp -d "+remoteDir+"/acceptance-upload.XXXXXXXX", nil)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(uploadDir) != remoteDir || !uploadName.MatchString(filepath.Base(uploadDir)) {
		t.Fatal("invalid private upload directory returned by fixture")
	}
	remoteBinary := uploadDir + "/bkplight"
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cleanupCancel()
		cleanup := exec.CommandContext(cleanupCtx, "ssh", "-T", "-F", sshConfig, "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=8", "bkl-m02-stage", "rm -f -- "+remoteBinary+" && rmdir -- "+uploadDir)
		_ = cleanup.Run()
	}()
	file, err := os.Open(binary)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := ssh("umask 077; cat > "+remoteBinary+" && chmod 700 "+remoteBinary, file); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "ssh", "-T", "-F", sshConfig, "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=8", "bkl-m02-stage", "timeout 320 bash -s -- "+remoteDir+" "+uploadDir)
	cmd.Stdin = strings.NewReader(backupAcceptanceScript)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		// The script writes only fixed progress markers to stdout. Keep tool
		// diagnostics on the private host, but surface the failing stage/line.
		progress := stdout.String()
		if len(progress) > 2048 {
			progress = progress[:2048]
		}
		t.Fatalf("integrated acceptance failed (%v); progress: %q; remote diagnostics were suppressed", err, progress)
	}
	if !strings.HasSuffix(stdout.String(), "integrated acceptance passed\n") {
		t.Fatal("integrated acceptance completion marker missing")
	}
	t.Log(strings.TrimSpace(stdout.String()))
}
