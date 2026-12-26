package log

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// secretKeys are the parts of a key, in lower case and without _ and -, that say its value is a secret.
var secretKeys = []string{"password", "passwd", "secret", "token", "authorization", "accesskey", "apikey", "credential", "privatekey"}

var separators = strings.NewReplacer("_", "", "-", "")

// maxNesting is how deep text in text is read: JSON in a string, an escape in an escape. Each level reads the text again,
// and a client chooses how many there are.
const maxNesting = 5

// isSecret says whether a key names a secret; for a longer text, whether it contains such a key.
func isSecret(key string) bool {
	key = separators.Replace(strings.ToLower(key))
	for _, part := range secretKeys {
		if strings.Contains(key, part) {
			return true
		}
	}
	return false
}

func maskValue(key, value string) string {
	if isSecret(key) {
		return "***"
	}
	return maskText(value, 0)
}

// maskJSON replaces the value of each secret key, at any depth, and leaves every other byte as it is: the order of the
// keys, a key sent twice, long numbers. It reports false if data is not one JSON value. nested is the level of data.
func maskJSON(data []byte, nested int) ([]byte, bool) {
	if !json.Valid(data) {
		return nil, false
	}
	m := masker{nested: nested, data: data, dec: json.NewDecoder(bytes.NewReader(data))}
	m.value()
	return append(m.out, data[m.done:]...), true
}

type masker struct {
	nested int
	data   []byte
	dec    *json.Decoder // reads data, which is valid JSON, so its errors are not checked
	out    []byte        // data[:done], masked
	done   int
}

func (m *masker) value() {
	start := m.next()
	token, _ := m.dec.Token()
	switch token := token.(type) {
	case json.Delim:
		for m.dec.More() {
			if token == '{' {
				key, _ := m.dec.Token()
				if isSecret(key.(string)) {
					start := m.next()
					var skipped json.RawMessage
					m.dec.Decode(&skipped)
					m.replace(start, "***")
					continue
				}
			}
			m.value()
		}
		m.dec.Token() // the closing bracket
	case string:
		if masked := maskText(token, m.nested+1); masked != token {
			m.replace(start, masked)
		}
	}
}

// next returns where the next value starts.
func (m *masker) next() int {
	i := int(m.dec.InputOffset())
	for strings.IndexByte(" \t\r\n:,", m.data[i]) >= 0 {
		i++
	}
	return i
}

// replace puts a string in the place of the value that starts at start and was just read.
func (m *masker) replace(start int, value string) {
	quoted, _ := json.Marshal(value)
	m.out = append(append(m.out, m.data[m.done:start]...), quoted...)
	m.done = int(m.dec.InputOffset())
}

// name is a key that can be shown: no text, secret or not, hides in it.
var name = regexp.MustCompile(`^[\w.\[\]-]+$`)

// maskText masks the secrets in a string that is itself JSON, a URL or a form. In a URL or a form nothing after the first
// secret is shown: where the secret ends is not known, as the text may have been unescaped already.
func maskText(s string, nested int) string {
	if len(s) > maxBody {
		return omitted(len(s))
	}
	if t := strings.TrimSpace(s); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		if nested < maxNesting {
			if masked, ok := maskJSON([]byte(s), nested); ok {
				return string(masked)
			}
		}
		if mayHide(s) {
			return omitted(len(s))
		}
	}
	start, inForm := 0, false
	for part := range strings.FieldsFuncSeq(s, func(c rune) bool { return c == '?' || c == '&' || c == '#' }) {
		start += strings.Index(s[start:], part)
		// Without =, an escape or a quote, as JSON has, it is text, such as: reset your password. Or it is a path.
		if (inForm || strings.ContainsAny(part, `=%"`)) && mayHide(part) {
			if key, _, found := strings.Cut(part, "="); found && name.MatchString(key) {
				return s[:start] + key + "=***"
			}
			return s[:start] + "***"
		}
		start += len(part)
		inForm = inForm || strings.Contains(part, "=")
	}
	return s
}

// mayHide says whether s may contain the key of a secret, escaped or not.
func mayHide(s string) bool {
	for range maxNesting {
		if isSecret(s) || strings.Contains(s, `\u`) { // a JSON escape
			return true
		}
		unescaped := unescape(s)
		if unescaped == s {
			return false
		}
		s = unescaped
	}
	return true
}

// unescape replaces each %XX. Unlike url.QueryUnescape it leaves a % that is no escape, which must not hide the others.
func unescape(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if b, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				out = append(out, byte(b))
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return string(out)
}
