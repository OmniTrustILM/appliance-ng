// Package support builds the diagnostic bundle an operator can send to the vendor.
package support

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"iter"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

const (
	redacted = "<redacted>"

	// minKnownLen is the shortest known value that is matched; shorter values would redact ordinary text.
	minKnownLen = 4
	// minInWordLen is the shortest form of a known value that is matched inside a word; a shorter form is
	// matched only as a whole word, so that it is not redacted all over ordinary text.
	minInWordLen = 8
)

var (
	pemPrivateKeyRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY[A-Z ]*-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY[A-Z ]*-----|\z)`)
	pemEndRe        = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY[A-Z ]*-----`)
	authorizationRe = regexp.MustCompile(`(?i)authorization["'\\]*\s*[:=]\s*[\["'\\]*(?:bearer|basic|token|apikey|api-key|digest|negotiate|ntlm|bot)\s+([^\s"'\\,;\]]+)`)
	authListRe      = regexp.MustCompile(`(?i)\b(?:proxy-)?authorization(["'\\]*)\s*[:=]\s*([\[{])`)
	bearerRe        = regexp.MustCompile(`(?i)\bbearer[ \t]+([A-Za-z0-9._~+/=-]{8,})`)
	cookieRe        = regexp.MustCompile(`(?i)\b(?:set-)?cookie(["'\\]*)\s*[:=]\s*([\[{]?)((?:\\(?:\\\\)*)?["']?)`)
	base64PEMRe     = regexp.MustCompile(`LS0tLS1CRUdJTi[A-Za-z0-9+/_=-]*`)
	jwtRe           = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)
	urlUserinfoRe   = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s/@:]*:([^\s/]*)@`)
	keyValueRe      = regexp.MustCompile(`((?:[A-Za-z0-9_.-]|\\+(?:u[0-9A-Fa-f]{4}|[/bfnrt]))+)(?:(?:\\(?:\\\\)*)?["']\s*[:=](?:\s*((?:\\(?:\\\\)*)?["'])|[ \t]*)|[ \t]*[:=][ \t]*((?:\\(?:\\\\)*)?["'])?)`)
	// digestRe matches the start of the parameters of a Digest authorization.
	digestRe = regexp.MustCompile(`(?i)\bdigest[ \t]+([A-Za-z0-9_-]+[ \t]*=)`)
)

var urlSafeToStd = strings.NewReplacer("-", "+", "_", "/")

// secretWords are the last word of a key name that marks its value as secret.
var secretWords = map[string]bool{
	"password": true, "passwd": true, "passphrase": true, "secret": true, "token": true, "pass": true, "pwd": true,
	"pin": true, "apikey": true, "credential": true, "credentials": true, "authorization": true,
}

// secretSuffixes name a secret at the end of a name that is not split into words, as in PGPASSWORD.
var secretSuffixes = []string{
	"password", "passwd", "passphrase", "secret", "token", "apikey", "credential", "credentials", "authorization",
}

// shortSecretSuffixes name a secret at the end of an upper-case name, as in DBPASS; in other names they end ordinary
// words, such as bypass.
var shortSecretSuffixes = []string{"pass", "pwd"}

// keyQualifiers turn a trailing "key" word into a secret key name, as in api_key.
var keyQualifiers = map[string]bool{
	"api": true, "private": true, "secret": true, "access": true, "signing": true, "encryption": true,
}

// Scrubber removes secrets from diagnostic text. It is safe for concurrent use.
type Scrubber struct {
	known [][]byte
}

// NewScrubber returns a Scrubber that also removes the given known secret values, in plain, base64
// (standard and URL-safe), hex, URL-encoded and JSON-escaped form. Values too short to match reliably (minKnownLen)
// are ignored.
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
		jsonEscaped([]byte(jsonEscaped(v, true)), true),
		jsonEscaped([]byte(jsonEscaped(v, false)), false),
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
// BEGIN line from the start of p. Every span is found in p itself, and overlapping or adjacent spans are
// replaced as one, so a known value is redacted whole even where a pattern covers only part of it.
func (s *Scrubber) Scrub(p []byte) (out []byte, n int) {
	pem := wholeMatches(pemPrivateKeyRe, p)
	spans := append(pem, headlessPEMSpans(p, pem)...)
	for _, pass := range []func([]byte) []span{
		digestSpans,
		authListSpans,
		func(b []byte) []span { return groupMatches(authorizationRe, b) },
		func(b []byte) []span { return groupMatches(bearerRe, b) },
		cookieSpans,
		base64PEMSpans,
		func(b []byte) []span { return wholeMatches(jwtRe, b) },
		func(b []byte) []span { return groupMatches(urlUserinfoRe, b) },
		keyValueSpans,
		s.knownSpans,
	} {
		spans = append(spans, pass(p)...)
	}
	out, n = replaceSpans(p, mergeSpans(spans))
	if n == 0 {
		return append([]byte(nil), p...), 0
	}
	return out, n
}

// knownSpans returns every occurrence of a known secret value in b, a short one only where it is a whole word.
func (s *Scrubber) knownSpans(b []byte) []span {
	var spans []span
	for _, k := range s.known {
		for i := 0; ; {
			j := bytes.Index(b[i:], k)
			if j < 0 {
				break
			}
			start, end := i+j, i+j+len(k)
			if len(k) >= minInWordLen || !inWord(b, start-1) && !inWord(b, end) {
				spans = append(spans, span{start: start, end: end})
				i = end
			} else {
				i = start + 1
			}
		}
	}
	return spans
}

// inWord reports whether b[i] exists and is a letter, digit, '_' or '-'.
func inWord(b []byte, i int) bool {
	return i >= 0 && i < len(b) && (isAlphanumeric(b[i]) || b[i] == '_' || b[i] == '-')
}

// headlessPEMSpans returns the tail of a PEM private key whose BEGIN line was cut off: everything from the
// start of b up to the first END line outside the private keys in pem.
func headlessPEMSpans(b []byte, pem []span) []span {
	i := 0
	for m := range matches(pemEndRe, b) {
		for i < len(pem) && pem[i].end < m[1] {
			i++
		}
		if i == len(pem) || m[0] < pem[i].start {
			return []span{{start: 0, end: m[1]}}
		}
	}
	return nil
}

// mergeSpans sorts spans and joins the ones that overlap or touch. A joined span keeps the marker of the one
// it starts with.
func mergeSpans(spans []span) []span {
	slices.SortFunc(spans, func(x, y span) int { return cmp.Or(x.start-y.start, y.end-x.end) })
	var merged []span
	for _, sp := range spans {
		if last := len(merged) - 1; last >= 0 && sp.start <= merged[last].end {
			merged[last].end = max(merged[last].end, sp.end)
			continue
		}
		merged = append(merged, sp)
	}
	return merged
}

// span is a half-open byte range of the input to redact, and what replaces it when that is not the bare marker.
type span struct {
	start, end int
	marker     string
}

// matches yields the submatch indexes of each match of re in b, left to right as FindAllSubmatchIndex finds them, but
// one at a time, so that only the matches a pass keeps are held. Each search reads b from the end of the last match
// on, which leaves a \b that starts a pattern as it is: no match here ends between two word characters.
func matches(re *regexp.Regexp, b []byte) iter.Seq[[]int] {
	return func(yield func([]int) bool) {
		for from := 0; from <= len(b); {
			m := re.FindSubmatchIndex(b[from:])
			if m == nil {
				return
			}
			for i := range m {
				if m[i] >= 0 {
					m[i] += from
				}
			}
			next := max(m[1], from+1)
			if !yield(m) {
				return
			}
			from = next
		}
	}
}

func wholeMatches(re *regexp.Regexp, b []byte) []span {
	var spans []span
	for m := range matches(re, b) {
		spans = append(spans, span{start: m[0], end: m[1]})
	}
	return spans
}

// groupMatches returns the first capture group of each match.
func groupMatches(re *regexp.Regexp, b []byte) []span {
	var spans []span
	for m := range matches(re, b) {
		spans = append(spans, span{start: m[2], end: m[3]})
	}
	return spans
}

// cookieSpans finds the whole value of every Cookie and Set-Cookie header: a collection whole, and otherwise up to the
// end of the string that holds it or of the line. The quotes of cookie values do not end it.
func cookieSpans(b []byte) []span {
	var spans []span
	lastEnd, budget := 0, jsonCollectionBudget(b)
	for m := range matches(cookieRe, b) {
		if m[4] < lastEnd {
			continue
		}
		sp := cookieValue(b, m, &budget)
		spans = append(spans, sp)
		lastEnd = max(sp.end, m[1])
	}
	return spans
}

// cookieValue returns the value of the cookieRe match m.
func cookieValue(b []byte, m []int, budget *int) span {
	if m[5] > m[4] {
		return headerList(b, m, budget)
	}
	start := m[1]
	if m[7] > m[6] {
		return span{start: start, end: closedOrEnd(b, quotedValueEnd(b, start, m[7]-m[6]-1))}
	}
	return span{start: start, end: yamlHeaderEnd(b, m, start, headerValueEnd(b, start))}
}

// yamlHeaderEnd returns where the value of the cookieRe match m, which starts at start and ends on its line at end,
// ends when it goes on over the lines after it as YAML: a value that starts on the line after its key, such as a
// sequence, which a comment may come before, a block scalar, or a plain value that runs to the end of its line and
// goes on over the lines indented more than its key.
func yamlHeaderEnd(b []byte, m []int, start, end int) int {
	if bytes.IndexByte(b[m[3]:start], ':') < 0 {
		return end
	}
	keyEOL := lineEnd(b, m[0])
	value := bytes.TrimSpace(b[skipNodeProperties(b, start, end):end])
	block := len(value) > 0 && len(value) <= 3 && (value[0] == '|' || value[0] == '>')
	empty := keyEOL < start || emptyValue(b, start, keyEOL)
	if !empty && !block && end != keyEOL {
		return end
	}
	return max(end, continuationEnd(b, m[0], keyEOL, empty))
}

// emptyValue reports whether a YAML value that starts at start, on a line that ends at eol, is empty on its line:
// nothing but node properties, anchors and tags, and a comment is there.
func emptyValue(b []byte, start, eol int) bool {
	i := skipNodeProperties(b, start, eol)
	return eol == i || b[i] == '#' && i > 0 && (b[i-1] == ' ' || b[i-1] == '\t')
}

// skipNodeProperties returns where a YAML value that starts at start, on a line that ends at eol, goes on after the
// anchors (&name) and tags (!tag, !!tag) that come first, and the blanks after them.
func skipNodeProperties(b []byte, start, eol int) int {
	i := start
	for i < eol && (b[i] == '&' || b[i] == '!') {
		for i < eol && b[i] != ' ' && b[i] != '\t' {
			i++
		}
		for i < eol && (b[i] == ' ' || b[i] == '\t') {
			i++
		}
	}
	return i
}

// digestSpans finds the parameters of every Digest authorization, up to the end of the string that holds them or of
// the line.
func digestSpans(b []byte) []span {
	var spans []span
	lastEnd := 0
	for m := range matches(digestRe, b) {
		if m[2] < lastEnd {
			continue
		}
		sp := span{start: m[2], end: digestEnd(b, m)}
		spans = append(spans, sp)
		lastEnd = sp.end
	}
	return spans
}

// digestEnd returns where the parameters of the digestRe match m end. Written in a string that opens right before
// the scheme, they end at the first quote escaped as that string's own quotes are; otherwise as a header value.
func digestEnd(b []byte, m []int) int {
	q := m[0] - 1
	if q < 0 || b[q] != '"' {
		return headerValueEnd(b, m[2])
	}
	return closedOrEnd(b, escapedStringEnd(b, m[2], backslashesBefore(b, q, 0)))
}

// closedOrEnd returns end, where a value closes, or the end of b when the value is not closed there but at the end of
// its line or of b: a value whose end cannot be told is redacted to the end of the input.
func closedOrEnd(b []byte, end int) int {
	if end >= len(b) || b[end] == '\n' || b[end] == '\r' {
		return len(b)
	}
	return end
}

// escapedStringEnd returns where the rest of a string, from from, ends whose quotes are escaped by run backslashes: at
// the backslashes of its first quote escaped by no more than run, or at the end of its line.
func escapedStringEnd(b []byte, from, run int) int {
	for i := from; i < len(b); i++ {
		switch b[i] {
		case '\n', '\r':
			return i
		case '"':
			if k := backslashesBefore(b, i, from); k <= run {
				return i - k
			}
		}
	}
	return len(b)
}

// backslashesBefore returns how many backslashes come right before i, from from on.
func backslashesBefore(b []byte, i, from int) int {
	k := 0
	for i-k-1 >= from && b[i-k-1] == '\\' {
		k++
	}
	return k
}

// authListSpans finds every Authorization and Proxy-Authorization header given as a list or an object of values, and
// redacts it whole.
func authListSpans(b []byte) []span {
	var spans []span
	lastEnd, budget := 0, jsonCollectionBudget(b)
	for m := range matches(authListRe, b) {
		if m[4] < lastEnd {
			continue
		}
		sp := headerList(b, m, &budget)
		spans = append(spans, sp)
		lastEnd = sp.end
	}
	return spans
}

// headerList returns the list or object value of a header, which opens at m[4]; the quotes after the header's name, at
// m[2] to m[3], tell whether it is quoted, and escaped inside a JSON string. One that is not a whole value is redacted as
// far as it was read.
func headerList(b []byte, m []int, budget *int) span {
	quotes := b[m[2]:m[3]]
	inString := bytes.IndexByte(quotes, '\\') >= 0
	if bytes.IndexByte(quotes, '"') >= 0 {
		if sp, ok := jsonCollectionSpan(b, m[4], inString, budget); ok {
			return sp
		}
	}
	sp, _ := collectionSpan(b, m[0], m[4], inString)
	return sp
}

// headerValueEnd returns where an unquoted header value, such as a cookie, ends: at the end of its line, or at a quote
// that closes the string the header is written in, which a blank, a delimiter or the end of the line follows. A quote
// after '=' opens a quoted value, which is skipped; one that is not closed on its line runs to the end of b.
func headerValueEnd(b []byte, start int) int {
	for i := start; i < len(b); i++ {
		c := b[i]
		escaped := c == '\\' && i+1 < len(b) && b[i+1] == '"'
		opens := i > start && b[i-1] == '='
		switch {
		case c == '\n' || c == '\r':
			return i
		case c != '"' && c != '\'' && !escaped:
			continue
		case !opens && closesString(b, i+1+btoi(escaped)):
			return i
		case !opens:
			continue
		case escaped:
			i = closedOrEnd(b, quotedEnd(b, i+2, '"', true)) + 1
		default:
			i = closedOrEnd(b, quotedEnd(b, i+1, c, false))
		}
	}
	return len(b)
}

// closesString reports whether a quote that ends before i can close a string: the end of b, a blank or a delimiter
// follows it.
func closesString(b []byte, i int) bool {
	return i >= len(b) || bytes.IndexByte([]byte(" \t\r\n,:}]"), b[i]) >= 0
}

func btoi(v bool) int {
	if v {
		return 1
	}
	return 0
}

// base64PEMSpans finds base64-encoded PEM private keys, as kubeconfig and talosconfig embed them.
func base64PEMSpans(b []byte) []span {
	var spans []span
	for m := range matches(base64PEMRe, b) {
		head := b[m[0]:min(m[1], m[0]+64)]
		head = head[:len(head)/4*4]
		dec, _ := base64.StdEncoding.DecodeString(urlSafeToStd.Replace(string(head)))
		if bytes.Contains(dec, []byte("PRIVATE KEY")) {
			spans = append(spans, span{start: m[0], end: m[1]})
		}
	}
	return spans
}

// keyValueSpans finds the values of secret-named keys in key=value, key: value and JSON forms,
// including JSON that is itself escaped inside a string. A YAML value runs on over the lines indented more than its key,
// and an object or array value is replaced whole with a string, so that JSON stays valid.
func keyValueSpans(b []byte) []span {
	var spans []span
	lastEnd := 0
	budget := jsonCollectionBudget(b)
	for m := range matches(keyValueRe, b) {
		// The quote of the value of a quoted key, which may be on another line, or of an unquoted key.
		if m[4] < 0 {
			m = append(m[:4], m[6:]...)
		}
		if m[4] < 0 {
			m[1] = nextLineJSONValue(b, m)
		}
		start := m[1]
		if m[4] >= 0 {
			start = m[5]
		}
		// A value that starts inside one already redacted, such as a block scalar's body, is skipped as replaceSpans
		// would skip it; measuring it would make nested block scalars quadratic.
		if start < lastEnd || !secretName(b[m[2]:m[3]]) {
			continue
		}
		sp := valueSpan(b, m, &budget)
		spans = append(spans, sp)
		lastEnd = sp.end
	}
	return spans
}

// secretName reports whether the key name raw, its JSON escapes decoded, names a secret. A name spelled with escapes
// may also be that of a cookie header, which the cookie pass does not see.
func secretName(raw []byte) bool {
	name := keyName(raw)
	return IsSecretKey(name) || name != string(raw) && isCookieHeader(name)
}

// keyName returns the key name raw with its JSON escapes, \uXXXX and the simple ones, decoded at any escape depth.
func keyName(raw []byte) string {
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw)
	}
	var name strings.Builder
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			name.WriteByte(raw[i])
			continue
		}
		for i < len(raw) && raw[i] == '\\' {
			i++
		}
		switch {
		case i == len(raw):
		case raw[i] == 'u' && i+4 < len(raw):
			r, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
			name.WriteRune(rune(r))
			i += 4
		default:
			name.WriteByte(simpleEscapes[raw[i]])
		}
	}
	return name.String()
}

// simpleEscapes are the characters that a backslash and a letter or slash stand for in a JSON string.
var simpleEscapes = map[byte]byte{'/': '/', 'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t'}

// nextLineJSONValue returns where the unquoted value of the keyValueRe match m starts: for a quoted key whose colon ends
// its line, at the number, true, false, null, object or array that starts the next line, and otherwise right after the
// match.
func nextLineJSONValue(b []byte, m []int) int {
	if m[1] == len(b) || b[m[1]] != '\n' && b[m[1]] != '\r' || b[m[3]] != '"' && b[m[3]] != '\\' {
		return m[1]
	}
	next := slices.Clone(m)
	next[1] = len(b) - len(bytes.TrimLeft(b[m[1]:], " \t\r\n"))
	if next[1] < len(b) && (b[next[1]] == '{' || b[next[1]] == '[') {
		return next[1]
	}
	if _, ok := jsonScalarSpan(b, next); ok {
		return next[1]
	}
	return m[1]
}

// valueSpan returns the value of the keyValueRe match m.
func valueSpan(b []byte, m []int, budget *int) span {
	start, keyStart := m[1], quotedKeyStart(b, m[2])
	if m[4] >= 0 {
		return quotedSpan(b, keyStart, m[5], m[5]-m[4]-1)
	}
	if sp, ok := jsonScalarSpan(b, m); ok {
		return sp
	}
	if start < len(b) && (b[start] == '{' || b[start] == '[') {
		return collectionValueSpan(b, m, keyStart, start, budget)
	}
	if !plainScalar(b, m[2], m[3], start) {
		return span{start: start, end: valueEnd(b, start)}
	}
	sp := span{start: start, end: lineEnd(b, start)}
	if separator(b, m[3], start) == ':' {
		eol := sp.end
		// A value that starts on the next line may be a sequence at the key's own indentation.
		empty := emptyValue(b, start, eol)
		if sp.end = continuationEnd(b, keyStart, eol, empty); eol == start {
			sp.marker = " " + redacted
		}
	}
	return sp
}

// collectionValueSpan returns the object or array value that opens at start of the keyValueRe match m, whose key
// starts at keyStart.
func collectionValueSpan(b []byte, m []int, keyStart, start int, budget *int) span {
	inString := b[m[3]] == '\\'
	if b[m[3]] == '"' || inString {
		if sp, ok := jsonCollectionSpan(b, start, inString, budget); ok {
			return sp
		}
	}
	sp, ok := collectionSpan(b, keyStart, start, inString)
	if !ok {
		// What follows a bracket that is not a whole value may still be inside it.
		sp.end = max(sp.end, continuationEnd(b, keyStart, lineEnd(b, start), false))
	}
	return sp
}

// quotedValueEnd returns where the quoted value that starts at start, after its quote and the run backslashes that
// escape it, ends on its line. A value in a string escaped more than once ends at its first quote escaped no more than
// its opening quote.
func quotedValueEnd(b []byte, start, run int) int {
	if quote := b[start-1]; run > 1 && quote == '"' {
		return escapedStringEnd(b, start, run)
	}
	return quotedEnd(b, start, b[start-1], run > 0)
}

// quotedKeyStart returns where the key whose name starts at nameStart starts, its opening quote included, so that its
// indentation is measured from there.
func quotedKeyStart(b []byte, nameStart int) int {
	start := nameStart
	if start > 0 && (b[start-1] == '"' || b[start-1] == '\'') {
		start--
		if start > 0 && b[start-1] == '\\' {
			start--
		}
	}
	return start
}

// quotedSpan returns the quoted value that starts at start, after its quote, of the key that starts at keyStart. A
// YAML value with no closing quote on its line goes on over the lines indented more than its key, up to the first
// closing quote; one that does not close runs to the end of b. Run backslashes escape its opening quote.
func quotedSpan(b []byte, keyStart, start, run int) span {
	quote := b[start-1]
	end := quotedValueEnd(b, start, run)
	if run > 0 {
		return span{start: start, end: closedOrEnd(b, end)}
	}
	keyColumn := -1
	for end < len(b) && b[end] == '\n' {
		if keyColumn < 0 {
			keyColumn = column(b, keyStart)
		}
		next, ok := nextLine(b, end, keyColumn)
		if !ok {
			break
		}
		end = quotedEnd(b, next, quote, false)
	}
	return span{start: start, end: closedOrEnd(b, end)}
}

// collectionSpan returns the object or array value that opens at start, replaced with a string so that JSON stays
// valid; inString says it is itself escaped inside a JSON string. For a bracket that is not closed by the value's last
// line or the line after it, it reports false and returns all of b from start; for one followed by more of the value,
// it reports false and returns up to the end of the line the bracket closes on. More of the value is anything
// but a comma, a closing bracket or the end of the line, or blanks when the value is all on one line.
func collectionSpan(b []byte, keyStart, start int, inString bool) (span, bool) {
	end, ok := collectionEnd(b, start, inString, keyStart)
	if !ok {
		return span{start: start, end: len(b)}, false
	}
	blankFollows := end < len(b) && (b[end] == ' ' || b[end] == '\t') && !bytes.ContainsAny(b[start:end], "\r\n")
	if !valueEndsAt(b, end) && !blankFollows {
		return span{start: start, end: lineEnd(b, end)}, false
	}
	return span{start: start, end: end, marker: stringMarker(inString)}, true
}

// jsonScalarSpan returns the number, true, false or null value of the quoted key of the keyValueRe match m, replaced
// with a string so that JSON stays valid.
func jsonScalarSpan(b []byte, m []int) (span, bool) {
	if b[m[3]] != '"' && b[m[3]] != '\\' {
		return span{}, false
	}
	start, end := m[1], m[1]
	for end < len(b) && (isAlphanumeric(b[end]) || b[end] == '.' || b[end] == '+' || b[end] == '-') {
		end++
	}
	if end == start || !json.Valid(b[start:end]) || !valueEndsAt(b, end) {
		return span{}, false
	}
	return span{start: start, end: end, marker: stringMarker(b[m[3]] == '\\')}, true
}

func isAlphanumeric(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// stringMarker is the marker as a JSON string; inString says it stands inside a JSON string itself.
func stringMarker(inString bool) string {
	if inString {
		return `\"` + redacted + `\"`
	}
	return `"` + redacted + `"`
}

