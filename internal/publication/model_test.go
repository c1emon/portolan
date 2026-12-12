package publication

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	s := Snapshot{Format: IndependentFormat, Source: "sea", Version: 1, Synced: true, Ready: []Declaration{{Ref: Ref{"app/site", "gw/public:https", "site.example"}, Gateway: "gw/public", Listener: "https", Backend: "vip"}}, Waiting: []Pending{{Ref{"app/other", "gw/public:https", ""}, "awaiting acceptance"}}}
	b, e := json.Marshal(s)
	var got Snapshot
	if e != nil || json.Unmarshal(b, &got) != nil || got.Validate() != nil || !reflect.DeepEqual(s, got) {
		t.Fatal("snapshot round trip")
	}
}

func TestSnapshotFormats(t *testing.T) {
	file := Snapshot{Format: IndependentFormat, Source: "file", Version: 2, Synced: true, Ready: []Declaration{{Ref: Ref{Object: "site.example", Host: "site.example"}, Backend: "sea-gateway"}}}
	if err := file.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*Snapshot){
		func(s *Snapshot) { s.Format = 2 },
		func(s *Snapshot) { s.Format = 0 },
		func(s *Snapshot) { s.Ready[0].EntranceID = "other" },
		func(s *Snapshot) { s.Ready[0].Port = 22 },
		func(s *Snapshot) { s.Ready[0].Addresses = []string{"192.0.2.1"} },
		func(s *Snapshot) { s.Backends = []Backend{{Name: "gw"}, {Name: "gw"}} },
	} {
		s := file
		s.Ready = append([]Declaration(nil), file.Ready...)
		edit(&s)
		if s.Validate() == nil {
			t.Error("invalid envelope accepted")
		}
	}
}
