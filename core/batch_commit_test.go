package core

import (
	"app/generated"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func buildRawCommitItem(uploadToken []byte, statusCode uint64, mediaKey string, reasonCode uint64) []byte {
	var item []byte
	if len(uploadToken) > 0 {
		item = protowire.AppendTag(item, 1, protowire.BytesType)
		item = protowire.AppendBytes(item, uploadToken)
	}
	if statusCode != 0 {
		item = protowire.AppendTag(item, 2, protowire.VarintType)
		item = protowire.AppendVarint(item, statusCode)
	}
	if mediaKey != "" {
		resBytes, _ := proto.Marshal(&generated.CreateMediaItemResult{MediaKey: mediaKey})
		item = protowire.AppendTag(item, 3, protowire.BytesType)
		item = protowire.AppendBytes(item, resBytes)
	}
	if reasonCode != 0 {
		item = protowire.AppendTag(item, 4, protowire.VarintType)
		item = protowire.AppendVarint(item, reasonCode)
	}
	var top []byte
	top = protowire.AppendTag(top, 1, protowire.BytesType)
	top = protowire.AppendBytes(top, item)
	return top
}

func makeBatchEntryFixture(t *testing.T, p *pipeline, idx int, tokenSuffix string) (batchEntry, []byte) {
	t.Helper()
	name := fmt.Sprintf("sample-%d.jpg", idx)
	hash := []byte(fmt.Sprintf("sha1-fixture-00000%02d", idx))
	job := &fileJob{pipeline: p, hash: hash}
	a := &Api{job: job, useQuota: true}
	_, err := a.CommitUpload(&generated.CommitToken{Field1: 2, Field2: []byte(tokenSuffix)}, name, hash, 946699200)
	if !errors.Is(err, errQueued) {
		t.Fatalf("expected errQueued, got %v", err)
	}
	var single generated.CreateMediaItemsRequest
	if err := proto.Unmarshal(job.payload, &single); err != nil {
		t.Fatal(err)
	}
	return batchEntry{job: job, worker: idx, path: name, reply: make(chan batchReply, 1)}, single.BlueprintArray[0].GetUploadToken()
}

func TestBatchCommitPayload(t *testing.T) {
	for _, n := range []int{1, 2, 5, 10, 20, 30, 50, 51} {
		entries := make([]batchEntry, n)
		reply := &generated.CreateMediaItemsResponse{}
		for i := range entries {
			name := fmt.Sprintf("sample-%d", i)
			job := &fileJob{}
			a := &Api{job: job, useQuota: true}
			_, err := a.CommitUpload(&generated.CommitToken{Field1: 1, Field2: []byte("fixture")}, name, []byte(name), 946699200)
			if err != errQueued {
				t.Fatal(err)
			}
			entries[i].job = job
			reply.Item = append(reply.Item, &generated.CreateMediaItemResponseItem{ResultItem: &generated.CreateMediaItemResult{MediaKey: name}})
		}
		raw, e := batchPayload(entries)
		if n > 50 {
			if e == nil {
				t.Fatal("oversized batch")
			}
			continue
		}
		var decoded generated.CreateMediaItemsRequest
		if e != nil || proto.Unmarshal(raw, &decoded) != nil || len(decoded.BlueprintArray) != n {
			t.Fatal(n, e)
		}
		data, _ := proto.Marshal(reply)
		keys := batchKeys(data, n)
		if len(keys) != n || batchKeys(data, n+1) != nil {
			t.Fatal("invalid count")
		}
		for i, k := range keys {
			if decoded.BlueprintArray[i].FileName != k {
				t.Fatal("order")
			}
		}
		if n > 1 {
			reply.Item[0] = reply.Item[1]
			data, _ = proto.Marshal(reply)
			if batchKeys(data, n) != nil {
				t.Fatal("duplicate")
			}
		}
		reply.Item[0] = &generated.CreateMediaItemResponseItem{}
		data, _ = proto.Marshal(reply)
		if batchKeys(data, n) != nil {
			t.Fatal("missing key")
		}
	}
}

// Verifies that when Google rejects 1 corrupt file (code=3) and 1 expired token (code=5)
// inside a 4-item batch:
//   - The 2 valid items succeed immediately without extra HashCheck or failure.
//   - The global concurrency window is NOT halved by per-file code=3/code=5.
//   - code=3 produces a clear media rejection message, and code=5 returns errUploadTokenExpired.
func TestSendGroupPartialCommitIsolatesRejections(t *testing.T) {
	p := &pipeline{window: flightWindow{limit: 16, ceiling: 32}, report: NopReporter{}}
	e0, tok0 := makeBatchEntryFixture(t, p, 0, "tok-good-0")
	e1, tok1 := makeBatchEntryFixture(t, p, 1, "tok-bad-media-1")
	e2, tok2 := makeBatchEntryFixture(t, p, 2, "tok-good-2")
	e3, tok3 := makeBatchEntryFixture(t, p, 3, "tok-expired-3")
	group := []batchEntry{e0, e1, e2, e3}

	// Build response with items intentionally out of order to verify UploadToken matching.
	var respBody []byte
	respBody = append(respBody, buildRawCommitItem(tok2, 0, "MK-GOOD-2", 0)...)
	respBody = append(respBody, buildRawCommitItem(tok1, 3, "", 2)...)
	respBody = append(respBody, buildRawCommitItem(tok0, 0, "MK-GOOD-0", 0)...)
	respBody = append(respBody, buildRawCommitItem(tok3, 5, "", 0)...)

	var lookupCount int
	var lookedUpHashes [][]byte
	tr := simulatedCommit(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "5084965799730810217") {
			lookupCount++
			reqBody, _ := io.ReadAll(r.Body)
			lookedUpHashes = decodeRequestHashes(reqBody)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{},
				Body:       io.NopCloser(bytes.NewReader(encodeMockRemoteMatches(nil))),
			}, nil
		}
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{},
			Body:       io.NopCloser(bytes.NewReader(respBody)),
		}, nil
	})
	api := &Api{
		client:            &http.Client{Transport: tr},
		authResponseCache: map[string]string{"Expiry": "4102444800", "Auth": "test"},
	}

	p.sendGroup(context.Background(), api, group, 0)

	r0, r1, r2, r3 := <-e0.reply, <-e1.reply, <-e2.reply, <-e3.reply
	if r0.err != nil || r0.key != "MK-GOOD-0" {
		t.Fatalf("item 0 should succeed with MK-GOOD-0, got %+v", r0)
	}
	if r2.err != nil || r2.key != "MK-GOOD-2" {
		t.Fatalf("item 2 should succeed with MK-GOOD-2, got %+v", r2)
	}
	if r1.err == nil || !strings.Contains(r1.err.Error(), "code=3") {
		t.Fatalf("item 1 should report code=3 rejection, got %+v", r1)
	}
	if !errors.Is(r3.err, errUploadTokenExpired) {
		t.Fatalf("item 3 should return errUploadTokenExpired, got %+v", r3)
	}
	if lookupCount != 1 || len(lookedUpHashes) != 2 {
		t.Fatalf("expected 1 lookup for only the 2 unresolved items, got count=%d hashes=%d", lookupCount, len(lookedUpHashes))
	}
	if p.window.size() != 16 {
		t.Fatalf("expected concurrency window to remain 16 for per-file code=3/5, got %d", p.window.size())
	}
}

