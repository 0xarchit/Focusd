//go:build windows

package system

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// StagedInstaller holds the verified image open until Windows hands the same
// read-only sharing lock to the installer process.
type StagedInstaller struct {
	path      string
	directory string
	file      *os.File
	launched  bool
}

// StageVerifiedInstaller bounds the download and publishes only verified bytes
// beneath a private, uniquely named directory in this user's Focusd profile.
func StageVerifiedInstaller(reader io.Reader, expectedSHA string, maxBytes int64) (*StagedInstaller, error) {
	if len(expectedSHA) != sha256.Size*2 {
		return nil, fmt.Errorf("invalid installer checksum")
	}
	if _, err := hex.DecodeString(expectedSHA); err != nil || maxBytes < 1 {
		return nil, fmt.Errorf("invalid installer checksum or size limit")
	}
	root := GetInstallDir()
	if root == "" {
		return nil, fmt.Errorf("APPDATA environment variable not set")
	}
	updates := filepath.Join(root, "updates")
	if err := ensurePrivateFileParent(filepath.Join(updates, "placeholder")); err != nil {
		return nil, err
	}
	if err := CleanupUpdateStages(updates); err != nil {
		return nil, fmt.Errorf("clean completed update stages: %w", err)
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	directory := filepath.Join(updates, "stage-"+hex.EncodeToString(nonce[:]))
	if err := createPrivateUpdateDirectory(directory); err != nil {
		return nil, err
	}
	expectedSHA = strings.ToLower(expectedSHA)
	stage := &StagedInstaller{path: filepath.Join(directory, "focusd_setup.exe"), directory: directory}
	if err := WritePrivateFileAtomic(stage.path, func(writer io.Writer) error {
		hash := sha256.New()
		written, err := io.Copy(io.MultiWriter(writer, hash), io.LimitReader(reader, maxBytes+1))
		if err != nil {
			return fmt.Errorf("write installer: %w", err)
		}
		if written > maxBytes {
			return fmt.Errorf("installer exceeds %d byte limit", maxBytes)
		}
		actual := hex.EncodeToString(hash.Sum(nil))
		if actual != expectedSHA {
			return fmt.Errorf("installer checksum mismatch")
		}
		return nil
	}); err != nil {
		stage.Close()
		return nil, err
	}
	file, err := lockVerifiedInstaller(stage.path, expectedSHA)
	if err != nil {
		stage.Close()
		return nil, err
	}
	stage.file = file
	return stage, nil
}

// CleanupUpdateStages removes only recognized files from prior operation
// directories. An image locked by verification or a running installer is left alone;
// reparse points, unknown contents and other directories are never followed.
func CleanupUpdateStages(updates string) error {
	return cleanupUpdateStages(updates, time.Hour)
}

// CleanInstalledUpdateCache removes completed stages during uninstall. A
// locked image or an unrecognized directory is left for the user.
func CleanInstalledUpdateCache() error {
	root := GetInstallDir()
	if root == "" {
		return fmt.Errorf("APPDATA environment variable not set")
	}
	updates := filepath.Join(root, "updates")
	if err := validatePrivateFilePath(filepath.Join(updates, "focusd_setup.exe")); err != nil {
		return err
	}
	if err := cleanupUpdateStages(updates, 0); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Remove(updates); err != nil && !os.IsNotExist(err) && !errors.Is(err, windows.ERROR_DIR_NOT_EMPTY) {
		return err
	}
	return nil
}

func cleanupUpdateStages(updates string, minAge time.Duration) error {
	if err := rejectReparsePath(updates); err != nil {
		return err
	}
	entries, err := os.ReadDir(updates)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !strings.HasPrefix(name, "stage-") || len(name) != len("stage-")+32 {
			continue
		}
		if _, err := hex.DecodeString(strings.TrimPrefix(name, "stage-")); err != nil {
			continue
		}
		directory := filepath.Join(updates, name)
		info, infoErr := entry.Info()
		if infoErr != nil || (minAge > 0 && time.Since(info.ModTime()) < minAge) {
			continue
		}
		if err := rejectReparsePath(directory); err != nil {
			continue
		}
		files, err := os.ReadDir(directory)
		if err != nil || len(files) == 0 {
			continue
		}
		recognized := true
		for _, file := range files {
			if file.IsDir() || (file.Name() != "focusd_setup.exe" && file.Name() != "launch.ps1" && file.Name() != "ready.json" && file.Name() != "failed.txt" && file.Name() != "acknowledged" && file.Name() != "locked") || rejectReparsePath(filepath.Join(directory, file.Name())) != nil {
				recognized = false
				break
			}
		}
		if !recognized {
			continue
		}
		image := filepath.Join(directory, "focusd_setup.exe")
		if err := os.Remove(image); err != nil && !os.IsNotExist(err) {
			continue
		}
		for _, file := range files {
			_ = os.Remove(filepath.Join(directory, file.Name()))
		}
		_ = os.Remove(directory)
	}
	return nil
}

