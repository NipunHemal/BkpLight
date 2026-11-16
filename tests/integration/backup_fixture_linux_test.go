package integration

import (
	"bytes"
	"context"
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

//go:embed backup_fixture_linux.sh
var backupFixtureScript string

func TestBackupFixture(t *testing.T) {
	config := os.Getenv("BKPLIGHT_FIXTURE_SSH_CONFIG")
	if config == "" {
		t.Skip("disposable database fixture disabled; set BKPLIGHT_FIXTURE_SSH_CONFIG")
	}
	if !filepath.IsAbs(config) {
		t.Fatal("BKPLIGHT_FIXTURE_SSH_CONFIG must be an absolute path")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 140*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", "-T", "-F", config, "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=8",
		"bkl-m02-stage", "timeout 125 bash -s")
	cmd.Stdin = strings.NewReader(backupFixtureScript)
	var output bytes.Buffer
	cmd.Stdout = &output // The remote script reserves stdout for non-secret evidence.
	if err := cmd.Run(); err != nil {
		t.Fatalf("fixture checks failed (%v)\n%s", err, output.String())
	}
	if !strings.HasSuffix(output.String(), "fixture checks passed\n") {
		t.Fatalf("fixture completion marker missing\n%s", output.String())
	}
	t.Log(output.String())
}
