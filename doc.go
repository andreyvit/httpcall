// Package httpcall runs typical non-streaming, single-roundtrip HTTP API calls
// using only the Go standard library.
//
// Build a [Request] close to the call site, pass it through shared helpers that
// configure auth, headers, logging, and retries, and call [Request.Do].
//
// # Composable configuration
//
// Instead of overwriting hook fields, compose behavior with
// [Request.OnShouldStart], [Request.OnStarted], [Request.OnFailed],
// [Request.OnFinished], and [Request.OnValidate]. [Request.OnShouldStart],
// [Request.OnStarted], and [Request.OnValidate] run in FIFO order (first added
// runs first). [Request.OnFailed] and [Request.OnFinished] run in LIFO order
// (last added runs first), so with build-then-configure outer hooks run first
// and call-site hooks get the final word.
//
// # Input, output, and errors
//
// By default, httpcall encodes [Request.Input] as JSON (or form data for
// url.Values), reads the response body up to [Request.MaxResponseLength]
// (default [DefaultMaxResponseLength], returning [ErrResponseTooLong] if
// exceeded), and decodes 2xx JSON responses into [Request.OutputPtr].
//
// Any error returned by [Request.Do] is an *[Error], which preserves status
// code, raw body, retry hints, and application-defined [ErrorCategory] tags
// matched via errors.Is. Use [Error.ShortError] when your log line already
// includes CallID and status code.
//
// # Retries and rate limiting
//
// Set [Request.MaxAttempts] above 1 to retry network errors (including
// interrupted response reads), HTTP 5xx, HTTP 429, and GET/HEAD default JSON
// parse failures that look like non-JSON proxy responses. Rate-limit headers
// are parsed by [ComputeDefaultRateLimitDelay] (disable with
// [NoRateLimitDelay]). If the delay exceeds [Request.MaxAllowedDelay] (default
// [DefaultMaxAllowedDelay]; negative disables the limit), [Request.Do] returns
// the error without retrying.
//
// # Important invariants
//
//   - No default timeout: set [Request.Context] with a deadline covering all
//     attempts and retry sleeps, or set HTTPClient.Timeout per attempt.
//   - Non-idempotent retries: MaxAttempts > 1 resends POST, PATCH, and PUT
//     bodies on network errors, 5xx, and 429. Only enable retries when
//     duplicates are safe (for example, with an idempotency key).
//   - Finished hook rule: [Request.Finished] runs once if and only if at least
//     one attempt passed [Request.ShouldStart]. Init errors and first-attempt
//     vetoes leave Attempts at 0 and skip Finished; a retry veto runs Finished
//     with the count of prior attempts.
//   - Body replay: library-built requests replay automatically. A
//     caller-supplied [Request.HTTPRequest] with a body requires GetBody to
//     replay across retries, repeated [Request.Do] calls, and [Request.Clone].
//   - Cloning and concurrency: [Request.Init] freezes the URL and body.
//     [Request.Clone] copies headers, query params, path params, HTTPRequest,
//     and the UserData map, but shares Input, OutputPtr, body bytes, and values
//     inside UserData. Give concurrent calls separate output pointers.
//   - Redaction and secrets: *url.Error values from setup and transport strip
//     userinfo, query strings, and fragments, but paths, response bodies, and
//     custom errors can still contain secrets. [Error.PrintResponseBody]
//     defaults to true on HTTP, parse, and validation errors. [Request.Curl]
//     prints unredacted URLs, headers, and request bodies.
package httpcall