// jsonCollectionLines bounds how many lines the brackets of a quoted key's object or array are matched over.
const jsonCollectionLines = 1000

// jsonCollectionBudget returns how many bytes the JSON collections of b may read in all, so that matching their
// brackets keeps a scan of b linear.
func jsonCollectionBudget(b []byte) int {
	return 2 * len(b)
}

// jsonCollectionSpan returns the object or array value of a quoted key that opens at start, replaced with a string so
// that JSON stays valid; inString says it is itself escaped inside a JSON string. It matches brackets outside strings
// whatever the lines and their indentation, charging the budget with the bytes it reads. When the brackets do not
// close within jsonCollectionLines lines, the budget left or b, it returns all of b from start. It reports false when
// more of the value follows the closing bracket.
func jsonCollectionSpan(b []byte, start int, inString bool, budget *int) (span, bool) {
	depth, lines, stop := 0, 0, min(len(b), start+*budget)
	i := start
	for ; i < stop && lines < jsonCollectionLines; i++ {
		switch c := b[i]; {
		case c == '{' || c == '[':
			depth++
		case c == '}' || c == ']':
			if depth--; depth == 0 {
				*budget -= i + 1 - start
				return span{start: start, end: i + 1, marker: stringMarker(inString)}, valueEndsAt(b, i+1)
			}
		case c == '\n':
			lines++
		case opensString(b, i, inString):
			i = stringEnd(b, i, inString)
		}
	}
	*budget -= min(i, len(b)) - start
	return span{start: start, end: len(b)}, true
}

