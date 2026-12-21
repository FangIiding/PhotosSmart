package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const mediaEndpoint = "https://photos.googleapis.com/data/upload/uploadmedia/interactive"

var protectSession func([]byte, bool) ([]byte, error)

type checkpoint struct {
	path, hash, token string
	cached            bool
}

func (c *checkpoint) store(tok string) error {
	c.token = tok
	if protectSession == nil {
		return errors.New("no local session protection")
	}
	data, e := protectSession([]byte(tok), true)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(c.path), "checkpoint-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(data)
	ce := f.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	return os.Rename(f.Name(), c.path)
}
func (a *Api) GetUploadToken(hash string, size int64) (string, error) {
	a.transferLabel = ""
	if smart == nil {
		return a.newSession(hash, size)
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%s|%t|%t", a.authData, size, hash, a.saver, a.useQuota)))
	c := checkpoint{path: filepath.Join(resumeDir(), hex.EncodeToString(digest[:])+".session"), hash: hash}
	if protectSession != nil {
		if b, e := os.ReadFile(c.path); e == nil {
			if plain, e := protectSession(b, false); e == nil && len(plain) > 0 {
				c.token = string(plain)
				c.cached = true
				a.check = c
				return c.token, nil
			}
		}
	}
	tok, e := a.newSession(hash, size)
	if e != nil {
		return "", e
	}
	if e = c.store(tok); e != nil {
		smart.message("无法保存断点，本次仅支持进程内重试")
	}
	a.check = c
	return tok, nil
}

func (p *scheduler) message(s string) { p.Lock(); p.note = s; p.Unlock() }
func (p *scheduler) threads() int     { p.Lock(); defer p.Unlock(); return p.cfg.Threads }

type transferError struct{ status int }

func (e transferError) Error() string { return fmt.Sprintf("上传接口返回 HTTP %d", e.status) }
func confirmed(h http.Header, size int64) (int64, error) {
	r := h.Get("Range")
	if r == "" {
		return 0, nil
	}
	if !strings.HasPrefix(r, "bytes=0-") {
		return 0, errors.New("无法识别服务端断点")
	}
	n, e := strconv.ParseInt(strings.TrimPrefix(r, "bytes=0-"), 10, 64)
	if e != nil || n < 0 || n >= size-1 {
		return 0, errors.New("服务端断点越界")
	}
	return n + 1, nil
}
func (a *Api) rangePut(ctx context.Context, c *http.Client, tok string, size, off, n int64, r io.Reader) (int64, ScottyFinalizeToken, error) {
	var zero ScottyFinalizeToken
	bearer, e := a.BearerToken()
	if e != nil {
		return 0, zero, errors.New("获取账号授权失败")
	}
	req, e := http.NewRequestWithContext(ctx, "PUT", mediaEndpoint+"?upload_id="+url.QueryEscape(tok), r)
	if e != nil {
		return 0, zero, errors.New("无法创建上传请求")
	}
	req.ContentLength = n
	span := "*"
	if n > 0 {
		span = fmt.Sprintf("%d-%d", off, off+n-1)
	}
	req.Header.Set("Content-Range", fmt.Sprintf("bytes %s/%d", span, size))
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("User-Agent", a.userAgent)
	req.Header.Set("Accept-Language", a.language)
	resp, e := c.Do(req)
	if e != nil {
		return 0, zero, errors.New("上传连接中断")
	}
	defer resp.Body.Close()
	if resp.StatusCode == 308 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 65536))
		pos, err := confirmed(resp.Header, size)
		return pos, zero, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, zero, transferError{resp.StatusCode}
	}
	data, e := ReadResponseBody(resp)
	if e != nil {
		return 0, zero, errors.New("读取上传结果失败")
	}
	final, e := ParseScottyFinalizeToken(data)
	if e != nil {
		return 0, zero, errors.New("未收到有效完成凭据")
	}
	return size, final, nil
}

var stallDuration = 35 * time.Second
var errSlowChunkSwitch = errors.New("单分片相对总带宽偏慢，换线续传")

const maxSlowSwitchesPerFile = 3

