package httpcall

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
)

func TestResponseLimit(t *testing.T) {
	for _, body := range []string{"ab", "abc", "abcd"} {
		t.Run(body, func(t *testing.T) {
			var want error
			if len(body) > 3 {
				want = ErrResponseTooLong
			}
			b, err := io.ReadAll(&limitedReader{strings.NewReader(body), 3})
			if err != want || string(b) != body[:min(3, len(body))] {
				t.Fatalf("%q %v", b, err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.(http.Flusher).Flush()
				io.WriteString(w, body)
			}))
			defer srv.Close()
			r := &Request{Method: "GET", Path: srv.URL, MaxResponseLength: 3}
			err = r.Do()
			if !errors.Is(err, want) || string(r.RawResponseBody) != string(b) || r.HTTPResponse.ContentLength != -1 {
				t.Fatalf("%q %v", r.RawResponseBody, err)
			}
			if want != nil && (r.Error.IsNetwork || r.Error.IsRetriable || r.Error.PrintResponseBody || r.Error.StatusCode != 200 || string(r.Error.RawResponseBody) != "abc") {
				t.Fatalf("%+v", *r.Error)
			}
		})
	}
}

func TestInterruptedBody(t *testing.T) {
	r := retryRequest(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 201, Body: io.NopCloser(io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(io.ErrUnexpectedEOF)))}, nil
	})
	r.Method = "POST"
	r.MaxResponseLength = 3
	if err := r.Do(); !errors.Is(err, io.ErrUnexpectedEOF) || r.Attempts != 2 || !r.Error.IsNetwork || r.Error.PrintResponseBody || r.Error.StatusCode != 201 || string(r.Error.RawResponseBody) != "abc" {
		t.Fatal(err)
	}
}

func TestParseRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		method   string
		status   int
		body     string
		network  bool
		attempts int
	}{
		{"GET", 200, "<html>", true, 2}, {"HEAD", 204, "", true, 2}, {"GET", 200, " \t\r\n{", false, 1}, {"GET", 200, " [", false, 1},
		{"POST", 204, "", true, 1}, {"PATCH", 200, "", true, 1}, {"POST", 200, "<html>", true, 1},
	} {
		r := retryRequest(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})
		r.Method = tc.method
		r.OutputPtr = new(any)
		if err := r.Do(); err == nil || r.Error.IsNetwork != tc.network || r.Attempts != tc.attempts {
			t.Fatalf("%+v: %v attempts=%d", tc, err, r.Attempts)
		}
		called := false
		r.ParseResponse = func(*Request) error { called = true; return nil }
		if err := r.Do(); err != nil || !called {
			t.Fatal(err)
		}
	}
}
