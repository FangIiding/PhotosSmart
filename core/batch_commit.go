package core

import (
	"app/generated"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const batchMax = 50

// Typed errors returned from batch commit so pipeline recovery can distinguish
// expired upload tokens (re-upload fresh) from permanent media rejections.
var (
	errUploadTokenExpired = errors.New("上传凭据已过期，需重新上传")
	errBatchIncomplete    = errors.New("批量提交响应不完整，需核对入库")
)

type batchEntry struct {
	job    *fileJob
	worker int
	path   string
	reply  chan batchReply
}
type batchReply struct {
	key string
	err error
}

// batchItemResult holds the decoded wire fields of one CreateMediaItemsResponse.Item.
// Empirically verified against photosdata-pa CreateMediaItems (16538846908252377752):
//   - field 1 (bytes): echoed MediaItemBlueprint.upload_token
//   - field 2 (varint): Google canonical status code (0=OK, 3=INVALID_ARGUMENT, 5=NOT_FOUND, 6=ALREADY_EXISTS, 4/8/10/13/14=transient)
//   - field 3 (bytes): ResultItem { field 1 = media_key }
//   - field 4 (varint): optional rejection sub-reason
type batchItemResult struct {
	matched     bool
	uploadToken []byte
	statusCode  uint64
	reasonCode  uint64
	mediaKey    string
	ambiguous   bool
}

func isTransientCommitCode(code uint64) bool {
	switch code {
	case 4, 8, 10, 13, 14: // DEADLINE_EXCEEDED, RESOURCE_EXHAUSTED, ABORTED, INTERNAL, UNAVAILABLE
		return true
	default:
		return false
	}
}

func formatCommitItemError(res batchItemResult, gotItems, wantItems int) error {
	if !res.matched {
		if gotItems != wantItems {
			return fmt.Errorf("%w (收到 %d/%d 项)", errBatchIncomplete, gotItems, wantItems)
		}
		return errBatchIncomplete
	}
	switch res.statusCode {
	case 3:
		return fmt.Errorf("Google 拒绝入库：文件可能损坏或格式不受支持 (code=3)")
	case 5:
		return errUploadTokenExpired
	case 6:
		return fmt.Errorf("提交重复或冲突，云端暂未查到入库记录 (code=6)")
	case 4, 8, 10, 13, 14:
		return fmt.Errorf("服务端暂时异常，提交未完成 (code=%d)", res.statusCode)
	case 0:
		if res.ambiguous {
			return fmt.Errorf("%w (返回媒体标识冲突)", errBatchIncomplete)
		}
		return fmt.Errorf("%w (空媒体标识)", errBatchIncomplete)
	default:
		return fmt.Errorf("服务端拒绝提交 (code=%d)", res.statusCode)
	}
}

func batchPayload(entries []batchEntry) ([]byte, error) {
	raw, _, err := batchPayloadWithTokens(entries)
	return raw, err
}

func batchPayloadWithTokens(entries []batchEntry) ([]byte, [][]byte, error) {
	if len(entries) == 0 || len(entries) > batchMax {
		return nil, nil, errors.New("批次大小错误")
	}
	var merged *generated.CreateMediaItemsRequest
	tokens := make([][]byte, 0, len(entries))
	for _, entry := range entries {
		var single generated.CreateMediaItemsRequest
		if proto.Unmarshal(entry.job.payload, &single) != nil || len(single.BlueprintArray) != 1 {
			return nil, nil, errors.New("提交数据损坏")
		}
		bp := single.BlueprintArray[0]
		tok := append([]byte(nil), bp.GetUploadToken()...)
		tokens = append(tokens, tok)
		if merged == nil {
			merged = &single
			continue
		}
		if !proto.Equal(merged.UploadDeviceInfo, single.UploadDeviceInfo) {
			return nil, nil, errors.New("批次上传设置不一致")
		}
		merged.BlueprintArray = append(merged.BlueprintArray, bp)
	}
	raw, err := proto.Marshal(merged)
	if err != nil {
		return nil, nil, err
	}
	return raw, tokens, nil
}

func parseCreateMediaResponseItem(raw []byte) (batchItemResult, error) {
	var res batchItemResult
	for len(raw) > 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return batchItemResult{}, protowire.ParseError(n)
		}
		raw = raw[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			b, m := protowire.ConsumeBytes(raw)
			if m < 0 {
				return batchItemResult{}, protowire.ParseError(m)
			}
			raw = raw[m:]
			res.uploadToken = append([]byte(nil), b...)
		case num == 2 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(raw)
			if m < 0 {
				return batchItemResult{}, protowire.ParseError(m)
			}
			raw = raw[m:]
			res.statusCode = v
		case num == 3 && typ == protowire.BytesType:
			b, m := protowire.ConsumeBytes(raw)
			if m < 0 {
				return batchItemResult{}, protowire.ParseError(m)
			}
			raw = raw[m:]
			var resultItem generated.CreateMediaItemResult
			if err := proto.Unmarshal(b, &resultItem); err == nil {
				if mk := resultItem.GetMediaKey(); mk != "" {
					res.mediaKey = mk
				}
			}
		case num == 4 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(raw)
			if m < 0 {
				return batchItemResult{}, protowire.ParseError(m)
			}
			raw = raw[m:]
			res.reasonCode = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, raw)
			if m < 0 {
				return batchItemResult{}, protowire.ParseError(m)
			}
			raw = raw[m:]
		}
	}
	res.matched = true
	return res, nil
}

