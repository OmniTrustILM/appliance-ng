package support

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	knownValue = "Tr0ub4dor&3-horse/staple"
	pemBody    = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj"
)

func pemBlock(label string) string {
	return "-----BEGIN " + label + "-----\n" + pemBody + "\nabcdef0123456789\n-----END " + label + "-----\n"
}

func TestScrubRedacts(t *testing.T) {
	known := []byte(knownValue)
	tests := []struct {
		name   string
		input  string
		secret string
	}{
		{"pem rsa", "key:\n" + pemBlock("RSA PRIVATE KEY") + "after", pemBody},
		{"pem ec", pemBlock("EC PRIVATE KEY"), pemBody},
		{"pem pkcs8", pemBlock("PRIVATE KEY"), pemBody},
		{"pem encrypted", pemBlock("ENCRYPTED PRIVATE KEY"), pemBody},
		{"pem openssh", pemBlock("OPENSSH PRIVATE KEY"), pemBody},
		{"pem without end", "-----BEGIN RSA PRIVATE KEY-----\n" + pemBody + "\nmore lines\nfinal", "final"},
		{"pem headless tail", pemBody + "\nabcdef0123456789\n-----END RSA PRIVATE KEY-----\nafter", pemBody},
		{"pem headless tail after text", "log line\n" + pemBody + "\n-----END PRIVATE KEY-----\n", pemBody},
		{"pem headless tail after block", pemBlock("PRIVATE KEY") + pemBody + "\n-----END EC PRIVATE KEY-----\n", pemBody},
		{"pem in json", `{"key":"-----BEGIN PRIVATE KEY-----\n` + pemBody + `\n-----END PRIVATE KEY-----\n"}`, pemBody},
		{"pem in json without end", `{"key":"-----BEGIN PRIVATE KEY-----\n` + pemBody + `\n"}`, pemBody},
		{"bearer", "Authorization: Bearer s3cr3tt0ken", "s3cr3tt0ken"},
		{"bearer short", "authorization: bearer x", "bearer x"},
		{"header map", "map[Authorization:[Bearer opaque-tok-123]]", "opaque-tok-123"},
		{"token scheme", "Authorization: Token opaque-tok-123", "opaque-tok-123"},
		{"apikey scheme", "Authorization: ApiKey opaque-tok-123", "opaque-tok-123"},
		{"digest scheme", "Authorization: Digest opaque-tok-123", "opaque-tok-123"},
		{"bare bearer", "sent Bearer opaque-tok-123 upstream", "opaque-tok-123"},
		{"cookie", "Cookie: session=opaque-tok-123; theme=dark", "opaque-tok-123"},
		{"set-cookie", "Set-Cookie: session=opaque-tok-123; Path=/", "opaque-tok-123"},
		{"cookie header map", "map[Cookie:[session=opaque-tok-123]]", "opaque-tok-123"},
		{"base64 pem key", "client-key-data: " + base64.StdEncoding.EncodeToString([]byte(pemBlock("RSA PRIVATE KEY"))), "LS0tLS1CRUdJTiBSU0EgUFJJVkFURSBLRVk"},
		{"base64 pem key pkcs8", "key: " + base64.StdEncoding.EncodeToString([]byte(pemBlock("PRIVATE KEY"))), "LS0tLS1CRUdJTiBQUklWQVRFIEtFWS"},
		{"yaml plain scalar with spaces", "passphrase: correct horse battery", "battery"},
		{"yaml plain scalar then next key", "secret: a b c\nname: x", "a b c"},
		{"env assignment with spaces", "first\nPASSWORD=correct horse battery\nlast", "battery"},
		{"basic", "Authorization: Basic dXNlcjpwYXNz", "dXNlcjpwYXNz"},
		{"json authorization", `{"Authorization":"Bearer abcdef123456"}`, "abcdef123456"},
		{"jwt", "token eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dBjftJeZ4CVPmB92K27uhbUJU1p1r", "eyJhbGci"},
		{"password equals", "password=hunter2", "hunter2"},
		{"password json", `{"password":"hunter2"}`, "hunter2"},
		{"password json spaced", `{"password" : "hun ter2"}`, "ter2"},
		{"password yaml", "password: hunter2", "hunter2"},
		{"password yaml quoted", "password: 'hunter2'", "hunter2"},
		{"password escaped json", `{\"password\":\"hunter2\"}`, "hunter2"},
		{"password json escaped quote", `{"password":"hun\"ter2"}`, "ter2"},
		{"secret key named in a quoted value", `password: "my_token": SECRET`, "SECRET"},
		{"secret", "client_secret=abc123xyz", "abc123xyz"},
		{"token", "access_token: abc123xyz", "abc123xyz"},
		{"token upper", "X_AUTH_TOKEN=abc123xyz", "abc123xyz"},
		{"apikey", "apikey=abc123xyz", "abc123xyz"},
		{"api_key", "api_key=abc123xyz", "abc123xyz"},
		{"apiKey", `{"apiKey":"abc123xyz"}`, "abc123xyz"},
		{"pin", "pin=987654", "987654"},
		{"query password encoded", "GET /x?password=a%40b&x=1", "a%40b"},
		{"url userinfo", "see https://alice:p4ssw0rd@host/path", "p4ssw0rd"},
		{"url userinfo with at", "see https://alice:p4ss@w0rd@host/path", "w0rd"},
		{"jdbc", "jdbc:postgresql://h/db?user=u&password=p4ssw0rd", "p4ssw0rd"},
		{"amqp", "amqp://guest:g4est@broker:5672", "g4est"},
		{"known literal", "connecting with " + knownValue + " now", knownValue},
		{"known base64", "blob " + base64.StdEncoding.EncodeToString(known), base64.StdEncoding.EncodeToString(known)},
		{"known base64 url", "blob " + base64.URLEncoding.EncodeToString(known), base64.URLEncoding.EncodeToString(known)},
		{"known base64 raw", "blob " + base64.RawStdEncoding.EncodeToString(known), base64.RawStdEncoding.EncodeToString(known)},
		{"known hex", "blob " + hex.EncodeToString(known), hex.EncodeToString(known)},
		{"known hex upper", "blob " + strings.ToUpper(hex.EncodeToString(known)), strings.ToUpper(hex.EncodeToString(known))},
		{"known query escaped", "q=" + url.QueryEscape(knownValue), url.QueryEscape(knownValue)},
		{"known path escaped", "p=" + url.PathEscape(knownValue), url.PathEscape(knownValue)},
	}
	s := NewScrubber([][]byte{known})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, n := s.Scrub([]byte(tt.input))
			if bytes.Contains(out, []byte(tt.secret)) {
				t.Errorf("secret %q still present in %q", tt.secret, out)
			}
			if n < 1 {
				t.Errorf("n = %d, want >= 1 (output %q)", n, out)
			}
			if !bytes.Contains(out, []byte("<redacted>")) {
				t.Errorf("no replacement marker in %q", out)
			}
		})
	}
}