// Verifies that when Google returns a transient per-item error (code=14) or code=6
// ALREADY_EXISTS without MediaKey, healthy items succeed immediately while only the
// unresolved items are verified via HashCheck and split-retried if still missing.
func TestSendGroupTransientPerItemRetriesOnlyMissing(t *testing.T) {
	p := &pipeline{window: flightWindow{limit: 8, ceiling: 16}, report: NopReporter{}}
	e0, tok0 := makeBatchEntryFixture(t, p, 0, "tok-ok-0")
	e1, tok1 := makeBatchEntryFixture(t, p, 1, "tok-dup-1")
	e2, tok2 := makeBatchEntryFixture(t, p, 2, "tok-transient-2")
	group := []batchEntry{e0, e1, e2}

	commitCalls := 0
	tr := simulatedCommit(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "5084965799730810217") {
			// Item 1 (code=6) is already in cloud; Item 2 (code=14) is not yet committed.
			hits := map[string]string{
				hex.EncodeToString(e1.job.hash): "MK-EXISTING-1",
			}
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{},
				Body:       io.NopCloser(bytes.NewReader(encodeMockRemoteMatches(hits))),
			}, nil
		}
		commitCalls++
		var body []byte
		if commitCalls == 1 {
			body = append(body, buildRawCommitItem(tok0, 0, "MK-OK-0", 0)...)
			body = append(body, buildRawCommitItem(tok1, 6, "", 0)...)
			body = append(body, buildRawCommitItem(tok2, 14, "", 0)...)
		} else {
			// Retry contains only item 2 and succeeds.
			reqBody, _ := io.ReadAll(r.Body)
			var req generated.CreateMediaItemsRequest
			if err := proto.Unmarshal(reqBody, &req); err != nil || len(req.BlueprintArray) != 1 {
				t.Errorf("expected retry batch size 1, got %d err=%v", len(req.BlueprintArray), err)
			}
			body = append(body, buildRawCommitItem(tok2, 0, "MK-RETRIED-2", 0)...)
		}
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{},
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil
	})
	api := &Api{
		client:            &http.Client{Transport: tr},
		authResponseCache: map[string]string{"Expiry": "4102444800", "Auth": "test"},
	}

	p.sendGroup(context.Background(), api, group, 0)

	r0, r1, r2 := <-e0.reply, <-e1.reply, <-e2.reply
	if r0.err != nil || r0.key != "MK-OK-0" {
		t.Fatalf("item 0 failed: %+v", r0)
	}
	if r1.err != nil || r1.key != "MK-EXISTING-1" {
		t.Fatalf("item 1 should recover from HashCheck: %+v", r1)
	}
	if r2.err != nil || r2.key != "MK-RETRIED-2" {
		t.Fatalf("item 2 should recover on split retry: %+v", r2)
	}
	if commitCalls != 2 {
		t.Fatalf("expected 2 commit RPCs, got %d", commitCalls)
	}
}
