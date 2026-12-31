package httpcall

import (
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestURLConstruction(t *testing.T) {
	const base = "https://example.com"
	for _, tc := range []struct {
		base, path, want string
		params           map[string]string
	}{
		{"", base + "/my dir/{id}", base + "/my%20dir/a%2Fb", map[string]string{"{id}": "a/b"}},
		{"", base + "/☀/{id}", base + "/%E2%98%80/a%2Fb", map[string]string{"{id}": "a/b"}},
		{"", base + "/x?id={id}", base + "/x?id=a%2Bb%26mode%3Dx", map[string]string{"{id}": "a+b&mode=x"}},
		{"", "https://e.com/projects/g%2Fp/issues/{id}", "https://e.com/projects/g%2Fp/issues/7", map[string]string{"{id}": "7"}},
		{"", "https://e.com/x?id={id}", "https://e.com/x?id=a%2Fb", map[string]string{"{id}": "a/b"}},
		{"", "https://{shop}.e.com/x/{id}", "https://demo.e.com/x/a%2Fb", map[string]string{"{shop}": "demo", "{id}": "a/b"}},
		{base, "/v1beta/models/{model}:generateContent", base + "/v1beta/models/m%2F1:generateContent", map[string]string{"{model}": "m/1"}},
		{base, "/proxy/https://other", base + "/proxy/https://other", nil},
	} {
		r := Request{Method: "GET", BaseURL: tc.base, Path: tc.path, PathParams: tc.params}
		r.Init()
		if got := r.HTTPRequest.URL.String(); got != tc.want {
			t.Errorf("%s: got %s want %s", tc.path, got, tc.want)
		}
	}
	for _, tc := range []struct {
		base, path, override, want string
		params                     map[string]string
	}{
		{base + "/api/", "/v1/x", "", base + "/api/v1/x?q=1", nil},
		{base + "/a%2Fb", "/my dir/{id}", "", base + "/a%2Fb/my%20dir/hello%2Fworld?q=1", map[string]string{"{id}": "hello/world"}},
		{base, "/:id2/:id/☀/{empty}", "", base + "/:id/a%20%25%C3%A9/%E2%98%80/?q=1", map[string]string{":id": "a %é", ":id2": ":id", "{empty}": ""}},
		{base, "/a%2Fb ?", "", base + "/a%252Fb%20%3F?q=1", nil},
		{"", base + "/{id}?old=yes", "", base + "/a%2Fb?q=1", map[string]string{"{id}": "a/b"}},
		{"", "/x", "", "/x?q=1", nil},
		{base, "/{id}", "/next?cb=https://x", base + "/next?cb=https://x", map[string]string{"{id}": "ignored"}},
		{base, "/{id}", "/a%2Fb", base + "/a%2Fb?q=1", nil},
		{base, "/{id}", "/next?", base + "/next?", nil},
		{"%", "/{id}", "https://other.example/x?k=v", "https://other.example/x?k=v", nil},
	} {
		r := Request{Method: "GET", Path: tc.path, BaseURL: tc.base, FullURLOverride: tc.override, PathParams: tc.params, QueryParams: url.Values{"q": {"1"}}}
		r.Init()
		if got := r.HTTPRequest.URL.String(); got != tc.want || r.Path != tc.path {
			t.Errorf("%+v: got %s path=%s", tc, got, r.Path)
		}
	}
}

func TestInitFailure(t *testing.T) {
	for _, r := range []*Request{
		{Method: "GET", Path: "https://user:password@example.com/%zz?token=secret"},
		{Method: "GET", Path: "/x", FullURLOverride: "//other.example"},
		{Method: "GET", Path: "/x", FullURLOverride: "bad?token=secret"},
		{Method: "GET", Path: "/x", FullURLOverride: "https:///x"},
		{Method: "GET", Path: "/x", FullURLOverride: "/bad%"},
		{Method: "GET", Path: "/x", FullURLOverride: "https://%zz"},
		{Method: "POST", Path: "/x", Input: make(chan int)},
		{Method: "bad method", Path: "/x", Input: 42},
	} {
		r.CallID = "Init"
		r.Finished = func(*Request) { t.Fatal("finished before start") }
		err := r.Do()
		if err == nil || err != r.Error || r.Error.CallID != "Init" || r.Attempts != 0 || r.initDone || r.HTTPRequest != nil || r.Context != nil || r.RawRequestBody != nil || r.RequestBodyContentType != "" {
			t.Fatalf("partial init: %+v", r)
		}
		if curl := r.Curl(); !strings.HasPrefix(curl, "# curl unavailable: ") || strings.Contains(curl+err.Error(), "secret") || strings.Contains(curl+err.Error(), "password") {
			t.Fatalf("%q %v", curl, err)
		}
		var ue *url.Error
		if strings.Contains(r.Path, "password") && !errors.As(err, &ue) {
			t.Fatal(err)
		}
		r.Method, r.Path, r.Input, r.FullURLOverride = "GET", "/fixed", nil, ""
		r.Init()
		if r.HTTPRequest.URL.Path != "/fixed" {
			t.Fatal(r.HTTPRequest)
		}
	}
}

func TestHeaderPrecedence(t *testing.T) {
	for _, supplied := range []bool{false, true} {
		h := http.Header{"x-test": {"before"}, "content-type": {"custom"}, "authorization": {"explicit"}}
		r := Request{Method: "POST", Path: "/x", Input: 1, Headers: h, BasicAuth: BasicAuth{Username: "u"}}
		if supplied {
			r.HTTPRequest = &http.Request{Method: "POST"}
		}
		r.SetHeader("X-Test", "after")
		r.Init()
		h["content-type"][0] = "changed"
		if r.Headers.Get("X-Test") != "after" || r.Headers.Get("Content-Type") != "custom" || r.Headers.Get("Authorization") != "explicit" || len(r.Headers) != 3 {
			t.Fatal(r.Headers)
		}
	}
}

func TestCloneIsolation(t *testing.T) {
	r := Request{Method: "GET", PathParams: map[string]string{"id": "1"}, UserData: map[string]any{"x": 1}, Headers: http.Header{"X": {"1"}}, QueryParams: url.Values{"q": {"1"}}}
	if !r.IsIdempotent() || r.initDone {
		t.Fatal("unexpected init")
	}
	c := r.Clone()
	c.Headers["X"][0] = "2"
	c.QueryParams["q"][0] = "2"
	c.PathParams["id"] = "2"
	c.UserData["x"] = 2
	if r.Headers.Get("X") != "1" || r.QueryParams.Get("q") != "1" || r.PathParams["id"] != "1" || r.UserData["x"] != 1 {
		t.Fatal("shared maps")
	}
}

func TestParallelClones(t *testing.T) {
	req, _ := http.NewRequest("POST", "https://example.com/x", strings.NewReader("body"))
	r := &Request{HTTPRequest: req}
	r.Init()
	if r.IsIdempotent() {
		t.Fatal("POST")
	}
	for i := range 8 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			c := r.Clone()
			c.SetHeader("X", t.Name())
			c.Started = func(r *Request) {
				dump, err := httputil.DumpRequestOut(r.HTTPRequest, true)
				if err != nil || !strings.HasSuffix(string(dump), "body") {
					t.Fatalf("dump %q: %v", dump, err)
				}
			}
			c.HTTPClient = &http.Client{Transport: rtFunc(func(q *http.Request) (*http.Response, error) {
				defer q.Body.Close()
				b, err := io.ReadAll(q.Body)
				if err != nil || string(b) != "body" || q.Header.Get("X") != t.Name() || req.Header.Get("X") != "" {
					t.Errorf("clone: %q %v %v", b, q.Header, err)
				}
				return &http.Response{StatusCode: 200}, nil
			})}
			if err := c.Do(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSuppliedHeaderAliases(t *testing.T) {
	for _, key := range []string{"Authorization", "authorization"} {
		h := http.Header{key: {"explicit"}, "x-test": {"lower"}, "X-Test": {"canonical"}}
		req := &http.Request{Header: h}
		r := Request{HTTPRequest: req, Headers: h, BasicAuth: BasicAuth{Username: "auto"}}
		r.Init()
		h["X-Test"][0] = "changed"
		if len(req.Header) != 2 || req.Header.Get("Authorization") != "explicit" || req.Header.Get("X-Test") != "canonical" {
			t.Fatal(req.Header)
		}
	}
	req := &http.Request{Header: http.Header{"x-test": {"value"}}}
	(&Request{HTTPRequest: req}).Init()
	if req.Header.Get("X-Test") != "value" {
		t.Fatal(req.Header)
	}
}

func TestCloneOneShotBody(t *testing.T) {
	original := io.NopCloser(strings.NewReader("original"))
	req, _ := http.NewRequest("POST", "https://example.com/x", original)
	failure := errors.New("cannot reopen")
	r := &Request{HTTPRequest: req, HTTPClient: &http.Client{Transport: rtFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected send")
		return nil, nil
	})}}
	t.Cleanup(func() {
		b, err := io.ReadAll(original)
		if err != nil || string(b) != "original" {
			t.Fatalf("original %q: %v", b, err)
		}
	})
	for i := range 8 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			template := *r
			template.HTTPRequest = req.Clone(req.Context())
			if i%2 == 1 {
				template.HTTPRequest.GetBody = func() (io.ReadCloser, error) { return nil, failure }
			}
			c := template.Clone()
			c.Started = func(c *Request) {
				if c.HTTPRequest.Body == original {
					t.Fatal("shared reader")
				}
				if _, err := httputil.DumpRequestOut(c.HTTPRequest, true); err == nil {
					t.Fatal("dump succeeded")
				}
			}
			if err := c.Do(); err == nil || c.Error.IsRetriable || i%2 == 1 && !errors.Is(err, failure) {
				t.Fatalf("replay: %v", err)
			}
		})
	}
}
