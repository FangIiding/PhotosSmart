package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

func openJournal(path string) (*sql.DB, error) {
	db, e := sql.Open("sqlite", path)
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(1)
	_, e = db.Exec(`
 PRAGMA journal_mode=WAL;
 PRAGMA synchronous=FULL;
 CREATE TABLE IF NOT EXISTS snapshot(account TEXT PRIMARY KEY,data BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS pending(id TEXT PRIMARY KEY,payload BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS albums(id TEXT PRIMARY KEY,remote BLOB);
 CREATE TABLE IF NOT EXISTS members(groupid TEXT, media TEXT, album TEXT, confirmed INTEGER, PRIMARY KEY(groupid,media));
 CREATE INDEX IF NOT EXISTS album_state ON members(album,confirmed);`)
	if e != nil {
		db.Close()
		return nil, e
	}
	return db, nil
}

type albumWriter interface {
	CreateAlbum(string, []string) (string, error)
	AddMediaToAlbum(string, []string) error
}

type albumContextWriter interface {
	CreateAlbumContext(context.Context, string, []string) (string, error)
	AddMediaToAlbumContext(context.Context, string, []string) error
}
type albumBatch struct {
	group, name string
	keys        []string
	known       map[string]bool
	count       int
	blocked     bool
}

var errUnconfirmed = errors.New("相册写入结果待确认，已停止重复请求")

func (b *albumBatch) flush(ctx context.Context, db *sql.DB, api albumWriter, report UploadReporter) error {
	if len(b.keys) == 0 || b.blocked {
		return nil
	}
	for len(b.keys) > 0 {
		part := b.count / AlbumLimit
		name := b.name
		explicit := IsAlbumKey(name)
		if explicit && part > 0 {
			return errors.New("指定相册达到本地分册上限")
		}
		if part > 0 {
			name = fmt.Sprintf("%s (%d)", name, part+1)
		}
		id := taskID(b.group, fmt.Sprint(part))
		n := min(len(b.keys), AlbumLimit-b.count%AlbumLimit)
		keys := b.keys[:n]
		var enc []byte
		err := db.QueryRow("SELECT remote FROM albums WHERE id=?", id).Scan(&enc)
		create := errors.Is(err, sql.ErrNoRows) && !explicit
		remote := ""
		if explicit {
			remote = name
		} else if !create {
			if err != nil {
				return err
			}
			if len(enc) == 0 {
				return errUnconfirmed
			}
			data, e := protectSession(enc, false)
			if e != nil {
				return e
			}
			remote = string(data)
		}
		tx, e := db.Begin()
		if e != nil {
			return e
		}
		if create {
			_, e = tx.Exec("INSERT INTO albums(id) VALUES(?)", id)
		}
		for _, key := range keys {
			if e != nil {
				break
			}
			_, e = tx.Exec("INSERT INTO members VALUES(?,?,?,0)", b.group, taskID(b.group, key), id)
		}
		if e != nil {
			tx.Rollback()
			return e
		}
		if e = tx.Commit(); e != nil {
			return e
		}
		if create {
			if ctxAPI, ok := api.(albumContextWriter); ok {
				remote, e = ctxAPI.CreateAlbumContext(ctx, name, keys)
			} else {
				remote, e = api.CreateAlbum(name, keys)
			}
			if e == nil && remote != "" {
				enc, e = protectSession([]byte(remote), true)
			}
		} else {
			if ctxAPI, ok := api.(albumContextWriter); ok {
				e = ctxAPI.AddMediaToAlbumContext(ctx, remote, keys)
			} else {
				e = api.AddMediaToAlbum(remote, keys)
			}
		}
		if errors.Is(e, errRPCNotDispatched) {
			// Request was cancelled before leaving the client; roll back the pre-inserted unconfirmed rows.
			txRollback, rerr := db.Begin()
			if rerr == nil {
				_, _ = txRollback.Exec("DELETE FROM members WHERE album=? AND confirmed=0", id)
				if create {
					_, _ = txRollback.Exec("DELETE FROM albums WHERE id=? AND remote IS NULL", id)
				}
				_ = txRollback.Commit()
			}
			return e
		}
		if e != nil || remote == "" {
			return errUnconfirmed
		}
		tx, e = db.Begin()
		if e != nil {
			return e
		}
		if create {
			_, e = tx.Exec("UPDATE albums SET remote=? WHERE id=?", enc, id)
		}
		if e == nil {
			_, e = tx.Exec("UPDATE members SET confirmed=1 WHERE album=? AND confirmed=0", id)
		}
		if e != nil {
			tx.Rollback()
			return e
		}
		if e = tx.Commit(); e != nil {
			return e
		}
		b.count += n
		b.keys = b.keys[n:]
		for _, k := range keys {
			delete(b.known, k)
		}
		report.AlbumComplete(AlbumStatus{AlbumName: name, ItemsAdded: b.count - part*AlbumLimit, TotalItems: b.count - part*AlbumLimit, IsComplete: true})
	}
	return nil
}

