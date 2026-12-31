# <picture><source media="(prefers-color-scheme: dark)" srcset="_docs/mark-dark.svg"><source media="(prefers-color-scheme: light)" srcset="_docs/mark-light.svg"><img alt="" src="_docs/mark-light.svg" height="26"></picture> httpcall

[![Go Reference](https://pkg.go.dev/badge/github.com/andreyvit/httpcall.svg)](https://pkg.go.dev/github.com/andreyvit/httpcall) [![CI](https://github.com/andreyvit/httpcall/actions/workflows/run_tests.yml/badge.svg?branch=main)](https://github.com/andreyvit/httpcall/actions/workflows/run_tests.yml)

Go library for making typical non-streaming single-roundtrip HTTP API calls. Yes, really.

[Install](#install) · [Composable configuration](#composable-configuration) · [Errors](#errors) · [Retries and rate limiting](#retries-and-rate-limiting) · [API reference](https://pkg.go.dev/github.com/andreyvit/httpcall)

```go
ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
defer cancel()

var out Widget
r := &httpcall.Request{
	Context:     ctx,
	CallID:      "GetWidget",
	Method:      http.MethodGet,
	BaseURL:     "https://api.example.com",
	Path:        "/v1/widgets/42",
	OutputPtr:   &out,
	MaxAttempts: 3,
}
configure(r)
if err := r.Do(); err != nil {
	return err
}
```

See runnable examples in [example_test.go](example_test.go) or on [pkg.go.dev](https://pkg.go.dev/github.com/andreyvit/httpcall#pkg-examples).

## Install

```sh
go get github.com/andreyvit/httpcall@latest
```

Requires Go 1.22 or newer. Uses only the standard library.

> [!CAUTION]
> - **No default timeout.** Set a `Context` deadline to cover all attempts and retry sleeps, or `HTTPClient.Timeout` per attempt.
> - **Retries resend POST, PATCH, and PUT bodies.** With `MaxAttempts > 1`, network errors, HTTP 5xx, and HTTP 429 retry any method, even after the server may have applied the change. Only enable retries when duplicates are safe (for example, with an idempotency key).
> - **Credentials and bodies can reach logs.** `Curl()` prints unredacted URLs, headers, and bodies. `Error()` and `ShortError()` include UTF-8 response bodies by default; set `r.Error.PrintResponseBody = false` when responses may contain secrets or PII.

## Why?

Normally, Go apps are supposed to avoid stupid dependencies like this one.

This library saves you from four sins, however:

- poor networking behaviors due to laziness (lack of retries or no rate limiting — networking is an area where “good enough for now” is a far cry from “good”)
- unhelpful logs (why on earth did that call fail and what did it even say?)
- subtle vulnerabilities (did you forget to limit response length?)
- hard to extract common HTTP configuration across multiple subsystems

...and, of course, some would find it appealing just to avoid pasting the same 50-line HTTP helper again.

## Composable configuration

Build requests near the call site, then pass them through shared helpers that attach an HTTP client, auth, logging, error parsing, and retry rules.

Use `OnShouldStart`, `OnStarted`, `OnValidate`, `OnFailed`, and `OnFinished` instead of assigning the hook fields directly so wrappers compose without clobbering earlier hooks. `OnShouldStart`, `OnStarted`, and `OnValidate` run FIFO (first added runs first). `OnFailed` and `OnFinished` run LIFO (last added runs first), so outer hooks run first and call-site hooks get the final word.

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

func (svc *SomeService) ConfigureHTTPRequest(r *httpcall.Request) {
	r.BaseURL = "https://api.example.com/v1"
	r.ParseErrorResponse = parseAPIError
	svc.app.ConfigureHTTPRequest(r)
}

func (svc *SomeService) listWidgets(ctx context.Context) ([]*Widget, error) {
	var widgets []*Widget
	r := &httpcall.Request{
		Context:     ctx,
		CallID:      "ListWidgets",
		Method:      http.MethodGet,
		Path:        "/widgets",
		QueryParams: url.Values{"limit": {"100"}},
		OutputPtr:   &widgets,
		MaxAttempts: 3,
	}
	svc.ConfigureHTTPRequest(r)
	err := r.Do()
	return widgets, err
}
```

## Building URLs

Combine `BaseURL` and `Path`, or pass a full URL directly in `Path` (any value containing `://` that does not start with `/` ignores `BaseURL`). Non-empty `QueryParams` replace any existing query string.

Use `PathParams` for path placeholders. Keys match literally in one pass, longest first, and unescaped values are path-escaped once (in a standalone URL's query string, `url.QueryEscape` is used):

```go
r := &httpcall.Request{
	Method:      http.MethodGet,
	BaseURL:     "https://api.example.com",
	Path:        "/v1/widgets/{id}",
	PathParams:  map[string]string{"{id}": "hello/world"},
	QueryParams: url.Values{"limit": {"100"}},
}
// -> https://api.example.com/v1/widgets/hello%2Fworld?limit=100
```

Use `FullURLOverride` for pagination links (both forms ignore `PathParams`):

- A path starting with a single `/` replaces the path. `/next` keeps the existing query; `/next?cursor=2` replaces it (including `QueryParams`); `/next?` clears it. `/next?cb=https://x` stays on the original host.
- An absolute URL with scheme and host replaces the entire URL. Check the host before forwarding credentials. Links starting with `//` are rejected.

`Do()` returns an `*httpcall.Error` on malformed URLs, invalid methods, or JSON encoding errors so you can fix and retry. Explicit `Init()` panics on those errors. Missing method/URL configuration and GET/HEAD requests with a body panic in both.

## Input and output

If `RawRequestBody` is non-nil, it is sent as-is and `Input` is ignored (set `RequestBodyContentType` as needed). Otherwise `Input` populates `RawRequestBody` and sets the default `Content-Type`:

- `url.Values`: form-encoded (`application/x-www-form-urlencoded; charset=utf-8`)
- Any other value: JSON-marshaled (`application/json`)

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

httpcall always reads the full response body into `r.RawResponseBody` (up to `MaxResponseLength`). On fully read 2xx responses:

- `ParseResponse`, if set, runs on every fully read 2xx response including 204 and empty bodies.
- Otherwise `OutputPtr: nil` ignores the body, `*[]byte` shares the `RawResponseBody` slice, and any other pointer receives decoded JSON (an empty body fails JSON decoding).
- `ValidateOutput`, if set, runs after parsing and fails the call with `IsRetriable = false` if it returns an error.

Fully read non-2xx responses run `ParseErrorResponse` if set.

## Errors

Any error returned by `Do()` is an `*httpcall.Error` exposing `StatusCode`, `RawResponseBody`, `IsNetwork`, `IsRetriable`, `RetryDelay`, and `Cause` (via `errors.Unwrap`).

### Custom error responses and categories

`ParseErrorResponse` runs on non-2xx responses after reading the body, before rate-limit delay initialization and before `Failed`. It can set `Type`/`Message`, adjust `IsRetriable`/`RetryDelay`, suppress body logging (`PrintResponseBody = false`), attach pointer-compared `*httpcall.ErrorCategory` values via `AddCategory`, or clear `r.Error = nil` to treat the call as successful (use sparingly).

```go
var InvalidEmailCategory = &httpcall.ErrorCategory{Name: "invalid_email"}

func parseAPIError(r *httpcall.Request) {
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

// Match categories with errors.Is:
if errors.Is(err, InvalidEmailCategory) {
	// handle validation error
}
```

### External sleep and logging

To compute backoff without sleeping inside `Do()`, leave `MaxAttempts: 1` and read `e.RetryDelay` (already populated from headers/defaults before `Failed` runs):

```go
var e *httpcall.Error
if errors.As(err, &e) && e.IsRetriable && e.RetryDelay > 0 {
	// reschedule job or time.Sleep(e.RetryDelay)
}
```

For logs, `e.Error()` includes `CallID` and status code; `e.ShortError()` omits them when your logger already prints them. On URL setup and transport errors, httpcall strips userinfo, query strings, and fragments from `*url.Error.URL` (paths, response bodies, and custom errors can still carry secrets).

### Hook lifecycle

`Finished` runs once if at least one attempt passed `ShouldStart`. Init failure or a first-attempt veto leaves `Attempts == 0` and skips `Finished`; a retry veto sets `r.Error` and runs `Finished` with the count of prior attempts. `Duration` measures the last attempt. On retries, `ShouldStart` and `Started` can inspect the previous error and response; `Started` can refresh headers or tracing on `r.HTTPRequest` (if replacing `HTTPRequest.Body`, update `GetBody` too).

## Retries and rate limiting

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="_docs/diagram-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="_docs/diagram-light.svg">
  <img alt="Retry and hook lifecycle: each attempt runs ShouldStart, Started, send and parse, and rate-limit delay (on both 2xx and error responses); successful attempts go to Finished, while failed attempts run Failed and either stop at Finished or sleep and loop back to ShouldStart." src="_docs/diagram-light.svg">
</picture>

Set `MaxAttempts > 1` to retry automatically on network errors (including interrupted body reads), HTTP 5xx, and HTTP 429 on any method. `IsIdempotent()` reports GET or HEAD without initializing the request; only those methods also retry default JSON decode errors that look like non-JSON proxy responses (empty or not starting with `{` or `[` after whitespace).

Library-built requests replay their body automatically across retries and repeated `Do()` calls. A caller-supplied `HTTPRequest` with a body needs `GetBody` to replay; without it, retries return the original failure and a second `Do()` fails before sending. An explicit `Request.Context` overrides `HTTPRequest.Context()`, and cancellation stops retries including during sleep (while a per-attempt `HTTPClient.Timeout` can still retry if the context is active).

Retry timeline per attempt:

1. On non-2xx, `ParseErrorResponse` runs and may set a non-zero `r.Error.RetryDelay`.
2. `ComputeRateLimitDelay` (default `ComputeDefaultRateLimitDelay`) computes `r.RateLimitDelay` (also available on 2xx calls to throttle future requests).
3. If `r.Error.RetryDelay == 0`, it defaults to `r.RateLimitDelay`, then `r.RetryDelay`, then `DefaultRetryDelay` (500ms).
4. `Failed` runs and may adjust `r.Error.IsRetriable` and `r.Error.RetryDelay`.
5. If non-retriable, `Attempts >= MaxAttempts`, canceled, unreplayable body, or `r.Error.RetryDelay > MaxAllowedDelay` (default 65s; negative disables the cap), `Do()` returns without sleeping.
6. Otherwise `Do()` sleeps `r.Error.RetryDelay` and starts the next attempt.

### Default rate-limit headers

`ComputeDefaultRateLimitDelay` treats HTTP 429 or `X-Ratelimit-Remaining` (or `RateLimit-Remaining`) `== 0` as rate-limited. A valid `Retry-After` (seconds or HTTP date) takes priority and also applies to any HTTP 5xx (a plain 5xx without a valid `Retry-After` or rate-limit signal uses the ordinary retry delay). Next come `X-RateLimit-Reset-After` (always delta seconds), then `RateLimit-Reset` and `X-RateLimit-Reset` (delta seconds, or Unix seconds `>= 1e9` / Unix milliseconds `>= 1e12`), all accepting fractional seconds, falling back to `RateLimitFallbackDelay` (default 1m). Tune with `MinRateLimitDelay`, `RateLimitExtraBuffer`, `RateLimitFallbackDelay`, and `MaxAllowedDelay`, or disable with `ComputeRateLimitDelay = httpcall.NoRateLimitDelay`.

### Exponential backoff

```go
delays := []time.Duration{time.Second, 4 * time.Second, 16 * time.Second, time.Minute}

r.OnFailed(func(r *httpcall.Request) {
	next := delays[min(r.Attempts-1, len(delays)-1)]
	r.Error.RetryDelay = max(next, r.Error.RetryDelay)
})
```

## Reusing requests

`Init()` freezes the URL and body; clone a template before initialization to change them. `Clone()` copies headers, query values, path parameters, `UserData` map, and `HTTPRequest`, while sharing `Input`, `OutputPtr`, body bytes, and values inside `UserData`. Give concurrent calls separate output pointers and keep shared input immutable. Explicit headers override `BasicAuth` and automatic `Content-Type`, with canonical header keys winning capitalization collisions.

## Debugging with curl

`r.Curl()` formats a runnable `curl` command (`-I` for HEAD, `--globoff` for `[]{}`, `--data-raw` for non-empty `RawRequestBody`). It does not read a caller-supplied `HTTPRequest.Body` stream, shell arguments cannot represent NUL bytes, and setup errors return a shell comment. Remember that the output includes unredacted credentials.

## Response size limit

Responses default to a 100 MiB cap (`DefaultMaxResponseLength`). Exactly `MaxResponseLength` bytes are allowed; a negative value disables the limit. Longer responses return a non-retriable error matching `errors.Is(err, httpcall.ErrResponseTooLong)`. Body read errors keep the status code and partial body without printing the body by default.

## License

Published under the [MIT License](LICENSE).
