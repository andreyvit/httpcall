package httpcall

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrorCategory is an application-defined classification that can be attached
// to an [Error].
//
// Categories are intended for business-level routing/handling ("unsupported
// event", "invalid credentials", "rate limited"), rather than transport-level
// classification.
//
// A category is comparable by identity (pointer): you typically define package
// globals and check them with errors.Is or [Error.IsInCategory].
type ErrorCategory struct {
	// Name is an arbitrary identifier for the category.
	//
	// Categories are intended for business-level classification (as opposed to
	// transport-level classification like "network error" or "HTTP 500").
	Name string
}

// Error returns the category name (so categories can be treated as errors).
func (err *ErrorCategory) Error() string {
	return err.Name
}

// Error represents a failed [Request].
//
// [Request.Do] returns *[Error]. The underlying cause is available in Cause and
// via errors.Unwrap, errors.Is, and errors.As.
//
// The intent is to make logging/observability easy: Error stores the request
// identity, status code (if any), the raw response body, and flags used by
// retry logic.
type Error struct {
	// CallID is copied from [Request.CallID].
	CallID string

	// IsNetwork is true for errors that occurred before a valid HTTP response was
	// received (DNS, timeouts, interrupted reads, etc), and for some parsing
	// failures that heuristically look like the expected API response was not
	// received at all.
	IsNetwork bool

	// IsRetriable controls retry behavior in [Request.Do].
	// It is set by httpcall (see [Request.Do]) but can be overridden by hooks.
	IsRetriable bool

	// RetryDelay optionally overrides the delay before the next retry attempt.
	//
	// In [Request.Do], RetryDelay is initialized before calling [Request.Failed]
	// (if it was still zero), so Failed hooks can read and adjust it. The
	// default initialization order is:
	//
	//   1. [Request.RateLimitDelay] (computed from headers)
	//   2. [Request.RetryDelay]
	//   3. [DefaultRetryDelay]
	RetryDelay time.Duration

	// StatusCode is the HTTP status code, or 0 if a response was never received.
	StatusCode int

	// Type is an optional machine-friendly classification (often an API error code).
	Type string

	// Path is an optional locator for where an error occurred (for example, a JSON
	// path inside a response).
	Path string

	// Message is an optional human-friendly summary.
	Message string

	// RawResponseBody contains the response body read by httpcall, if any.
	RawResponseBody []byte

	// PrintResponseBody controls whether [Error.Error] and [Error.ShortError]
	// include RawResponseBody inline. It defaults to true for non-2xx, parse,
	// and validation errors, and false for body read errors. Set it to false
	// in [Request.ParseErrorResponse] or [Request.Failed] when responses may
	// contain secrets or PII.
	PrintResponseBody bool

	// Cause is the underlying error (network failure, JSON parsing error, a
	// validation error, etc). URL errors from request setup and transport
	// omit userinfo, query strings, and fragments from their URL field.
	Cause error

	category1      *ErrorCategory
	category2      *ErrorCategory
	moreCategories []*ErrorCategory // third and more
}

// Error formats the error with request identity (CallID/status) when available.
//
// If PrintResponseBody is true, Error includes the response body inline.
// See [Error.ShortError] for a more compact variant.
func (e *Error) Error() string {
	return e.customError(true)
}

// ShortError formats the error without including request identity (CallID and
// status code).
//
// This is useful in logs where the call identity is already included elsewhere
// (for example, when logging "CallID -> ShortError()").
func (e *Error) ShortError() string {
	return e.customError(false)
}
func (e *Error) customError(withIdentity bool) string {
	var buf strings.Builder
	separator := func(sep string) {
		if buf.Len() > 0 {
			buf.WriteString(sep)
		}
	}
	if withIdentity {
		buf.WriteString(e.CallID)
		if e.StatusCode != 0 {
			separator(": ")
			fmt.Fprintf(&buf, "HTTP %d", e.StatusCode)
		}
	}
	if e.IsNetwork {
		separator(": ")
		buf.WriteString("network")
	}
	if e.Type != "" {
		separator(": ")
		buf.WriteString(e.Type)
	}
	if e.category1 != nil {
		separator(" ")
		buf.WriteString("<")
		buf.WriteString(e.category1.Name)
		buf.WriteString(">")
	}
	if e.category2 != nil {
		separator(" ")
		buf.WriteString("<")
		buf.WriteString(e.category2.Name)
		buf.WriteString(">")
	}
	for _, cat := range e.moreCategories {
		separator(" ")
		buf.WriteString("<")
		buf.WriteString(cat.Name)
		buf.WriteString(">")
	}
	if e.Message != "" {
		separator(": ")
		buf.WriteString(e.Message)
	}
	if e.Path != "" {
		separator(" ")
		buf.WriteString("[at ")
		buf.WriteString(e.Path)
		buf.WriteString("]")
	}
	if e.Cause != nil {
		separator(": ")
		buf.WriteString(e.Cause.Error())
	}
	if e.PrintResponseBody {
		separator("  // ")
		buf.WriteString("response: ")
		if len(e.RawResponseBody) == 0 {
			buf.WriteString("<empty>")
		} else if utf8.Valid(e.RawResponseBody) {
			buf.Write(e.RawResponseBody)
		} else {
			fmt.Fprintf(&buf, "<binary %d bytes>", len(e.RawResponseBody))
		}
	}
	return buf.String()
}

// Unwrap returns the underlying cause, enabling errors.Is / errors.As.
func (e *Error) Unwrap() error {
	return e.Cause
}

// IsUnprocessableEntity reports whether StatusCode is HTTP 422.
func (e *Error) IsUnprocessableEntity() bool {
	return e.StatusCode == http.StatusUnprocessableEntity
}

// AddCategory attaches a category to the error and returns e.
func (e *Error) AddCategory(cat *ErrorCategory) *Error {
	if cat == nil || e.IsInCategory(cat) {
		return e
	}

	if e.category1 == nil {
		e.category1 = cat
	} else if e.category2 == nil {
		e.category2 = cat
	} else {
		e.moreCategories = append(e.moreCategories, cat)
	}
	return e
}

// Is implements custom errors.Is matching: comparing an [Error] against an
// *[ErrorCategory] checks category membership via [Error.IsInCategory].
func (e *Error) Is(target error) bool {
	if cat, ok := target.(*ErrorCategory); ok {
		return e.IsInCategory(cat)
	}
	return false
}

// IsInCategory reports whether this error has the specified category attached.
func (e *Error) IsInCategory(cat *ErrorCategory) bool {
	if cat == nil {
		return false
	}
	if e.category1 == cat || e.category2 == cat {
		return true
	}
	return slices.Contains(e.moreCategories, cat)
}
