package nacos

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	loginPath   = "/nacos/v3/auth/user/login"
	readPath    = "/nacos/v3/client/cs/config"
	validLogin  = `{"accessToken":"secret-token","tokenTtl":3600}`
	validConfig = `{"code":0,"data":{"resultCode":200,"errorCode":0,"content":"backends: []\npublications: []"}}`
)

func forServer(t *testing.T, base string) *Reader {
	t.Helper()
	reader, err := NewReader(base+"/nacos", "ns", "group", "site.yaml", "agent", "secret-password")
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

func TestReadAndReauthenticate(t *testing.T) {
	var logins, reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case loginPath:
			if req.Method != http.MethodPost || req.PostFormValue("username") != "agent" || req.PostFormValue("password") != "secret-password" || req.URL.RawQuery != "" {
				t.Error("incorrect login request")
			}
			logins.Add(1)
			io.WriteString(w, validLogin)
		case readPath:
			if req.Method != http.MethodGet || req.Header.Get("Authorization") != "Bearer secret-token" || req.URL.Query().Get("namespaceId") != "ns" || req.URL.Query().Get("groupName") != "group" || req.URL.Query().Get("dataId") != "site.yaml" || len(req.URL.Query()) != 3 {
				t.Error("incorrect read request")
			}
			if reads.Add(1) == 2 {
				http.Error(w, "secret-body", http.StatusForbidden)
				return
			}
			io.WriteString(w, validConfig)
		default:
			t.Error("unexpected path")
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	reader := forServer(t, server.URL)
	for i, wantLogins := range []int32{1, 1, 2, 3} {
		if i == 3 {
			reader.expires = time.Now()
		}
		doc, err := reader.Read(t.Context())
		if i == 1 {
			if err == nil || err.Error() != "Nacos read: HTTP 403" {
				t.Fatalf("want rejection: %v", err)
			}
		} else if doc != "backends: []\npublications: []" || err != nil {
			t.Fatalf("poll %d returned unexpected document: %v", i, err)
		}
		if logins.Load() != wantLogins {
			t.Fatalf("poll %d caused unexpected login count", i)
		}
	}
}

func TestProtocolErrorsAndEmptyContent(t *testing.T) {
	for _, tc := range []struct{ name, login, config, want string }{
		{"empty content", validLogin, `{"code":0,"data":{"content":""}}`, ""},
		{"duplicate status", validLogin, `{"code":300,"CODE":0,"data":{"content":"secret-body"}}`, "duplicate field"},
		{"duplicate data", validLogin, `{"code":0,"data":null,"data":{"content":"secret-body"}}`, "duplicate field"},
		{"duplicate content", validLogin, `{"code":0,"data":{"content":"secret-body","conte\u006et":""}}`, "duplicate field"},
		{"duplicate result", validLogin, `{"code":0,"data":{"success":false,"ſuccess":true,"content":"secret-body"}}`, "duplicate field"},
		{"duplicate token", `{"accessToken":"secret-first","AccessToken":"secret-last","tokenTtl":5}`, "", "duplicate field"},
		{"missing code", validLogin, `{"data":{"content":"secret-body"}}`, "missing response code"},
		{"remote error", validLogin, `{"code":300,"message":"secret-body","data":"secret-body"}`, "API code 300"},
		{"nested error", validLogin, `{"code":0,"data":{"resultCode":500,"errorCode":300,"content":"secret-body"}}`, "error 300"},
		{"nested unsuccessful", validLogin, `{"code":0,"data":{"success":false,"content":"secret-body"}}`, "query unsuccessful"},
		{"nested result", validLogin, `{"code":0,"data":{"resultCode":500,"content":"secret-body"}}`, "configuration result 500"},
		{"missing data", validLogin, `{"code":0}`, "expected configuration object"},
		{"null content", validLogin, `{"code":0,"data":{"content":null}}`, "missing configuration content"},
		{"absent content", validLogin, `{"code":0,"data":{}}`, "missing configuration content"},
		{"incorrect content type", validLogin, `{"code":0,"data":{"content":42}}`, "expected configuration object"},
		{"partial body", validLogin, `{"code":0,`, "invalid or incomplete JSON"},
		{"second JSON", validLogin, validConfig + " {}", "additional JSON"},
		{"login returned error", `{"code":403,"message":"secret-body"}`, "", "login: API code 403"},
		{"missing token", `{"message":"secret-body"}`, "", "invalid access token"},
		{"invalid token", `{"accessToken":"secret-token\n","tokenTtl":42}`, "", "invalid access token"},
		{"unusable ttl", `{"accessToken":"secret-token","tokenTtl":0}`, "", "invalid token lifetime"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == loginPath {
					io.WriteString(w, tc.login)
					return
				}
				if tc.config == "" {
					t.Error("read after failed login")
				}
				io.WriteString(w, tc.config)
			}))
			defer server.Close()
			doc, err := forServer(t, server.URL).Read(t.Context())
			if doc != "" {
				t.Fatal("unexpected content")
			}
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret-") {
				t.Fatalf("unexpected diagnostic, expected %s", tc.want)
			}
		})
	}
}

func TestSafeConnection(t *testing.T) {
	for _, base := range []string{"http://nacos.example", "https://secret-user@nacos.example", "https://nacos.example?secret-arg=1", "https://nacos.example#secret-fragment"} {
		if _, err := NewReader(base, "ns", "group", "site.yaml", "agent", "pw"); err == nil || strings.Contains(err.Error(), "secret-") {
			t.Fatal("unsafe URL accepted or exposed")
		}
	}
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		if req.URL.Path == loginPath {
			io.WriteString(w, validLogin)
			return
		}
		io.WriteString(w, validConfig)
	}))
	defer server.Close()
	reader := forServer(t, server.URL)
	if _, err := reader.Read(t.Context()); err == nil || !strings.Contains(err.Error(), "TLS certificate verification failed") || requests.Load() != 0 {
		t.Fatalf("unexpected untrusted HTTPS result: %v", err)
	}
	reader.client.Transport = server.Client().Transport
	if _, err := reader.Read(t.Context()); err != nil || requests.Load() != 2 {
		t.Fatalf("trusted HTTPS: %v", err)
	}
}

