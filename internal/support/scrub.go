// Package support builds the diagnostic bundle an operator can send to the vendor.
package support

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const (
	redacted = "<redacted>"

	// minKnownLen is the shortest known value that is matched literally; shorter values would
	// redact ordinary text.
	minKnownLen = 8
)

var (
	pemPrivateKeyRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY[A-Z ]*-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY[A-Z ]*-----|\z)`)
	pemEndRe        = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY[A-Z ]*-----`)
	pemBeginRe      = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY[A-Z ]*-----`)
	authorizationRe = regexp.MustCompile(`(?i)authorization["'\\]*\s*[:=]\s*[\["'\\]*(?:bearer|basic|token|apikey|api-key|digest|negotiate|ntlm|bot)\s+([^\s"'\\,;\]]+)`)
	bearerRe        = regexp.MustCompile(`(?i)\bbearer[ \t]+([A-Za-z0-9._~+/=-]{8,})`)
	cookieRe        = regexp.MustCompile(`(?i)\b(?:set-)?cookie["'\\]*\s*[:=]\s*[\["'\\]*([^\r\n"'\\\]]+)`)
	base64PEMRe     = regexp.MustCompile(`LS0tLS1CRUdJTi[A-Za-z0-9+/_=-]*`)
	jwtRe           = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)
	urlUserinfoRe   = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s/@:]*:([^\s/]*)@`)
	keyValueRe      = regexp.MustCompile(`([A-Za-z0-9_.-]+)\\?["']?[ \t]*[:=][ \t]*(\\?["'])?`)
	// digestRe matches every parameter of a Digest authorization, quoted values with escaped quotes included.
	digestRe = regexp.MustCompile(`(?i)\bdigest[ \t]+(` + digestParam + `(?:[ \t]*,[ \t]*` + digestParam + `)*)`)
	// blockScalarRe matches the indicator of a YAML block scalar, which starts its value on the next lines.
	blockScalarRe = regexp.MustCompile(`^[|>][0-9+-]*[ \t]*(?:#.*)?$`)
)

const digestParam = `[A-Za-z0-9_-]+[ \t]*=[ \t]*(?:\\*"[^"\\]*\\*"|[^\s,"\\\]]+)`

var urlSafeToStd = strings.NewReplacer("-", "+", "_", "/")

// secretWords are the last word of a key name that marks its value as secret.
var secretWords = map[string]bool{
	"password": true, "passwd": true, "passphrase": true, "secret": true, "token": true,
	"pin": true, "apikey": true, "credential": true, "credentials": true,
}

// keyQualifiers turn a trailing "key" word into a secret key name, as in api_key.
var keyQualifiers = map[string]bool{
	"api": true, "private": true, "secret": true, "access": true, "signing": true, "encryption": true,
}

// Scrubber removes secrets from diagnostic text. It is safe for concurrent use.
type Scrubber struct {
	known [][]byte
}

// NewScrubber returns a Scrubber that also removes the given known secret values, in plain, base64
// (standard and URL-safe), hex and URL-encoded form. Values too short to match reliably (minKnownLen) are ignored.
func NewScrubber(known [][]byte) *Scrubber {
	forms := map[string]struct{}{}
	for _, v := range known {
		if len(v) < minKnownLen {
			continue
		}
		for _, f := range encodedForms(v) {
			forms[f] = struct{}{}
		}
	}
	s := &Scrubber{}
	for f := range forms {
		s.known = append(s.known, []byte(f))
	}
	sort.Slice(s.known, func(i, j int) bool {
		if len(s.known[i]) != len(s.known[j]) {
			return len(s.known[i]) > len(s.known[j])
		}
		return bytes.Compare(s.known[i], s.known[j]) < 0
	})
	return s
}

func encodedForms(v []byte) []string {
	hexed := hex.EncodeToString(v)
	return []string{
		string(v),
		base64.StdEncoding.EncodeToString(v),
		base64.RawStdEncoding.EncodeToString(v),
		base64.URLEncoding.EncodeToString(v),
		base64.RawURLEncoding.EncodeToString(v),
		hexed,
		strings.ToUpper(hexed),
		url.QueryEscape(string(v)),
		url.PathEscape(string(v)),
		jsonEscaped(v, true),
		jsonEscaped(v, false),
	}
}