// valueEndsAt reports whether a value ends at end: only blanks follow before a comma, a closing bracket or the end of
// the line.
func valueEndsAt(b []byte, end int) bool {
	for i := end; i < len(b); i++ {
		switch b[i] {
		case ' ', '\t':
		case ',', '}', ']', '\r', '\n':
			return true
		default:
			return false
		}
	}
	return true
}

// plainScalar reports whether an unquoted value is a YAML plain scalar or a line-leading
// assignment, which may contain spaces and so runs to the end of the line; a YAML one also runs over the lines indented
// more than its key. The key spans
// keyStart to keyEnd and the separator is found before valueStart.
func plainScalar(b []byte, keyStart, keyEnd, valueStart int) bool {
	return separator(b, keyEnd, valueStart) == ':' || keyStart == 0 || b[keyStart-1] == '\n'
}

// separator returns the ':' or '=' between a key that ends at keyEnd and its value, which starts at valueStart.
func separator(b []byte, keyEnd, valueStart int) byte {
	return b[keyEnd+bytes.IndexAny(b[keyEnd:valueStart], ":=")]
}

// continuationEnd returns where a YAML value that goes on past its key's line, such as a block scalar, ends: at the
// end of its last line indented more than the key that starts at keyStart, the key's line ending at eol. With
// sequence, the items of a sequence at the key's own indentation are part of it as well.
func continuationEnd(b []byte, keyStart, eol int, sequence bool) int {
	keyColumn := column(b, keyStart)
	end := eol
	for {
		start, ok := nextLine(b, end, keyColumn)
		if !ok && (!sequence || !sequenceItem(b, start, keyColumn)) {
			return end
		}
		end = lineEnd(b, start)
	}
}

