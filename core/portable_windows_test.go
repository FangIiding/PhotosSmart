package core

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPortableWindows(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Data")
	oldConfig, oldPath := AppConfig, ConfigPath
	defer func() {
		portableDir = ""
		portableRules = nil
		accountLocked = false
		AppConfig = oldConfig
		ConfigPath = oldPath
	}()
	rules := []byte(`[[["photos.googleapis.com"],"photos.googleapis.com","192.0.2.1"]]`)
	unlock, e := InitPortable(dir, rules)
	if e != nil {
		t.Fatal(e)
	}
	defer unlock()
	if other, e := InitPortable(dir, rules); e == nil {
		other()
		t.Fatal("duplicate instance")
	}
	t.Setenv("PHOTO_RULES", "non-existent")
	if _, e := NewHTTPClientWithProxy(""); e != nil {
		t.Fatal(e)
	}
	account := "name@example.invalid"
	secret := "Email=name%40example.invalid&Token=test-only-credential"
	AppConfig.Account = AccountConfig{Credentials: []string{secret}, Selected: account}
	AppConfig.Preferences.Recursive = true
	if e := saveAppConfigLocked(); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{ConfigPath, portableFile("accounts.dpapi")} {
		b, e := os.ReadFile(p)
		if e != nil || bytes.Contains(b, []byte(account)) || bytes.Contains(b, []byte("test-only-credential")) {
			t.Fatal("unprotected data", p)
		}
	}
	if e := LoadConfig(""); e != nil || AppConfig.Account.Selected != account || !AppConfig.Preferences.Recursive || AppConfig.Account.Credentials[0] != secret {
		t.Fatal("restore failed")
	}
	temp, cleanup, e := NewCache()
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(temp, "test"), nil, 0600); e != nil {
		t.Fatal(e)
	}
	cleanup()
	if _, e = os.Stat(temp); !os.IsNotExist(e) {
		t.Fatal("cache survived")
	}
	f := filepath.Join(resumeDir(), strings.Repeat("a", 64)+".session")
	if e = os.WriteFile(f, nil, 0600); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(portableFile("accounts.dpapi"), []byte("broken"), 0600); e != nil {
		t.Fatal(e)
	}
	if LoadConfig("") != nil || !accountLocked || saveAppConfigLocked() == nil {
		t.Fatal("vault overwritten")
	}
	if e = (&ConfigManager{}).ClearLocalAccounts(); e != nil {
		t.Fatal(e)
	}
	for _, path := range []string{f, portableFile("accounts.dpapi")} {
		if _, e = os.Stat(path); !os.IsNotExist(e) {
			t.Fatal("not cleared")
		}
	}
	if LoadConfig("") != nil || accountLocked || len(AppConfig.Account.Credentials) != 0 || !AppConfig.Preferences.Recursive {
		t.Fatal("reset failed")
	}
}
