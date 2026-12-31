# httpcall

[![Go reference](https://pkg.go.dev/badge/github.com/andreyvit/httpcall.svg)](https://pkg.go.dev/github.com/andreyvit/httpcall) ![Zero dependencies](https://img.shields.io/badge/deps-zero-brightgreen) [![Go Report Card](https://goreportcard.com/badge/github.com/andreyvit/httpcall)](https://goreportcard.com/report/github.com/andreyvit/httpcall)

Go library for making typical non-streaming single-roundtrip HTTP API calls. Yes, really.

Requires Go 1.22 or newer. Uses only the standard library.


## Why?

Normally, Go apps are supposed to avoid stupid dependencies like this one.

This library saves you from four sins, however:

- poor networking behaviors due to laziness (lack of retries or no rate limiting — networking is an area where “good enough for now” is a far cry from “good”)
- unhelpful logs (why on earth did that call fail and what did it even say?)
- subtle vulnerabilities (did you forget to limit response length?)
- hard to extract common HTTP configuration across multiple subsystems

...and, of course, some would find it appealing just to avoid pasting the same 50-line HTTP helper again.


## Features

- makes simple things simple and hard things possible
- makes your calling code easy to read
- makes your HTTP configuration composable and centralizable
- makes error handling easy
- retries on failures if you allow
- handles typical HTTP rate limiting headers (and you can plug in your own)


## Usage

Installation:

```sh
go get github.com/andreyvit/httpcall@latest
```

**There is no default timeout.** Set a context deadline to cover all attempts and retry sleeps. An `http.Client.Timeout` applies separately to each attempt. This complete example uses a local test server:

```go
package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/andreyvit/httpcall"
)

func main() {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"answer":42}`)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out struct {
		Answer int `json:"answer"`
	}
	r := &httpcall.Request{
		Context: ctx, CallID: "GetAnswer", Method: http.MethodGet,
		BaseURL: server.URL, Path: "/", OutputPtr: &out, MaxAttempts: 3,
	}
	if err := r.Do(); err != nil {
		panic(err)
	}
	fmt.Println(out.Answer) // 42
}
```


### Composable configuration

The intended way to use httpcall is to build requests locally, then let the common code and outer environment configure them (HTTP client, logging, retry rules, auth, throttling, etc).

All lifecycle hooks are composable: instead of overwriting `r.Started`, `r.Failed`, etc, use `r.OnStarted`, `r.OnFailed`, `r.OnFinished`, `r.OnShouldStart`, and `r.OnValidate` to add behavior without clobbering whatever was configured before.

Example:

```go
func (app *MyApp) ConfigureHTTPRequest(r *httpcall.Request) {
	if r.HTTPClient == nil {
		r.HTTPClient = app.APIClient
	}

	r.OnStarted(func(r *httpcall.Request) {
		log.Printf("%s: %s", r.CallID, r.Method)
	})

	r.OnFinished(func(r *httpcall.Request) {
		if r.Error == nil {
			log.Printf("%s -> HTTP %d [%d ms]", r.CallID, r.StatusCode(), r.Duration.Milliseconds())
		} else {
			log.Printf("%s -> %s", r.CallID, r.Error.ShortError())
		}
	})
}
```

You would typically define a subsystem-local configuration function which sets `BaseURL`, `ParseErrorResponse`, auth headers and the like, and calls system-wide configuration function:

```go
func (svc *SomeService) ConfigureHTTPRequest(r *httpcall.Request) {
	r.BaseURL = "https://api.example.com/v1"
	r.ParseErrorResponse = parseSomeServiceErrorResponse
	svc.app.ConfigureHTTPRequest(r)
}
```

and then specific calls would be like:

```go
func (svc *SomeService) listWhatever() ([]*Whatever, error) {
	var whatevers []*Whatever
	r := &httpcall.Request{
		CallID:  "ListWhatever",
		Method:  http.MethodGet,
		Path:    "/whatevers",
		QueryParams: url.Values{
			"limit": {"100"},
		},
		OutputPtr: &whatevers,
		MaxAttempts: 3,
	}
	svc.ConfigureHTTPRequest(r)
	err := r.Do()
	return whatevers, err
}
```


### Building URLs

Use `BaseURL` and `Path` for convenience, or just provide the full URL in `Path`. Use `QueryParams` to set the query string:

```go
r := &httpcall.Request{
	Method:  http.MethodGet,
	BaseURL: "https://api.example.com/api",
	Path:    "/v1/widgets",
	QueryParams: url.Values{
		"limit": {"100"},
	},
}
// -> https://api.example.com/api/v1/widgets?limit=100
```

If `Path` contains `://` and does not start with `/`, it is treated as a full URL and `BaseURL` is ignored. Non-empty `QueryParams` replace any existing query string.

