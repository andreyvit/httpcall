// Package httpcall takes boilerplate out of typical non-streaming single-roundtrip HTTP API calls.
//
// This package is intentionally small and opinionated:
//
//   - One request → one response body (no streaming).
//   - Automatic JSON request/response handling for the common case.
//   - A safety response-size limit (to avoid accidentally downloading huge payloads).
//   - Built-in retry loop (network errors + HTTP 5xx) with pluggable policy.
//   - Rate-limit aware retry delays (HTTP 429 and common X-RateLimit-* headers).
//
// The key design feature is composable configuration.
//
// Instead of having every API client reinvent retries, logging, auth, rate
// limiting, etc, you build a Request close to the call site and then let the
// "outer environment" configure it by composing hooks with OnStarted/OnFailed/
// OnFinished/OnShouldStart/OnValidate. This lets wrappers add behavior without
// clobbering existing configuration.
package httpcall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
)

// DefaultMaxResponseLength is the default maximum number of bytes read from the
// response body.
//
// It exists as a safety net: most API calls should not download huge payloads.
// Override per call via Request.MaxResponseLength.
//
// The current value is 100 MiB, but it can be adjusted in later versions. If you
// rely on accepting huge responses, set an explicit value.
const DefaultMaxResponseLength int64 = 100 * 1024 * 1024

// DefaultRetryDelay is the delay between automatic retries when neither
// Error.RetryDelay nor Request.RetryDelay is set.
const DefaultRetryDelay time.Duration = 500 * time.Millisecond

// ErrResponseTooLong is returned (wrapped in *Error) when reading the response
// body exceeds Request.MaxResponseLength / DefaultMaxResponseLength.
var ErrResponseTooLong = errors.New("response too long")