func TestRedirectsNotFollowed(t *testing.T) {
	var redirected atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
	defer other.Close()
	for _, path := range []string{loginPath, readPath} {
		t.Run(path, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == path {
					http.Redirect(w, req, other.URL+"/secret-location", http.StatusTemporaryRedirect)
					return
				}
				io.WriteString(w, validLogin)
			}))
			defer server.Close()
			doc, err := forServer(t, server.URL).Read(t.Context())
			if err == nil || !strings.Contains(err.Error(), "HTTP 307") || strings.Contains(err.Error(), "secret-") || doc != "" || redirected.Load() != 0 {
				t.Fatal("redirect was followed, consumed, or not safely reported")
			}
		})
	}
}

func TestCancellationAndTimeout(t *testing.T) {
	for _, name := range []string{"cancel login", "timeout while reading config body"} {
		t.Run(name, func(t *testing.T) {
			started := make(chan struct{})
			stopped := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == loginPath {
					_ = req.ParseForm()
					if name != "cancel login" {
						io.WriteString(w, validLogin)
						return
					}
				}
				w.(http.Flusher).Flush()
				close(started)
				select {
				case <-req.Context().Done():
				case <-stopped:
				}
			}))
			defer server.Close()
			defer close(stopped)
			reader := forServer(t, server.URL)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := context.Canceled
			if name != "cancel login" {
				reader.client.Timeout = 200 * time.Millisecond
				want = context.DeadlineExceeded
			}
			result := make(chan error, 1)
			go func() { _, err := reader.Read(ctx); result <- err }()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("request did not reach test server")
			}
			if name == "cancel login" {
				cancel()
			}
			select {
			case err := <-result:
				if !errors.Is(err, want) {
					t.Fatalf("unexpected termination: %v", err)
				}
				if want == context.DeadlineExceeded && reader.token == "" {
					t.Fatal("read timeout discarded the current login")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("request did not stop")
			}
		})
	}
}

func TestResponseSizeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		path  string
		body  string
		limit int
	}{{loginPath, validLogin, maxLoginResponse}, {readPath, validConfig, maxConfigResponse}} {
		t.Run(tc.path, func(t *testing.T) {
			var calls atomic.Int32
			atLimit := tc.body + strings.Repeat(" ", tc.limit-len(tc.body))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tc.path {
					w.(http.Flusher).Flush() // chunked response without a declared size
					io.WriteString(w, atLimit)
					if calls.Add(1) == 1 {
						io.WriteString(w, " ")
					}
					return
				}
				if r.URL.Path == loginPath {
					io.WriteString(w, validLogin)
				} else {
					io.WriteString(w, validConfig)
				}
			}))
			defer server.Close()
			reader := forServer(t, server.URL)
			doc, err := reader.Read(t.Context())
			if doc != "" || err == nil || !strings.Contains(err.Error(), "response exceeds") {
				t.Fatalf("oversize response: %v", err)
			}
			if doc, err = reader.Read(t.Context()); err != nil || doc == "" {
				t.Fatalf("exact limit after recovery: %v", err)
			}
		})
	}
}

func TestTokenReuseAfterReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantLogins int32
	}{
		{"deleted", 200, `{"code":20004,"data":null}`, 1},
		{"unavailable", 503, "", 1},
		{"invalid JSON", 200, "{", 1},
		{"nested server error", 200, `{"code":0,"data":{"resultCode":500,"errorCode":300}}`, 1},
		{"HTTP unauthorized", 401, "", 2},
		{"API auth failure", 200, `{"code":10001}`, 2},
		{"nested auth failure", 200, `{"code":0,"data":{"resultCode":403,"errorCode":300}}`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logins, reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == loginPath {
					logins.Add(1)
					io.WriteString(w, validLogin)
					return
				}
				if reads.Add(1) == 1 {
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
					return
				}
				io.WriteString(w, validConfig)
			}))
			defer server.Close()
			reader := forServer(t, server.URL)
			if doc, err := reader.Read(t.Context()); err == nil || doc != "" {
				t.Fatal("expected a failed poll")
			}
			if doc, err := reader.Read(t.Context()); err != nil || doc == "" {
				t.Fatalf("recovery failed: %v", err)
			}
			if got := logins.Load(); got != tc.wantLogins {
				t.Fatalf("got %d logins, want %d", got, tc.wantLogins)
			}
		})
	}
}

func TestContentUnicodeEscapes(t *testing.T) {
	for _, tc := range []struct{ name, encoded, want string }{
		{"high surrogate", `\uD800`, ""},
		{"low surrogate", `\uDFFF`, ""},
		{"wrong pair", `\uD800\u0041`, ""},
		{"valid pair", `\uD83D\uDE00`, "😀"},
		{"literal backslash", `\\uD800`, `\uD800`},
		{"replacement character", `\ufffd`, "�"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == loginPath {
					io.WriteString(w, validLogin)
					return
				}
				io.WriteString(w, `{"code":0,"data":{"content":"`+tc.encoded+`"}}`)
			}))
			defer server.Close()
			got, err := forServer(t, server.URL).Read(t.Context())
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "invalid Unicode escape") || got != "" {
					t.Fatalf("unexpected content or error: %q, %v", got, err)
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
