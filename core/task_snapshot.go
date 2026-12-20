package core

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

type taskSnapshot struct {
	Files   []string
	Options UploadOptions
}

func saveSnapshot(db *sql.DB, o UploadOptions, files []string) error {
	id := taskID("last", o.Api.Account)
	if len(files) == 0 {
		_, e := db.Exec("DELETE FROM snapshot WHERE account=?", id)
		return e
	}
	o.DeleteFromHost = false
	o.ForceUpload = false
	o.Api.Proxy = ""
	data, e := json.Marshal(taskSnapshot{files, o})
	if e != nil {
		return e
	}
	ciphertext, e := protectSession(data, true)
	if e != nil {
		return e
	}
	_, e = db.Exec("INSERT OR REPLACE INTO snapshot VALUES(?,?)", id, ciphertext)
	return e
}
func readSnapshot(db *sql.DB, account string) (taskSnapshot, error) {
	var s taskSnapshot
	var encrypted []byte
	e := db.QueryRow("SELECT data FROM snapshot WHERE account=?", taskID("last", account)).Scan(&encrypted)
	if e != nil {
		return s, e
	}
	raw, e := protectSession(encrypted, false)
	if e != nil {
		return s, e
	}
	e = json.Unmarshal(raw, &s)
	if e != nil || s.Options.Api.Account != account || account == "" {
		return taskSnapshot{}, errors.New("任务账号不匹配")
	}
	return s, nil
}
func (m *UploadManager) ResumeLast(account string) {
	if m.IsRunning() || portableDir == "" || account == "" || account != currentConfig().Account.Selected {
		return
	}
	db, e := openJournal(filepath.Join(resumeDir(), "tasks.db"))
	var s taskSnapshot
	if e == nil {
		s, e = readSnapshot(db, account)
		db.Close()
	}
	if e != nil {
		m.reporter.AlbumError(AlbumError{Error: "当前账号没有可恢复的任务，或任务记录不可读取"})
		return
	}
	for _, path := range s.Files {
		info, e := os.Stat(path)
		if e != nil || !info.Mode().IsRegular() {
			m.reporter.AlbumError(AlbumError{Error: "原文件已移动或无法访问，请重新拖入目录核对"})
			return
		}
	}
	s.Options.DeleteFromHost = false
	s.Options.ForceUpload = false
	m.Upload(s.Files, s.Options)
}
