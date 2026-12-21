package core

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

const (
	photosHashCheckEndpoint = "https://photosdata-pa.googleapis.com/6439526531001121323/5084965799730810217"
	hashBatchMax            = 500
	hashBatchWait           = 150 * time.Millisecond
	hashPrecheckWorkers     = 8
	hashBatchWorkerID       = -1
)

type hashBatchTier struct {
	minBacklog  int
	batchSize   int
	concurrency int
}

// Adaptive hash-check tiers: small backlog uses small batches with higher concurrency
// for low latency; large backlog scales up to 500 hashes per RPC to minimize RPC overhead.
var hashBatchTiers = []hashBatchTier{
	{minBacklog: 400, batchSize: 500, concurrency: 1},
	{minBacklog: 200, batchSize: 250, concurrency: 2},
	{minBacklog: 100, batchSize: 125, concurrency: 3},
	{minBacklog: 20, batchSize: 25, concurrency: 4},
	{minBacklog: 0, batchSize: 5, concurrency: 5},
}

func selectHashBatchTier(backlog int) hashBatchTier {
	for _, t := range hashBatchTiers {
		if backlog >= t.minBacklog {
			return t
		}
	}
	return hashBatchTiers[len(hashBatchTiers)-1]
}

func appendProtoBytesField(dst []byte, fieldNum protowire.Number, body []byte) []byte {
	dst = protowire.AppendTag(dst, fieldNum, protowire.BytesType)
	return protowire.AppendBytes(dst, body)
}

// encodeBatchHashCheck encodes FormatA: HashCheck.field1 { repeated field1 { sha1Hash = 1 }; field2 {} }.
// Verified live against photosdata-pa.googleapis.com for up to 1,000 hashes per RPC.
func encodeBatchHashCheck(hashes [][]byte) []byte {
	seen := make(map[string]struct{}, len(hashes))
	var f1 []byte
	for _, h := range hashes {
		if len(h) == 0 {
			continue
		}
		key := string(h)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		var entry []byte
		entry = appendProtoBytesField(entry, 1, h)
		f1 = appendProtoBytesField(f1, 1, entry)
	}
	f1 = appendProtoBytesField(f1, 2, nil)
	return appendProtoBytesField(nil, 1, f1)
}

// decodeBatchRemoteMatches parses RemoteMatches wire bytes into hex(sha1) -> media_key.
// When len(requested) > 1, entries without an explicit sha1_hash are ignored so a key can
// never be assigned to the wrong file. When len(requested) == 1, a key-only mock response
// is mapped to requested[0] for backward compatibility with single-hash unit tests.
func decodeBatchRemoteMatches(data []byte, requested [][]byte) (map[string]string, error) {
	matches := make(map[string]string)
	var fallbackKey string
	top := data
	for len(top) > 0 {
		num, typ, n := protowire.ConsumeTag(top)
		if n < 0 {
			return nil, fmt.Errorf("invalid RemoteMatches tag: %w", protowire.ParseError(n))
		}
		top = top[n:]
		if num == 1 && typ == protowire.BytesType {
			f1, m := protowire.ConsumeBytes(top)
			if m < 0 {
				return nil, fmt.Errorf("invalid RemoteMatches.field1: %w", protowire.ParseError(m))
			}
			top = top[m:]
			if err := parseRemoteMatchesField1(f1, matches, &fallbackKey); err != nil {
				return nil, err
			}
		} else {
			m := protowire.ConsumeFieldValue(num, typ, top)
			if m < 0 {
				return nil, fmt.Errorf("invalid RemoteMatches field %d: %w", num, protowire.ParseError(m))
			}
			top = top[m:]
		}
	}
	if len(matches) == 0 && fallbackKey != "" && len(requested) == 1 && len(requested[0]) > 0 {
		matches[hex.EncodeToString(requested[0])] = fallbackKey
	}
	return matches, nil
}

func parseRemoteMatchesField1(f1 []byte, out map[string]string, fallbackKey *string) error {
	for len(f1) > 0 {
		num, typ, n := protowire.ConsumeTag(f1)
		if n < 0 {
			return fmt.Errorf("invalid RemoteMatches.field1 tag: %w", protowire.ParseError(n))
		}
		f1 = f1[n:]
		if num == 2 && typ == protowire.BytesType {
			entry, m := protowire.ConsumeBytes(f1)
			if m < 0 {
				return fmt.Errorf("invalid RemoteMatches.field2: %w", protowire.ParseError(m))
			}
			f1 = f1[m:]
			sha, key, err := parseRemoteMatchEntry(entry)
			if err != nil {
				return err
			}
			if key != "" {
				if len(sha) > 0 {
					out[hex.EncodeToString(sha)] = key
				} else if *fallbackKey == "" {
					*fallbackKey = key
				}
			}
		} else {
			m := protowire.ConsumeFieldValue(num, typ, f1)
			if m < 0 {
				return fmt.Errorf("invalid RemoteMatches.field1.%d: %w", num, protowire.ParseError(m))
			}
			f1 = f1[m:]
		}
	}
	return nil
}