// jsonEscaped returns v as the content of a JSON string, with or without the escapes of <, > and &.
func jsonEscaped(v []byte, escapeHTML bool) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(escapeHTML)
	_ = enc.Encode(string(v)) // a string always encodes
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(buf.String(), "\n"), `"`), `"`)
}

// Scrub returns a copy of p with every secret replaced by "<redacted>" and the number of
// replacements made. A PEM private key without an END line is redacted to the end of p, and one without a
// BEGIN line from the start of p.
func (s *Scrubber) Scrub(p []byte) (out []byte, n int) {
	out = p
	for _, k := range s.known {
		if c := bytes.Count(out, k); c > 0 {
			out = bytes.ReplaceAll(out, k, []byte(redacted))
			n += c
		}
	}
	passes := []func([]byte) []span{
		func(b []byte) []span { return wholeMatches(pemPrivateKeyRe, b) },
		func(b []byte) []span { return groupMatches(digestRe, b) },
		func(b []byte) []span { return groupMatches(authorizationRe, b) },
		func(b []byte) []span { return groupMatches(bearerRe, b) },
		func(b []byte) []span { return groupMatches(cookieRe, b) },
		base64PEMSpans,
		func(b []byte) []span { return wholeMatches(jwtRe, b) },
		func(b []byte) []span { return groupMatches(urlUserinfoRe, b) },
		keyValueSpans,
	}
	for i, pass := range passes {
		var c int
		out, c = replaceSpans(out, pass(out))
		n += c
		if i == 0 {
			var h bool
			if out, h = redactHeadlessPEM(out); h {
				n++
			}
		}
	}
	if n == 0 {
		return append([]byte(nil), p...), 0
	}
	return out, n
}

// redactHeadlessPEM redacts the tail of a PEM private key whose BEGIN line was cut off: everything
// from the start of b up to the first END line that no BEGIN line precedes.
func redactHeadlessPEM(b []byte) ([]byte, bool) {
	m := pemEndRe.FindIndex(b)
	if m == nil || pemBeginRe.Match(b[:m[0]]) {
		return b, false
	}
	return append([]byte(redacted), b[m[1]:]...), true
}

// span is a half-open byte range of the input to redact.
type span struct{ start, end int }

func wholeMatches(re *regexp.Regexp, b []byte) []span {
	var spans []span
	for _, m := range re.FindAllIndex(b, -1) {
		spans = append(spans, span{m[0], m[1]})
	}
	return spans
}

// groupMatches returns the first capture group of each match.
func groupMatches(re *regexp.Regexp, b []byte) []span {
	var spans []span
	for _, m := range re.FindAllSubmatchIndex(b, -1) {
		spans = append(spans, span{m[2], m[3]})
	}
	return spans
}

// base64PEMSpans finds base64-encoded PEM private keys, as kubeconfig and talosconfig embed them.
func base64PEMSpans(b []byte) []span {
	var spans []span
	for _, m := range base64PEMRe.FindAllIndex(b, -1) {
		head := b[m[0]:min(m[1], m[0]+64)]
		head = head[:len(head)/4*4]
		dec, _ := base64.StdEncoding.DecodeString(urlSafeToStd.Replace(string(head)))
		if bytes.Contains(dec, []byte("PRIVATE KEY")) {
			spans = append(spans, span{m[0], m[1]})
		}
	}
	return spans
}

// keyValueSpans finds the values of secret-named keys in key=value, key: value and JSON forms,
// including JSON that is itself escaped inside a string.
func keyValueSpans(b []byte) []span {
	var spans []span
	lastEnd := 0
	for _, m := range keyValueRe.FindAllSubmatchIndex(b, -1) {
		start, quote, escaped := m[1], byte(0), false
		if m[4] >= 0 {
			start = m[5]
			quote = b[start-1]
			escaped = m[5]-m[4] == 2
		}
		// A value that starts inside one already redacted, such as a block scalar's body, is skipped as replaceSpans
		// would skip it; measuring it would make nested block scalars quadratic.
		if start < lastEnd || !IsSecretKey(string(b[m[2]:m[3]])) {
			continue
		}
		end := valueEnd(b, start, quote, escaped)
		if quote == 0 && plainScalar(b, m[2], m[3], m[1]) {
			end = lineEnd(b, start)
			if blockScalarRe.Match(b[start:end]) {
				end = blockScalarEnd(b, m[2], end)
			}
		}
		spans = append(spans, span{start, end})
		lastEnd = end
	}
	return spans
}