// Request describes a single HTTP API call.
//
// Typical usage:
//
//	r := &httpcall.Request{
//		CallID:      "ListWidgets",
//		Method:      http.MethodGet,
//		BaseURL:     "https://api.example.com",
//		Path:        "/v1/widgets",
//		OutputPtr:   &out,
//		MaxAttempts: 3,
//	}
//	configure(r)
//	err := r.Do()
//
// Init() freezes derived state (it builds HTTPRequest and marshals Input).
// If you want to reuse a request as a template, use Clone() and modify the
// clone before calling Do().
type Request struct {
	// Context is used for request cancellation and for sleeps between retries.
	// If nil, it defaults to HTTPRequest.Context() or context.Background().
	Context context.Context

	// CallID is an optional human-friendly identifier used in errors/logging.
	CallID string

	// Method is required unless HTTPRequest is provided.
	Method string

	// BaseURL is joined with Path when Path is not an absolute URL. Example:
	// "https://api.example.com".
	BaseURL string

	// Path is either a URL path (when used with BaseURL) or an absolute URL
	// when it contains "://" and does not start with "/".
	Path string

	// PathParams replaces literal keys in Path in one pass, longest match
	// first. Values are path-escaped once, so "hello/world" becomes "hello%2Fworld".
	// In a standalone URL's query string, values use url.QueryEscape instead.
	PathParams map[string]string

	// Non-empty QueryParams replace the URL query.
	QueryParams url.Values

	// FullURLOverride accepts an absolute URL or a path starting with a single
	// slash. An absolute URL replaces the entire URL. A path keeps the original
	// query unless it contains "?", in which case it supplies the new query.
	// Both forms ignore PathParams.
	FullURLOverride string

	// Input is marshaled into the request body unless RawRequestBody is
	// provided.
	//
	// If Input is url.Values, it is form-encoded. Otherwise it is
	// JSON-marshaled.
	Input any

	// RawRequestBody, when non-nil, is used as-is. When nil and Input is
	// provided, it is computed from Input.
	RawRequestBody []byte

	// RequestBodyContentType is applied as the "Content-Type" header.
	//
	// When Input is marshaled automatically, it defaults to JSON or
	// form-encoding content types.
	RequestBodyContentType string

	// Headers are applied to the request. They are copied into HTTPRequest and
	// then r.Headers is set to the final request headers map. Explicit headers
	// override BasicAuth and Content-Type. Canonical spelling wins collisions.
	Headers http.Header

	// BasicAuth sets the HTTP Basic Authorization header (unless overwritten by
	// Headers).
	BasicAuth BasicAuth

	// HTTPRequest can be provided to bypass URL/body construction. If provided,
	// Method and Path are derived from it unless explicitly set. A non-empty
	// body needs GetBody for retries, repeated Do calls and clones.
	HTTPRequest *http.Request

	// OutputPtr controls response parsing:
	//
	//   - nil: body is read but ignored on 2xx
	//   - *[]byte: shares the RawResponseBody slice
	//   - any other pointer: body is unmarshaled as JSON
	OutputPtr any

	// MaxResponseLength limits response body size for this request. If 0,
	// DefaultMaxResponseLength is used. If negative, response size is
	// unlimited.
	MaxResponseLength int64

	// HTTPClient is used to perform the request. If nil, http.DefaultClient is
	// used. No timeout is set by default. Set a context deadline for the
	// whole call or a client timeout per attempt.
	HTTPClient *http.Client

	// MaxAttempts controls retry behavior. 1 or 0 means "no retries".
	MaxAttempts int

	// RetryDelay is used between retries when Error.RetryDelay is not set. If
	// 0, DefaultRetryDelay is used.
	RetryDelay time.Duration

	// LastRetryDelay records the most recent delay actually used between
	// attempts.
	LastRetryDelay time.Duration

	// ComputeRateLimitDelay computes a retry delay based on rate-limit response
	// headers.
	//
	// This hook is intentionally NOT composable: setting it overrides all
	// previous behavior. Set it to a no-op function that returns 0 to disable
	// rate-limit delay handling entirely -- you can use [NoRateLimitDelay] as
	// such a function.
	//
	// If nil, ComputeDefaultRateLimitDelay is used.
	ComputeRateLimitDelay func(r *Request) time.Duration

	// MinRateLimitDelay controls the minimum delay returned by
	// ComputeDefaultRateLimitDelay for rate-limited responses.
	//
	// If zero, DefaultMinRateLimitDelay is used.
	MinRateLimitDelay time.Duration

	// RateLimitExtraBuffer is added to header-derived delays returned by
	// ComputeDefaultRateLimitDelay.
	//
	// This is a pragmatic clock-skew / timing buffer. Since 0 means "use the
	// default" (DefaultRateLimitExtraBuffer), set this to 1ns to effectively
	// disable the buffer.
	RateLimitExtraBuffer time.Duration

	// RateLimitFallbackDelay is used by ComputeDefaultRateLimitDelay when a
	// response appears to be rate-limited but doesn't provide a usable reset
	// time via headers.
	//
	// Why not just use MinRateLimitDelay? MinRateLimitDelay is a *floor* for
	// computed, i.e. server-provided delays. When the call is clearly
	// rate-limited but the server doesn't provide a concrete retry time,
	// blindly retrying after MinRateLimitDelay (often 1s) results in us
	// hammering the server in a tight loop. RateLimitFallbackDelay provides a
	// conservative backoff for the "no usable headers" case.
	//
	// Since 0 means "use the default" (DefaultRateLimitFallbackDelay), set this
	// to 1ns to effectively disable the fallback (i.e. make it not exceed
	// MinRateLimitDelay). Note that MinRateLimitDelay still applies as a floor.
	RateLimitFallbackDelay time.Duration

	// RateLimitDelay is the computed rate-limit delay from the last attempt.
	// It is set right after the HTTP round-trip completes (after doOnce, before
	// Failed hooks and retry decisions).
	RateLimitDelay time.Duration

	// MaxAllowedDelay is an upper bound for retry sleeps.
	//
	// If a computed delay exceeds this value, Do() returns the error without
	// sleeping/retrying.
	//
	// If zero, DefaultMaxAllowedDelay is used.
	MaxAllowedDelay time.Duration

	// ShouldStart is called right before each attempt. Returning an error
	// aborts the call and Do returns an *Error wrapping it.
	ShouldStart func(r *Request) error

	// Started is called at the beginning of each attempt, after ShouldStart.
	// Both hooks can inspect the previous attempt's Error and HTTPResponse.
	// Header and HTTPRequest context changes apply to the upcoming send.
	// When replacing HTTPRequest.Body, also update GetBody for retries.
	Started func(r *Request)

	// ValidateOutput runs after a successful (2xx) response is parsed. If it
	// returns an error, the request fails with IsRetriable=false.
	ValidateOutput func() error

	// ParseResponse overrides response parsing for 2xx responses. It can
	// populate OutputPtr (or ignore it). It runs even for empty bodies and 204.
	ParseResponse func(r *Request) error

	// ParseErrorResponse can inspect/transform Error for non-2xx responses. It
	// may set r.Error fields, or even set r.Error=nil to suppress the error.
	ParseErrorResponse func(r *Request)

	// Failed is called after an attempt fails (r.Error != nil), before retry
	// logic.
	Failed func(r *Request)

	// Finished runs once if any attempt passed ShouldStart. If ShouldStart
	// rejects a retry, Attempts counts only the attempts that started.
	Finished func(r *Request)

	// UserObject and UserData are reserved for callers/frameworks to attach
	// arbitrary data for logging/metrics/correlation, etc.
	UserObject any
	UserData   map[string]any

	// Attempts is the number of attempts performed by the most recent Do().
	Attempts int

	// HTTPResponse is set after the HTTP round-trip succeeds.
	HTTPResponse *http.Response

	// RawResponseBody is the raw body read from HTTPResponse.Body (bounded by
	// MaxResponseLength).
	RawResponseBody []byte

	// Error is the last error produced by Do(), if any.
	Error *Error

	// Duration measures the time spent inside a single attempt.
	Duration time.Duration

	initDone     bool
	consumedBody io.ReadCloser
}

