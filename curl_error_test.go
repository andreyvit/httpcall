package httpcall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestRequest_Curl(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	var out struct {
		OK bool `json:"ok"`
	}
	r := &Request{
		CallID:      "Curl",
		Method:      http.MethodPost,
		Path:        srv.URL + "/v1/x",
		Input:       map[string]any{"a": 1},
		OutputPtr:   &out,
		MaxAttempts: 1,
		Headers: http.Header{
			"X-Test": {"hello world"},
		},
	}
	r.Init()

	want := "curl -i" +
		" -XPOST" +
		" -H " + ShellQuote("Content-Type: application/json") +
		" -H " + ShellQuote("X-Test: hello world") +
		" --data-raw " + ShellQuote(`{"a":1}`) +
		" " + ShellQuote(r.HTTPRequest.URL.String())

	if got := r.Curl(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRequest_Curl_FormInput(t *testing.T) {
	r := &Request{
		Method: http.MethodPost,
		Path:   "https://example.com/x",
		Input: url.Values{
			"a": {"1"},
			"b": {"2"},
		},
	}
	curl := r.Curl()
	if !strings.Contains(curl, " --data-raw 'a=1&b=2'") {
		t.Fatalf("curl=%q", curl)
	}
}

func TestRequest_Curl_RawBodyWhenInputNil(t *testing.T) {
	r := &Request{
		Method:         http.MethodPost,
		Path:           "https://example.com/x",
		Input:          nil,
		RawRequestBody: []byte(`{"x":1}`),
		Headers:        http.Header{"Content-Type": {"application/json"}},
	}
	curl := r.Curl()
	if !strings.Contains(curl, " --data-raw '{\"x\":1}'") {
		t.Fatalf("curl=%q", curl)
	}
}

func TestErrorFormattingAndCategories(t *testing.T) {
	c1 := &ErrorCategory{Name: "cat1"}
	c2 := &ErrorCategory{Name: "cat2"}
	c3 := &ErrorCategory{Name: "cat3"}
	if c1.Error() != "cat1" {
		t.Fatalf("got %q", c1.Error())
	}

	e := (&Error{
		CallID:            "Call",
		IsNetwork:         true,
		StatusCode:        400,
		Type:              "bad",
		Message:           "nope",
		Path:              "/x",
		RawResponseBody:   []byte("hi"),
		PrintResponseBody: true,
		Cause:             errors.New("boom"),
	}).AddCategory(c1).AddCategory(c2).AddCategory(c3)

	if !e.Is(c1) || !e.Is(c2) {
		t.Fatalf("expected categories to match via errors.Is")
	}
	if !e.Is(c3) {
		t.Fatalf("expected 3rd category to match via errors.Is")
	}
	if e.IsUnprocessableEntity() {
		t.Fatalf("unexpected")
	}
	const short = "network: bad <cat1> <cat2> <cat3>: nope [at /x]: boom  // response: hi"
	if e.ShortError() != short || e.Error() != "Call: HTTP 400: "+short {
		t.Fatalf("%q / %q", e.Error(), e.ShortError())
	}
	wrapped := fmt.Errorf("outer: %w", e)
	if !errors.Is(wrapped, c1) || errors.Is(wrapped, &ErrorCategory{Name: "cat1"}) || !errors.Is(wrapped, e.Cause) {
		t.Fatal(wrapped)
	}
	if got := (&Error{PrintResponseBody: true}).ShortError(); got != "response: <empty>" {
		t.Fatal(got)
	}

	e2 := &Error{CallID: "Fetch", StatusCode: 400, Message: "bad",
		PrintResponseBody: true,
		RawResponseBody:   []byte{0xff, 0xfe},
	}
	if got := e2.Error(); got != "Fetch: HTTP 400: bad  // response: <binary 2 bytes>" || e2.ShortError() != "bad  // response: <binary 2 bytes>" {
		t.Fatal(got)
	}
}

func TestError_AddCategorySupportsMany(t *testing.T) {
	cats := make([]*ErrorCategory, 0, 10)
	for i := range 10 {
		cats = append(cats, &ErrorCategory{Name: strconv.Itoa(i)})
	}

	e := &Error{}
	e.AddCategory(nil)
	if e.IsInCategory(nil) {
		t.Fatalf("expected nil category to be false")
	}
	for _, cat := range cats {
		e.AddCategory(cat)
	}
	e.AddCategory(cats[0]) // duplicate should be a no-op
	for _, cat := range cats {
		if !e.IsInCategory(cat) {
			t.Fatalf("expected IsInCategory for %q", cat.Name)
		}
		if !errors.Is(e, cat) {
			t.Fatalf("expected errors.Is for %q", cat.Name)
		}
	}
}

func TestRequest_OnShouldStartComposition(t *testing.T) {
	r := &Request{
		Context:     context.Background(),
		CallID:      "Start",
		Method:      http.MethodGet,
		Path:        "https://example.com",
		MaxAttempts: 1,
		HTTPClient: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			return nil, errors.New("should not run")
		})},
	}

	r.OnShouldStart(func(r *Request) error { return errors.New("a") })
	r.OnShouldStart(func(r *Request) error { return errors.New("b") })

	err := r.Do()
	var hcErr *Error
	if !errors.As(err, &hcErr) || hcErr.CallID != "Start" {
		t.Fatalf("got %#v", err)
	}
	if hcErr.Cause == nil || hcErr.Cause.Error() != "a" {
		t.Fatalf("cause=%v", hcErr.Cause)
	}
}

