package publication

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	s := Snapshot{"sea", 1, true, []Declaration{{Ref{"app/site", "gw/public:https", "site.example"}, "gw/public", "https", "", []string{"192.0.2.1"}}}, []Pending{{Ref{"app/other", "gw/public:https", ""}, "awaiting acceptance"}}}
	b, e := json.Marshal(s)
	var got Snapshot
	if e != nil || json.Unmarshal(b, &got) != nil || got.Validate() != nil || !reflect.DeepEqual(s, got) {
		t.Fatal("snapshot round trip")
	}
}
