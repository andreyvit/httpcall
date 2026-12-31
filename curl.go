package httpcall

import (
	"fmt"

	"sort"
	"strings"
)

// Curl returns a runnable `curl` command that mirrors this request.
//
// This is primarily meant for logging/debugging production issues.
//
// Includes request method, headers, body and URL. Uses ShellQuote for safe
// shell escaping.Headers are emitted in a stable (sorted) order to make logs
// diffable.
//
// Curl calls Init(), so it reflects the prepared HTTPRequest (including any
// marshaled body).
func (r *Request) Curl() string {
	if err := r.init(); err != nil {
		return fmt.Sprintf("# curl unavailable: %q", err.Error())
	}

	var buf strings.Builder
	buf.WriteString("curl")
	buf.WriteString(" -i")
	switch method := r.HTTPRequest.Method; method {
	case "GET":
	case "HEAD":
		buf.WriteString(" -I")
	default:
		buf.WriteString(" -X")
		quoted := ShellQuote(method)
		if quoted != method {
			buf.WriteByte(' ')
		}
		buf.WriteString(quoted)
	}
	keys := make([]string, 0, len(r.HTTPRequest.Header))
	for k := range r.HTTPRequest.Header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range r.HTTPRequest.Header[k] {
			buf.WriteString(" -H ")
			buf.WriteString(ShellQuote(k + ": " + v))
		}
	}
	if len(r.RawRequestBody) > 0 {
		buf.WriteString(" --data-raw ")
		buf.WriteString(ShellQuote(string(r.RawRequestBody)))
	}
	buf.WriteString(" ")
	buf.WriteString(ShellQuote(r.HTTPRequest.URL.String()))
	return buf.String()
}

// ShellQuote quotes a string for use as a single shell argument.
//
// It uses POSIX single quotes when the argument needs escaping.
func ShellQuote(source string) string {
	const specialChars = "\\'\"`${[|&;<>()*?! \t\n~}\r]"
	if source != "" && source[0] != '#' && !strings.ContainsAny(source, specialChars) {
		return source
	}
	return "'" + strings.ReplaceAll(source, "'", "'\\''") + "'"
}