// BasicAuth holds credentials for HTTP Basic authentication.
type BasicAuth struct {
	// Username is the HTTP Basic username.
	Username string

	// Password is the HTTP Basic password.
	Password string
}

// Clone copies the request, including independent header and query slices,
// PathParams, UserData map and HTTPRequest. It shares Input, OutputPtr,
// body bytes and values inside UserData. Give parallel calls separate output
// pointers. Clone before initialization to change URL or body settings.
func (r *Request) Clone() *Request {
	result := new(Request)
	*result = *r
	result.QueryParams = maps.Clone(r.QueryParams)
	for key, v := range r.QueryParams {
		result.QueryParams[key] = slices.Clone(v)
	}
	result.Headers = r.Headers.Clone()
	result.PathParams = maps.Clone(r.PathParams)
	result.UserData = maps.Clone(r.UserData)
	if r.HTTPRequest != nil {
		result.HTTPRequest = r.HTTPRequest.Clone(r.HTTPRequest.Context())
		if r.initDone {
			result.Headers = result.HTTPRequest.Header
		}
		if hasBody(result.HTTPRequest) && !result.refreshBody() {
			// Hooks must never see the original one-shot reader.
			result.HTTPRequest.Body = unreplayableBody{}
			result.consumedBody = result.HTTPRequest.Body
		}
	}
	return result
}

// IsIdempotent reports whether the HTTP method is considered idempotent by this
// package (GET or HEAD). An empty HTTPRequest.Method means GET.
// This check does not initialize the request.
//
// This could be used by outer layers to disallow mutations in read-only mode.
func (r *Request) IsIdempotent() bool {
	method := r.Method
	if r.HTTPRequest != nil {
		method = r.HTTPRequest.Method
		if method == "" {
			return true
		}
	}
	return method == http.MethodGet || method == http.MethodHead
}

// StatusCode returns the HTTP status code from the last response, or 0 if the
// request hasn't received a response yet (e.g. network error before headers).
func (r *Request) StatusCode() int {
	if r.HTTPResponse == nil {
		return 0
	}
	return r.HTTPResponse.StatusCode
}

// SetHeader sets a header in r.Headers, creating the header map if needed.
//
// Prefer this helper when building requests so callers don't need to remember
// to initialize Headers.
func (r *Request) SetHeader(key, value string) {
	if r.Headers == nil {
		r.Headers = make(http.Header)
	}
	r.Headers.Set(key, value)
}