// parseBatchCommitResponse decodes per-item outcomes from CreateMediaItemsResponse.
// When echoed UploadTokens are present and unique across expectedTokens, items are
// matched by exact UploadToken (safe against reordering or omitted items); otherwise
// positional matching is used when len(parsed) == len(expectedTokens).
func parseBatchCommitResponse(data []byte, expectedTokens [][]byte, group []batchEntry) ([]batchItemResult, int, error) {
	var parsed []batchItemResult
	cur := data
	for len(cur) > 0 {
		num, typ, n := protowire.ConsumeTag(cur)
		if n < 0 {
			return nil, 0, protowire.ParseError(n)
		}
		cur = cur[n:]
		if num == 1 && typ == protowire.BytesType {
			b, m := protowire.ConsumeBytes(cur)
			if m < 0 {
				return nil, 0, protowire.ParseError(m)
			}
			cur = cur[m:]
			item, err := parseCreateMediaResponseItem(b)
			if err != nil {
				return nil, 0, err
			}
			parsed = append(parsed, item)
		} else {
			m := protowire.ConsumeFieldValue(num, typ, cur)
			if m < 0 {
				return nil, 0, protowire.ParseError(m)
			}
			cur = cur[m:]
		}
	}

	n := len(expectedTokens)
	out := make([]batchItemResult, n)

	// Build unique expectedToken -> slot index map when all expected tokens are distinct and non-empty.
	tokenIndex := make(map[string]int, n)
	canMatchByToken := n > 0
	for i, tok := range expectedTokens {
		if len(tok) == 0 {
			canMatchByToken = false
			break
		}
		k := string(tok)
		if _, dup := tokenIndex[k]; dup {
			canMatchByToken = false
			break
		}
		tokenIndex[k] = i
	}
	hasEchoedToken := false
	for _, item := range parsed {
		if len(item.uploadToken) > 0 {
			hasEchoedToken = true
			break
		}
	}

	if canMatchByToken && hasEchoedToken {
		seenSlot := make([]bool, n)
		for _, item := range parsed {
			if len(item.uploadToken) == 0 {
				continue
			}
			idx, ok := tokenIndex[string(item.uploadToken)]
			if !ok {
				continue
			}
			if seenSlot[idx] {
				out[idx].mediaKey = ""
				out[idx].ambiguous = true
				continue
			}
			seenSlot[idx] = true
			out[idx] = item
		}
	} else if len(parsed) == n {
		copy(out, parsed)
	}

	// Guard against duplicate MediaKey assigned to two different files (different SHA-1).
	type keyOwner struct {
		idx int
		sha string
	}
	owners := make(map[string]keyOwner, n)
	for i := range out {
		if !out[i].matched || out[i].statusCode != 0 || out[i].mediaKey == "" {
			continue
		}
		sha := ""
		if i < len(group) && group[i].job != nil && len(group[i].job.hash) > 0 {
			sha = hex.EncodeToString(group[i].job.hash)
		}
		if prev, dup := owners[out[i].mediaKey]; dup && (sha == "" || prev.sha == "" || prev.sha != sha) {
			out[prev.idx].mediaKey = ""
			out[prev.idx].ambiguous = true
			out[i].mediaKey = ""
			out[i].ambiguous = true
			continue
		}
		owners[out[i].mediaKey] = keyOwner{idx: i, sha: sha}
	}

	return out, len(parsed), nil
}

func batchKeys(data []byte, n int) []string {
	var response generated.CreateMediaItemsResponse
	if proto.Unmarshal(data, &response) != nil || len(response.Item) != n {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, n)
	for _, item := range response.Item {
		key := item.GetResultItem().GetMediaKey()
		if key == "" || seen[key] {
			return nil
		}
		seen[key] = true
		out = append(out, key)
	}
	return out
}

func (p *pipeline) batchLoop(ctx context.Context, a *Api) {
	a.client.Timeout = 90 * time.Second
	for {
		var group []batchEntry
		select {
		case <-ctx.Done():
			return
		case first := <-p.batches:
			group = append(group, first)
		}
		timer := time.NewTimer(1200 * time.Millisecond)
	collect:
		for len(group) < batchMax {
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				break collect
			case next := <-p.batches:
				group = append(group, next)
			}
		}
		timer.Stop()
		p.sendGroup(ctx, a, group, 0)
	}
}

type unresolvedEntry struct {
	entry     batchEntry
	res       batchItemResult
	retryable bool
	err       error
}

