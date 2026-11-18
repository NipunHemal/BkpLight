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
	"strings"
	"testing"
	"time"
)

//go:embed backup_edge_acceptance_linux.sh
var backupEdgeAcceptanceScript string

// TestBackupEdgeAcceptance exercises live MongoDB writes and an exhausted,
// test-owned tmpfs on the opt-in disposable Docker fixture. It uploads only a
// freshly built BkpLight binary; no fixture secret leaves the server.
func TestBackupEdgeAcceptance(t *testing.T) {
	sshConfig := os.Getenv("BKPLIGHT_FIXTURE_SSH_CONFIG")
	remoteDir := os.Getenv("BKPLIGHT_ACCEPTANCE_REMOTE_DIR")
	if sshConfig == "" && remoteDir == "" {
		t.Skip("integrated disposable fixture disabled")
	}
	if !filepath.IsAbs(sshConfig) || !privateRemotePath.MatchString(remoteDir) || filepath.Clean(remoteDir) != remoteDir || strings.Contains(remoteDir, "..") || remoteDir == "/" {
		t.Fatal("edge acceptance requires an absolute SSH config and safe absolute remote directory")
	}
	if info, err := os.Stat(sshConfig); err != nil || !info.Mode().IsRegular() {
		t.Fatal("edge acceptance SSH config is unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	ssh := func(remoteCommand string, input *os.File) (string, error) {
		cmd := exec.CommandContext(ctx, "ssh", "-T", "-F", sshConfig, "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=8", "bkl-m02-stage", remoteCommand)
		cmd.Stdin = input
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("edge acceptance remote step failed: %w", err)
		}
		return strings.TrimSpace(stdout.String()), nil
	}
	uploadDir, err := ssh("umask 077; test -d "+remoteDir+" && test ! -L "+remoteDir+" && test -O "+remoteDir+" && test \"$(stat -c %a "+remoteDir+")\" = 700 && mktemp -d "+remoteDir+"/acceptance-upload.XXXXXXXX", nil)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(uploadDir) != remoteDir || !uploadName.MatchString(filepath.Base(uploadDir)) {
		t.Fatal("invalid private edge upload directory returned by fixture")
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
	cmd := exec.CommandContext(ctx, "ssh", "-T", "-F", sshConfig, "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=8", "bkl-m02-stage", "timeout 400 bash -s -- "+remoteDir+" "+uploadDir)
	cmd.Stdin = strings.NewReader(backupEdgeAcceptanceScript)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		progress := stdout.String()
		if len(progress) > 2048 {
			progress = progress[:2048]
		}
		t.Fatalf("edge acceptance failed (%v); progress: %q; remote diagnostics suppressed", err, progress)
	}
	if !strings.HasSuffix(stdout.String(), "edge acceptance passed\n") {
		t.Fatal("edge acceptance completion marker missing")
	}
	t.Log(strings.TrimSpace(stdout.String()))
}