Use `PathParams` to substitute values in the path with proper escaping:

```go
r := &httpcall.Request{
	Method:  http.MethodGet,
	BaseURL: "https://api.example.com",
	Path:    "/v1/widgets/{id}",
	PathParams: map[string]string{
		"{id}": "hello/world",
	},
}
// -> https://api.example.com/v1/widgets/hello%2Fworld
```

Keys match literally in one pass, longest first. Pass unescaped values. In a standalone URL, placeholders in the query use `url.QueryEscape` so characters like `&` stay inside the value. Earlier versions could send `hello%252Fworld` when joining paths. Check any workarounds for double encoding before upgrading.

Use `FullURLOverride` for pagination links. Both forms ignore `PathParams`.

- A path starting with one slash replaces the path. `/next` keeps the existing query. `/next?cursor=2` replaces it, including any `QueryParams`. `/next?` clears it. Even `/next?cb=https://x` stays on the original host.
- An absolute URL with a scheme and host replaces the entire URL. Check the destination before forwarding credentials. A link starting with `//` is rejected.

`Do()` returns a `*httpcall.Error` on malformed URLs, invalid methods or JSON encoding failures. You can correct the request and try again. Explicit `Init()` panics on these errors. Missing required configuration and building GET or HEAD with a body are programmer errors and still panic.

### Reusing requests

Initialization freezes the URL and body. Clone a template before initialization to change them. `Clone()` copies the underlying HTTP request, headers, query values, path parameters and user data map. It shares body bytes, input, output pointers and objects inside user data. Give concurrent calls separate output pointers and keep shared input immutable.

Explicit headers override automatic Basic auth and content type. Canonically spelled keys win if the same header appears with different capitalization.

### Input

If `RawRequestBody` is non-nil, it is sent as-is and `Input` is ignored. Otherwise, `Input` is encoded to populate `RawRequestBody` and set a default `Content-Type`.


#### JSON input

```go
r := &httpcall.Request{
	CallID:    "CreateWidget",
	Method:    http.MethodPost,
	BaseURL:   "https://api.example.com",
	Path:      "/v1/widgets",
	Input:     &CreateWidgetRequest{Name: "hello"},
	OutputPtr: &out,
}
```

#### Form input (`url.Values`)

```go
r := &httpcall.Request{
	Method: http.MethodPost,
	Path:   "https://example.com/oauth/token",
	Input: url.Values{
		"grant_type": {"client_credentials"},
	},
}
```

#### Binary/raw input

```go
r := &httpcall.Request{
	CallID:                 "CreateWidget",
	Method:                 http.MethodPost,
	BaseURL:                "https://api.example.com",
	Path:                   "/v1/widgets",
	RawRequestBody:         []byte{1, 2, 3},
	RequestBodyContentType: "application/octet-stream",
	OutputPtr:              &out,
}
```


### Output

httpcall always reads the body into `r.RawResponseBody` (bounded by `MaxResponseLength`).

`ParseResponse` runs on every fully read 2xx response, including 204 and empty bodies. Otherwise, `OutputPtr: nil` ignores the body, `*[]byte` shares the `RawResponseBody` slice, and other pointers receive decoded JSON. An empty body fails JSON decoding.