func parseRemoteMatchEntry(entry []byte) ([]byte, string, error) {
	var sha []byte
	var key string
	for len(entry) > 0 {
		num, typ, n := protowire.ConsumeTag(entry)
		if n < 0 {
			return nil, "", fmt.Errorf("invalid match entry tag: %w", protowire.ParseError(n))
		}
		entry = entry[n:]
		if typ != protowire.BytesType {
			m := protowire.ConsumeFieldValue(num, typ, entry)
			if m < 0 {
				return nil, "", fmt.Errorf("invalid match entry field %d: %w", num, protowire.ParseError(m))
			}
			entry = entry[m:]
			continue
		}
		val, m := protowire.ConsumeBytes(entry)
		if m < 0 {
			return nil, "", fmt.Errorf("invalid match entry bytes %d: %w", num, protowire.ParseError(m))
		}
		entry = entry[m:]
		switch num {
		case 1:
			sub := val
			for len(sub) > 0 {
				sn, st, snLen := protowire.ConsumeTag(sub)
				if snLen < 0 {
					return nil, "", fmt.Errorf("invalid sha1 wrapper tag: %w", protowire.ParseError(snLen))
				}
				sub = sub[snLen:]
				if sn == 1 && st == protowire.BytesType {
					b, bm := protowire.ConsumeBytes(sub)
					if bm < 0 {
						return nil, "", fmt.Errorf("invalid sha1 bytes: %w", protowire.ParseError(bm))
					}
					sub = sub[bm:]
					sha = append([]byte(nil), b...)
				} else {
					bm := protowire.ConsumeFieldValue(sn, st, sub)
					if bm < 0 {
						return nil, "", fmt.Errorf("invalid sha1 wrapper field %d: %w", sn, protowire.ParseError(bm))
					}
					sub = sub[bm:]
				}
			}
		case 2:
			sub := val
			for len(sub) > 0 {
				sn, st, snLen := protowire.ConsumeTag(sub)
				if snLen < 0 {
					return nil, "", fmt.Errorf("invalid media_key wrapper tag: %w", protowire.ParseError(snLen))
				}
				sub = sub[snLen:]
				if sn == 1 && st == protowire.BytesType {
					s, sm := protowire.ConsumeString(sub)
					if sm < 0 {
						return nil, "", fmt.Errorf("invalid media_key string: %w", protowire.ParseError(sm))
					}
					sub = sub[sm:]
					if s != "" {
						key = s
					}
				} else if sn == 6 && st == protowire.BytesType {
					f6, sm := protowire.ConsumeBytes(sub)
					if sm < 0 {
						return nil, "", fmt.Errorf("invalid field6 bytes: %w", protowire.ParseError(sm))
					}
					sub = sub[sm:]
					for len(f6) > 0 {
						fn, ft, fnLen := protowire.ConsumeTag(f6)
						if fnLen < 0 {
							return nil, "", fmt.Errorf("invalid field6 tag: %w", protowire.ParseError(fnLen))
						}
						f6 = f6[fnLen:]
						if fn == 1 && ft == protowire.BytesType {
							s, fsm := protowire.ConsumeString(f6)
							if fsm < 0 {
								return nil, "", fmt.Errorf("invalid field6 media_key: %w", protowire.ParseError(fsm))
							}
							f6 = f6[fsm:]
							if key == "" && s != "" {
								key = s
							}
						} else {
							fsm := protowire.ConsumeFieldValue(fn, ft, f6)
							if fsm < 0 {
								return nil, "", fmt.Errorf("invalid field6.%d: %w", fn, protowire.ParseError(fsm))
							}
							f6 = f6[fsm:]
						}
					}
				} else {
					sm := protowire.ConsumeFieldValue(sn, st, sub)
					if sm < 0 {
						return nil, "", fmt.Errorf("invalid media_key wrapper field %d: %w", sn, protowire.ParseError(sm))
					}
					sub = sub[sm:]
				}
			}
		}
	}
	return sha, key, nil
}

// FindRemoteMediaByHashesContext queries Google Photos in a single RPC for multiple SHA-1 hashes.
// Returns a map of lowercase hex(sha1) -> media_key for every hash found in the library.
func (a *Api) FindRemoteMediaByHashesContext(ctx context.Context, hashes [][]byte) (map[string]string, error) {
	return a.findRemoteMediaByHashes(ctx, hashes, rpcCheck)
}