// sequenceItem reports whether the line that starts at start is a YAML sequence item indented by keyColumn.
func sequenceItem(b []byte, start, keyColumn int) bool {
	dash := start + keyColumn
	if dash >= len(b) || b[dash] != '-' || len(bytes.TrimLeft(b[start:dash], " ")) > 0 {
		return false
	}
	return dash+1 == len(b) || b[dash+1] == ' ' || b[dash+1] == '\r' || b[dash+1] == '\n'
}

// nextLine returns where the line of a value after the one ending at eol starts, and whether it goes on with the value;
// a variable so that tests can count the lines read.
var nextLine = nextContinuation

// nextContinuation returns the start of the first line after the one ending at eol that is not blank or a comment, or
// the end of b when there is none, and whether that line is indented more than keyColumn, which makes it part of the
// value. After a line that is itself a comment, such as a key commented out, comments are not skipped: a run of
// commented keys would otherwise each read the whole run.
func nextContinuation(b []byte, eol, keyColumn int) (int, bool) {
	line := bytes.TrimLeft(b[bytes.LastIndexByte(b[:eol], '\n')+1:eol], " \t")
	skipComments := len(line) == 0 || line[0] != '#'
	for pos := eol; pos < len(b); {
		start := pos + 1
		if b[pos] == '\r' && start < len(b) && b[start] == '\n' {
			start++
		}
		next := lineEnd(b, start)
		line := b[start:next]
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 && (trimmed[0] != '#' || !skipComments) {
			return start, len(line)-len(bytes.TrimLeft(line, " ")) > keyColumn
		}
		pos = next
	}
	return len(b), false
}