func syncAlbums(ctx context.Context, db *sql.DB, api albumWriter, o UploadOptions, in <-chan FileUploadResult, r UploadReporter) (failed bool) {
	groups := map[string]*albumBatch{}
	dirty := map[*albumBatch]bool{}
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	fail := func(b *albumBatch, e error) {
		failed = true
		b.blocked = true
		delete(dirty, b)
		msg := "相册任务记录异常，已暂停该相册"
		if errors.Is(e, errUnconfirmed) {
			msg = e.Error()
		}
		r.AlbumError(AlbumError{AlbumName: b.name, Error: msg})
	}
	flush := func(b *albumBatch) {
		delete(dirty, b)
		if ctx.Err() != nil {
			return
		}
		if e := b.flush(ctx, db, api, r); e != nil {
			if errors.Is(e, errRPCNotDispatched) || ctx.Err() != nil {
				return
			}
			fail(b, e)
		}
	}
	for {
		select {
		case <-tick.C:
			for b := range dirty {
				flush(b)
			}
		case result, ok := <-in:
			if !ok {
				for b := range dirty {
					flush(b)
				}
				return
			}
			if ctx.Err() != nil {
				continue
			}
			name := strings.TrimSpace(o.AlbumName)
			identity := "manual:" + name
			if o.AlbumAutoMode {
				dir, e := filepath.Abs(filepath.Dir(result.Path))
				if e != nil {
					failed = true
					r.AlbumError(AlbumError{Error: "无法确定所属目录"})
					continue
				}
				name = filepath.Base(dir)
				identity = "auto:" + strings.ToLower(dir)
			}
			if name == "" {
				continue
			}
			group := taskID(o.Api.Account, identity)
			b := groups[group]
			if b == nil {
				b = &albumBatch{group: group, name: name, known: map[string]bool{}}
				groups[group] = b
				var uncertain int
				e := db.QueryRow("SELECT count(*),coalesce(sum(1-confirmed),0) FROM members WHERE groupid=?", group).Scan(&b.count, &uncertain)
				if e != nil {
					fail(b, e)
					continue
				}
				if uncertain > 0 {
					fail(b, errUnconfirmed)
					continue
				}
			}
			key := result.MediaKey
			if b.blocked || b.known[key] {
				continue
			}
			var present int
			e := db.QueryRow("SELECT EXISTS(SELECT 1 FROM members WHERE groupid=? AND media=?)", group, taskID(group, key)).Scan(&present)
			if e != nil {
				fail(b, e)
				continue
			}
			if present != 0 {
				continue
			}
			b.keys = append(b.keys, key)
			b.known[key] = true
			dirty[b] = true
			if b.count == 0 || len(b.keys) >= 50 {
				flush(b)
			}
		}
	}
}