A failed (non-2xx) response is parsed by `r.ParseErrorResponse` if set.


#### JSON output

```go
var out SomeResponse
err := (&httpcall.Request{
	Method:    http.MethodGet,
	Path:      "https://api.example.com/v1/widgets",
	OutputPtr: &out,
}).Do()
```

#### Raw bytes output

```go
var body []byte
err := (&httpcall.Request{
	Method:    http.MethodGet,
	Path:      "https://example.com/file.bin",
	OutputPtr: &body,
}).Do()
```

#### Ignore output

```go
err := (&httpcall.Request{
	Method: http.MethodPost,
	Path:   "https://example.com/v1/widgets/123/refresh",
}).Do()
```

#### Custom parsing

```go
var text string
err := (&httpcall.Request{
	Method: http.MethodGet,
	Path:   "https://example.com/healthz",
	ParseResponse: func(r *httpcall.Request) error {
		text = string(r.RawResponseBody)
		return nil
	},
}).Do()
```


#### Parsing error responses

When the server responds with a non-2xx status code, httpcall returns `*httpcall.Error`.

If `ParseErrorResponse` is set, it runs right after the response body has been
read and before retry-delay initialization and before the `Failed` hook. It can:

- decode `r.RawResponseBody`;
- populate `r.Error.Type` and `r.Error.Message` for better logs/errors;
- adjust `r.Error.IsRetriable` and/or set `r.Error.RetryDelay`;
- set `r.Error.PrintResponseBody` to false to suppress a sensitive or long body when logging the error;
- attach application-defined error categories (see below);
- suppress the error entirely by setting `r.Error = nil` (use sparingly).

Example:

```go
var InvalidEmailCategory = &httpcall.ErrorCategory{Name: "invalid_email"}

func parseSomeAPIErrorResponse(r *httpcall.Request) {
	var resp struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(r.RawResponseBody, &resp) == nil {
		r.Error.Type = resp.Code
		r.Error.Message = resp.Message
	}
	switch r.Error.Type {
	case "server_overloaded":
		r.Error.IsRetriable = true
		r.Error.RetryDelay = 10 * time.Second
	case "invalid_email":
		r.Error.IsRetriable = false
		r.Error.AddCategory(InvalidEmailCategory)
	}
}

r := &httpcall.Request{
	Method:             http.MethodGet,
	Path:               "https://api.example.com/v1/widgets",
	ParseErrorResponse:  parseSomeAPIErrorResponse,
}
err := r.Do()
```


#### Error categories

Error categories are a lightweight way to attach application-defined classification to an `*httpcall.Error`.

Key properties:

- Categories are compared by identity (pointer), so you typically define them as package-level globals.
- A category can be checked with `errors.Is(err, MyCategory)` (because `*httpcall.Error` implements a custom `Is` method).

Example:

```go
// Use the same InvalidEmailCategory pointer as the parser above.
err := r.Do()

if errors.Is(err, InvalidEmailCategory) {
	// Handle as a user / data problem.
}
```


#### Validating output

`ValidateOutput` runs after a successful response has been parsed and lets you fail the call with a domain-specific error.

Example:

```go
var out struct {
	ID string `json:"id"`
}
err := (&httpcall.Request{
	Method:    http.MethodGet,
	Path:      "https://api.example.com/v1/widgets/123",
	OutputPtr: &out,
	ValidateOutput: func() error {
		if out.ID == "" {
			return fmt.Errorf("missing id in response")
		}
		return nil
	},
}).Do()
```


### Error type: `httpcall.Error`

If `Do()` returns an error, it is always `*httpcall.Error`, so you can access all the details.

```go
err := r.Do()
if err != nil {
	var e *httpcall.Error
	if errors.As(err, &e) {
		_ = e.StatusCode
		_ = e.RawResponseBody
		_ = e.IsNetwork
		_ = e.IsRetriable
		_ = e.RetryDelay
	}
}
```

