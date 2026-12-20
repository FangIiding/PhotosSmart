package core

import (
	"app/generated"
	"fmt"
	"google.golang.org/protobuf/proto"
	"testing"
)

// No network or user data: compare the two local protobuf schemas.
func TestOfflineBatchShapes(t *testing.T) {
	for _, n := range []int{2, 5, 10, 20, 50} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			req := &generated.CreateMediaItemsRequest{}
			resp := &generated.CreateMediaItemsResponse{}
			for i := 0; i < n; i++ {
				name := fmt.Sprintf("synthetic-%d.jpg", i)
				req.BlueprintArray = append(req.BlueprintArray, &generated.MediaItemBlueprint{FileName: name})
				resp.Item = append(resp.Item, &generated.CreateMediaItemResponseItem{ResultItem: &generated.CreateMediaItemResult{MediaKey: fmt.Sprintf("mock-%d", i)}})
			}
			payload, e := proto.Marshal(req)
			if e != nil {
				t.Fatal(e)
			}
			var repeated generated.CreateMediaItemsRequest
			var single generated.CommitUpload
			if proto.Unmarshal(payload, &repeated) != nil || len(repeated.BlueprintArray) != n {
				t.Fatal("array decode")
			}
			if proto.Unmarshal(payload, &single) != nil || single.GetField1().GetFileName() != req.BlueprintArray[n-1].FileName {
				t.Fatal("single decode")
			}
			reply, e := proto.Marshal(resp)
			if e != nil {
				t.Fatal(e)
			}
			var full generated.CreateMediaItemsResponse
			if proto.Unmarshal(reply, &full) != nil || len(full.Item) != n {
				t.Fatal("reply decode")
			}
			key, e := parseCreateMediaItemsResponse(reply)
			if e != nil || key != "mock-0" {
				t.Fatal(key, e)
			}
			t.Logf("array=%d single_filename=%s mock_results=%d current_parser=%s", n, single.GetField1().GetFileName(), len(full.Item), key)
		})
	}
}
