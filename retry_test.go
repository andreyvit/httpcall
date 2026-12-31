package httpcall

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPostReplay(t *testing.T) {
	for _, status := range []int{500, 429} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			const payload = `{"id":1}`
			requests := make(chan string, 3)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				b, err := io.ReadAll(req.Body)
				if err != nil || string(b) != payload || req.Header.Get("Content-Length") != strconv.Itoa(len(payload)) {
					t.Errorf("body=%q length=%d err=%v", b, req.ContentLength, err)
				}
				requests <- req.Header.Get("Attempt")
				if len(requests) == 1 {
					w.WriteHeader(status)
				}
			}))
			defer srv.Close()
			r := &Request{Method: "POST", Path: srv.URL, Input: map[string]int{"id": 1}, MaxAttempts: 2, RetryDelay: 1, ComputeRateLimitDelay: NoRateLimitDelay}
			r.Started = func(r *Request) {
				r.SetHeader("Attempt", strconv.Itoa(r.Attempts))
				if r.Attempts == 1 && (r.Error != nil || r.HTTPResponse != nil || r.RawResponseBody != nil || r.Duration != 0 || r.LastRetryDelay != 0 || r.RateLimitDelay != 0) {
					t.Fatal("stale call state")
				}
				if r.Attempts == 2 && (r.Error == nil || r.StatusCode() != status) {
					t.Fatal("missing prior attempt")
				}
			}
			for range 2 {
				if err := r.Do(); err != nil {
					t.Fatal(err)
				}
			}
			if len(requests) != 3 || <-requests != "1" || <-requests != "2" || <-requests != "1" {
				t.Fatal("wrong attempt headers")
			}
		})
	}
}

func retryRequest(f rtFunc) *Request {
	return &Request{Method: "GET", Path: "/x", MaxAttempts: 2, RetryDelay: 1, HTTPClient: &http.Client{Transport: f}}
}

func TestCallerBodyReplay(t *testing.T) {
	for _, reopen := range []bool{false, true} {
		original := io.NopCloser(strings.NewReader("data"))
		req, _ := http.NewRequest("POST", "/x", original)
		failure := errors.New("reopen")
		if reopen {
			req.GetBody = func() (io.ReadCloser, error) { return nil, failure }
		}
		calls := 0
		r := retryRequest(func(q *http.Request) (*http.Response, error) {
			calls++
			if q.Body != original {
				t.Fatal("original body replaced")
			}
			q.Body.Close()
			return &http.Response{StatusCode: 500}, nil
		})
		r.HTTPRequest = req
		err := r.Do()
		if reopen {
			if !errors.Is(err, failure) || r.Error.IsRetriable {
				t.Fatalf("reopen: %v", err)
			}
		} else {
			if err != r.Error || r.Error.StatusCode != 500 || r.Attempts != 1 || r.LastRetryDelay != 0 {
				t.Fatalf("original: %v", err)
			}
			if err = r.Do(); err == nil || r.Error.IsRetriable || r.Error.StatusCode != 0 {
				t.Fatalf("repeat: %v", err)
			}
		}
		if calls != 1 {
			t.Fatal(calls)
		}
	}
}

func TestRetryCancellation(t *testing.T) {
	for _, cause := range []error{nil, errors.New("offline")} {
		ctx, cancel := context.WithCancel(context.Background())
		r := retryRequest(func(*http.Request) (*http.Response, error) {
			if cause != nil {
				return nil, cause
			}
			return &http.Response{StatusCode: 500}, nil
		})
		r.HTTPRequest, _ = http.NewRequestWithContext(ctx, "GET", "/x", nil)
		r.RetryDelay = time.Second
		r.Failed = func(*Request) { time.AfterFunc(10*time.Millisecond, cancel) }
		err := r.Do()
		cancel()
		if r.Attempts != 1 || r.LastRetryDelay != time.Second || !errors.Is(err, context.Canceled) || cause != nil && !errors.Is(err, cause) || r.Error.IsRetriable || strings.Contains(err.Error(), "\n") {
			t.Fatalf("cancel: %v", err)
		}
	}
}

