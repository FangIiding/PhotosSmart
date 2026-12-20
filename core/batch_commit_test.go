package core

import (
	"app/generated"
	"fmt"
	"google.golang.org/protobuf/proto"
	"testing"
)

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
