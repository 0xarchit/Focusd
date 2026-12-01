//go:build windows

package system

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func installerHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func TestVerifiedInstallerStageRejectsBadHashAndOversize(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	for _, test := range []struct {
		content string
		hash    string
		limit   int64
	}{{"wrong", installerHash("wanted"), 20}, {"too large", installerHash("too large"), 3}} {
		if stage, err := StageVerifiedInstaller(strings.NewReader(test.content), test.hash, test.limit); err == nil || stage != nil {
			t.Fatalf("invalid installer accepted: stage=%v err=%v", stage, err)
		}
	}
	stages, err := filepath.Glob(filepath.Join(GetInstallDir(), "updates", "stage-*"))
	if err != nil || len(stages) != 0 {
		t.Fatalf("failed stages remain=%v err=%v", stages, err)
	}
}

func installerArchive(t *testing.T, name, content string, mode os.FileMode, extra bool) string {
	t.Helper()
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	header := &zip.FileHeader{Name: name, Method: zip.Deflate}
	header.SetMode(mode)
	entry, err := archive.CreateHeader(header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if extra {
		if _, err := archive.Create("unrelated.exe"); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return data.String()
}

func TestVerifiedInstallerZIPStagesLockedImage(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	archive := installerArchive(t, installerFilename, "installer", 0644, false)
	stage, err := StageVerifiedInstallerZIP(strings.NewReader(archive), installerHash(archive), 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	data, err := os.ReadFile(stage.path)
	if err != nil || string(data) != "installer" {
		t.Fatalf("staged image=%q err=%v", data, err)
	}
	if err := os.Remove(stage.path); err == nil {
		t.Fatal("verified image permitted deletion")
	}
}

func TestVerifiedInstallerZIPRejectsInvalidPackages(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	valid := installerArchive(t, installerFilename, "installer", 0644, false)
	for _, test := range []struct {
		name, data, checksum string
		limit                int64
	}{
		{"checksum mismatch", valid, installerHash("wrong"), 1024},
		{"download too large", valid, installerHash(valid), 10},
		{"malformed ZIP", "not a ZIP", "", 1024},
		{"nested path", installerArchive(t, "subdir/"+installerFilename, "installer", 0644, false), "", 1024},
		{"symbolic link", installerArchive(t, installerFilename, "target", os.ModeSymlink|0777, false), "", 1024},
		{"extra payload", installerArchive(t, installerFilename, "installer", 0644, true), "", 1024},
		{"empty installer", installerArchive(t, installerFilename, "", 0644, false), "", 1024},
		{"expanded installer too large", installerArchive(t, installerFilename, strings.Repeat("x", 1025), 0644, false), "", 1024},
	} {
		t.Run(test.name, func(t *testing.T) {
			checksum := test.checksum
			if checksum == "" {
				checksum = installerHash(test.data)
			}
			stage, err := StageVerifiedInstallerZIP(strings.NewReader(test.data), checksum, test.limit)
			if stage != nil {
				stage.Close()
			}
			if err == nil || stage != nil {
				t.Fatalf("invalid ZIP accepted: stage=%v err=%v", stage, err)
			}
		})
	}
	stages, err := filepath.Glob(filepath.Join(GetInstallDir(), "updates", "stage-*"))
	if err != nil || len(stages) != 0 {
		t.Fatalf("failed stages remain=%v err=%v", stages, err)
	}
}

func TestVerifiedInstallerStageDeniesWriteAndDeleteUntilClosed(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	stage, err := StageVerifiedInstaller(strings.NewReader("installer"), installerHash("installer"), 20)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	if file, err := os.OpenFile(stage.path, os.O_WRONLY|os.O_TRUNC, 0); err == nil {
		file.Close()
		t.Fatal("verified image permitted writing")
	}
	if err := os.Remove(stage.path); err == nil {
		t.Fatal("verified image permitted deletion")
	}
	if err := CleanupUpdateStages(filepath.Dir(stage.directory)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage.path); err != nil {
		t.Fatalf("cleanup deleted active locked stage: %v", err)
	}
	if err := stage.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage.directory); !os.IsNotExist(err) {
		t.Fatalf("aborted stage still exists: %v", err)
	}
}

func TestCompletedUpdateStageCleanupLeavesUnknownContents(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	stage, err := StageVerifiedInstaller(strings.NewReader("installer"), installerHash("installer"), 20)
	if err != nil {
		t.Fatal(err)
	}
	stage.file.Close()
	stage.file = nil
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stage.directory, old, old); err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(stage.directory, "unrelated.txt")
	if err := os.WriteFile(unknown, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := CleanupUpdateStages(filepath.Dir(stage.directory)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Fatalf("cleanup removed unknown contents: %v", err)
	}
	if err := os.Remove(unknown); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stage.directory, old, old); err != nil {
		t.Fatal(err)
	}
	if err := CleanupUpdateStages(filepath.Dir(stage.directory)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage.directory); !os.IsNotExist(err) {
		t.Fatalf("completed stage remains: %v", err)
	}
}

func TestInstallerChildInheritsVerificationLock(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	stage, err := StageVerifiedInstaller(strings.NewReader("installer"), installerHash("installer"), 20)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()

	// findstr waits for stdin and does not use the staged file itself. Any lock
	// remaining after the parent closes its copy therefore belongs to the child.
	child := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "findstr.exe"), ".")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := startWithInstallerLock(child, stage.file); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	stage.launched = true
	if err := stage.Close(); err != nil {
		t.Fatal(err)
	}

	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stage.directory, old, old); err != nil {
		t.Fatal(err)
	}
	if file, err := os.OpenFile(stage.path, os.O_WRONLY, 0); err == nil {
		file.Close()
		t.Fatal("child permitted writing to the verified installer")
	}
	if err := CleanupUpdateStages(filepath.Dir(stage.directory)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage.path); err != nil {
		t.Fatalf("cleanup did not preserve the child's locked installer: %v", err)
	}

	if _, err := stdin.Write([]byte("done\r\n")); err != nil {
		t.Fatal(err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := CleanupUpdateStages(filepath.Dir(stage.directory)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage.directory); !os.IsNotExist(err) {
		t.Fatalf("completed stage remains after child exit: %v", err)
	}
}