// plainScalar reports whether an unquoted value is a YAML plain scalar or a line-leading
// assignment, which may contain spaces and so runs to the end of the line. The key spans
// keyStart to keyEnd and the separator is found before valueStart.
func plainScalar(b []byte, keyStart, keyEnd, valueStart int) bool {
	switch b[keyEnd+bytes.IndexAny(b[keyEnd:valueStart], ":=")] {
	case ':':
		return true
	default:
		return keyStart == 0 || b[keyStart-1] == '\n'
	}
}

// blockScalarEnd returns where the body of a YAML block scalar ends: at the end of its last line indented more than
// the key that starts at keyStart, the indicator's line ending at eol.
func blockScalarEnd(b []byte, keyStart, eol int) int {
	keyColumn := keyStart - (bytes.LastIndexByte(b[:keyStart], '\n') + 1)
	end := eol
	for pos := eol; pos < len(b); {
		start := pos + 1
		if b[pos] == '\r' && start < len(b) && b[start] == '\n' {
			start++
		}
		next := lineEnd(b, start)
		line := b[start:next]
		if len(bytes.TrimSpace(line)) > 0 {
			if len(line)-len(bytes.TrimLeft(line, " ")) <= keyColumn {
				break
			}
			end = next
		}
		pos = next
	}
	return end
}

func lineEnd(b []byte, from int) int {
	for i := from; i < len(b); i++ {
		if b[i] == '\n' || b[i] == '\r' {
			return i
		}
	}
	return len(b)
}

// valueEnd returns where the value starting at start ends. An unquoted value ends at white space,
// '&' or a quote; a quoted one at its closing quote, or the end of the line when it has none.
func valueEnd(b []byte, start int, quote byte, escaped bool) int {
	i := start
	for i < len(b) {
		c := b[i]
		switch {
		case quote == 0 && (c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '&' || c == '"' || c == '\''):
			return i
		case quote != 0 && c == '\n':
			return i
		case quote != 0 && c == quote:
			if escaped {
				for i > start && b[i-1] == '\\' {
					i--
				}
			}
			return i
		case quote != 0 && !escaped && c == '\\' && i+1 < len(b) && b[i+1] != '\n':
			i++
		}
		i++
	}
	return len(b)
}

// replaceSpans replaces the spans in b with the marker. Empty spans, spans that overlap an earlier
// one and values that are already the marker are skipped.
func replaceSpans(b []byte, spans []span) ([]byte, int) {
	var out []byte
	last, n := 0, 0
	for _, sp := range spans {
		if sp.start < last || sp.end <= sp.start || bytes.Equal(b[sp.start:sp.end], []byte(redacted)) {
			continue
		}
		out = append(out, b[last:sp.start]...)
		out = append(out, redacted...)
		last = sp.end
		n++
	}
	if n == 0 {
		return b, 0
	}
	return append(out, b[last:]...), n
}

// IsSecretKey reports whether a key name, such as a field, header or environment variable, names a
// secret. Names are split into words at punctuation and case changes, and only the last word counts,
// so X_PASSWORD and apiKey match while secretName, tokenType and pinned do not.
func IsSecretKey(name string) bool {
	words := keyWords(name)
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	if secretWords[last] {
		return true
	}
	return last == "key" && len(words) > 1 && keyQualifiers[words[len(words)-2]]
}

// keyWords splits a name into lower-case words at non-alphanumerics, at a lower-to-upper case
// change and before the last capital of an acronym followed by a lower-case letter.
func keyWords(name string) []string {
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	runes := []rune(name)
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if !unicode.IsUpper(prev) || nextLower {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return words
}