func TestRequest_SetHeader(t *testing.T) {
	r := &Request{}
	r.SetHeader("X", "1")
	if r.Headers.Get("X") != "1" {
		t.Fatalf("got %q", r.Headers.Get("X"))
	}
}

func TestRequest_FullURLOverride(t *testing.T) {
	r := &Request{
		Method:          http.MethodGet,
		BaseURL:         "https://example.com/a",
		Path:            "/b",
		FullURLOverride: "/c",
	}
	r.Init()
	if got := r.HTTPRequest.URL.String(); got != "https://example.com/c" {
		t.Fatalf("got %q", got)
	}

	r2 := &Request{
		Method:          http.MethodGet,
		Path:            "https://example.com/a",
		FullURLOverride: "https://other.example/z",
	}
	r2.Init()
	if got := r2.HTTPRequest.URL.String(); got != "https://other.example/z" {
		t.Fatalf("got %q", got)
	}
}

func TestRequest_MaxResponseLengthUnlimited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), 64))
	}))
	defer srv.Close()

	r := &Request{
		Method:            http.MethodGet,
		Path:              srv.URL,
		MaxResponseLength: -1,
		MaxAttempts:       1,
	}
	if err := r.Do(); err != nil {
		t.Fatalf("err=%v", err)
	}
}

func TestRedactedURL(t *testing.T) {
	cause := errors.New("offline")
	const raw = "https://user:pass@example.com/x?token=secret"
	original := &url.Error{Op: "Get", URL: raw, Err: cause}
	err := &Error{CallID: "Fetch", IsNetwork: true, Cause: sanitizeURLError(original)}
	var ue *url.Error
	if got := err.Error(); got != `Fetch: network: Get "https://example.com/x": offline` || original.URL != raw || !errors.As(err, &ue) || !errors.Is(err, cause) {
		t.Fatal(got)
	}
	r := retryRequest(func(*http.Request) (*http.Response, error) { return nil, cause })
	r.Path = raw
	r.MaxAttempts = 1
	if got := r.Do().Error(); got != `network: Get "https://example.com/x": offline` {
		t.Fatal(got)
	}
}

