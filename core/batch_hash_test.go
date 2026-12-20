package core

import (
	"app/generated"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func encodeMockRemoteMatches(pairs map[string]string) []byte {
	var f1 []byte
	for shaHex, mediaKey := range pairs {
		sha, _ := hex.DecodeString(shaHex)
		var w1 []byte
		if len(sha) > 0 {
			w1 = appendProtoBytesField(w1, 1, sha)
		}
		var w2 []byte
		w2 = protowire.AppendTag(w2, 1, protowire.BytesType)
		w2 = protowire.AppendString(w2, mediaKey)

		var entry []byte
		if len(w1) > 0 {
			entry = appendProtoBytesField(entry, 1, w1)
		}
		entry = appendProtoBytesField(entry, 2, w2)
		f1 = appendProtoBytesField(f1, 2, entry)
	}
	return appendProtoBytesField(nil, 1, f1)
}

func decodeRequestHashes(body []byte) [][]byte {
	var out [][]byte
	for len(body) > 0 {
		num, typ, n := protowire.ConsumeTag(body)
		if n < 0 {
			break
		}
		body = body[n:]
		if num == 1 && typ == protowire.BytesType {
			f1, m := protowire.ConsumeBytes(body)
			body = body[m:]
			for len(f1) > 0 {
				sn, st, snLen := protowire.ConsumeTag(f1)
				if snLen < 0 {
					break
				}
				f1 = f1[snLen:]
				if sn == 1 && st == protowire.BytesType {
					entry, sm := protowire.ConsumeBytes(f1)
					f1 = f1[sm:]
					for len(entry) > 0 {
						en, et, enLen := protowire.ConsumeTag(entry)
						if enLen < 0 {
							break
						}
						entry = entry[enLen:]
						if en == 1 && et == protowire.BytesType {
							h, em := protowire.ConsumeBytes(entry)
							entry = entry[em:]
							out = append(out, append([]byte(nil), h...))
						} else {
							em := protowire.ConsumeFieldValue(en, et, entry)
							entry = entry[em:]
						}
					}
				} else {
					sm := protowire.ConsumeFieldValue(sn, st, f1)
					f1 = f1[sm:]
				}
			}
		} else {
			m := protowire.ConsumeFieldValue(num, typ, body)
			body = body[m:]
		}
	}
	return out
}

func TestBatchHashEncodeDecodeAndStrictness(t *testing.T) {
	h1 := sha1.Sum([]byte("photo-1"))
	h2 := sha1.Sum([]byte("photo-2"))
	h3 := sha1.Sum([]byte("photo-3"))

	// Encode with a duplicate h1 -> should dedupe to 3 entries
	raw := encodeBatchHashCheck([][]byte{h1[:], h2[:], h1[:], h3[:]})
	gotReq := decodeRequestHashes(raw)
	if len(gotReq) != 3 {
		t.Fatalf("expected 3 unique hashes in request, got %d", len(gotReq))
	}

	// Decode multi-match response
	want := map[string]string{
		hex.EncodeToString(h1[:]): "key-1",
		hex.EncodeToString(h3[:]): "key-3",
	}
	respBytes := encodeMockRemoteMatches(want)
	got, err := decodeBatchRemoteMatches(respBytes, [][]byte{h1[:], h2[:], h3[:]})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[hex.EncodeToString(h1[:])] != "key-1" || got[hex.EncodeToString(h3[:])] != "key-3" {
		t.Fatalf("unexpected decoded matches: %+v", got)
	}

	// Strictness: multi-hash request must NOT assign a key-only entry lacking sha1_hash
	keyOnly := encodeMockRemoteMatches(map[string]string{"": "ambiguous-key"})
	strictGot, err := decodeBatchRemoteMatches(keyOnly, [][]byte{h1[:], h2[:]})
	if err != nil {
		t.Fatal(err)
	}
	if len(strictGot) != 0 {
		t.Fatalf("multi-hash batch must ignore entries without sha1_hash, got %+v", strictGot)
	}
	// Single-hash fallback preserves backward compatibility with key-only mocks
	singleGot, err := decodeBatchRemoteMatches(keyOnly, [][]byte{h1[:]})
	if err != nil || singleGot[hex.EncodeToString(h1[:])] != "ambiguous-key" {
		t.Fatalf("single-hash fallback failed: got=%+v err=%v", singleGot, err)
	}
}

func TestStartPrecheckBatchesAndBypassesUploadWorkers(t *testing.T) {
	tmp := t.TempDir()
	const dupCount = 70
	const newCount = 48
	var items []UploadWorkItem
	remoteDupes := map[string]string{}

	for i := 0; i < dupCount; i++ {
		p := filepath.Join(tmp, fmt.Sprintf("dup-%03d.jpg", i))
		data := []byte(fmt.Sprintf("existing-remote-photo-%d", i))
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
		sum := sha1.Sum(data)
		remoteDupes[hex.EncodeToString(sum[:])] = fmt.Sprintf("remote-key-%d", i)
		items = append(items, UploadWorkItem{Kind: UploadWorkSingle, Single: &SingleMedia{Path: p}})
	}
	for i := 0; i < newCount; i++ {
		p := filepath.Join(tmp, fmt.Sprintf("new-%03d.jpg", i))
		data := []byte(fmt.Sprintf("brand-new-photo-%d", i))
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
		items = append(items, UploadWorkItem{Kind: UploadWorkSingle, Single: &SingleMedia{Path: p}})
	}
	// Add two identical local new files to verify second copy forces re-check
	twinData := []byte("identical-local-new-file")
	for _, name := range []string{"twin-a.jpg", "twin-b.jpg"} {
		p := filepath.Join(tmp, name)
		if err := os.WriteFile(p, twinData, 0600); err != nil {
			t.Fatal(err)
		}
		items = append(items, UploadWorkItem{Kind: UploadWorkSingle, Single: &SingleMedia{Path: p}})
	}

	var rpcCalls atomic.Int32
	api := &Api{
		client: &http.Client{Transport: mockRoundTripper(func(r *http.Request) (*http.Response, error) {
			rpcCalls.Add(1)
			reqBody, _ := io.ReadAll(r.Body)
			reqHashes := decodeRequestHashes(reqBody)
			hits := map[string]string{}
			for _, h := range reqHashes {
				hHex := hex.EncodeToString(h)
				if k, ok := remoteDupes[hHex]; ok {
					hits[hHex] = k
				}
			}
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(encodeMockRemoteMatches(hits))),
			}, nil
		})},
		authResponseCache: map[string]string{"Auth": "synthetic", "Expiry": "9999999999"},
	}

	p := &pipeline{
		window: flightWindow{limit: 16, ceiling: 16},
		report: NopReporter{},
	}

	var mu sync.Mutex
	var resolved []FileUploadResult
	ready, done := p.startPrecheck(context.Background(), api, items, UploadOptions{}, func(r FileUploadResult) {
		mu.Lock()
		resolved = append(resolved, r)
		mu.Unlock()
	})

	var toUpload []preparedItem
	for prep := range ready {
		toUpload = append(toUpload, prep)
	}
	<-done

	if got := rpcCalls.Load(); got == 0 || got > 4 {
		t.Fatalf("expected batched RPC count (1..4) for 120 files, got %d", got)
	}
	if len(resolved) != dupCount {
		t.Fatalf("expected %d duplicates resolved directly, got %d", dupCount, len(resolved))
	}
	for _, r := range resolved {
		if r.IsError || r.MediaKey == "" {
			t.Fatalf("unexpected error/empty key in resolved duplicate: %+v", r)
		}
	}
	if len(toUpload) != newCount+2 {
		t.Fatalf("expected %d new items queued for upload, got %d", newCount+2, len(toUpload))
	}
	twinPrechecked := 0
	twinRecheck := 0
	twinSum := sha1.Sum(twinData)
	for _, prep := range toUpload {
		if len(prep.sha1) != 20 {
			t.Fatalf("missing precomputed SHA-1 for %s", prep.item.Single.Path)
		}
		if bytes.Equal(prep.sha1, twinSum[:]) {
			if prep.prechecked {
				twinPrechecked++
			} else {
				twinRecheck++
			}
		}
	}
	if twinPrechecked != 1 || twinRecheck != 1 {
		t.Fatalf("expected 1 prechecked + 1 recheck for identical local new files, got %d / %d", twinPrechecked, twinRecheck)
	}
}