func (a *Api) onLane(ctx context.Context, p *scheduler, l *lane, nic NICBinding, path, tok string, info os.FileInfo, startPos int64, query bool, allowSlowSwitch bool, attempt int, progress UploadProgressCallback) (int64, ScottyFinalizeToken, error) {
	var zero ScottyFinalizeToken
	c, cleanup := routeClientOnNIC(a.client, l.IP, nic)
	defer cleanup()
	size := info.Size()
	pos := startPos
	if query {
		q, stop := context.WithTimeout(ctx, 25*time.Second)
		offset, final, e := a.rangePut(q, c, tok, size, 0, 0, nil)
		stop()
		if e != nil {
			return pos, zero, e
		}
		if offset == size {
			return size, final, nil
		}
		pos = offset
	}
	f, e := os.Open(path)
	if e != nil {
		return pos, zero, e
	}
	defer f.Close()
	a.transferLabel = l.IP
	if nic.valid() {
		a.transferLabel = fmt.Sprintf("[%s] %s", nic.Name, l.IP)
	}
	if pos > 0 {
		a.transferLabel += fmt.Sprintf(" · 从 %.2f MB 续传", float64(pos)/1e6)
		p.message(a.transferLabel)
	}
	if progress != nil {
		progress(pos, size, attempt)
	}
	pace := &pacedReader{p: p, lane: l, nic: nic, last: time.Now()}
	for pos < size {
		if ctx.Err() != nil {
			return pos, zero, ctx.Err()
		}
		cur, e := f.Stat()
		if e != nil || cur.Size() != size || !cur.ModTime().Equal(info.ModTime()) {
			return pos, zero, errors.New("上传期间文件发生变化")
		}
		n := min(size-pos, int64(16<<20))
		part, cancel := context.WithCancel(ctx)
		timer := time.AfterFunc(stallDuration, cancel)
		pace.ctx = part
		pace.Reader = io.NewSectionReader(f, pos, n)
		base := pos
		var body io.Reader = &activityReader{Reader: pace, timer: timer, duration: stallDuration}
		if progress != nil {
			body = NewProgressReader(body, n, func(sent, _ int64) { progress(base+sent, size, attempt) })
		}
		chunkStart := time.Now()
		next, final, e := a.rangePut(part, c, tok, size, pos, n, body)
		stalled := part.Err() != nil && ctx.Err() == nil
		timer.Stop()
		cancel()
		if stalled {
			return pos, zero, errors.New("线路无进度超时")
		}
		if e != nil {
			return pos, zero, e
		}
		if next <= pos || next > pos+n {
			return pos, zero, errors.New("服务器确认的分片范围异常")
		}
		pos = next
		if progress != nil {
			progress(pos, size, attempt)
		}
		if pos == size {
			return size, final, nil
		}
		// Evaluate bandwidth-aware slow-lane switch at clean 16 MiB chunk boundaries.
		if allowSlowSwitch && n >= int64(16<<20) {
			if dur := time.Since(chunkStart).Seconds(); dur > 1.0 {
				chunkKB := float64(n) / 1000.0 / dur
				if p.shouldSwitchSlowChunk(l, nic, chunkKB) {
					p.message(fmt.Sprintf("%s 单分片 %.0f KB/s 相对偏慢，下一分片换线续传", l.IP, chunkKB))
					return pos, zero, errSlowChunkSwitch
				}
			}
		}
	}
	return pos, zero, errors.New("文件为空")
}
func (a *Api) smartUpload(ctx context.Context, path, tok string, info os.FileInfo, cb UploadProgressCallback) (ScottyFinalizeToken, error) {
	var zero ScottyFinalizeToken
	p := smart
	query := a.check.cached && a.check.token == tok
	resumePos := int64(0)
	prevIP := ""
	prevNIC := ""
	refreshed := false
	slowSwitches := 0
	errorAttempts := 0
	var last error
	for errorAttempts < 6 {
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		l, nic, e := p.takeOnNIC(ctx, prevIP, prevNIC)
		if e != nil {
			return zero, e
		}
		nextPos, final, e := a.onLane(ctx, p, l, nic, path, tok, info, resumePos, query, slowSwitches < maxSlowSwitchesPerFile, errorAttempts+1, cb)
		if errors.Is(e, errSlowChunkSwitch) {
			p.releaseOnNIC(l, nic, false)
			slowSwitches++
			resumePos = nextPos
			query = false
			prevIP = l.IP
			prevNIC = "" // Allow switching to another IP on the same fast NIC or another NIC
			continue
		}
		errorAttempts++
		var status transferError
		errors.As(e, &status)
		bad := e != nil && ctx.Err() == nil && (status.status >= 500 || e.Error() == "线路无进度超时" || e.Error() == "上传连接中断" || e.Error() == "读取上传结果失败")
		p.releaseOnNIC(l, nic, bad)
		if e == nil {
			if a.check.path != "" {
				os.Remove(a.check.path)
			}
			a.check = checkpoint{}
			return final, nil
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		last = e
		if (status.status == 404 || status.status == 410) && !refreshed && a.check.hash != "" {
			refreshed = true
			os.Remove(a.check.path)
			tok, e = a.newSession(a.check.hash, info.Size())
			if e != nil {
				return zero, e
			}
			if a.check.store(tok) != nil {
				p.message("本次无法保存新断点")
			} else {
				p.message("会话已过期，已从头开始")
			}
			resumePos = 0
			query = false
			continue
		}
		if !bad && status.status != 429 {
			return zero, e
		}
		p.Lock()
		switchIP := p.cfg.Switch
		p.Unlock()
		if a.job != nil {
			a.job.fail()
		}
		if !switchIP && bad {
			return zero, e
		}
		query = true
		if bad {
			prevIP = l.IP
			prevNIC = nic.Name
		}
		if errorAttempts < 6 {
			if a.job != nil {
				if e := a.job.pauseRetry(ctx, min(errorAttempts-1, 4)); e != nil {
					return zero, e
				}
				continue
			}
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-time.After(time.Second << min(errorAttempts-1, 4)):
			}
		}
	}
	return zero, last
}

// Session creation and data transfer have different endpoint support.
// Keep the validated control-plane mapping, independent of the bulk IP pool.
func (a *Api) startRequest(req *http.Request) (*http.Response, error) {
	if smart == nil {
		return a.client.Do(req)
	}
	c := *a.client
	c.Timeout = 30 * time.Second
	return c.Do(req)
}