func TestScrubKeeps(t *testing.T) {
	inputs := []string{
		"CN=ilm.example.com,O=Acme",
		"-----BEGIN CERTIFICATE-----\n" + pemBody + "\n-----END CERTIFICATE-----\n",
		"node cp-1.example.com at 10.0.0.12:6443 and [fd00::1]:50000",
		"user=admin",
		"password changed for admin",
		"the password was rotated",
		"secretName: ilm-tls",
		"tokenType: Bearer",
		"spinning pinned",
		"password=",
		"password:",
		"Authorization failed for user",
		"https://host:8443/path?a=1",
		"ssh://git@host/repo",
		"short value " + "abc1234",
		"tokenType: Bearer\nnext: line",
		"bearer token missing",
		"name: secret\nnext: value",
		"cookie policy accepted",
		"-----BEGIN CERTIFICATE-----\nLS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0t\n-----END CERTIFICATE-----\n",
		"cert: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUM=",
	}
	s := NewScrubber([][]byte{[]byte("abc"), []byte("12")})
	for _, in := range inputs {
		out, n := s.Scrub([]byte(in))
		if n != 0 || string(out) != in {
			t.Errorf("Scrub(%q) = %q, %d; want unchanged", in, out, n)
		}
	}
}

func TestScrubCountsAndIdempotent(t *testing.T) {
	s := NewScrubber([][]byte{[]byte(knownValue)})
	in := "password=one\ntoken=two\nnote " + knownValue + " " + knownValue
	out, n := s.Scrub([]byte(in))
	if n != 4 {
		t.Errorf("n = %d, want 4 (output %q)", n, out)
	}
	again, n2 := s.Scrub(out)
	if n2 != 0 || !bytes.Equal(again, out) {
		t.Errorf("second pass changed %q to %q (%d)", out, again, n2)
	}
}

func TestScrubDoesNotModifyInput(t *testing.T) {
	in := []byte("password=hunter2")
	NewScrubber(nil).Scrub(in)
	if string(in) != "password=hunter2" {
		t.Errorf("input modified: %q", in)
	}
}

func TestScrubKeepsKeyNameAndKnownOrder(t *testing.T) {
	out, _ := NewScrubber(nil).Scrub([]byte(`{"password":"x","user":"admin"}`))
	if got, want := string(out), `{"password":"<redacted>","user":"admin"}`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	long := []byte("longer-secret-value-1234")
	out, _ = NewScrubber([][]byte{[]byte("longer-secret"), long}).Scrub(long)
	if string(out) != "<redacted>" {
		t.Errorf("overlapping known values: got %q", out)
	}
}

func TestIsSecretKey(t *testing.T) {
	yes := []string{"password", "Password", "X_PASSWORD", "db.password", "passwd", "secret", "client_secret",
		"token", "accessToken", "apikey", "api_key", "api-key", "apiKey", "APIKey", "privateKey", "pin", "PIN",
		"passphrase", "credentials", "Authorization", "Proxy-Authorization", "PGPASSWORD", "RABBITMQ_DEFAULT_PASS",
		"DBPASS", "db_pass", "userPass", "pwd", "DB_PWD", "csrftoken", "clientsecret"}
	no := []string{"", "secretName", "tokenType", "pinned", "spinning", "user", "key", "keyUsage", "passwordPolicy",
		"tokens_total", "CN", "tokenizer", "passive", "bypass", "compass", "passThrough", "pass_through", "bypassCache",
		"passes", "compassHeading"}
	for _, k := range yes {
		if !IsSecretKey(k) {
			t.Errorf("IsSecretKey(%q) = false, want true", k)
		}
	}
	for _, k := range no {
		if IsSecretKey(k) {
			t.Errorf("IsSecretKey(%q) = true, want false", k)
		}
	}
}

func FuzzScrub(f *testing.F) {
	known := []string{"s3cr3t-Value_123456", "An0ther/Secret+Value=9"}
	s := NewScrubber([][]byte{[]byte(known[0]), []byte(known[1])})
	for _, seed := range []string{
		"", "password=" + known[0], known[1], base64.StdEncoding.EncodeToString([]byte(known[0])),
		pemBlock("PRIVATE KEY"), `{\"password\":\"x\"}`, "https://u:p@h/", "Authorization: Bearer abc",
		"-----BEGIN PRIVATE KEY-----", "token=\"unterminated",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		out, n := s.Scrub(in)
		if n < 0 {
			t.Fatalf("negative count %d", n)
		}
		for _, k := range known {
			if bytes.Contains(out, []byte(k)) {
				t.Fatalf("known value %q survived in %q", k, out)
			}
		}
	})
}

func TestScrubRedactsTheTailAfterAKnownPrefix(t *testing.T) {
	s := NewScrubber([][]byte{[]byte("known-prefix")})
	out, _ := s.Scrub([]byte("login user=admin password=known-prefixTAILSECRET next"))
	if bytes.Contains(out, []byte("TAILSECRET")) {
		t.Errorf("Scrub left the tail of a secret after its known prefix: %q", out)
	}
	if !bytes.Contains(out, []byte(" next")) {
		t.Errorf("Scrub removed text after the secret: %q", out)
	}
}

func TestScrubRedactsJSONEscapedKnownValues(t *testing.T) {
	known := `pa"ss\word<&>` + "\t1"
	s := NewScrubber([][]byte{[]byte(known)})
	for _, escapeHTML := range []bool{true, false} {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(escapeHTML)
		if err := enc.Encode(map[string]string{"detail": known}); err != nil {
			t.Fatal(err)
		}
		out, _ := s.Scrub(buf.Bytes())
		if !bytes.Contains(out, []byte(`"detail":"<redacted>"`)) {
			t.Errorf("escape HTML %v: the JSON-escaped known value survived in %q", escapeHTML, out)
		}
	}
}

