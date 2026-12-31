package httpcall

import (
	"sort"
	"strconv"
	"strings"
)

// Curl prepares the request and returns a curl command for debugging.
// The command exposes credentials in the URL, sorted headers, and body.
// It uses -I for HEAD, --globoff when the URL contains brackets or braces,
// and --data-raw for non-empty [Request.RawRequestBody] (including encoded
// forms). It does not read a caller-supplied [Request.HTTPRequest] body stream.
// Shell arguments cannot represent NUL bytes. Runtime preparation errors
// produce a shell comment quoted with [ShellQuote].
func (r *Request) Curl() string {
	if err := r.init(); err != nil {
		return "# curl unavailable: " + ShellQuote(strconv.Quote(err.Error()))
	}
	if r.HTTPRequest.URL == nil {
		return "# curl unavailable: " + ShellQuote(strconv.Quote("missing request URL"))
	}

	var buf strings.Builder
	buf.WriteString("curl")
	buf.WriteString(" -i")
	switch method := r.HTTPRequest.Method; method {
	case "", "GET":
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
	rawURL := r.HTTPRequest.URL.String()
	if strings.ContainsAny(rawURL, "[]{}") {
		buf.WriteString(" --globoff")
	}
	buf.WriteString(" ")
	buf.WriteString(ShellQuote(rawURL))
	return buf.String()
}

// ShellQuote quotes a string for use as a single shell argument.
//
// It uses POSIX single quotes when the argument needs escaping.
func ShellQuote(source string) string {
	const specialChars = "\\'\"`${[|&;<>()*?! \t\n~}\r]"
	if source != "" && source[0] != '#' && source[0] != '=' && !strings.ContainsAny(source, specialChars) {
		return source
	}
	return "'" + strings.ReplaceAll(source, "'", "'\\''") + "'"
}
