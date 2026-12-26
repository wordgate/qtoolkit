package log

import (
	"bytes"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

// secretKeys are the parts of a key, in lower case and without _ and -, that say its value is a secret.
var secretKeys = []string{"password", "passwd", "secret", "token", "authorization", "accesskey", "apikey", "credential", "privatekey"}

var separators = strings.NewReplacer("_", "", "-", "")

// isSecret says whether a key names a secret; for a longer text, whether it may contain such a key.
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
	return maskText(value)
}

// maskJSON replaces the value of each secret key, at any depth, and leaves every other byte as it is: the order of the
// keys, a key sent twice, long numbers. It reports false if data is not one JSON value.
func maskJSON(data []byte) ([]byte, bool) {
	if !json.Valid(data) {
		return nil, false
	}
	m := masker{data: data, dec: json.NewDecoder(bytes.NewReader(data))}
	m.value()
	return append(m.out, data[m.done:]...), true
}

type masker struct {
	data []byte
	dec  *json.Decoder // reads data, which is valid JSON, so its errors are not checked
	out  []byte        // data[:done], masked
	done int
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
		if masked := maskText(token); masked != token {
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

var parameter = regexp.MustCompile(`([^\s?&#=]+)=([^\s&#]+)`)

// maskText masks the secrets in a string that is itself JSON, a URL or a form.
func maskText(s string) string {
	if t := strings.TrimSpace(s); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		if masked, ok := maskJSON([]byte(s)); ok {
			return string(masked)
		}
		if isSecret(s) {
			return omitted(len(s))
		}
	}
	return parameter.ReplaceAllStringFunc(s, func(pair string) string {
		key, value, _ := strings.Cut(pair, "=")
		if name, err := url.QueryUnescape(key); err == nil && isSecret(name) {
			return key + "=***"
		}
		// A URL inside a URL, escaped or not, such as ?next=%2Fa%3Ftoken%3D1.
		inner, err := url.QueryUnescape(value)
		if err != nil {
			inner = value
		}
		masked := maskText(inner)
		if masked == inner {
			return pair
		}
		if inner != value {
			masked = url.QueryEscape(masked)
		}
		return key + "=" + masked
	})
}