func createPrivateUpdateDirectory(path string) error {
	descriptor, err := privateFileDescriptor()
	if err != nil {
		return err
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	attributes := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: descriptor}
	err = windows.CreateDirectory(ptr, &attributes)
	runtime.KeepAlive(descriptor)
	return err
}

// StartUpdateDaemon restarts only the image identified by the authenticated
// daemon endpoint. It never searches PATH or replaces installation files.
func StartUpdateDaemon(path string) error {
	if !filepath.IsAbs(path) || !strings.EqualFold(filepath.Base(path), DaemonProcessName) {
		return fmt.Errorf("invalid daemon restart path")
	}
	command := exec.Command(path)
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP}
	if err := command.Start(); err != nil {
		return err
	}
	return command.Process.Release()
}

func lockVerifiedInstaller(path, expectedSHA string) (*os.File, error) {
	if err := validatePrivateFilePath(path); err != nil {
		return nil, err
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(ptr, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, fmt.Errorf("lock verified installer: %w", err)
	}
	file := os.NewFile(uintptr(handle), path)
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		file.Close()
		return nil, err
	}
	if hex.EncodeToString(hash.Sum(nil)) != strings.ToLower(expectedSHA) {
		file.Close()
		return nil, fmt.Errorf("installer changed before launch")
	}
	return file, nil
}

// Close removes an aborted operation. Successfully launched images are
// collected by CleanupUpdateStages after the installer releases its handle.
func (stage *StagedInstaller) Close() error {
	var closeErr error
	if stage.file != nil {
		closeErr = stage.file.Close()
		stage.file = nil
	}
	if stage.launched {
		return closeErr
	}
	if err := os.Remove(stage.path); err != nil && !os.IsNotExist(err) {
		return errors.Join(closeErr, err)
	}
	if err := os.Remove(stage.directory); err != nil && !os.IsNotExist(err) {
		return errors.Join(closeErr, err)
	}
	return closeErr
}

// Launch starts the verified installer without a shell or elevation. Windows
// transfers the open file to the child, so the lock survives the CLI's exit.
func (stage *StagedInstaller) Launch() error {
	if stage.file == nil || stage.launched {
		return fmt.Errorf("installer stage is not ready")
	}
	command := exec.Command(stage.path, "/S")
	command.Dir = stage.directory
	if err := startWithInstallerLock(command, stage.file); err != nil {
		return fmt.Errorf("start verified installer: %w", err)
	}
	stage.launched = true
	_ = stage.Close()
	_ = command.Process.Release()
	return nil
}

func startWithInstallerLock(command *exec.Cmd, file *os.File) error {
	current := windows.CurrentProcess()
	var inherited windows.Handle
	err := windows.DuplicateHandle(current, windows.Handle(file.Fd()), current, &inherited, 0, true, windows.DUPLICATE_SAME_ACCESS)
	if err != nil {
		return fmt.Errorf("duplicate installer lock: %w", err)
	}
	defer windows.CloseHandle(inherited)
	command.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags:              windows.CREATE_NEW_PROCESS_GROUP,
		AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(inherited)},
	}
	return command.Start()
}
