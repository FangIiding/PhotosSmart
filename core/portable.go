package core

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var portableDir string
var portableRules []byte
var accountLocked bool
var lockData func(string) (func(), error)
var showError func(string)

func StartupError(e error) {
	if showError != nil {
		showError(e.Error())
	} else {
		fmt.Fprintln(os.Stderr, e)
	}
}

func InitPortable(root string, rules []byte) (func(), error) {
	if protectSession == nil || lockData == nil {
		return nil, errors.New("便携版需要 Windows")
	}
	if _, err := parseMappings(rules); err != nil {
		return nil, err
	}
	for _, part := range []string{"", "Config", "Accounts", "Resume", "Cache"} {
		dir := filepath.Join(root, part)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, errors.New("无法创建 Data。请把程序放在可写的本地文件夹中。")
		}
		st, err := os.Lstat(dir)
		if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("Data 目录不可用")
		}
	}
	unlock, e := lockData(filepath.Join(root, "Config", "running.lock"))
	if e != nil {
		return nil, e
	}
	portableDir = root
	portableRules = rules
	if e = LoadConfig(""); e != nil {
		unlock()
		return nil, e
	}
	return unlock, nil
}
func portableFile(name string) string { return filepath.Join(portableDir, "Accounts", name) }
func resumeDir() string {
	if portableDir != "" {
		return filepath.Join(portableDir, "Resume")
	}
	return smart.dir
}
func loadPortable() error {
	AppConfig = DefaultConfig
	accountLocked = false
	b, e := os.ReadFile(ConfigPath)
	if e == nil {
		if json.Unmarshal(b, &AppConfig.Preferences) != nil {
			return errors.New("Data/Config/settings.json 无法解析，原文件已保留")
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	AppConfig.Preferences.Proxy = ""
	data, e := os.ReadFile(portableFile("accounts.dpapi"))
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	plain, e := protectSession(data, false)
	var saved AccountConfig
	if e != nil || json.Unmarshal(plain, &saved) != nil {
		accountLocked = true
		return nil
	}
	AppConfig.Account = saved
	return nil
}
func savePortable() error {
	prefs := AppConfig.Preferences
	prefs.Proxy = ""
	prefs.AlbumName = ""
	prefs.AlbumAutoMode = false
	b, e := json.MarshalIndent(prefs, "", "  ")
	if e != nil {
		return e
	}
	if e = writeConfigAtomically(ConfigPath, b); e != nil {
		return e
	}
	if accountLocked {
		return errors.New("当前 Windows 用户无法解密账号。请先备份 Data，再清除本地账号。")
	}
	file := portableFile("accounts.dpapi")
	if len(AppConfig.Account.Credentials) == 0 {
		if e = os.Remove(file); e != nil && !os.IsNotExist(e) {
			return e
		}
		return nil
	}
	plain, e := json.Marshal(AppConfig.Account)
	if e != nil {
		return e
	}
	sealed, e := protectSession(plain, true)
	if e != nil {
		return errors.New("Windows 凭据加密失败")
	}
	return writeConfigAtomically(file, sealed)
}
func (g *ConfigManager) AccountsLocked() bool {
	configMu.RLock()
	defer configMu.RUnlock()
	return accountLocked
}
func (g *ConfigManager) ClearLocalAccounts() error {
	configMu.Lock()
	defer configMu.Unlock()
	if portableDir == "" {
		return errors.New("未启用便携存储")
	}
	if e := os.Remove(portableFile("accounts.dpapi")); e != nil && !os.IsNotExist(e) {
		return e
	}
	accountLocked = false
	AppConfig.Account = AccountConfig{}
	entries, e := os.ReadDir(resumeDir())
	if e != nil {
		return e
	}
	for _, f := range entries {
		if !f.IsDir() && ((strings.HasSuffix(f.Name(), ".session") && len(f.Name()) == 72) || f.Name() == "tasks.db" || f.Name() == "tasks.db-wal" || f.Name() == "tasks.db-shm" || f.Name() == "tasks.db-journal") {
			if e = os.Remove(filepath.Join(resumeDir(), f.Name())); e != nil {
				return errors.New("账号已清除，有断点文件未清理")
			}
		}
	}
	return nil
}

// A fresh WebView2 profile per run. Only remove directories marked by this application.
func NewCache() (string, func(), error) {
	parent := filepath.Join(portableDir, "Cache")
	entries, e := os.ReadDir(parent)
	if e != nil {
		return "", nil, e
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "webview-") {
			continue
		}
		d := filepath.Join(parent, entry.Name())
		if marker, e := os.ReadFile(filepath.Join(d, ".photosmart-cache")); e == nil && string(marker) == "v1" {
			_ = os.RemoveAll(d)
		}
	}
	d, e := os.MkdirTemp(parent, "webview-")
	if e != nil {
		return "", nil, e
	}
	if e = os.WriteFile(filepath.Join(d, ".photosmart-cache"), []byte("v1"), 0600); e != nil {
		return "", nil, e
	}
	cleanup := func() {
		for range 24 {
			if os.RemoveAll(d) == nil {
				return
			}
			time.Sleep(150 * time.Millisecond)
		}
		if st, e := os.Lstat(d); e == nil && st.IsDir() {
			_ = os.WriteFile(filepath.Join(d, ".photosmart-cache"), []byte("v1"), 0600)
		}
	}
	return d, cleanup, nil
}

func (g *ConfigManager) CheckEndpoints() map[string]bool {
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var login, upload, auth bool
	wg.Go(func() {
		dial := tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS12}}
		c, e := dial.DialContext(ctx, "tcp", "accounts.google.com:443")
		if e == nil {
			login = true
			c.Close()
		}
	})
	probe := func(host string) bool {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		if configureDirect(tr) != nil || tr.DialTLSContext == nil {
			return false
		}
		c, e := tr.DialTLSContext(ctx, "tcp", net.JoinHostPort(host, "443"))
		if e != nil {
			return false
		}
		c.Close()
		return true
	}
	wg.Go(func() { upload = probe(uploadHost) })
	wg.Go(func() { auth = probe("android.clients.google.com") && probe("android.googleapis.com") })
	wg.Wait()
	return map[string]bool{"login": login, "auth": auth, "upload": upload}
}