#### External sleep/reschedule via `RetryDelay`

If you want httpcall to *compute* a backoff delay but not to sleep/retry by itself,
set `MaxAttempts=1` and use `Error.RetryDelay`:

```go
r.MaxAttempts = 1
err := r.Do()

var e *httpcall.Error
if errors.As(err, &e) && e.IsRetriable && e.RetryDelay > 0 {
	time.Sleep(e.RetryDelay) // or reschedule a job instead of sleeping
}
```

`Error.RetryDelay` is initialized by `Do()` before calling the `Failed` hook, so hooks can safely read and adjust it.

#### Logging (including error responses)

`*httpcall.Error` is designed to be log-friendly:

- `e.ShortError()` omits CallID and status code (useful when you already log those separately).
- `e.Error()` includes CallID/status and, when `PrintResponseBody` is true, includes the raw response body inline.
- `e.RawResponseBody` is always available if you prefer structured logging.

Example:

```go
if err := r.Do(); err != nil {
	e := err.(*httpcall.Error)
	log.Printf("%s -> HTTP %d (retry=%v)", r.CallID, e.StatusCode, e.RetryDelay)
}
```

For URL parsing and transport failures, httpcall removes userinfo, query strings and fragments from the `*url.Error.URL` field. Paths, response bodies and custom errors can still contain sensitive data.

Be mindful of secrets: if responses can contain credentials/PII, you may want to set `e.PrintResponseBody = false` in `ParseErrorResponse` or `Failed`.

#### Checking categories

If you attach categories (see above), you can branch on them:

```go
if errors.Is(err, InvalidEmailCategory) {
	// ...
}
```

#### Custom final logs via `OnFinished`

`Finished` runs once if at least one attempt passed `ShouldStart`. Initialization failure or a first-attempt veto leaves `Attempts` at zero and skips `Finished`. A veto on retry sets `r.Error` and runs `Finished` with the count of prior attempts. `Duration` measures the last attempt.

On retries, `ShouldStart` and `Started` can inspect the previous error and response. Use `Started` to refresh headers or attach tracing to `r.HTTPRequest` before each send. If you replace `HTTPRequest.Body`, update `GetBody` too so retries replay the new body.

```go
r.OnFinished(func(r *httpcall.Request) {
	if r.Error == nil {
		log.Printf("%s -> HTTP %d [%d ms]", r.CallID, r.StatusCode(), r.Duration.Milliseconds())
		return
	}
	log.Printf("%s -> HTTP %d [%d ms] retry=%v err=%s",
		r.CallID,
		r.StatusCode(),
		r.Duration.Milliseconds(),
		r.Error.RetryDelay,
		r.Error.Error(),
	)
})
```


### Retries and rate limiting

Set `MaxAttempts` to more than 1 to enable automatic retries. Set `RetryDelay` to adjust the delay between retries, or use `OnFailed` hook for custom retry logic.

**Retries can duplicate a POST.** HTTP 5xx, HTTP 429 and network failures, including a connection lost partway through the response body, can trigger retries on any method. The server may already have applied the change. Use an API-supported idempotency key or keep `MaxAttempts` at 1 when duplicates would be harmful.

`IsIdempotent()` checks for GET or HEAD without initializing the request. Only these methods retry default JSON decoding failures that look like a proxy response (empty or starting with something other than `{` or `[` after whitespace). A fully read 2xx response with invalid JSON does not automatically retry a POST or PATCH.

Library-built requests replay the same body for retries and repeated `Do()` calls. With a caller-supplied `HTTPRequest`, the original body is sent once. Further sends and clones need `GetBody`. Without it, the retry loop returns the original failure, and a second `Do()` fails before sending.

An explicit `Context` takes precedence over the supplied HTTP request's context. Cancellation stops retries, including during sleep. A per-attempt client timeout can still trigger a retry while the request context is active.

Retry timeline:

