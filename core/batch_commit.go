package core

import (
	"app/generated"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"google.golang.org/protobuf/proto"
)

const batchMax = 50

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

func batchPayload(entries []batchEntry) ([]byte, error) {
	if len(entries) == 0 || len(entries) > batchMax {
		return nil, errors.New("批次大小错误")
	}
	var merged *generated.CreateMediaItemsRequest
	for _, entry := range entries {
		var single generated.CreateMediaItemsRequest
		if proto.Unmarshal(entry.job.payload, &single) != nil || len(single.BlueprintArray) != 1 {
			return nil, errors.New("提交数据损坏")
		}
		if merged == nil {
			merged = &single
			continue
		}
		if !proto.Equal(merged.UploadDeviceInfo, single.UploadDeviceInfo) {
			return nil, errors.New("批次上传设置不一致")
		}
		merged.BlueprintArray = append(merged.BlueprintArray, single.BlueprintArray[0])
	}
	return proto.Marshal(merged)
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
func (p *pipeline) sendGroup(ctx context.Context, a *Api, group []batchEntry, attempt int) {
	if ctx.Err() != nil {
		return
	}
	payload, e := batchPayload(group)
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
	if e == nil {
		if keys := batchKeys(data, len(group)); keys != nil {
			for i, v := range group {
				v.reply <- batchReply{key: keys[i]}
			}
			return
		}
		e = errors.New("批量提交响应不完整，需核对入库")
	}
	if ctx.Err() != nil {
		return
	}
	// Reduce the window once per failed RPC, not once per member.
	p.window.feedback(false, time.Now())
	currentWindow.Store(int32(p.window.size()))
	for _, v := range group {
		v.job.failed = true
		status(v, attempt+1)
	}
	if errors.Is(e, errRateLimited) {
		if a.waitRPCCooldown(ctx) != nil {
			return
		}
	} else {
		if p.pauseRetry(ctx, attempt) != nil {
			return
		}
		if a.waitRPCCooldown(ctx) != nil {
			return
		}
	}
	hashes := make([][]byte, 0, len(group))
	for _, v := range group {
		hashes = append(hashes, v.job.hash)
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
		for _, v := range group {
			v.reply <- batchReply{err: errors.New(msg)}
		}
		return
	}
	var missing []batchEntry
	for _, v := range group {
		if ctx.Err() != nil {
			return
		}
		key := matches[hex.EncodeToString(v.job.hash)]
		switch {
		case key != "":
			v.reply <- batchReply{key: key}
		case attempt < 2 && (retry || errors.Is(e, errConflict) || errors.Is(e, errRateLimited)):
			missing = append(missing, v)
		default:
			v.reply <- batchReply{err: e}
		}
	}
	if len(missing) > 0 {
		size := (len(missing) + 1) / 2
		for start := 0; start < len(missing); start += size {
			p.sendGroup(ctx, a, missing[start:min(start+size, len(missing))], attempt+1)
		}
	}
}