// OnShouldStart composes a new ShouldStart hook on top of the existing one.
//
// Order: The previous hook runs first; if it returns an error, the new hook is
// not run.
func (r *Request) OnShouldStart(f func(r *Request) error) {
	if f == nil {
		return
	}
	if prev := r.ShouldStart; prev != nil {
		r.ShouldStart = func(r *Request) error {
			if err := prev(r); err != nil {
				return err
			}
			return f(r)
		}
	} else {
		r.ShouldStart = f
	}
}

// OnStarted composes a new Started hook on top of the existing one.
//
// Order: The previous hook runs first, then the new hook.
func (r *Request) OnStarted(f func(r *Request)) {
	if f == nil {
		return
	}
	if prev := r.Started; prev != nil {
		r.Started = func(r *Request) {
			prev(r)
			f(r)
		}
	} else {
		r.Started = f
	}
}

// OnFailed composes a new Failed hook on top of the existing one.
//
// Order: The new hook runs first, then the previous hook.
//
// This order is useful when the "inner" call site wants to run logic before a
// broader framework handler runs (for example, to modify Error.IsRetriable or
// to wrap the error cause).
func (r *Request) OnFailed(f func(r *Request)) {
	if f == nil {
		return
	}
	if prev := r.Failed; prev != nil {
		r.Failed = func(r *Request) {
			f(r)
			prev(r)
		}
	} else {
		r.Failed = f
	}
}

// OnFinished composes a new Finished hook on top of the existing one.
//
// Order: The new hook runs first, then the previous hook.
func (r *Request) OnFinished(f func(r *Request)) {
	if f == nil {
		return
	}
	if prev := r.Finished; prev != nil {
		r.Finished = func(r *Request) {
			f(r)
			prev(r)
		}
	} else {
		r.Finished = f
	}
}

// OnValidate composes a new ValidateOutput hook on top of the existing one.
//
// Order: The previous hook runs first; if it returns an error, the new hook is
// not run.
func (r *Request) OnValidate(f func() error) {
	if f == nil {
		return
	}
	if prev := r.ValidateOutput; prev != nil {
		r.ValidateOutput = func() error {
			if err := prev(); err != nil {
				return err
			}
			return f()
		}
	} else {
		r.ValidateOutput = f
	}
}

// Init prepares the request for execution.
//
// Init freezes URL and body settings. Subsequent calls do nothing.
// Init panics on preparation errors. Do returns runtime errors as *Error,
// and Curl returns a shell comment. All three panic on missing method or
// URL configuration, or when building a GET or HEAD with a body.
func (r *Request) Init() {
	if err := r.init(); err != nil {
		panic(err)
	}
}

func (r *Request) init() error {
	if r.initDone {
		return nil
	}
	// Build on a copy so a failed initialization can be corrected and retried.
	next := *r
	if err := next.prepare(); err != nil {
		return sanitizeURLError(err)
	}
	next.initDone = true
	*r = next
	return nil
}

func (r *Request) prepare() error {
	if r.HTTPRequest == nil {
		if r.Method == "" {
			panic("Method must be specified (or HTTPRequest)")
		}
		if r.Context == nil {
			r.Context = context.Background()
		}
		u, err := r.buildURL()
		if err != nil {
			return err
		}
		var body io.Reader
		if r.Input != nil || r.RawRequestBody != nil {
			if r.IsIdempotent() {
				panic("GET/HEAD incompatible with body (Input / RawRequestBody)")
			}
			if r.RawRequestBody == nil {
				contentType := "application/json"
				if v, ok := r.Input.(url.Values); ok {
					r.RawRequestBody = []byte(v.Encode())
					contentType = "application/x-www-form-urlencoded; charset=utf-8"
				} else {
					r.RawRequestBody, err = json.Marshal(r.Input)
					if err != nil {
						return err
					}
				}
				if r.RequestBodyContentType == "" {
					r.RequestBodyContentType = contentType
				}
			}
			body = bytes.NewReader(r.RawRequestBody)
		}
		r.HTTPRequest, err = http.NewRequestWithContext(r.Context, r.Method, u.String(), body)
		if err != nil {
			return err
		}
		if body != nil && r.RequestBodyContentType != "" {
			r.HTTPRequest.Header.Set("Content-Type", r.RequestBodyContentType)
		}
	} else {
		if r.Context == nil {
			r.Context = r.HTTPRequest.Context()
		} else {
			r.HTTPRequest = r.HTTPRequest.WithContext(r.Context)
		}
		if r.Method == "" {
			r.Method = r.HTTPRequest.Method
		}
		if r.Path == "" && r.HTTPRequest.URL != nil {
			r.Path = r.HTTPRequest.URL.Path
		}
		headers := make(http.Header, len(r.HTTPRequest.Header))
		copyHeaders(headers, r.HTTPRequest.Header)
		r.HTTPRequest.Header = headers
	}
	if r.BasicAuth != (BasicAuth{}) {
		r.HTTPRequest.SetBasicAuth(r.BasicAuth.Username, r.BasicAuth.Password)
	}
	copyHeaders(r.HTTPRequest.Header, r.Headers)
	r.Headers = r.HTTPRequest.Header
	return nil
}