func TestScrubRedactsEveryParameterOfADigestHeader(t *testing.T) {
	inputs := []string{
		`Authorization: Digest username="bob", realm="x", nonce="n1", uri="/", response="6629fae49393a05397450978507c4ef1"`,
		`{"Authorization":"Digest username=\"bob\", realm=\"x\", response=\"6629fae49393a05397450978507c4ef1\""}`,
		`map[Authorization:[Digest username="bob", response="6629fae49393a05397450978507c4ef1"]]`,
	}
	for _, in := range inputs {
		out, _ := NewScrubber(nil).Scrub([]byte(in))
		if bytes.Contains(out, []byte("6629fae49393a05397450978507c4ef1")) {
			t.Errorf("the digest response survived in %q", out)
		}
	}
}

func TestScrubRedactsYAMLBlockScalarsOfSecretKeys(t *testing.T) {
	tests := []struct{ in, want string }{
		{"password: |\n  line-one\n  line-two\nuser: admin\n", "password: <redacted>\nuser: admin\n"},
		{"auth:\n  token: >-\n    folded\n\n    more\n  user: admin\n", "auth:\n  token: <redacted>\n  user: admin\n"},
		{"- secret: |2\n    body\n- name: x\n", "- secret: <redacted>\n- name: x\n"},
		{"password: |\n  tail-at-end", "password: <redacted>"},
	}
	for _, tt := range tests {
		out, _ := NewScrubber(nil).Scrub([]byte(tt.in))
		if string(out) != tt.want {
			t.Errorf("Scrub(%q) = %q, want %q", tt.in, out, tt.want)
		}
	}
}

func TestScrubBlockScalarsInLinearTime(t *testing.T) {
	// Every line opens a block scalar that holds all the lines below it, indented further each time. Each block
	// scalar measured scans the rest of the input, so only the outermost one may be.
	var in strings.Builder
	for i := range 2000 {
		in.WriteString(strings.Repeat(" ", i) + "password: |\n")
	}
	if spans := keyValueSpans([]byte(in.String())); len(spans) != 1 {
		t.Errorf("%d block scalars measured, want only the outermost one", len(spans))
	}
	if out, _ := NewScrubber(nil).Scrub([]byte(in.String())); string(out) != "password: <redacted>\n" {
		t.Errorf("Scrub kept %d bytes of the nested block scalars", len(out))
	}
}

func TestScrubRedactsTheWholeOfAQuotedValue(t *testing.T) {
	inner, err := json.Marshal(`{"password":"prefix\"TAILSECRET","user":"admin"}`)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct{ name, in, keep string }{
		{"escaped quote in JSON inside JSON", `{"log":` + string(inner) + `}`, `user\":\"admin`},
		{"escaped backslash before the close in JSON inside JSON", `{"log":"{\"password\":\"x\\\\\",\"user\":\"admin\"}"}`, `user\":\"admin`},
		{"doubled quote in YAML single quotes", "password: 'prefix''TAILSECRET'\nuser: admin\n", "user: admin"},
		{"YAML double-quoted value over lines", "password: \"prefix\n  TAILSECRET\"\nuser: admin\n", "user: admin"},
		{"YAML single-quoted value over lines", "auth:\n  password: 'prefix\n\n    TAILSECRET'\n  user: admin\n", "  user: admin"},
		{"YAML plain value over lines", "password: prefix\n  TAILSECRET\nuser: admin\n", "user: admin"},
		{"YAML mapping below a secret key", "password:\n  value: TAILSECRET\nuser: admin\n", "user: admin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _ := NewScrubber(nil).Scrub([]byte(tt.in))
			if bytes.Contains(out, []byte("TAILSECRET")) || !bytes.Contains(out, []byte(redacted)) {
				t.Errorf("Scrub(%q) = %q, want the whole value redacted", tt.in, out)
			}
			if !bytes.Contains(out, []byte(tt.keep)) {
				t.Errorf("Scrub(%q) = %q, want %q kept", tt.in, out, tt.keep)
			}
		})
	}
}