// column returns the indentation of a key that starts at pos: the blanks that start its line, and the "- " of the
// sequence items it opens. Text before the key on its line, such as the prefix of a log line, does not count, so that
// the lines indented under the key's line are part of its value.
func column(b []byte, pos int) int {
	start := bytes.LastIndexByte(b[:pos], '\n') + 1
	i := start
	for i < pos && (b[i] == ' ' || b[i] == '-' && i+1 < pos && b[i+1] == ' ') {
		i += 1 + btoi(b[i] == '-')
	}
	return i - start
}

// lineEnd returns where the line that from lies in ends; a variable so that tests can count the bytes read.
var lineEnd = endOfLine

func endOfLine(b []byte, from int) int {
	for i := from; i < len(b); i++ {
		if b[i] == '\n' || b[i] == '\r' {
			return i
		}
	}
	return len(b)
}

// valueEnd returns where the unquoted value starting at start ends: at white space, '&' or a quote.
func valueEnd(b []byte, start int) int {
	for i := start; i < len(b); i++ {
		switch b[i] {
		case ' ', '\t', '\r', '\n', '&', '"', '\'':
			return i
		}
	}
	return len(b)
}

// quotedEnd returns where the quoted value starting at start ends: at its closing quote, or at the end of the line
// when it has none there. A backslash escapes the next character, except in a YAML single-quoted value, whose quote is
// escaped by doubling it. In a value escaped inside a JSON string the closing quote is a backslash and the quote.
func quotedEnd(b []byte, start int, quote byte, escaped bool) int {
	for i := start; i < len(b); i++ {
		c := b[i]
		switch {
		case c == '\n':
			return i
		case c == '\\' && escaped:
			if i+1 < len(b) && b[i+1] == quote {
				return i
			}
			i = escapeEnd(b, i)
		case c == quote && doubledQuote(b, i, quote, escaped):
			i++
		case c == quote:
			return i
		case c == '\\' && quote != '\'' && i+1 < len(b) && b[i+1] != '\n':
			i++
		}
	}
	return len(b)
}