func (p *pipeline) sendGroup(ctx context.Context, a *Api, group []batchEntry, attempt int) {
	if ctx.Err() != nil {
		return
	}
	payload, expectedTokens, e := batchPayloadWithTokens(group)
	if e != nil {
		for _, v := range group {
			v.reply <- batchReply{err: e}
		}
		return
	}
	status := func(v batchEntry, attempt int) {
		p.report.ThreadStatus(ThreadStatus{WorkerID: v.worker, Status: "finalizing", FilePath: v.path, FileName: filepath.Base(v.path), Attempt: attempt, Message: fmt.Sprintf("批量提交 %d 项", len(group))})
	}
	for _, v := range group {
		status(v, 0)
	}

	data, retry, e := a.commitBody(ctx, payload)
	if ctx.Err() != nil {
		return
	}

	var unresolved []unresolvedEntry
	reduceWindow := false

	if e == nil {
		items, gotCount, parseErr := parseBatchCommitResponse(data, expectedTokens, group)
		if parseErr != nil {
			reduceWindow = true
			fallbackErr := fmt.Errorf("%w (响应解析失败)", errBatchIncomplete)
			for _, v := range group {
				unresolved = append(unresolved, unresolvedEntry{
					entry:     v,
					retryable: attempt < 1,
					err:       fallbackErr,
				})
			}
		} else {
			for i, v := range group {
				res := items[i]
				if res.matched && res.statusCode == 0 && res.mediaKey != "" && !res.ambiguous {
					v.reply <- batchReply{key: res.mediaKey}
					continue
				}
				itemErr := formatCommitItemError(res, gotCount, len(group))
				canRetry := false
				switch {
				case !res.matched:
					canRetry = attempt < 1
					reduceWindow = true
				case res.statusCode == 6 || isTransientCommitCode(res.statusCode):
					canRetry = attempt < 2
					if isTransientCommitCode(res.statusCode) {
						reduceWindow = true
					}
				case res.statusCode == 0:
					canRetry = attempt < 1
					reduceWindow = true
				case res.statusCode == 5:
					// Expired/unknown upload token: cannot succeed by re-committing the same token;
					// pipeline.executePrepared will clear pending and re-upload fresh once.
					canRetry = false
				case res.statusCode == 3:
					// Permanent per-file rejection (corrupt/unsupported media): do not halve global window.
					canRetry = false
				default:
					canRetry = attempt < 1
				}
				unresolved = append(unresolved, unresolvedEntry{
					entry:     v,
					res:       res,
					retryable: canRetry,
					err:       itemErr,
				})
			}
			if len(unresolved) == 0 {
				return
			}
		}
	} else {
		reduceWindow = true
		httpRetryable := attempt < 2 && (retry || errors.Is(e, errConflict) || errors.Is(e, errRateLimited))
		for _, v := range group {
			unresolved = append(unresolved, unresolvedEntry{
				entry:     v,
				retryable: httpRetryable,
				err:       e,
			})
		}
	}

	if ctx.Err() != nil {
		return
	}
	// Reduce the window once per failed RPC, not once per member, and never for
	// purely per-file permanent rejections (e.g. code=3 corrupt file) or expired tokens.
	if reduceWindow {
		if errors.Is(e, errRateLimited) {
			p.window.feedbackRateLimit(time.Now())
		} else {
			p.window.feedback(false, time.Now())
		}
		currentWindow.Store(int32(p.window.size()))
	}
	for _, u := range unresolved {
		if reduceWindow {
			u.entry.job.failed = true
		}
		status(u.entry, attempt+1)
	}
	if errors.Is(e, errRateLimited) {
		if a.waitRPCCooldown(ctx) != nil {
			return
		}
	} else if reduceWindow || len(unresolved) > 0 {
		// Wait briefly before verifying cloud indexing for unresolved items.
		if e != nil || reduceWindow {
			if p.pauseRetry(ctx, attempt) != nil {
				return
			}
		}
		if a.waitRPCCooldown(ctx) != nil {
			return
		}
	}

	hashes := make([][]byte, 0, len(unresolved))
	for _, u := range unresolved {
		hashes = append(hashes, u.entry.job.hash)
	}
	matches, lookup := a.findRemoteMediaByHashes(ctx, hashes, rpcVerify)
	if ctx.Err() != nil {
		return
	}
	if lookup != nil {
		msg := "提交结果待确认，查重失败"
		if errors.Is(lookup, errRateLimited) {
			msg = "提交结果待确认，查重受限 (HTTP 429)"
		}
		for _, u := range unresolved {
			u.entry.reply <- batchReply{err: errors.New(msg)}
		}
		return
	}

	var missing []batchEntry
	for _, u := range unresolved {
		if ctx.Err() != nil {
			return
		}
		key := matches[hex.EncodeToString(u.entry.job.hash)]
		switch {
		case key != "":
			u.entry.reply <- batchReply{key: key}
		case u.retryable:
			missing = append(missing, u.entry)
		default:
			u.entry.reply <- batchReply{err: u.err}
		}
	}
	if len(missing) > 0 {
		size := (len(missing) + 1) / 2
		for start := 0; start < len(missing); start += size {
			p.sendGroup(ctx, a, missing[start:min(start+size, len(missing))], attempt+1)
		}
	}
}