func TestSendGroupUsesSingleBatchLookupOn409(t *testing.T) {
	var lookupRPCs atomic.Int32
	expected := map[string]string{}

	group := make([]batchEntry, 10)
	for i := range group {
		sum := sha1.Sum([]byte(fmt.Sprintf("batch-409-%d", i)))
		expected[hex.EncodeToString(sum[:])] = fmt.Sprintf("confirmed-key-%d", i)
		job := &fileJob{hash: sum[:]}
		tmp := &Api{job: job, useQuota: true}
		_, _ = tmp.CommitUpload(&generated.CommitToken{Field1: 1, Field2: []byte("tok")}, fmt.Sprintf("f-%d.jpg", i), sum[:], 946699200)
		group[i] = batchEntry{job: job, worker: i, path: fmt.Sprintf("f-%d.jpg", i), reply: make(chan batchReply, 1)}
	}

	api := &Api{
		client: &http.Client{Transport: mockRoundTripper(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "5084965799730810217") {
				lookupRPCs.Add(1)
				reqBody, _ := io.ReadAll(r.Body)
				reqHashes := decodeRequestHashes(reqBody)
				if len(reqHashes) != 10 {
					t.Errorf("expected single batch lookup of 10 hashes, got %d", len(reqHashes))
				}
				return &http.Response{
					StatusCode: 200,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(encodeMockRemoteMatches(expected))),
				}, nil
			}
			return &http.Response{StatusCode: http.StatusConflict, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(nil))}, nil
		})},
		authResponseCache: map[string]string{"Auth": "synthetic", "Expiry": "9999999999"},
	}

	p := &pipeline{window: flightWindow{limit: 8, ceiling: 16}, report: NopReporter{}}
	p.sendGroup(context.Background(), api, group, 0)

	if got := lookupRPCs.Load(); got != 1 {
		t.Fatalf("expected exactly 1 batch lookup RPC for 10-item 409 group, got %d", got)
	}
	for i, entry := range group {
		reply := <-entry.reply
		wantKey := fmt.Sprintf("confirmed-key-%d", i)
		if reply.err != nil || reply.key != wantKey {
			t.Fatalf("item %d: got key=%q err=%v, want %q", i, reply.key, reply.err, wantKey)
		}
	}
}