// doubledQuote reports whether the quote at i is a YAML single quote escaped by doubling it.
func doubledQuote(b []byte, i int, quote byte, escaped bool) bool {
	return quote == '\'' && !escaped && i+1 < len(b) && b[i+1] == '\''
}

// escapeEnd returns where the escape at i of a value escaped inside a JSON string ends: a doubled backslash starts an
// escape of the value itself, which takes the next escaped character with it.
func escapeEnd(b []byte, i int) int {
	switch {
	case i+1 >= len(b) || b[i+1] == '\n':
		return i
	case b[i+1] != '\\':
		return i + 1
	case i+2 < len(b) && b[i+2] == '\\':
		return i + 3
	default:
		return i + 2
	}
}

// collectionEnd returns where the JSON or YAML flow object or array that opens at start ends, past its closing
// bracket, and whether it closes on a line of its value, indented more than its key, which starts at keyStart, or on
// the line after the last one. When it does not, it returns the end of the value's last line. Brackets in its strings do not count; inString says it is itself escaped inside a JSON string, so that its
// strings are quoted with a backslash and a quote.
func collectionEnd(b []byte, start int, inString bool, keyStart int) (int, bool) {
	depth, lines := 0, valueLines{keyStart: keyStart, keyColumn: -1, end: -1}
	for i := start; i < len(b); i++ {
		switch c := b[i]; {
		case c == '{' || c == '[':
			depth++
		case c == '}' || c == ']':
			if depth--; depth == 0 {
				return i + 1, true
			}
		case opensString(b, i, inString):
			i = stringEnd(b, i, inString)
		case c == '\r' || c == '\n':
			next, more := lines.next(b, i)
			if !more {
				return lines.end, false
			}
			i = next - 1
		}
	}
	if lines.end >= 0 {
		return lines.end, false
	}
	return len(b), false
}

