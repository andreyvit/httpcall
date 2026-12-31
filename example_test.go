package httpcall_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/andreyvit/httpcall"
)

func ExampleRequest() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answer":42}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var resp struct {
		Answer int `json:"answer"`
	}

	err := (&httpcall.Request{
		Context:     ctx,
		CallID:      "Answer",
		Method:      http.MethodGet,
		Path:        srv.URL,
		OutputPtr:   &resp,
		MaxAttempts: 1,
	}).Do()

	fmt.Println(err == nil, resp.Answer)
	// Output: true 42
}

func ExampleRequest_composableConfiguration() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	var log []string
	var resp struct {
		OK bool `json:"ok"`
	}

	r := &httpcall.Request{
		CallID:      "Composed",
		Method:      http.MethodGet,
		Path:        srv.URL,
		OutputPtr:   &resp,
		MaxAttempts: 1,
	}
	r.OnStarted(func(r *httpcall.Request) { log = append(log, "started-1") })
	r.OnStarted(func(r *httpcall.Request) { log = append(log, "started-2") })
	r.OnFinished(func(r *httpcall.Request) { log = append(log, "finished") })

	_ = r.Do()

	fmt.Println(resp.OK)
	fmt.Println(strings.Join(log, ","))
	// Output:
	// true
	// started-1,started-2,finished
}

func ExampleRequest_retries() {
	var bodies []string
	var keys []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ord_1"}`))
	}))
	defer srv.Close()

	var out struct {
		ID string `json:"id"`
	}

	r := &httpcall.Request{
		CallID:  "CreateOrder",
		Method:  http.MethodPost,
		BaseURL: srv.URL,
		Path:    "/orders",
		Input: struct {
			Item string `json:"item"`
		}{Item: "widget"},
		OutputPtr:   &out,
		MaxAttempts: 2,
		RetryDelay:  time.Millisecond,
	}
	r.SetHeader("Idempotency-Key", "order-42")

	err := r.Do()

	fmt.Println(err == nil, r.Attempts, out.ID)
	fmt.Println(bodies[0] == bodies[1], keys[0] == "order-42" && keys[1] == "order-42")
	// Output:
	// true 2 ord_1
	// true true
}

func ExampleErrorCategory() {
	invalidEmail := &httpcall.ErrorCategory{Name: "invalid_email"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"invalid_email","message":"bad address"}`))
	}))
	defer srv.Close()

	r := &httpcall.Request{
		CallID:  "CreateUser",
		Method:  http.MethodPost,
		BaseURL: srv.URL,
		Path:    "/users",
		ParseErrorResponse: func(r *httpcall.Request) {
			var resp struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if json.Unmarshal(r.RawResponseBody, &resp) == nil {
				r.Error.Type = resp.Code
				r.Error.Message = resp.Message
				if resp.Code == "invalid_email" {
					r.Error.AddCategory(invalidEmail)
				}
			}
		},
	}

	err := r.Do()
	var e *httpcall.Error
	_ = errors.As(err, &e)

	fmt.Println(errors.Is(err, invalidEmail), e.StatusCode, e.Type)
	// Output: true 400 invalid_email
}

func ExampleRequest_Clone() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		id := strings.TrimPrefix(r.URL.Path, "/widgets/")
		fmt.Fprintf(w, `{"id":%q}`, id)
	}))
	defer srv.Close()

	tmpl := &httpcall.Request{
		Method:  http.MethodGet,
		BaseURL: srv.URL,
		Path:    "/widgets/{id}",
	}

	var first, second struct {
		ID string `json:"id"`
	}

	r1 := tmpl.Clone()
	r1.PathParams = map[string]string{"{id}": "one"}
	r1.OutputPtr = &first

	r2 := tmpl.Clone()
	r2.PathParams = map[string]string{"{id}": "two"}
	r2.OutputPtr = &second

	fmt.Println(r1.Do() == nil, first.ID, r2.Do() == nil, second.ID)
	// Output: true one true two
}