func (a *Api) findRemoteMediaByHashes(ctx context.Context, hashes [][]byte, kind rpcKind) (map[string]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(hashes) == 0 {
		return map[string]string{}, nil
	}

	serializedData := encodeBatchHashCheck(hashes)

	bearerToken, err := a.BearerToken()
	if err != nil {
		return nil, fmt.Errorf("failed to get bearer token: %w", err)
	}

	headers := map[string]string{
		"Accept-Encoding": "gzip",
		"Accept-Language": a.language,
		"Content-Type":    "application/x-protobuf",
		"User-Agent":      a.userAgent,
		"Authorization":   "Bearer " + bearerToken,
	}

	const maxRateLimitRetries = 2
	var lastErr error
	for attempt := 0; attempt <= maxRateLimitRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		req, err := http.NewRequestWithContext(ctx, "POST", photosHashCheckEndpoint, bytes.NewReader(serializedData))
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := a.doPhotosDataRPC(ctx, kind, req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("查重网络请求失败: %w", err)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), a.clockNow())
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			lastErr = classifyHTTPStatus(resp.StatusCode, retryAfter)
			if resp.StatusCode == http.StatusTooManyRequests && attempt < maxRateLimitRetries && a.budget() != nil {
				continue
			}
			return nil, lastErr
		}

		bodyBytes, err := ReadResponseBody(resp)
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("failed to read response body: %w", err)
		}

		matches, err := decodeBatchRemoteMatches(bodyBytes, hashes)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal protobuf: %w", err)
		}
		return matches, nil
	}

	return nil, lastErr
}

type preparedItem struct {
	item       UploadWorkItem
	sha1       []byte
	prechecked bool
}

type hashedCandidate struct {
	item UploadWorkItem
	hash []byte
	size int64
	err  error
}

// startPrecheck runs a bounded streaming SHA-1 hasher + adaptive multi-tier batched
// remote deduplication stage ahead of the upload workers.
func (p *pipeline) startPrecheck(
	ctx context.Context,
	a *Api,
	items []UploadWorkItem,
	o UploadOptions,
	onResolved func(FileUploadResult),
) (<-chan preparedItem, <-chan struct{}) {
	var apis []*Api
	if a != nil {
		apis = []*Api{a}
	}
	return p.startPrecheckPool(ctx, apis, items, o, onResolved)
}

