package docker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/config"
)

func mock(t *testing.T, h http.HandlerFunc) *Reader {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Method != "GET" || q.Header.Get("Authorization") != "" || !strings.HasPrefix(q.URL.Path, "/v1.44/") {
			t.Error("unsafe request")
		}
		h(w, q)
	}))
	t.Cleanup(s.Close)
	r, e := New(config.Agent{Provider: "docker", Docker: &config.Docker{Endpoint: "tcp" + strings.TrimPrefix(s.URL, "http")}})
	if e != nil {
		t.Fatal(e)
	}
	return r
}

func TestScan(t *testing.T) {
	for _, data := range []string{"ok", "null", "[{}]", "[] trailing", "[", "timeout", "status", "missing", "changed"} {
		var n atomic.Int32
		r := mock(t, func(w http.ResponseWriter, q *http.Request) {
			switch q.RequestURI {
			case "/v1.44/info":
				id := "first"
				if data == "missing" || n.Add(1) == 2 && data == "changed" {
					id = ""
					if data == "changed" {
						id = "second"
					}
				}
				fmt.Fprintf(w, `{"ID":%q}`, id)
			case "/v1.44/containers/json?all=1":
				switch data {
				case "timeout":
					<-q.Context().Done()
				case "status":
					http.Error(w, "secret", 403)
				case "ok", "changed":
					fmt.Fprint(w, `[{"Id":"1","Names":["/stopped"],"State":"exited","Labels":{"other":"secret"}}]`)
				default:
					fmt.Fprint(w, data)
				}
			default:
				t.Error("unexpected path")
			}
		})
		if data == "timeout" {
			r.timeout = 20 * time.Millisecond
		}
		o := r.Scan(t.Context())
		if data == "ok" {
			if o.Err != nil || len(o.Containers) != 1 || len(o.Containers[0].Labels) != 0 {
				t.Fatal(o.Err)
			}
		} else if o.Err == nil || strings.Contains(o.Err.Error(), "secret") {
			t.Fatal(data)
		}
	}
}

func TestWatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var streams, lists atomic.Int32
	first := make(chan struct{})
	sent := make(chan struct{})
	r := mock(t, func(w http.ResponseWriter, q *http.Request) {
		switch q.URL.Path {
		case "/v1.44/info":
			fmt.Fprint(w, `{"ID":"a"}`)
		case "/v1.44/containers/json":
			if lists.Add(1) == 1 {
				close(first)
				select {
				case <-sent:
				case <-ctx.Done():
				}
			}
			fmt.Fprint(w, "[]")
		case "/v1.44/events":
			if streams.Add(1) == 1 {
				<-first
				fmt.Fprint(w, "{}{}")
				close(sent)
				return
			}
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			<-q.Context().Done()
		default:
			t.Error("unexpected path")
		}
	})
	r.Interval = 40 * time.Millisecond
	r.retry = 10 * time.Millisecond
	count := 0
	r.Watch(ctx, func() uint64 { return 1 }, func(g uint64, o Observation) {
		if o.Err != nil || g != 1 {
			t.Error("unexpected observation")
		}
		count++
		if count >= 5 && streams.Load() > 1 {
			cancel()
		}
	})
	if ctx.Err() != context.Canceled || lists.Load() < 5 {
		t.Fatal("missed rescan")
	}
}

func TestEndpointScheme(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/v1.44/info" {
			fmt.Fprint(w, `{"ID":"one"}`)
		} else {
			fmt.Fprint(w, "[]")
		}
	}))
	defer server.Close()
	r, e := New(config.Agent{Provider: "docker", Docker: &config.Docker{Endpoint: "TCP" + strings.TrimPrefix(server.URL, "http")}})
	if e != nil {
		t.Fatal(e)
	}
	if o := r.Scan(t.Context()); o.Err != nil || o.Engine != "one" {
		t.Fatal("validated endpoint failed", o.Err)
	}
}
