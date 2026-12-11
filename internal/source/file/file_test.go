package file

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	p "github.com/c1emon/portolan/internal/publication"
)

func TestStrictDocument(t *testing.T) {
	for name, doc := range map[string]string{
		"empty": "", "null": "null", "empty mapping": "{}", "single empty publications": "publications: []", "single empty backends": "backends: []",
		"misspelling": "publciations: []", "case": "Publications: []", "null list": "publications: null\nbackends: []",
		"duplicate key":         "publications: []\npublications: []\nbackends: []",
		"duplicate field":       "backends: [{name: home, name: office, addresses: [192.0.2.1]}]",
		"unknown field":         "publications: [{hostname: site.example, token: SECRET_MARKER}]",
		"duplicate backend":     "backends: [{name: home, addresses: [192.0.2.1]}, {name: home, addresses: [192.0.2.2]}]",
		"duplicate publication": "publications: [{hostname: site.example}, {hostname: site.example}]",
		"wildcard":              "backends: [{name: home, addresses: [192.0.2.1]}]\npublications: [{hostname: '*.bad.example'}]",
		"regex":                 "publications: [{hostname: '^.*[.]bad$'}]",
		"missing name":          "backends: [{addresses: [192.0.2.1]}]", "missing host": "publications: [{policy: edge}]",
		"address empty": "backends: [{name: gw, addresses: []}]", "address malformed": "backends: [{name: gw, addresses: [bad]}]",
		"address zone":   "backends: [{name: gw, addresses: ['fe80::1%eth0']}]",
		"port null":      "backends: [{name: gw, addresses: [192.0.2.1], port: null}]",
		"port string":    "backends: [{name: gw, addresses: [192.0.2.1], port: '443'}]",
		"port zero":      "backends: [{name: gw, addresses: [192.0.2.1], port: 0}]",
		"port high":      "backends: [{name: gw, addresses: [192.0.2.1], port: 65536}]",
		"malformed yaml": "publications: [", "second document": "backends: []\npublications: []\n---\n",
		"unknown anchor": "publications: *SECRET_MARKER",
	} {
		t.Run(name, func(t *testing.T) {
			r := Reader{Path: filepath.Join(t.TempDir(), "services.yaml"), Source: "file"}
			if err := os.WriteFile(r.Path, []byte(doc), 0600); err != nil {
				t.Fatal(err)
			}
			s, err := r.Read()
			if err == nil || !strings.Contains(err.Error(), r.Path) || strings.Contains(err.Error(), "SECRET_MARKER") || !reflect.DeepEqual(s, p.Snapshot{}) {
				t.Fatalf("expected safe file diagnostic and no snapshot: %v", err)
			}
		})
	}
}

func TestCanonicalAndIndependentCollections(t *testing.T) {
	read := func(doc string) p.Snapshot {
		t.Helper()
		s, err := Decode(strings.NewReader(doc))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a := read("backends: [{name: zz, addresses: ['2001:0db8::1', '::ffff:192.0.2.1', '192.0.2.1'], port: 8443}, {name: aa, addresses: [192.0.2.2]}]")
	b := read("publications: []\nbackends: [{addresses: [192.0.2.2], name: aa}, {port: 8443, name: zz, addresses: [192.0.2.1, '2001:db8::1']}]")
	if !reflect.DeepEqual(a, b) || a.Ready != nil || a.Backends[1].Port != 8443 {
		t.Fatal("equivalent backend-only documents differ")
	}
	a = read("publications: [{hostname: www.example}, {hostname: blog.example, backend: home, policy: edge}]")
	if a.Backends != nil || a.Ready[0].Host != "blog.example" || a.Ready[0].Object != "blog.example" || a.Ready[0].Backend != "home" || a.Ready[0].Policy != "edge" || a.Ready[1].Backend != "" {
		t.Fatal("publication-only document changed semantics")
	}
	a = read("publications: []\nbackends: []")
	if !a.Synced || a.Format != p.IndependentFormat || a.Backends != nil || a.Ready != nil {
		t.Fatal("explicit clear did not produce an empty complete snapshot")
	}
}

func TestWatchReopensAndRecovers(t *testing.T) {
	dir := t.TempDir()
	r := Reader{Path: filepath.Join(dir, "services.yaml"), Source: "file", Interval: 10 * time.Millisecond}
	replace := func(doc string) {
		t.Helper()
		tmp := filepath.Join(dir, "replacement.yaml")
		if err := os.WriteFile(tmp, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, r.Path); err != nil {
			t.Fatal(err)
		}
	}
	type event struct {
		s   p.Snapshot
		err error
	}
	events := make(chan event, 10)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	emit := func(e event) {
		select {
		case events <- e:
		case <-ctx.Done():
		}
	}
	go func() {
		done <- r.Watch(ctx, func(_ context.Context, s p.Snapshot) error { emit(event{s: s}); return nil }, func(err error) { emit(event{err: err}) })
	}()
	defer func() { cancel(); <-done }()
	expect := func(status string) {
		t.Helper()
		timeout := time.After(time.Second)
		for {
			select {
			case e := <-events:
				if e.err != nil {
					if status == "error" {
						return
					}
				} else if len(e.s.Ready) == 1 && e.s.Ready[0].Host == status {
					return
				}
				if e.err == nil && len(e.s.Ready) == 0 {
					t.Fatal("unexpected clear after read failure")
				}
			case <-timeout:
				t.Fatalf("no %s event", status)
			}
		}
	}
	expect("error") // missing mount
	replace("publications: [{hostname: old.example}]")
	expect("old.example")
	replace("publications: [{}]")
	expect("error")
	replace("publications: [{hostname: new.example}]")
	expect("new.example")
}

func TestReadPermissions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode 000")
	}
	r := Reader{Path: filepath.Join(t.TempDir(), "private.yaml")}
	if err := os.WriteFile(r.Path, []byte("publications: []\nbackends: []"), 0000); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(); !os.IsPermission(err) {
		t.Fatalf("want permission diagnostic, got %v", err)
	}
}

func TestMemoryAndFileDocuments(t *testing.T) {
	for _, doc := range []string{
		"backends: [{name: home, addresses: ['::ffff:192.0.2.1', '192.0.2.1']}]\npublications: [{hostname: app.example}]",
		"backends: [{name: home, addresses: [192.0.2.1]}]\npublications: [{hostname: '*.invalid'}]",
	} {
		r := Reader{Source: "from-file", Path: filepath.Join(t.TempDir(), "services.yaml")}
		if err := os.WriteFile(r.Path, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		disk, diskErr := r.Read()
		mem, memErr := Decode(strings.NewReader(doc))
		if memErr != nil {
			if diskErr == nil || diskErr.Error() != r.Path+": "+memErr.Error() || !strings.Contains(memErr.Error(), "publications[0] at line 2") {
				t.Fatalf("different error locations: disk=%v memory=%v", diskErr, memErr)
			}
			continue
		}
		mem.Source, mem.Path = r.Source, r.Path
		if diskErr != nil || !reflect.DeepEqual(mem, disk) {
			t.Fatalf("different snapshots: %v", diskErr)
		}
	}
}