func (p *pipeline) startPrecheckPool(
	ctx context.Context,
	apis []*Api,
	items []UploadWorkItem,
	o UploadOptions,
	onResolved func(FileUploadResult),
) (<-chan preparedItem, <-chan struct{}) {
	bufCap := max(512, p.window.ceiling*16)
	ready := make(chan preparedItem, bufCap)
	done := make(chan struct{})

	if o.ForceUpload || len(apis) == 0 {
		go func() {
			defer close(done)
			defer close(ready)
			for _, item := range items {
				select {
				case <-ctx.Done():
					return
				case ready <- preparedItem{item: item}:
				}
			}
		}()
		return ready, done
	}

	totalSingles := 0
	for _, item := range items {
		if item.Kind == UploadWorkSingle && item.Single != nil {
			totalSingles++
		}
	}

	toHash := make(chan UploadWorkItem, 256)
	hashed := make(chan hashedCandidate, 1024)

	// Stage A: feed ordinary single items to hash workers; Live Photos pass through unchanged.
	go func() {
		defer close(toHash)
		for _, item := range items {
			if ctx.Err() != nil {
				return
			}
			if item.Kind != UploadWorkSingle || item.Single == nil {
				select {
				case <-ctx.Done():
					return
				case ready <- preparedItem{item: item}:
				}
				continue
			}
			select {
			case <-ctx.Done():
				return
			case toHash <- item:
			}
		}
	}()

	// Stage B: concurrent local SHA-1 workers.
	var hashWG sync.WaitGroup
	for range hashPrecheckWorkers {
		hashWG.Add(1)
		go func() {
			defer hashWG.Done()
			for item := range toHash {
				if ctx.Err() != nil {
					return
				}
				path := item.Single.Path
				var sz int64
				if info, err := os.Stat(path); err == nil {
					sz = info.Size()
				}
				sum, err := CalculateSHA1(ctx, path)
				if ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case hashed <- hashedCandidate{item: item, hash: sum, size: sz, err: err}:
				}
			}
		}()
	}
	go func() {
		hashWG.Wait()
		close(hashed)
	}()

	// Stage C: adaptive multi-tier batch coordinator (5x5 / 4x25 / 3x125 / 2x250 / 1x500).
	go func() {
		defer close(done)
		defer close(ready)
		defer p.report.ThreadStatus(ThreadStatus{WorkerID: hashBatchWorkerID, Status: "idle"})

		var seenMu sync.Mutex
		seenNewHash := make(map[string]bool)

		apiPool := make(chan *Api, len(apis))
		for _, client := range apis {
			apiPool <- client
		}
		multiClients := len(apis) > 1

		var inFlight atomic.Int32
		doneNotify := make(chan struct{}, 1)
		notifyDone := func() {
			select {
			case doneNotify <- struct{}{}:
			default:
			}
		}

		var batchWG sync.WaitGroup
		runBatch := func(batch []hashedCandidate, client *Api, tier hashBatchTier) {
			defer batchWG.Done()
			defer func() {
				if multiClients {
					apiPool <- client
				}
				inFlight.Add(-1)
				notifyDone()
			}()

			if len(batch) == 0 || ctx.Err() != nil {
				return
			}
			var valid []hashedCandidate
			var hashes [][]byte
			for _, c := range batch {
				if c.err != nil {
					path := uploadWorkPrimaryPath(c.item)
					onResolved(FileUploadResult{
						IsError:      true,
						Error:        c.err,
						ErrorMessage: fmt.Sprintf("计算指纹失败: %v", c.err),
						Path:         path,
						Paths:        uploadWorkPaths(c.item),
					})
					continue
				}
				valid = append(valid, c)
				hashes = append(hashes, c.hash)
			}
			if len(valid) == 0 || ctx.Err() != nil {
				return
			}

			active := max(1, int(inFlight.Load()))
			p.report.ThreadStatus(ThreadStatus{
				WorkerID: hashBatchWorkerID,
				Status:   "checking",
				Message:  fmt.Sprintf("批量查重 %d 项（%d/%d路）…", len(valid), active, tier.concurrency),
			})

			matches, err := client.findRemoteMediaByHashes(ctx, hashes, rpcCheck)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				if errors.Is(err, errRateLimited) {
					p.window.feedbackRateLimit(time.Now())
				} else {
					p.window.feedback(false, time.Now())
				}
				currentWindow.Store(int32(p.window.size()))
				if errors.Is(err, errRateLimited) && smart != nil {
					smart.message("批量查重触发限流，已自动冷却")
				}
				for _, c := range valid {
					path := uploadWorkPrimaryPath(c.item)
					onResolved(FileUploadResult{
						IsError:      true,
						Error:        err,
						ErrorMessage: fmt.Sprintf("批量查重失败: %v", err),
						Path:         path,
						Paths:        uploadWorkPaths(c.item),
					})
				}
				return
			}

			for _, c := range valid {
				if ctx.Err() != nil {
					return
				}
				hHex := hex.EncodeToString(c.hash)
				path := uploadWorkPrimaryPath(c.item)
				if mediaKey := matches[hHex]; mediaKey != "" {
					if c.size > 0 {
						p.report.TotalBytesDelta(-c.size)
					}
					if o.DeleteFromHost && !o.AlbumAutoMode && o.AlbumName == "" {
						removeConfirmed(path, p.report)
					}
					onResolved(FileUploadResult{
						Path:     path,
						Paths:    uploadWorkPaths(c.item),
						MediaKey: mediaKey,
					})
					continue
				}
				seenMu.Lock()
				alreadyInRun := seenNewHash[hHex]
				seenNewHash[hHex] = true
				seenMu.Unlock()
				select {
				case <-ctx.Done():
					return
				case ready <- preparedItem{item: c.item, sha1: c.hash, prechecked: !alreadyInRun}:
				}
			}
		}

		remaining := totalSingles
		for {
			var batch []hashedCandidate
			select {
			case <-ctx.Done():
				batchWG.Wait()
				return
			case first, ok := <-hashed:
				if !ok {
					batchWG.Wait()
					return
				}
				batch = append(batch, first)
			}

			tier := selectHashBatchTier(max(remaining, len(hashed)+len(batch)))
			timer := time.NewTimer(hashBatchWait)
		collect:
			for len(batch) < tier.batchSize {
				select {
				case <-ctx.Done():
					timer.Stop()
					batchWG.Wait()
					return
				case <-timer.C:
					break collect
				case next, ok := <-hashed:
					if !ok {
						break collect
					}
					batch = append(batch, next)
				}
			}
			timer.Stop()
			remaining = max(0, remaining-len(batch))

			// Wait until active check concurrency is below the tier limit
			for int(inFlight.Load()) >= tier.concurrency {
				select {
				case <-ctx.Done():
					batchWG.Wait()
					return
				case <-doneNotify:
				}
			}

			var client *Api
			if multiClients {
				select {
				case <-ctx.Done():
					batchWG.Wait()
					return
				case client = <-apiPool:
				}
			} else {
				client = apis[0]
			}

			inFlight.Add(1)
			batchWG.Add(1)
			go runBatch(batch, client, tier)
		}
	}()

	return ready, done
}