func TestScrubReplacesAnObjectValueWithAString(t *testing.T) {
	pretty, err := json.MarshalIndent(map[string]any{
		"registerAdmin": map[string]any{"password": map[string]any{"enabled": true, "value": "TAILSECRET"}, "username": "admin"},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	escaped, err := json.Marshal(`{"privateKey":{"value":"TAILSECRET","brace":"}"},"user":"admin"}`)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct{ name, in, want string }{
		{"compact", `{"privateKey":{"algorithm":"ECDSA","value":["TAILSECRET"]},"user":"admin"}`, `{"privateKey":"<redacted>","user":"admin"}`},
		{"pretty", string(pretty), ""},
		{"escaped", `{"log":` + string(escaped) + `}`, `{"log":"{\"privateKey\":\"<redacted>\",\"user\":\"admin\"}"}`},
		{"YAML flow", "password: {value: TAILSECRET}\nuser: admin\n", "password: \"<redacted>\"\nuser: admin\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _ := NewScrubber(nil).Scrub([]byte(tt.in))
			if bytes.Contains(out, []byte("TAILSECRET")) {
				t.Errorf("Scrub(%q) = %q, want the object redacted", tt.in, out)
			}
			if tt.want != "" && string(out) != tt.want {
				t.Errorf("Scrub(%q) = %q, want %q", tt.in, out, tt.want)
			}
			if tt.name != "YAML flow" && !json.Valid(out) {
				t.Errorf("Scrub(%q) = %q, which is not valid JSON", tt.in, out)
			}
			if again, n := NewScrubber(nil).Scrub(out); n != 0 || !bytes.Equal(again, out) {
				t.Errorf("a second pass changed %q to %q", out, again)
			}
		})
	}
}

func TestScrubRedactsTextAfterABracketValue(t *testing.T) {
	for _, in := range []string{
		"password: {noop}S3CRET\n", "PASSWORD={bcrypt}S3CRET\n", "spring.datasource.password={noop}S3CRET\n",
		"login token=[]S3CRET done", `{"password":{"a":1}S3CRET}`,
	} {
		if out, _ := NewScrubber(nil).Scrub([]byte(in)); bytes.Contains(out, []byte("S3CRET")) {
			t.Errorf("Scrub(%q) = %q, want the text after the bracket redacted", in, out)
		}
	}
}

func TestScrubRedactsAnUnclosedBracketValueToTheEnd(t *testing.T) {
	in := "INFO before kept\nERROR login password=[ failed\n" + strings.Repeat("INFO next line\n", 50)
	out, _ := NewScrubber(nil).Scrub([]byte(in))
	if want := "INFO before kept\nERROR login password=<redacted>"; string(out) != want {
		t.Errorf("Scrub(%q) = %q, want %q", in, out, want)
	}
}

func TestScrubQuotedValuesInLinearTime(t *testing.T) {
	// Every quoted value closes on the next line, and every line below it is indented further: looking for the closing
	// quote must not read the lines past it.
	var in strings.Builder
	const values = 2000
	for i := range values {
		in.WriteString(strings.Repeat(" ", 2*i) + "password: \"a\n" + strings.Repeat(" ", 2*i+1) + "\"\n")
	}
	lines := 0
	saved := nextLine
	nextLine = func(b []byte, eol, keyColumn int) (int, bool) {
		lines++
		return saved(b, eol, keyColumn)
	}
	t.Cleanup(func() { nextLine = saved })
	out, _ := NewScrubber(nil).Scrub([]byte(in.String()))
	if lines > 4*values {
		t.Errorf("%d lines read for %d quoted values", lines, values)
	}
	if bytes.Count(out, []byte(`"<redacted>"`)) != values {
		t.Errorf("not every quoted value was redacted")
	}
}

func TestScrubKeepsTheLinesBelowAnAssignment(t *testing.T) {
	in := "TOKEN=abc123xyz\n  at com.example.Main(Main.java:10)\n"
	out, _ := NewScrubber(nil).Scrub([]byte(in))
	if want := "TOKEN=<redacted>\n  at com.example.Main(Main.java:10)\n"; string(out) != want {
		t.Errorf("Scrub(%q) = %q, want %q", in, out, want)
	}
}

func TestScrubRedactsTheWholeCookieHeader(t *testing.T) {
	tests := []struct{ in, want string }{
		{`Cookie: session="opaque-tok-123"; theme=dark`, `Cookie: <redacted>`},
		{"Set-Cookie: session=\"opaque-tok-123\"; Path=/\nnext", "Set-Cookie: <redacted>\nnext"},
		{`{"Cookie":"session=\"opaque-tok-123\"; theme=dark","user":"admin"}`, `{"Cookie":"<redacted>","user":"admin"}`},
		{`{"Set-Cookie":["session=\"opaque-tok-123\"; Path=/"],"user":"admin"}`, `{"Set-Cookie":"<redacted>","user":"admin"}`},
		{`map[Cookie:[session="opaque-tok-123"] User:[admin]]`, `map[Cookie:"<redacted>" User:[admin]]`},
	}
	for _, tt := range tests {
		if out, _ := NewScrubber(nil).Scrub([]byte(tt.in)); string(out) != tt.want {
			t.Errorf("Scrub(%q) = %q, want %q", tt.in, out, tt.want)
		}
	}
}

func TestScrubSkipsSingleQuotedStringsInABracketValue(t *testing.T) {
	for _, in := range []string{"password: {value: 'prefix}TAILSECRET'}\n", "password: {value: 'it''s}TAILSECRET'}\n",
		"password: {value: 'x}, more: TAILSECRET'}\n"} {
		if out, _ := NewScrubber(nil).Scrub([]byte(in)); bytes.Contains(out, []byte("TAILSECRET")) {
			t.Errorf("Scrub(%q) = %q, want the whole value redacted", in, out)
		}
	}
}

func TestScrubReplacesAJSONScalarWithAString(t *testing.T) {
	tests := []struct{ in, want string }{
		{`{"pin":1234,"user":"admin"}`, `{"pin":"<redacted>","user":"admin"}`},
		{`{"token": null, "user": "admin"}`, `{"token": "<redacted>", "user": "admin"}`},
		{`{"log":"{\"pin\":-12.5e3}"}`, `{"log":"{\"pin\":\"<redacted>\"}"}`},
	}
	for _, tt := range tests {
		if out, _ := NewScrubber(nil).Scrub([]byte(tt.in)); string(out) != tt.want {
			t.Errorf("Scrub(%q) = %q, want %q", tt.in, out, tt.want)
		}
	}
}

func TestScrubCookiesInLinearTime(t *testing.T) {
	inputs := []string{
		`{"reqs":[` + strings.Repeat(`{"Cookie":"sid=abc","path":"/x"},`, 2000) + `{}]}`,
		strings.Repeat(`"cookie=a "`, 2000),
		strings.Repeat(`{"Cookie":["sid=abc"],"path":"/x"},`, 2000),
	}
	for _, in := range inputs {
		read := 0
		saved := lineEnd
		lineEnd = func(b []byte, from int) int {
			end := saved(b, from)
			read += end - from
			return end
		}
		NewScrubber(nil).Scrub([]byte(in))
		lineEnd = saved
		if read > 4*len(in) {
			t.Errorf("%d bytes read to find line ends in %d bytes of %.40q", read, len(in), in)
		}
	}
}

func TestScrubEndsACookieValueWithItsString(t *testing.T) {
	tests := []struct{ in, want string }{
		{`{"msg":"Cookie: a=1","user":"keep","n":1}`, `{"msg":"Cookie: <redacted>","user":"keep","n":1}`},
		{`time=1 msg="got Cookie: a=1" user=keep`, `time=1 msg="got Cookie: <redacted>" user=keep`},
		{`{"msg":"{\"x\":\"Cookie: a=1\",\"user\":\"keep\"}"}`, `{"msg":"{\"x\":\"Cookie: <redacted>\",\"user\":\"keep\"}"}`},
		{`Cookie: session="opaque-tok-123"; theme=dark`, `Cookie: <redacted>`},
	}
	for _, tt := range tests {
		if out, _ := NewScrubber(nil).Scrub([]byte(tt.in)); string(out) != tt.want {
			t.Errorf("Scrub(%q) = %q, want %q", tt.in, out, tt.want)
		}
	}
}

func TestScrubRedactsBracketValuesWithinALine(t *testing.T) {
	tests := []struct{ in, want string }{
		{`level=info password={"v":"S3CRET"} msg=ok`, `level=info password="<redacted>" msg=ok`},
		{`level=info token=[S3CRET, S3CRET2] msg=ok`, `level=info token="<redacted>" msg=ok`},
		{"level=info password=[S3CRET, S3CRET2 msg=ok\nnext", "level=info password=<redacted>"},
	}
	for _, tt := range tests {
		if out, _ := NewScrubber(nil).Scrub([]byte(tt.in)); string(out) != tt.want {
			t.Errorf("Scrub(%q) = %q, want %q", tt.in, out, tt.want)
		}
	}
}

func TestScrubRedactsACookieCollectionWhole(t *testing.T) {
	for _, in := range []string{
		"cookie: [\n  sid=S3CRET]", `{"Cookie":["a=1","b=S3CRET"]}`, `Cookie: ["a=1", "b=S3CRET"]`,
		`{"Set-Cookie":["session=first-S3CRET","refresh=second-S3CRET"]}`,
		`{"log":"{\"Cookie\":[\"a=first-S3CRET\",\"b=second-S3CRET\"]}"}`,
		`{"log":"{\"Set-Cookie\":[\"session=first-S3CRET\",\"refresh=second-S3CRET\"]}"}`,
	} {
		if out, _ := NewScrubber(nil).Scrub([]byte(in)); bytes.Contains(out, []byte("S3CRET")) {
			t.Errorf("Scrub(%q) = %q, want the whole collection redacted", in, out)
		}
	}
}

func TestScrubMeasuresAnUnclosedCollectionOnce(t *testing.T) {
	// Every collection is open to the end of the input, so each one measured scans the rest of it: only the first may be.
	var stairs strings.Builder
	for i := range 2000 {
		stairs.WriteString(strings.Repeat(" ", i) + "cookie: [a\n")
	}
	inputs := map[string]string{
		"one line":  strings.Repeat(`Cookie: [a" `, 2000),
		"staircase": stairs.String(),
	}
	for name, in := range inputs {
		if spans := cookieSpans([]byte(in)); len(spans) != 1 {
			t.Errorf("%s: %d cookie values measured, want only the first", name, len(spans))
		}
		if spans := keyValueSpans([]byte(strings.ReplaceAll(in, "ookie", "token"))); len(spans) > 1 {
			t.Errorf("%s: %d values measured, want only the first", name, len(spans))
		}
	}
}

func TestScrubRedactsTheLinesOfABracketThatClosesBelow(t *testing.T) {
	for _, in := range []string{"x token=[a\n  b] S3CRET\nnext", "x password: {a\n  b} S3CRET\nnext", `Cookie: x"S3CRET`} {
		out, _ := NewScrubber(nil).Scrub([]byte(in))
		if bytes.Contains(out, []byte("S3CRET")) || bytes.Contains(out, []byte("b]")) || bytes.Contains(out, []byte("b}")) {
			t.Errorf("Scrub(%q) = %q, want the whole value redacted", in, out)
		}
	}
}

func TestScrubRedactsEveryValueOfAnAuthorizationList(t *testing.T) {
	for _, in := range []string{
		`{"Authorization":["Basic first-credential","Basic second-credential"]}`,
		`map[Authorization:[Basic first-credential Basic second-credential]]`,
		`{"Proxy-Authorization":["Basic first-credential","Basic second-credential"]}`,
		`{"log":"{\"Authorization\":[\"Basic first-credential\",\"Basic second-credential\"]}"}`,
	} {
		if out, _ := NewScrubber(nil).Scrub([]byte(in)); bytes.Contains(out, []byte("credential")) {
			t.Errorf("Scrub(%q) = %q, want every credential redacted", in, out)
		}
	}
}

func TestScrubRedactsAnIndentlessSequenceOfASecretKey(t *testing.T) {
	tests := []struct{ in, want string }{
		{"credentials:\n- FIRSTSECRET\n- SECONDSECRET\nuser: admin\n", "credentials: <redacted>\nuser: admin\n"},
		{"auth:\n  credentials:\n  - FIRSTSECRET\n  -\n    nested: SECONDSECRET\n  user: admin\n", "auth:\n  credentials: <redacted>\n  user: admin\n"},
	}
	for _, tt := range tests {
		if out, _ := NewScrubber(nil).Scrub([]byte(tt.in)); string(out) != tt.want {
			t.Errorf("Scrub(%q) = %q, want %q", tt.in, out, tt.want)
		}
	}
}

func TestScrubTakesBackslashesLiterallyInYAMLSingleQuotes(t *testing.T) {
	in := `password: 'prefix\''TAILSECRET'` + "\nuser: admin\n"
	if out, _ := NewScrubber(nil).Scrub([]byte(in)); string(out) != "password: '<redacted>'\nuser: admin\n" {
		t.Errorf("Scrub(%q) = %q, want the whole value redacted", in, out)
	}
}

func TestScrubRedactsADigestWithAnEscapedQuote(t *testing.T) {
	plain := `Authorization: Digest username="bo\"b", realm="x", nonce="n1", response="6629fae49393a05397450978507c4ef1"`
	encoded, err := json.Marshal(map[string]string{"Authorization": plain[len("Authorization: "):], "user": "admin"})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{plain, string(encoded)} {
		out, _ := NewScrubber(nil).Scrub([]byte(in))
		if bytes.Contains(out, []byte("6629fae49393a05397450978507c4ef1")) {
			t.Errorf("Scrub(%q) = %q, want the response redacted", in, out)
		}
		if in != plain && (!json.Valid(out) || !bytes.Contains(out, []byte(`"user":"admin"`))) {
			t.Errorf("Scrub(%q) = %q, want valid JSON that keeps the user", in, out)
		}
	}
}

func TestScrubMeasuresTheIndentOfAQuotedKeyFromItsQuote(t *testing.T) {
	tests := []struct{ in, want string }{
		{"\"password\": |\n FIRSTSECRET\n SECONDSECRET\nuser: admin\n", "\"password\": <redacted>\nuser: admin\n"},
		{"'credentials':\n- FIRSTSECRET\n- SECONDSECRET\nuser: admin\n", "'credentials': <redacted>\nuser: admin\n"},
	}
	for _, tt := range tests {
		if out, _ := NewScrubber(nil).Scrub([]byte(tt.in)); string(out) != tt.want {
			t.Errorf("Scrub(%q) = %q, want %q", tt.in, out, tt.want)
		}
	}
}

func TestScrubRedactsADigestInJSONEscapedTwice(t *testing.T) {
	in := `{"msg":"{\"Authorization\":\"Digest username=\\\"u\\\", response=\\\"S3CRETRESP\\\"\",\"u\":\"keep\"}"}`
	out, _ := NewScrubber(nil).Scrub([]byte(in))
	if bytes.Contains(out, []byte("S3CRETRESP")) || !bytes.Contains(out, []byte(`\"u\":\"keep\"`)) || !json.Valid(out) {
		t.Errorf("Scrub(%q) = %q, want the response redacted, the user kept and valid JSON", in, out)
	}
}

func TestScrubRedactsAnAuthorizationWithoutAScheme(t *testing.T) {
	if out, _ := NewScrubber(nil).Scrub([]byte("authorization: S3CRETS3CRET\n")); bytes.Contains(out, []byte("S3CRET")) {
		t.Errorf("the credential survived in %q", out)
	}
}

func TestScrubFindsSecretKeysThatAreKnownValues(t *testing.T) {
	s := NewScrubber([][]byte{[]byte("password"), []byte("Authorization")})
	for _, in := range []string{`{"password":"unlisted-credential-123"}`, `Authorization: Bearer unlisted-credential-123`} {
		if out, _ := s.Scrub([]byte(in)); bytes.Contains(out, []byte("unlisted-credential-123")) {
			t.Errorf("Scrub(%q) = %q, want the value redacted", in, out)
		}
	}
}

func TestScrubCoversAKnownValueThatAPatternPartlyCovers(t *testing.T) {
	for _, known := range []string{"Kn0wnHead password=abc Kn0wnTail", "Kn0wnHead Bearer abcdefgh123 Kn0wnTail"} {
		s := NewScrubber([][]byte{[]byte(known)})
		out, _ := s.Scrub([]byte("line " + known + " end"))
		for _, part := range []string{"Kn0wnHead", "Kn0wnTail", "abc"} {
			if bytes.Contains(out, []byte(part)) {
				t.Errorf("Scrub kept %q of the known value: %q", part, out)
			}
		}
	}
}

func TestScrubRedactsAShortKnownValueAsAWord(t *testing.T) {
	s := NewScrubber([][]byte{[]byte("hunter2")})
	for _, in := range []string{"connected with hunter2 ok", "auth " + base64.StdEncoding.EncodeToString([]byte("hunter2")) + " ok"} {
		if out, _ := s.Scrub([]byte(in)); bytes.Contains(out, []byte("hunter2")) || bytes.Contains(out, []byte("aHVudGVyMg")) {
			t.Errorf("Scrub(%q) = %q, want the value redacted", in, out)
		}
	}
	for _, in := range []string{"the word hunter2x stays", "a-hunter2 b_hunter2 hunter29"} {
		if out, n := s.Scrub([]byte(in)); n != 0 {
			t.Errorf("Scrub(%q) = %q, want it unchanged", in, out)
		}
	}
}

func TestScrubRedactsAKnownValueInJSONEscapedTwice(t *testing.T) {
	known := `pa"ss\wo<rd`
	inner, _ := json.Marshal(map[string]string{"msg": "login " + known})
	outer, _ := json.Marshal(map[string]string{"annotation": string(inner)})
	out, _ := NewScrubber([][]byte{[]byte(known)}).Scrub(outer)
	if bytes.Contains(out, []byte("ss")) || !json.Valid(out) {
		t.Errorf("Scrub(%s) = %s, want the value redacted", outer, out)
	}
}

func TestScrubRedactsASequenceAfterAComment(t *testing.T) {
	in := "credentials: # connection credentials\n- FIRSTSECRET\n- SECONDSECRET\nuser: admin"
	out, _ := NewScrubber(nil).Scrub([]byte(in))
	if bytes.Contains(out, []byte("SECRET")) || !bytes.Contains(out, []byte("user: admin")) {
		t.Errorf("Scrub(%q) = %q, want the sequence redacted", in, out)
	}
}

func TestScrubRedactsAKeyInJSONEmbeddedTwice(t *testing.T) {
	inner, _ := json.Marshal(map[string]string{"msg": `{"password":"unlisted-credential-123","u":"keep"}`})
	outer, _ := json.Marshal(map[string]string{"annotation": string(inner)})
	out, _ := NewScrubber(nil).Scrub(outer)
	if bytes.Contains(out, []byte("unlisted-credential-123")) || !bytes.Contains(out, []byte("keep")) || !json.Valid(out) {
		t.Errorf("Scrub(%s) = %s, want the value redacted in valid JSON", outer, out)
	}
}

func TestScrubRedactsAContinuationAfterACommentLine(t *testing.T) {
	in := "credentials:\n# client configuration\n  value: UNLISTED-CREDENTIAL-123\nuser: admin"
	out, _ := NewScrubber(nil).Scrub([]byte(in))
	if bytes.Contains(out, []byte("UNLISTED")) || !bytes.Contains(out, []byte("user: admin")) {
		t.Errorf("Scrub(%q) = %q, want the value redacted", in, out)
	}
}

func TestScrubRedactsAJSONValueAcrossANewline(t *testing.T) {
	for _, in := range []string{
		"{\n  \"password\":\n  \"UNLISTED-CREDENTIAL-123\",\n  \"u\": \"keep\"\n}",
		"{\n  \"password\"\n  : \"UNLISTED-CREDENTIAL-123\",\n  \"u\": \"keep\"\n}",
	} {
		out, _ := NewScrubber(nil).Scrub([]byte(in))
		if bytes.Contains(out, []byte("UNLISTED")) || !bytes.Contains(out, []byte("keep")) || !json.Valid(out) {
			t.Errorf("Scrub(%q) = %q, want the value redacted in valid JSON", in, out)
		}
	}
}

func TestScrubRedactsAJSONNonStringValueOnTheNextLine(t *testing.T) {
	for _, value := range []string{"98765", "-1.5e3", "true", "null", `{"v": "UNLISTED"}`, `["UNLISTED", 98765]`} {
		in := "{\n  \"password\":\n  " + value + ",\n  \"u\": \"keep\"\n}"
		out, _ := NewScrubber(nil).Scrub([]byte(in))
		if bytes.Contains(out, []byte(value)) || !bytes.Contains(out, []byte(`"<redacted>"`)) ||
			!bytes.Contains(out, []byte("keep")) || !json.Valid(out) {
			t.Errorf("Scrub(%q) = %q, want the value redacted in valid JSON", in, out)
		}
	}
}

func TestScrubRedactsAJSONCollectionWhateverItsIndentation(t *testing.T) {
	for _, in := range []string{
		"{\"credentials\":[\n\"FIRSTSECRET\",\n\"SECONDSECRET\"\n],\"user\":\"admin\"}",
		"{\"credentials\":{\n\"a\":\"FIRSTSECRET\",\n\"b\":\"SECONDSECRET\"\n},\"user\":\"admin\"}",
		"{\n\t\"credentials\": [\n\t\"FIRSTSECRET\",\n\t\"SECONDSECRET\"\n\t],\n\t\"user\": \"admin\"\n}",
		"{\n\t\"credentials\": {\n\t\"a\": \"FIRSTSECRET\",\n\t\"b\": {\"c\": \"SECONDSECRET\"}\n\t},\n\t\"user\": \"admin\"\n}",
	} {
		out, _ := NewScrubber(nil).Scrub([]byte(in))
		if bytes.Contains(out, []byte("SECRET")) || !bytes.Contains(out, []byte("admin")) || !json.Valid(out) {
			t.Errorf("Scrub(%q) = %q, want the collection redacted in valid JSON", in, out)
		}
	}
}

func TestScrubRedactsAMultiLineHeaderListInJSON(t *testing.T) {
	for _, header := range []string{"Cookie", "Set-Cookie", "Authorization", "Proxy-Authorization"} {
		for _, in := range []string{
			"{\"" + header + "\":[\n\"session=FIRSTSECRET\",\n\"refresh=SECONDSECRET\"\n],\"user\":\"admin\"}",
			"{\n\t\"" + header + "\": [\n\t\"Bearer FIRSTSECRET\",\n\t\"Basic SECONDSECRET\"\n\t],\n\t\"user\": \"admin\"\n}",
		} {
			out, _ := NewScrubber(nil).Scrub([]byte(in))
			if bytes.Contains(out, []byte("SECRET")) || !bytes.Contains(out, []byte("admin")) || !json.Valid(out) {
				t.Errorf("Scrub(%q) = %q, want the list redacted in valid JSON", in, out)
			}
		}
	}
}

func TestScrubRedactsACookieInJSONEmbeddedTwice(t *testing.T) {
	for _, header := range []string{"Cookie", "Set-Cookie"} {
		inner, _ := json.Marshal(map[string]string{"msg": `{"` + header + `":"session=UNLISTED-CREDENTIAL-123","u":"keep"}`})
		outer, _ := json.Marshal(map[string]string{"annotation": string(inner)})
		out, _ := NewScrubber(nil).Scrub(outer)
		if bytes.Contains(out, []byte("UNLISTED")) || !bytes.Contains(out, []byte("keep")) || !json.Valid(out) {
			t.Errorf("Scrub(%s) = %s, want the cookie redacted in valid JSON", outer, out)
		}
	}
}

func TestScrubRedactsAJSONCollectionPastTheBracketLimit(t *testing.T) {
	in := "{\"credentials\": [\n\"" + strings.Repeat("a", 66000) + "\",\n\"UNLISTED-TWO\"\n],\n\"user\": \"admin\"}"
	out, _ := NewScrubber(nil).Scrub([]byte(in))
	if bytes.Contains(out, []byte("UNLISTED")) || !bytes.Contains(out, []byte("admin")) || !json.Valid(out) {
		t.Errorf("Scrub kept the second item or broke the JSON: %q", out[max(0, len(out)-200):])
	}
}

func TestScrubRedactsAJSONCollectionPastTheLineLimitToTheEnd(t *testing.T) {
	items := strings.Repeat("\"READSECRET\",\n", jsonCollectionLines+10)
	in := "{\"credentials\": [\n" + items + "\"LAST\"\n],\n\"user\": \"admin\"}"
	out, _ := NewScrubber(nil).Scrub([]byte(in))
	if bytes.Contains(out, []byte("READSECRET")) || bytes.Contains(out, []byte("LAST")) {
		t.Errorf("Scrub kept an item past the line limit: %q", out[max(0, len(out)-200):])
	}
}

func TestScrubRedactsYAMLCookieListsAndBlockScalars(t *testing.T) {
	for _, header := range []string{"Cookie", "Set-Cookie", "cookie", "set-cookie"} {
		for _, in := range []string{
			header + ":\n- session=FIRSTSECRET\n- refresh=SECONDSECRET\nuser: admin",
			header + ": |\n  session=FIRSTSECRET\n  refresh=SECONDSECRET\nuser: admin",
		} {
			out, _ := NewScrubber(nil).Scrub([]byte(in))
			if bytes.Contains(out, []byte("SECRET")) || !bytes.Contains(out, []byte("user: admin")) {
				t.Errorf("Scrub(%q) = %q, want the cookies redacted", in, out)
			}
		}
	}
	for _, in := range []string{"cookie_policy: strict", "cookieDomain: example.com"} {
		if out, n := NewScrubber(nil).Scrub([]byte(in)); n != 0 {
			t.Errorf("Scrub(%q) = %q, want it unchanged", in, out)
		}
	}
}

func TestScrubRedactsAValueWhoseEndItCannotTellToTheEnd(t *testing.T) {
	for name, in := range map[string]string{
		"unclosed JSON collection":    "{\"password\": [\n\"a\",\n",
		"unclosed YAML collection":    "password: [a\nnext: b\n",
		"unclosed quote":              "password: \"abc\nnext: b\n",
		"unclosed escaped quote":      "{\\\"password\\\":\\\"abc\nnext\n",
		"unclosed cookie quote":       "Cookie: \"sid=abc\nnext\n",
		"unclosed cookie value quote": "Cookie: sid=\"abc\nnext\n",
		"unclosed digest string":      "x \"Digest username=abc\nnext\n",
	} {
		in += "UNLISTED-AFTER-THE-LIMIT\n"
		out, _ := NewScrubber(nil).Scrub([]byte(in))
		if bytes.Contains(out, []byte("UNLISTED")) {
			t.Errorf("%s: Scrub(%q) = %q", name, in, out)
		}
	}
}

func TestScrubRedactsACookieListAfterAComment(t *testing.T) {
	for _, header := range []string{"Cookie", "Set-Cookie"} {
		in := header + ": # sent cookies\n- session=FIRSTSECRET\n- refresh=SECONDSECRET\nuser: admin"
		out, _ := NewScrubber(nil).Scrub([]byte(in))
		if bytes.Contains(out, []byte("SECRET")) || !bytes.Contains(out, []byte("user: admin")) {
			t.Errorf("Scrub(%q) = %q, want the list redacted", in, out)
		}
	}
}

func TestScrubRedactsABlockValueAfterNodeProperties(t *testing.T) {
	for _, key := range []string{"credentials", "Cookie"} {
		for _, value := range []string{
			" &creds\n- FIRSTSECRET\n- SECONDSECRET",
			" !!seq\n- FIRSTSECRET\n- SECONDSECRET",
			" &creds !!seq\n- FIRSTSECRET\n- SECONDSECRET",
			" &creds # the credentials\n- FIRSTSECRET\n- SECONDSECRET",
			" !!str |\n  FIRSTSECRET\n  SECONDSECRET",
		} {
			in := key + ":" + value + "\nuser: admin"
			out, _ := NewScrubber(nil).Scrub([]byte(in))
			if bytes.Contains(out, []byte("SECRET")) || !bytes.Contains(out, []byte("user: admin")) {
				t.Errorf("Scrub(%q) = %q, want the value redacted", in, out)
			}
		}
	}
}

func TestScrubRedactsAHeaderObject(t *testing.T) {
	for _, header := range []string{"Cookie", "Set-Cookie", "Authorization", "Proxy-Authorization"} {
		plain := `{"` + header + `":{"a":"UNLISTED-ONE","b":"UNLISTED-TWO"},"user":"admin"}`
		embedded, _ := json.Marshal(map[string]string{"msg": plain})
		for _, in := range []string{plain, string(embedded)} {
			out, _ := NewScrubber(nil).Scrub([]byte(in))
			if bytes.Contains(out, []byte("UNLISTED")) || !bytes.Contains(out, []byte("admin")) || !json.Valid(out) {
				t.Errorf("Scrub(%s) = %s, want the object redacted in valid JSON", in, out)
			}
		}
	}
}

func TestScrubDecodesTheEscapesOfAQuotedKey(t *testing.T) {
	for _, plain := range []string{
		`{"pass\u0077ord":"UNLISTED-ONE","u":"keep"}`,
		`{"Co\u006fkie":"session=UNLISTED-ONE","u":"keep"}`,
		`{"api\u005fkey":"UNLISTED-ONE","u":"keep"}`,
	} {
		nested, _ := json.Marshal(map[string]string{"msg": plain})
		for _, in := range []string{plain, string(nested)} {
			out, _ := NewScrubber(nil).Scrub([]byte(in))
			if bytes.Contains(out, []byte("UNLISTED")) || !bytes.Contains(out, []byte("keep")) || !json.Valid(out) {
				t.Errorf("Scrub(%s) = %s, want the value redacted in valid JSON", in, out)
			}
		}
	}
}

func TestScrubRedactsTheContinuationLinesOfACookie(t *testing.T) {
	for _, header := range []string{"Cookie", "Set-Cookie"} {
		in := header + ": session=FIRSTSECRET;\n  refresh=SECONDSECRET\nuser: admin"
		out, _ := NewScrubber(nil).Scrub([]byte(in))
		if bytes.Contains(out, []byte("SECRET")) || !bytes.Contains(out, []byte("user: admin")) {
			t.Errorf("Scrub(%q) = %q, want both cookies redacted", in, out)
		}
	}
	in := `{"msg":"Cookie: session=FIRSTSECRET"}` + "\n  user: admin"
	if out, _ := NewScrubber(nil).Scrub([]byte(in)); !bytes.Contains(out, []byte("user: admin")) {
		t.Errorf("Scrub(%q) = %q, want the line after the string kept", in, out)
	}
}

func TestScrubCommentedKeysInLinearTime(t *testing.T) {
	// Every line is a commented key whose value may go on below it: looking for its next line must not read the whole
	// run of comments after it.
	const keys = 2000
	for _, line := range []string{"# password: a\n", "# password:\n", "# Cookie: a\n", "# Cookie:\n"} {
		in := bytes.Repeat([]byte(line), keys)
		lines := 0
		saved := lineEnd
		lineEnd = func(b []byte, from int) int {
			lines++
			return saved(b, from)
		}
		NewScrubber(nil).Scrub(in)
		lineEnd = saved
		if lines > 10*keys {
			t.Errorf("%d lines read for %d keys %q", lines, keys, line)
		}
	}
}

func TestMatchesFindsWhatFindAllFinds(t *testing.T) {
	in := []byte("xCookie: a=1 Cookie: b bearer abcdefgh_bearer abcdefghi digest a=1,digest b=2 Authorization: [x]" +
		"authorization: {y} password=a,token: b \"secret\":\"c\" -----END RSA PRIVATE KEY----- LS0tLS1CRUdJTiBx eyJa.b.c")
	for _, re := range []*regexp.Regexp{
		pemPrivateKeyRe, pemEndRe, authorizationRe, authListRe, bearerRe, cookieRe, base64PEMRe, jwtRe, urlUserinfoRe,
		keyValueRe, digestRe,
	} {
		var got [][]int
		for m := range matches(re, in) {
			got = append(got, m)
		}
		if want := re.FindAllSubmatchIndex(in, -1); !slices.EqualFunc(got, want, slices.Equal) {
			t.Errorf("matches(%s) = %v, want %v", re, got, want)
		}
	}
}

func TestScrubRedactsSecretEnvironmentVariables(t *testing.T) {
	for _, in := range []string{"PGPASSWORD=UNLISTED-ONE", "RABBITMQ_DEFAULT_PASS=UNLISTED-ONE", "export DBPASS=UNLISTED-ONE"} {
		if out, _ := NewScrubber(nil).Scrub([]byte(in)); bytes.Contains(out, []byte("UNLISTED")) {
			t.Errorf("Scrub(%q) = %q, want the value redacted", in, out)
		}
	}
}

func TestScrubRedactsTheBlockOfAKeyAfterALogPrefix(t *testing.T) {
	for _, value := range []string{
		"credentials: |\n  FIRSTSECRET\n  SECONDSECRET",
		"credentials:\n- FIRSTSECRET\n- SECONDSECRET",
		"credentials:\n  - FIRSTSECRET\n  - SECONDSECRET",
		"Cookie: |\n  session=FIRSTSECRET\n  refresh=SECONDSECRET",
		"Cookie: session=FIRSTSECRET;\n  refresh=SECONDSECRET",
		"Set-Cookie:\n- session=FIRSTSECRET\n- refresh=SECONDSECRET",
	} {
		in := "2026-12-14T12:00:00Z INFO " + value + "\nuser: admin"
		out, _ := NewScrubber(nil).Scrub([]byte(in))
		if bytes.Contains(out, []byte("SECRET")) || !bytes.Contains(out, []byte("user: admin")) {
			t.Errorf("Scrub(%q) = %q, want the block redacted", in, out)
		}
	}
	in := "db:\n  password: |\n    FIRSTSECRET\n  user: admin\nport: 5432"
	out, _ := NewScrubber(nil).Scrub([]byte(in))
	if bytes.Contains(out, []byte("SECRET")) || !bytes.Contains(out, []byte("  user: admin\nport: 5432")) {
		t.Errorf("Scrub(%q) = %q, want the sibling keys kept", in, out)
	}
}