func copyHeaders(dst, src http.Header) {
	for k, v := range src {
		key := http.CanonicalHeaderKey(k)
		if _, ok := src[key]; ok && k != key {
			continue
		}
		dst[key] = slices.Clone(v)
	}
}

// Do executes the HTTP request with optional retries.
//
// Retries happen only when Error.IsRetriable is true and Attempts < MaxAttempts.
//
// By default, httpcall marks these as retriable:
//
//   - network errors, including interrupted response reads
//   - HTTP 5xx responses
//   - HTTP 429 (Too Many Requests)
//   - GET/HEAD default JSON parsing failures that look like non-JSON responses
//
// A retry can repeat side effects, including POSTs. Only enable retries when
// duplicates are safe. Cancellation stops retries. A caller-supplied body
// without GetBody stops retries and leaves the original failure intact.
//
// Delay selection:
//
//  1. Error.RetryDelay (if already set)
//  2. RateLimitDelay (computed from response headers; see ComputeRateLimitDelay)
//  3. Request.RetryDelay
//  4. DefaultRetryDelay
//
// Before sleeping, Do enforces MaxAllowedDelay (default: DefaultMaxAllowedDelay).
// If the selected delay exceeds this value, Do returns the error without
// sleeping/retrying.
//
// The returned error, if any, is always *Error.
func (r *Request) Do() error {
	r.Attempts = 0
	r.clearResponse()
	r.LastRetryDelay = 0
	r.Duration = 0
	if err := r.init(); err != nil {
		r.Error = &Error{CallID: r.CallID, Cause: err}
		return r.Error
	}

	for {
		// Hooks may inspect or replace the reader. Leave replay failures for
		// doOnce so a hook can still supply a replacement.
		if hasBody(r.HTTPRequest) && r.bodyWasConsumed() {
			r.refreshBody()
		}
		r.Attempts++
		if r.ShouldStart != nil {
			if err := r.ShouldStart(r); err != nil {
				r.Attempts--
				r.Error = &Error{CallID: r.CallID, Cause: err}
				break
			}
		}
		if r.Started != nil {
			r.Started(r)
		}

		start := time.Now()
		r.Error = r.doOnce()
		r.Duration = time.Since(start)

		computeRateLimitDelay := r.ComputeRateLimitDelay
		if computeRateLimitDelay == nil {
			computeRateLimitDelay = ComputeDefaultRateLimitDelay
		}
		r.RateLimitDelay = computeRateLimitDelay(r)

		if r.Error != nil && r.Error.RetryDelay == 0 {
			if r.RateLimitDelay > 0 {
				r.Error.RetryDelay = r.RateLimitDelay
			} else if r.RetryDelay != 0 {
				r.Error.RetryDelay = r.RetryDelay
			} else {
				r.Error.RetryDelay = DefaultRetryDelay
			}
		}

		if r.Error != nil && r.Failed != nil {
			r.Failed(r)
		}
		if r.Error == nil || !r.Error.IsRetriable || r.Attempts >= r.MaxAttempts || r.retryCanceled() {
			break
		}
		if hasBody(r.HTTPRequest) && r.bodyWasConsumed() && r.HTTPRequest.GetBody == nil {
			break
		}

		maxAllowedDelay := r.MaxAllowedDelay
		if maxAllowedDelay == 0 {
			maxAllowedDelay = DefaultMaxAllowedDelay
		}
		if maxAllowedDelay > 0 && r.Error.RetryDelay > maxAllowedDelay {
			break
		}

		r.LastRetryDelay = r.Error.RetryDelay
		sleep(r.Context, r.Error.RetryDelay)
		if r.retryCanceled() {
			break
		}
	}

	if r.Attempts > 0 && r.Finished != nil {
		r.Finished(r)
	}

	if r.Error == nil {
		// avoid returning non-nil error interface with nil *Error inside
		return nil
	}
	return r.Error
}

