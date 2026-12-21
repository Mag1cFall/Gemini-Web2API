//go:build windows || darwin

package chromeauth

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func createMockChromeRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	profileDir := filepath.Join(root, "Default")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatalf("mkdir profile: %v", err)
	}
	localState := `{"profile":{"info_cache":{"Default":{"name":"Personal","user_name":"a@example.com"}}}}`
	if err := os.WriteFile(filepath.Join(root, "Local State"), []byte(localState), 0o600); err != nil {
		t.Fatalf("write Local State: %v", err)
	}
	prefs := `{"account_info":[{"gaia":"111","email":"a@example.com"},{"gaia":"222","email":"b@example.com"},{"gaia":"333","email":"c@example.com"}],"intl":{"accept_languages":"en-US,en"}}`
	if err := os.WriteFile(filepath.Join(profileDir, "Preferences"), []byte(prefs), 0o600); err != nil {
		t.Fatalf("write Preferences: %v", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(profileDir, "Web Data"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE token_service (service TEXT PRIMARY KEY, encrypted_token BLOB, binding_key BLOB)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO token_service (service, encrypted_token, binding_key) VALUES (?, ?, ?), (?, ?, ?), (?, ?, ?)`,
		"AccountId-111", []byte("v10ciphertext"), []byte{},
		"AccountId-222", []byte("v10ciphertext"), []byte("wrapped"),
		"AccountId-333", []byte("v20ciphertext"), []byte("wrapped"),
	); err != nil {
		t.Fatalf("insert rows: %v", err)
	}
	return root
}

func TestDiscoverAccountsByPlatform(t *testing.T) {
	root := createMockChromeRoot(t)

	macAccounts, err := discoverAccounts(root, "v10", false)
	if err != nil {
		t.Fatalf("discoverAccounts(v10): %v", err)
	}
	if len(macAccounts) != 3 {
		t.Fatalf("got %d accounts, want 3", len(macAccounts))
	}
	if !macAccounts[0].Importable {
		t.Errorf("account 111 (v10 unbound) should be importable on macOS, reason=%q", macAccounts[0].Reason)
	}
	if macAccounts[1].Importable || macAccounts[1].Reason != ReasonNeedsReauth {
		t.Errorf("account 222 (v10 bound) should require reauth on macOS, got importable=%v reason=%q", macAccounts[1].Importable, macAccounts[1].Reason)
	}
	if macAccounts[2].Importable || macAccounts[2].Reason != ReasonNeedsReauth {
		t.Errorf("account 333 (v20) should require reauth on macOS, got importable=%v reason=%q", macAccounts[2].Importable, macAccounts[2].Reason)
	}

	winAccounts, err := discoverAccounts(root, "v20", true)
	if err != nil {
		t.Fatalf("discoverAccounts(v20): %v", err)
	}
	if winAccounts[0].Importable || winAccounts[0].Reason != ReasonNeedsReauth {
		t.Errorf("account 111 (v10) should require reauth on Windows, got importable=%v reason=%q", winAccounts[0].Importable, winAccounts[0].Reason)
	}
	if !winAccounts[2].Importable {
		t.Errorf("account 333 (v20 bound) should be importable on Windows, reason=%q", winAccounts[2].Reason)
	}
}