func TestRetryClientTimeoutAndStartedContext(t *testing.T) {
	type key int
	calls := 0
	r := retryRequest(func(q *http.Request) (*http.Response, error) {
		calls++
		if q.Context().Value(key(0)) != "explicit" || q.Context().Value(key(1)) != calls {
			t.Fatal("lost context")
		}
		if calls == 1 {
			<-q.Context().Done()
			return nil, q.Context().Err()
		}
		return &http.Response{StatusCode: 200}, nil
	})
	r.HTTPRequest, _ = http.NewRequest("GET", "/x", nil)
	r.Context = context.WithValue(context.Background(), key(0), "explicit")
	r.Started = func(r *Request) {
		r.HTTPRequest = r.HTTPRequest.WithContext(context.WithValue(r.HTTPRequest.Context(), key(1), r.Attempts))
	}
	r.HTTPClient.Timeout = 20 * time.Millisecond
	if err := r.Do(); err != nil || calls != 2 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestRetryLifecycle(t *testing.T) {
	for _, abort := range []int{0, 1, 2} {
		calls, finished := 0, 0
		stop := errors.New("stop")
		r := retryRequest(func(*http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("bad"))}, nil
			}
			return nil, io.ErrUnexpectedEOF
		})
		r.ShouldStart = func(r *Request) error {
			if r.Attempts == 2 && (r.Error == nil || r.StatusCode() != 500) {
				t.Fatal("lost prior error")
			}
			if r.Attempts == abort {
				return stop
			}
			return nil
		}
		r.Finished = func(*Request) { finished++ }
		err := r.Do()
		if err != r.Error || r.Attempts != calls || finished != min(calls, 1) {
			t.Fatalf("abort=%d calls=%d finished=%d err=%v", abort, calls, finished, err)
		}
		if abort != 0 {
			if !errors.Is(err, stop) || calls != abort-1 {
				t.Fatal(err)
			}
		} else if !errors.Is(err, io.ErrUnexpectedEOF) || r.HTTPResponse != nil || r.RawResponseBody != nil {
			t.Fatalf("stale response: %v", err)
		}
	}
}

func TestFinalAttemptPreservesRetryPolicy(t *testing.T) {
	for _, limit := range []int{1, 2} {
		ctx, cancel := context.WithCancel(context.Background())
		r := retryRequest(func(*http.Request) (*http.Response, error) { return &http.Response{StatusCode: 503}, nil })
		r.Context = ctx
		r.MaxAttempts = limit
		r.Failed = func(r *Request) {
			if r.Attempts == limit {
				cancel()
			}
		}
		err := r.Do()
		cancel()
		if err == nil || r.Attempts != limit || !r.Error.IsRetriable || r.Error.Cause != nil {
			t.Fatalf("limit %d: %v", limit, err)
		}
	}
}

func TestStartedReplacesBody(t *testing.T) {
	for _, initial := range [][]byte{nil, []byte("old")} {
		calls := 0
		r := retryRequest(func(q *http.Request) (*http.Response, error) {
			defer q.Body.Close()
			b, err := io.ReadAll(q.Body)
			if string(b) != "new" || err != nil {
				t.Fatalf("body %q: %v", b, err)
			}
			calls++
			if calls == 1 {
				return &http.Response{StatusCode: 500}, nil
			}
			return &http.Response{StatusCode: 200}, nil
		})
		r.Method = "POST"
		r.RawRequestBody = initial
		r.Started = func(r *Request) {
			q := r.HTTPRequest
			q.Body = io.NopCloser(strings.NewReader("new"))
			q.GetBody = func() (io.ReadCloser, error) { return nil, errors.New("should use replacement") }
		}
		if err := r.Do(); err != nil || calls != 2 {
			t.Fatalf("%d sends: %v", calls, err)
		}
	}
}

func TestExpiredFinalAttempt(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	r := retryRequest(func(q *http.Request) (*http.Response, error) { return nil, q.Context().Err() })
	r.Context = ctx
	r.MaxAttempts = 1
	if err := r.Do(); !errors.Is(err, context.DeadlineExceeded) || !r.Error.IsRetriable {
		t.Fatal(err)
	}
}

func TestDumpBeforeRetry(t *testing.T) {
	const payload = "repeat me"
	calls := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		b, err := io.ReadAll(q.Body)
		if err != nil || string(b) != payload || q.Header.Get("Content-Length") != strconv.Itoa(len(payload)) {
			t.Errorf("body=%q length=%d err=%v", b, q.ContentLength, err)
		}
		calls <- struct{}{}
		if len(calls) == 1 {
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	r := Request{Method: "POST", Path: srv.URL, RawRequestBody: []byte(payload), MaxAttempts: 2, RetryDelay: 1}
	r.Started = func(r *Request) {
		dump, err := httputil.DumpRequestOut(r.HTTPRequest, true)
		if err != nil || !strings.HasSuffix(string(dump), payload) {
			t.Fatalf("dump %q: %v", dump, err)
		}
	}
	if err := r.Do(); err != nil || len(calls) != 2 {
		t.Fatalf("calls=%d err=%v", len(calls), err)
	}
}