func (r *Request) retryCanceled() bool {
	err := r.Context.Err()
	if err == nil {
		return false
	}
	r.Error.IsRetriable = false
	if r.Error.Cause == nil {
		r.Error.Cause = err
	} else if !errors.Is(r.Error.Cause, err) {
		r.Error.Cause = fmt.Errorf("%w (%w)", r.Error.Cause, err)
	}
	return true
}

type unreplayableBody struct{}

func (unreplayableBody) Read([]byte) (int, error) {
	return 0, errors.New("cannot replay request body without GetBody")
}
func (unreplayableBody) Close() error { return nil }

func (r *Request) refreshBody() bool {
	if r.HTTPRequest.GetBody == nil {
		return false
	}
	body, err := r.HTTPRequest.GetBody()
	if err != nil {
		return false
	}
	r.HTTPRequest.Body = body
	r.consumedBody = nil
	return true
}

func (r *Request) bodyWasConsumed() bool {
	// A custom reader can contain a slice. Conservatively require replay
	// when its identity cannot be compared.
	return r.consumedBody != nil && (!reflect.ValueOf(r.HTTPRequest.Body).Comparable() || r.HTTPRequest.Body == r.consumedBody)
}

func hasBody(req *http.Request) bool {
	return req.Body != nil && req.Body != http.NoBody
}

func (r *Request) clearResponse() {
	r.Error = nil
	r.HTTPResponse = nil
	r.RawResponseBody = nil
	r.RateLimitDelay = 0
}

func (r *Request) doOnce() *Error {
	client := r.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}

	maxLen := r.MaxResponseLength
	if maxLen == 0 {
		maxLen = DefaultMaxResponseLength
	}

	req := r.HTTPRequest.Clone(r.HTTPRequest.Context())
	r.clearResponse()
	if hasBody(req) {
		if r.bodyWasConsumed() {
			if req.GetBody == nil {
				return &Error{CallID: r.CallID, Message: "cannot replay request body without GetBody"}
			}
			body, err := req.GetBody()
			if err != nil {
				return &Error{CallID: r.CallID, Cause: sanitizeURLError(err)}
			}
			req.Body = body
		}
		r.consumedBody = r.HTTPRequest.Body
	}
	resp, err := client.Do(req)
	if err != nil {
		return &Error{
			CallID:      r.CallID,
			IsNetwork:   true,
			IsRetriable: true,
			Cause:       sanitizeURLError(err),
		}
	}
	defer resp.Body.Close()
	r.HTTPResponse = resp

	if maxLen > 0 {
		r.RawResponseBody, err = io.ReadAll(&limitedReader{resp.Body, maxLen})
	} else {
		r.RawResponseBody, err = io.ReadAll(resp.Body)
	}
	if err != nil {
		isNetwork := !errors.Is(err, ErrResponseTooLong)
		return &Error{
			CallID:      r.CallID,
			IsNetwork:   isNetwork,
			IsRetriable: isNetwork,
			StatusCode:  resp.StatusCode, RawResponseBody: r.RawResponseBody,
			Cause: sanitizeURLError(err),
		}
	}

	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		var err error
		var isNetwork bool
		if r.ParseResponse != nil {
			err = r.ParseResponse(r)
		} else if r.OutputPtr == nil {
			// ignore body
		} else if bytePtr, ok := r.OutputPtr.(*[]byte); ok {
			*bytePtr = r.RawResponseBody
		} else {
			err = json.Unmarshal(r.RawResponseBody, r.OutputPtr)
			if err != nil {
				body := bytes.TrimLeft(r.RawResponseBody, " \t\r\n")
				isNetwork = len(body) == 0 || (body[0] != '{' && body[0] != '[')
			}
		}
		if err != nil {
			return &Error{
				CallID:            r.CallID,
				IsNetwork:         isNetwork,
				IsRetriable:       isNetwork && r.IsIdempotent(),
				StatusCode:        resp.StatusCode,
				Message:           "error parsing response",
				RawResponseBody:   r.RawResponseBody,
				PrintResponseBody: true,
				Cause:             err,
			}
		}
		if r.ValidateOutput != nil {
			err := r.ValidateOutput()
			if err != nil {
				return &Error{
					CallID:            r.CallID,
					IsNetwork:         false,
					IsRetriable:       false,
					StatusCode:        resp.StatusCode,
					RawResponseBody:   r.RawResponseBody,
					PrintResponseBody: true,
					Cause:             err,
				}
			}
		}
		return nil
	} else {
		r.Error = &Error{
			CallID:            r.CallID,
			StatusCode:        resp.StatusCode,
			IsRetriable:       (resp.StatusCode >= 500 && resp.StatusCode <= 599) || resp.StatusCode == http.StatusTooManyRequests,
			RawResponseBody:   r.RawResponseBody,
			PrintResponseBody: true,
		}
		if r.ParseErrorResponse != nil {
			r.ParseErrorResponse(r)
			if r.Error == nil {
				return nil // avoid returning non-nil error interface with nil *Error inside
			}
		}
		return r.Error
	}
}