// opensString reports whether a string opens at i: with a double or YAML single quote, or with a backslash and a
// double quote inside a JSON string.
func opensString(b []byte, i int, inString bool) bool {
	if inString {
		return b[i] == '\\' && i+1 < len(b) && b[i+1] == '"'
	}
	return b[i] == '"' || b[i] == '\''
}

// valueLines follows the lines of a value whose key starts at keyStart: those indented more than the key, and the line
// after them.
type valueLines struct {
	keyStart, keyColumn int
	// end is the end of the value's last line once the line after it is reached, and -1 before.
	end int
}

// next returns where the line after the line end at i starts, and false once the line after the value's lines ends.
func (v *valueLines) next(b []byte, i int) (int, bool) {
	if v.end >= 0 {
		return i, false
	}
	if v.keyColumn < 0 {
		v.keyColumn = column(b, v.keyStart)
	}
	start, ok := nextLine(b, i, v.keyColumn)
	if !ok {
		v.end = i
	}
	return start, true
}

// stringEnd returns where the last byte of the string that opens at i lies, or the byte before the end of its line when
// it is not closed there. Out of a JSON string it is quoted with double or YAML single quotes.
func stringEnd(b []byte, i int, inString bool) int {
	quote, opening, closing := b[i], 1, 0
	if inString {
		quote, opening, closing = '"', 2, 1
	}
	end := quotedEnd(b, i+opening, quote, inString)
	if end < len(b) && b[end] == '\n' {
		return end - 1
	}
	return min(end+closing, len(b))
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
		out = append(out, cmp.Or(sp.marker, redacted)...)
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
// so X_PASSWORD and apiKey match while secretName, tokenType and pinned do not. A last word that ends with the name of
// a secret counts too, so PGPASSWORD and DBPASS match.
func IsSecretKey(name string) bool {
	words := keyWords(name)
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	if secretWords[last] || endsWithAny(last, secretSuffixes) {
		return true
	}
	if strings.ToUpper(name) == name && endsWithAny(last, shortSecretSuffixes) {
		return true
	}
	return last == "key" && len(words) > 1 && keyQualifiers[words[len(words)-2]]
}

func endsWithAny(word string, suffixes []string) bool {
	return slices.ContainsFunc(suffixes, func(s string) bool { return strings.HasSuffix(word, s) })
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