func TestCurlMethodAndRawForm(t *testing.T) {
	r := Request{Method: "HEAD", Path: "https://example.com"}
	if got := r.Curl(); got != "curl -i -I https://example.com" {
		t.Fatal(got)
	}
	post := Request{Method: "M!", Path: "https://example.com", Input: url.Values{"a": {"b"}}, RawRequestBody: []byte("@file")}
	if got := post.Curl(); got != "curl -i -X 'M!' --data-raw @file https://example.com" {
		t.Fatal(got)
	}
}

func TestCurlSpecialCases(t *testing.T) {
	r := Request{Method: "$(echo hi)", Path: "/x"}
	if got := r.Curl(); !strings.HasPrefix(got, "# curl unavailable: '\"") || !strings.Contains(got, "$(echo hi)") || !strings.HasSuffix(got, "\"'") || strings.Contains(got, "\n") {
		t.Fatal(got)
	}
	r = Request{HTTPRequest: &http.Request{}}
	if got := r.Curl(); got != `# curl unavailable: '"missing request URL"'` {
		t.Fatal(got)
	}
	r.HTTPRequest.URL, _ = url.Parse("https://example.com/?cursor=[1-2]")
	if got := r.Curl(); got != "curl -i --globoff 'https://example.com/?cursor=[1-2]'" || !r.IsIdempotent() || (&Request{}).IsIdempotent() {
		t.Fatal(got)
	}
	if got := ShellQuote("=ls"); got != "'=ls'" {
		t.Fatal(got)
	}
}

func TestMalformedURLRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://example.com/%zz?token=secret")
		w.WriteHeader(302)
	}))
	defer srv.Close()
	for _, r := range []*Request{
		{Method: "GET", Path: srv.URL},
		{Method: "GET", Path: "https://user:SEC/SECRET@example.com/x"},
		{Method: "GET", Path: "https://user:SEC?SECRET@example.com/x"},
		{Method: "GET", Path: "https://user:SEC#SECRET@example.com/x"},
		{Method: "GET", BaseURL: "user:SECRET@example.com"},
	} {
		err := r.Do()
		var ue *url.Error
		if !errors.As(err, &ue) || strings.Contains(strings.ToUpper(err.Error()+r.Error.ShortError()), "SEC") {
			t.Fatalf("%s: %v", r.Path, err)
		}
	}
	cause := errors.New("offline")
	req, _ := http.NewRequest("POST", "/x", strings.NewReader("a"))
	req.GetBody = func() (io.ReadCloser, error) {
		return nil, &url.Error{Op: "read", URL: "https://example.com/a//b@c?token=secret#secret", Err: cause}
	}
	r := retryRequest(func(q *http.Request) (*http.Response, error) {
		q.Body.Close()
		return &http.Response{StatusCode: 500}, nil
	})
	r.HTTPRequest = req
	err := r.Do()
	var ue *url.Error
	if !errors.As(err, &ue) || ue.URL != "https://example.com/a//b@c" || !errors.Is(err, cause) || strings.Contains(err.Error()+r.Error.ShortError(), "secret") {
		t.Fatal(err)
	}
}

func TestNestedURLRedaction(t *testing.T) {
	cause := errors.New("offline")
	inner := &url.Error{Op: "Get", URL: "https://user:secret@example.com/x?token=secret", Err: cause}
	outer := &url.Error{Op: "Get", URL: "https://example.com/#secret", Err: fmt.Errorf("redirect %w", inner)}
	err := sanitizeURLError(outer)
	if strings.Contains(err.Error(), "secret") || !errors.Is(err, cause) {
		t.Fatal(err)
	}
}

func TestRedactedWrapper(t *testing.T) {
	auth := errors.New("auth")
	for _, cause := range []error{nil, errors.New("offline")} {
		original := &url.Error{Op: "Get", URL: "https://example.com/x?token=secret", Err: cause}
		err := sanitizeURLError(fmt.Errorf("%w: %w", auth, original))
		var ue *url.Error
		if !errors.Is(err, auth) || !errors.As(err, &ue) || ue.URL != "https://example.com/x" || strings.Contains(err.Error(), "secret") {
			t.Fatalf("wrapped error: %v", err)
		}
	}
}