func (r *Request) buildURL() (*url.URL, error) {
	override := r.FullURLOverride
	if override != "" && !strings.HasPrefix(override, "/") {
		if strings.Contains(override, "://") {
			u, err := url.Parse(override)
			if err != nil {
				return nil, err
			}
			if u.Scheme != "" && u.Host != "" {
				return u, nil
			}
		}
		return nil, errors.New("FullURLOverride requires an absolute URL or a path starting with /")
	}
	if r.BaseURL == "" && r.Path == "" {
		panic("BaseURL and/or Path must be specified (or HTTPRequest)")
	}
	standalone := (!strings.HasPrefix(r.Path, "/") && strings.Contains(r.Path, "://")) || r.BaseURL == ""
	base := r.BaseURL
	if standalone {
		base = r.Path
		if override == "" && len(r.PathParams) > 0 {
			base = expandStandaloneURL(base, r.PathParams)
		}
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	if len(r.QueryParams) > 0 {
		u.RawQuery = r.QueryParams.Encode()
	}
	if override != "" {
		v, err := url.ParseRequestURI(override)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(override, "//") || v.Scheme != "" || v.Host != "" {
			return nil, errors.New("FullURLOverride path must start with a single slash")
		}
		u.Path, u.RawPath = v.Path, v.RawPath
		if strings.Contains(override, "?") {
			u.RawQuery, u.ForceQuery = v.RawQuery, v.ForceQuery
		}
	} else if !standalone && len(r.PathParams) > 0 {
		raw := joinURLPath(u.EscapedPath(), expandPath(r.Path, r.PathParams))
		u.RawPath = raw
		u.Path, err = url.PathUnescape(raw)
		if err != nil {
			return nil, err
		}
	} else if !standalone {
		u.Path = joinURLPath(u.Path, r.Path)
	}
	return u, nil
}

func expandStandaloneURL(raw string, params map[string]string) string {
	before, query, hasQuery := strings.Cut(raw, "?")
	before = strings.NewReplacer(paramReplacements(params, url.PathEscape)...).Replace(before)
	// Raw spaces or Unicode make net/url discard RawPath, losing escaped
	// slashes. Escape just those bytes and leave existing escapes untouched.
	start := 0
	if i := strings.Index(before, "://"); i >= 0 && !strings.HasPrefix(before, "/") {
		start = i + 3
		host, _, _ := strings.Cut(before[start:], "/")
		start += len(host)
	}
	var buf strings.Builder
	buf.WriteString(before[:start])
	for i := start; i < len(before); i++ {
		if before[i] == ' ' || before[i] >= 0x80 {
			buf.WriteString(url.PathEscape(before[i : i+1]))
		} else {
			buf.WriteByte(before[i])
		}
	}
	if hasQuery {
		buf.WriteByte('?')
		buf.WriteString(strings.NewReplacer(paramReplacements(params, url.QueryEscape)...).Replace(query))
	}
	return buf.String()
}

func paramReplacements(params map[string]string, escape func(string) string) []string {
	keys := make([]string, 0, len(params))
	for k := range params {
		if k != "" {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	pairs := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		pairs = append(pairs, k, escape(params[k]))
	}
	return pairs
}

// Escape literals and substitute parameters in one pass. Neither escaped
// bytes nor parameter values should be interpreted as more placeholders.
func expandPath(path string, params map[string]string) string {
	pairs := paramReplacements(params, url.PathEscape)
	var seen [256]bool
	for i := 0; i < len(path); i++ {
		b := path[i]
		if seen[b] {
			continue
		}
		seen[b] = true
		literal := path[i : i+1]
		if escaped := (&url.URL{Path: "/" + literal}).EscapedPath()[1:]; escaped != literal {
			pairs = append(pairs, literal, escaped)
		}
	}
	return strings.NewReplacer(pairs...).Replace(path)
}

func joinURLPath(base, url string) string {
	if base == "" {
		return url
	}
	if url == "" {
		return base
	}
	return strings.TrimSuffix(base, "/") + "/" + strings.TrimPrefix(url, "/")
}

func sleep(ctx context.Context, dur time.Duration) {
	ctxDone := ctx.Done()
	if ctxDone == nil {
		time.Sleep(dur)
	} else {
		timer := time.NewTimer(dur)
		select {
		case <-timer.C:
			break
		case <-ctx.Done():
			timer.Stop()
		}
	}
}

// Like io.LimitedReader, but returns ErrResponseTooLong instead of EOF.
type limitedReader struct {
	R io.Reader // underlying reader
	N int64     // max bytes remaining
}

func (l *limitedReader) Read(p []byte) (n int, err error) {
	if l.N <= 0 {
		var one [1]byte
		n, err := l.R.Read(one[:])
		if n > 0 {
			return 0, ErrResponseTooLong
		}
		return 0, err
	}
	if int64(len(p)) > l.N {
		p = p[0:l.N]
	}
	n, err = l.R.Read(p)
	l.N -= int64(n)
	return
}

// Keep the original cause available to errors.Is without printing details
// echoed by net/url or net/http from malformed URLs.
type redactedCause struct {
	message string
	cause   error
}

func (e redactedCause) Error() string { return e.message }
func (e redactedCause) Unwrap() error { return e.cause }

// Traverse the sanitized URL first for errors.As, then the original
// wrapper so errors.Is still finds sibling causes.
type redactedWrapper struct{ clean, orig error }

func (w redactedWrapper) Error() string   { return w.clean.Error() }
func (w redactedWrapper) Unwrap() []error { return []error{w.clean, w.orig} }

func sanitizeURLError(err error) error {
	ue, ok := err.(*url.Error)
	if !ok {
		if errors.As(err, &ue) {
			return redactedWrapper{clean: sanitizeURLError(ue), orig: err}
		}
		return err
	}
	clean := *ue
	raw := ue.URL
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
	start := 0
	if i := strings.Index(raw, "//"); i == 0 || (i > 0 && raw[i-1] == ':') {
		start = i + 2
	}
	authority, _, _ := strings.Cut(raw[start:], "/")
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		raw = raw[:start] + raw[start+at+1:]
	} else if strings.Contains(ue.URL, "@") {
		// Malformed passwords can contain unescaped /, ? or #.
		if _, parseErr := url.Parse(ue.URL); parseErr != nil || strings.Contains(authority, ":") {
			raw = raw[:start] + "[redacted]"
		}
	}
	clean.URL = raw
	if ue.Err == nil {
		clean.Err = errors.New("URL error")
		return &clean
	}
	switch {
	case strings.Contains(ue.Err.Error(), "failed to parse Location header"):
		clean.Err = redactedCause{"failed to parse Location header", ue.Err}
	case strings.Contains(ue.Err.Error(), "invalid port"):
		clean.URL = raw[:start] + "[redacted]"
		clean.Err = redactedCause{"invalid port", ue.Err}
	default:
		clean.Err = sanitizeURLError(ue.Err)
	}
	return &clean
}
