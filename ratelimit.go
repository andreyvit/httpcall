package httpcall

import (
	"math"
	"net/http"
	"strconv"
	"time"
)

// DefaultRateLimitExtraBuffer is added to header-derived delays returned by
// [ComputeDefaultRateLimitDelay].
//
// This is a pragmatic clock-skew / timing buffer: even if a server says "retry
// in 30 seconds", it's often safer to wait a bit longer to avoid immediately
// hitting the limit again.
//
// Note: [Request.RateLimitExtraBuffer] uses 0 to mean use the default.
// To effectively disable the buffer, set [Request.RateLimitExtraBuffer] to 1ns.
const DefaultRateLimitExtraBuffer = time.Second

// DefaultRateLimitFallbackDelay is used by [ComputeDefaultRateLimitDelay] when
// a response appears to be rate-limited (HTTP 429 or remaining==0), but none of
// the supported headers provide a concrete retry time.
//
// This is intentionally conservative: without a reset time, retrying too
// aggressively often causes tight 429 loops.
const DefaultRateLimitFallbackDelay = time.Minute

// DefaultMinRateLimitDelay is the default minimum delay returned by
// [ComputeDefaultRateLimitDelay].
//
// This is a safety net against returning zero/negative delays when a server's
// rate-limit reset time is already in the past (clock skew, stale headers, etc).
const DefaultMinRateLimitDelay = time.Second

// DefaultMaxAllowedDelay is the default upper bound for retry sleeps.
//
// If a computed retry delay exceeds [Request.MaxAllowedDelay] (or this default
// when unset), [Request.Do] returns the error without sleeping or retrying.
// This avoids requests getting stuck behind very long retry windows (for
// example, 15-minute rate limits) when the caller would rather handle the
// situation explicitly.
const DefaultMaxAllowedDelay = 65 * time.Second

// NoRateLimitDelay is a [Request.ComputeRateLimitDelay] implementation that
// disables rate-limit based delay computation.
//
// It always returns 0.
func NoRateLimitDelay(_ *Request) time.Duration {
	return 0
}

// ComputeDefaultRateLimitDelay computes a retry delay from common rate-limit
// headers on [Request.HTTPResponse].
//
// A response is treated as rate-limited on HTTP 429 (Too Many Requests) or when
// X-Ratelimit-Remaining (checked first, taking precedence over
// RateLimit-Remaining) equals 0.
//
// Header precedence (malformed values are skipped; all numeric headers accept
// fractional seconds):
//
//  1. Retry-After (seconds or HTTP date), also honored on any HTTP 5xx
//  2. X-Ratelimit-Reset-After (always delta seconds)
//  3. RateLimit-Reset, then X-Ratelimit-Reset (delta seconds, or Unix seconds
//     when >= 1e9 and Unix milliseconds when >= 1e12; these Unix timestamp
//     thresholds apply only to these two headers)
//
// The returned delay is at least [Request.MinRateLimitDelay] (default
// [DefaultMinRateLimitDelay]) and includes [Request.RateLimitExtraBuffer]
// (default [DefaultRateLimitExtraBuffer]). If the response is rate-limited but
// provides no usable timing header, the delay falls back to
// [Request.RateLimitFallbackDelay] (default [DefaultRateLimitFallbackDelay]).
//
// Without a rate-limit signal or a valid Retry-After on 5xx, the result is 0.
func ComputeDefaultRateLimitDelay(r *Request) time.Duration {
	resp := r.HTTPResponse
	if resp == nil {
		return 0
	}

	minDelay := r.MinRateLimitDelay
	if minDelay == 0 {
		minDelay = DefaultMinRateLimitDelay
	}

	extra := r.RateLimitExtraBuffer
	if extra < 0 {
		extra = 0
	}
	if extra == 0 {
		extra = DefaultRateLimitExtraBuffer
	}

	fallback := r.RateLimitFallbackDelay
	if fallback == 0 {
		fallback = DefaultRateLimitFallbackDelay
	}

	return computeDefaultRateLimitDelay(resp, time.Now(), minDelay, extra, fallback)
}

func computeDefaultRateLimitDelay(resp *http.Response, now time.Time, minDelay, extraBuffer, fallback time.Duration) time.Duration {
	isLimited := resp.StatusCode == http.StatusTooManyRequests
	if !isLimited {
		if remainingStr := headerGetAny(resp.Header, "X-Ratelimit-Remaining", "RateLimit-Remaining"); remainingStr != "" {
			remaining, err := strconv.Atoi(remainingStr)
			isLimited = (err == nil && remaining == 0)
		}
	}
	serverError := resp.StatusCode >= 500 && resp.StatusCode <= 599
	if !isLimited && !serverError {
		return 0
	}
	if d, ok := parseRetryAfter(resp, now); ok {
		return bufferedDelay(d, minDelay, extraBuffer)
	}
	if !isLimited {
		return 0
	}
	if d, ok := parseResetDelay(resp, now); ok {
		return bufferedDelay(d, minDelay, extraBuffer)
	}
	return max(minDelay, fallback)
}

func bufferedDelay(d, minDelay, extra time.Duration) time.Duration {
	if extra > 0 && d > math.MaxInt64-extra {
		return math.MaxInt64
	}
	return max(minDelay, d+extra)
}

func parseSeconds(value string) (float64, bool) {
	n, err := strconv.ParseFloat(value, 64)
	return n, err == nil && n >= 0 && !math.IsInf(n, 0)
}

func deltaSeconds(seconds float64) time.Duration {
	ns := seconds * float64(time.Second)
	if ns >= math.MaxInt64 {
		return math.MaxInt64
	}
	return time.Duration(ns)
}

func headerGetAny(h http.Header, keys ...string) string {
	for _, k := range keys {
		if v := h.Get(k); v != "" {
			return v
		}
	}
	return ""
}

func parseRetryAfter(resp *http.Response, now time.Time) (time.Duration, bool) {
	retryAfter := resp.Header.Get("Retry-After")
	if retryAfter == "" {
		return 0, false
	}
	if secs, ok := parseSeconds(retryAfter); ok {
		return deltaSeconds(secs), true
	}
	if when, err := http.ParseTime(retryAfter); err == nil {
		return when.Sub(now), true
	}
	if when, err := time.Parse(time.RFC1123, retryAfter); err == nil {
		return when.Sub(now), true
	}
	return 0, false
}

func parseResetDelay(resp *http.Response, now time.Time) (time.Duration, bool) {
	for _, key := range []string{"X-Ratelimit-Reset-After", "RateLimit-Reset", "X-Ratelimit-Reset"} {
		n, ok := parseSeconds(resp.Header.Get(key))
		if !ok {
			continue
		}
		if key == "X-Ratelimit-Reset-After" || n < 1e9 {
			return deltaSeconds(n), true
		}
		// Large reset values indicate Unix timestamps in seconds or milliseconds.
		if n >= 1e12 {
			if n >= math.MaxInt64 {
				return math.MaxInt64, true
			}
			return time.UnixMilli(int64(n)).Sub(now), true
		}
		seconds, fraction := math.Modf(n)
		return time.Unix(int64(seconds), int64(fraction*1e9)).Sub(now), true
	}
	return 0, false
}