func TestSelectHashBatchTier(t *testing.T) {
	cases := []struct {
		backlog int
		wantSz  int
		wantCon int
	}{
		{1, 5, 5},
		{19, 5, 5},
		{20, 25, 4},
		{99, 25, 4},
		{100, 125, 3},
		{199, 125, 3},
		{200, 250, 2},
		{399, 250, 2},
		{400, 500, 1},
		{1000, 500, 1},
	}
	for _, tc := range cases {
		got := selectHashBatchTier(tc.backlog)
		if got.batchSize != tc.wantSz || got.concurrency != tc.wantCon {
			t.Fatalf("backlog=%d: got (%d, %d), want (%d, %d)", tc.backlog, got.batchSize, got.concurrency, tc.wantSz, tc.wantCon)
		}
	}
}

type slowConcurrentAlbumMock struct {
	mu           sync.Mutex
	inFlight     int
	maxInFlight  int
	maxAddBatch  int
	createdByDir map[string]int
	addedTotal   int
}

func (m *slowConcurrentAlbumMock) CreateAlbum(name string, keys []string) (string, error) {
	m.mu.Lock()
	m.inFlight++
	if m.inFlight > m.maxInFlight {
		m.maxInFlight = m.inFlight
	}
	if m.createdByDir == nil {
		m.createdByDir = map[string]int{}
	}
	m.createdByDir[name]++
	m.addedTotal += len(keys)
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.inFlight--
		m.mu.Unlock()
	}()
	return "AF1Qip-" + name, nil
}

func (m *slowConcurrentAlbumMock) AddMediaToAlbum(_ string, keys []string) error {
	m.mu.Lock()
	m.inFlight++
	if m.inFlight > m.maxInFlight {
		m.maxInFlight = m.inFlight
	}
	if len(keys) > m.maxAddBatch {
		m.maxAddBatch = len(keys)
	}
	m.addedTotal += len(keys)
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.inFlight--
		m.mu.Unlock()
	}()
	return nil
}

func TestSyncAlbumsPoolNonBlockingAnd500Batch(t *testing.T) {
	if os.PathSeparator != '\\' {
		t.Skip("Windows DPAPI required")
	}
	db, err := openJournal(filepath.Join(t.TempDir(), "multi-album.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock := &slowConcurrentAlbumMock{}
	q := newAlbumQueue()
	base := t.TempDir()
	// Push 600 items into albumA and 100 each into albumB/albumC without any consumer running yet -> proves Push never blocks!
	for i := 0; i < 600; i++ {
		q.Push(FileUploadResult{MediaKey: fmt.Sprintf("a-%d", i), Path: filepath.Join(base, "albumA", "p.jpg")})
	}
	for i := 0; i < 100; i++ {
		q.Push(FileUploadResult{MediaKey: fmt.Sprintf("b-%d", i), Path: filepath.Join(base, "albumB", "p.jpg")})
		q.Push(FileUploadResult{MediaKey: fmt.Sprintf("c-%d", i), Path: filepath.Join(base, "albumC", "p.jpg")})
	}
	q.Close()

	apis := []albumWriter{mock, mock, mock}
	opts := UploadOptions{AlbumAutoMode: true, Api: ApiOptions{Account: "pool@example.com"}}
	if failed := syncAlbumsPool(context.Background(), db, apis, opts, q, NopReporter{}); failed {
		t.Fatal("syncAlbumsPool failed")
	}
	if mock.addedTotal != 800 {
		t.Fatalf("expected 800 total items added, got %d", mock.addedTotal)
	}
	for _, name := range []string{"albumA", "albumB", "albumC"} {
		if mock.createdByDir[name] != 1 {
			t.Fatalf("album %s created %d times, want 1", name, mock.createdByDir[name])
		}
	}
	if mock.maxAddBatch < 500 {
		t.Fatalf("expected album batch size up to 500 for 600-item album, got maxAddBatch=%d", mock.maxAddBatch)
	}
}
