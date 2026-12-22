package system

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// TestEnsureToastAppIDWritesRegistration verifies the registry entry Windows
// needs before it will display toasts for an AppUserModelID. Unregistered ids
// are dropped silently, which made every alert invisible on fresh installs.
func TestEnsureToastAppIDWritesRegistration(t *testing.T) {
	appID := fmt.Sprintf("Focusd.Test.%d", os.Getpid())
	keyPath := toastAppIDKeyBase + `\` + appID
	t.Cleanup(func() { _ = registry.DeleteKey(registry.CURRENT_USER, keyPath) })

	if err := EnsureToastAppID(appID, "Focusd Test", `C:\focusd-toast.png`); err != nil {
		t.Fatalf("EnsureToastAppID: %v", err)
	}

	key, err := registry.OpenKey(registry.CURRENT_USER, keyPath, registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("registration key missing: %v", err)
	}
	defer key.Close()

	name, _, err := key.GetStringValue("DisplayName")
	if err != nil || name != "Focusd Test" {
		t.Errorf("DisplayName = %q (err %v); want %q", name, err, "Focusd Test")
	}
	icon, _, err := key.GetStringValue("IconUri")
	if err != nil || icon != `C:\focusd-toast.png` {
		t.Errorf("IconUri = %q (err %v); want %q", icon, err, `C:\focusd-toast.png`)
	}
}

// The legacy startup shortcut used to be deleted before the Run value was
// written, so a failed registry write left no autostart at all. The shortcut
// must survive a failed write.
func TestEnableAutoStartKeepsLegacyShortcutWhenRegistryWriteFails(t *testing.T) {
	link := filepath.Join(t.TempDir(), startupShortcutName)
	if err := os.WriteFile(link, []byte("legacy"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("registry write failed")
	removed := false
	err := enableAutoStart(link, func() error { return writeErr }, func(path string) error {
		removed = true
		return os.Remove(path)
	})
	if !errors.Is(err, writeErr) {
		t.Fatalf("enableAutoStart error = %v; want %v", err, writeErr)
	}
	if removed {
		t.Error("the startup shortcut was removed even though the registry write failed")
	}
	if _, statErr := os.Stat(link); statErr != nil {
		t.Errorf("legacy startup shortcut is gone after a failed registry write: %v", statErr)
	}
}

// On success the Run value is written first and only then the shortcut is
// removed, so there is never a window with no autostart.
func TestEnableAutoStartRemovesShortcutAfterRegistryWrite(t *testing.T) {
	var order []string
	err := enableAutoStart(`C:\fake\Focus Daemon.lnk`,
		func() error { order = append(order, "registry"); return nil },
		func(string) error { order = append(order, "shortcut"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || order[0] != "registry" || order[1] != "shortcut" {
		t.Fatalf("operations ran in order %v; want registry before shortcut", order)
	}
}

func TestEnableAutoStartReportsShortcutRemovalFailure(t *testing.T) {
	shortcutErr := errors.New("shortcut locked")
	err := enableAutoStart(`C:\fake\Focus Daemon.lnk`,
		func() error { return nil },
		func(string) error { return shortcutErr })
	if !errors.Is(err, shortcutErr) {
		t.Fatalf("enableAutoStart error = %v; want %v", err, shortcutErr)
	}
}

func TestEnableAutoStartToleratesMissingShortcut(t *testing.T) {
	err := enableAutoStart(`C:\fake\Focus Daemon.lnk`,
		func() error { return nil },
		func(string) error { return os.ErrNotExist })
	if err != nil {
		t.Fatalf("a missing legacy shortcut was treated as an error: %v", err)
	}
}