1. When an error response is encountered, `r.ParseErrorResponse` hook is called to populate `r.Error` details; it can set `r.Error.RetryDelay` among other fields. Note that if you set a non-zero retry delay at this stage, it will be used without any further adjustments.
2. After each attempt finishes, httpcall computes `r.RateLimitDelay` using `r.ComputeRateLimitDelay` hook (defaults to `httpcall.ComputeDefaultRateLimitDelay`).
3. If `r.Error.RetryDelay` is still zero, it will be initialized to `r.RateLimitDelay` or `r.RetryDelay` or `httpcall.DefaultRetryDelay`, whichever is non-zero. This is where rate limit delay gets applied.
4. Then `Failed` hook runs, and it is free to adjust both `r.Error.IsRetriable` and `r.Error.RetryDelay`.
5. If the error is non-retriable, or max attempts have been reached, or the resulting `r.Error.RetryDelay` is more than `r.MaxAllowedDelay` (defaults to `httpcall.DefaultMaxAllowedDelay` = 65s), `Do()` returns the error immediately without sleeping or retrying.
6. Otherwise, `Do()` sleeps for `r.Error.RetryDelay` and retries.


#### Automatic rate limiting support

`r.ComputeRateLimitDelay` defaults to `ComputeDefaultRateLimitDelay`, which treats a response as rate-limited when either:

- status is HTTP 429, or
- `RateLimit-Remaining` / `X-Ratelimit-Remaining` is present and equals `0`.

A valid `Retry-After` (seconds or HTTP date) takes priority and also applies to any 5xx. A plain 5xx with no rate-limit signal gets the ordinary retry delay.

For rate-limited responses, httpcall next checks `X-RateLimit-Reset-After`, `RateLimit-Reset` and `X-RateLimit-Reset` in order, skipping malformed values. All accept fractional seconds. The last two interpret values from 1 billion as Unix seconds and from 1 trillion as Unix milliseconds. Without usable timing information, the fallback is `RateLimitFallbackDelay` (default 1 minute).

You can override all of that logic by replacing `r.ComputeRateLimitDelay` with your own function.

After a delay is computed:

- it is used by automatic retries logic by defaulting `r.Error.RetryDelay` to `r.RateLimitDelay`
- you can read `r.Error.RetryDelay` in the returned error response to throttle failures
- you can read `r.RateLimitDelay` to throttle after successful calls


#### Example: exponential backoff

You can implement your own backoff policy using `OnFailed`:

```go
delays := []time.Duration{time.Second, 4 * time.Second, 16 * time.Second, time.Minute}

r.OnFailed(func(r *httpcall.Request) {
	next := delays[min(r.Attempts-1, len(delays)-1)]
	r.Error.RetryDelay = max(next, r.RateLimitDelay)
})
```

#### Rate limiting adjustments

- Disable rate-limit delay computation: `r.ComputeRateLimitDelay = httpcall.NoRateLimitDelay`.
- Replace it completely: set `r.ComputeRateLimitDelay` to your own function.
- Tune rate-limit parsing: `MinRateLimitDelay`, `RateLimitExtraBuffer` (a clock skew buffer added to server-reported time), `RateLimitFallbackDelay` (a delay to use when server doesn't provide a usable one), `MaxAllowedDelay`.


### Debugging with `curl`

`r.Curl()` formats the request as a runnable curl command. It uses `-I` for HEAD and `--data-raw` for non-empty `RawRequestBody`, including encoded forms. It does not read a caller-supplied request stream. Shell arguments cannot represent NUL bytes. Setup errors produce a shell comment. **The URL, headers and body can expose credentials.** Use only for controlled debugging after checking for credentials and private data.


### Response size limit

The default limit is 100 MiB. Exactly `MaxResponseLength` bytes are allowed. A negative limit disables the check. Excess data causes a non-retriable error matching `errors.Is(err, httpcall.ErrResponseTooLong)`. Read errors retain the status and partial body without printing the body by default.


## License

Copyright 2023–2026, Andrey Tarantsov. Published under the terms of the [MIT license](LICENSE).
