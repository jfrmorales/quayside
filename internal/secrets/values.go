package secrets

import (
	"bytes"
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// MinValueLen is the shortest value returned for redaction. Shorter values
// ("1", "true", "prod") would mask innocent text everywhere.
const MinValueLen = 4

// trivialValues are settings that often sit in an env file next to real
// secrets. They are long enough to pass MinValueLen but reveal nothing, and
// masking them hides ordinary log output.
var trivialValues = map[string]bool{"true": true, "false": true, "null": true, "none": true}

func maskable(v string) bool {
	return len(v) >= MinValueLen && !trivialValues[strings.ToLower(v)]
}

// maxBinaryValueLen bounds what counts as "short text" for binary files.
const maxBinaryValueLen = 4096

// Values extracts the secret values from plaintext, for redaction.
//
//   - dotenv: the VALUE of each KEY=VALUE line (optional "export " prefix,
//     quotes removed, comments ignored).
//   - json / yaml: every leaf string value.
//   - binary: the whole content (trimmed) if it is short valid text.
//
// A multi-line value also contributes each of its lines, since tools often
// print them one at a time. Values shorter than MinValueLen bytes, and
// booleans and nulls, are dropped. The result is deduplicated and sorted longest first.
func Values(format Format, plaintext []byte) []string {
	set := map[string]struct{}{}
	add := func(v string) {
		if maskable(v) {
			set[v] = struct{}{}
		}
		if strings.Contains(v, "\n") {
			for _, l := range strings.Split(v, "\n") {
				if l = strings.TrimSpace(l); maskable(l) {
					set[l] = struct{}{}
				}
			}
		}
	}
	switch format {
	case FormatDotenv:
		for _, v := range dotenvValues(plaintext) {
			add(v)
		}
	case FormatJSON:
		var doc any
		if err := json.Unmarshal(plaintext, &doc); err == nil {
			walkStrings(doc, add)
		}
	case FormatYAML:
		dec := yaml.NewDecoder(bytes.NewReader(plaintext))
		for {
			var doc any
			if err := dec.Decode(&doc); err != nil {
				break // io.EOF, or unparseable: stop rather than guess
			}
			walkStrings(doc, add)
		}
	default:
		// A binary secret is often a dotenv file under a name that does not
		// say so (".env.production"). Mask its values one by one, or a value
		// printed on its own would slip through.
		if utf8.Valid(plaintext) && looksLikeDotenv(plaintext) {
			for _, v := range dotenvValues(plaintext) {
				add(v)
			}
		}
		if len(plaintext) <= maxBinaryValueLen && utf8.Valid(plaintext) && !bytes.ContainsRune(plaintext, 0) {
			add(strings.TrimSpace(string(plaintext)))
		}
	}
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

func walkStrings(v any, add func(string)) {
	switch t := v.(type) {
	case string:
		add(t)
	case []any:
		for _, e := range t {
			walkStrings(e, add)
		}
	case map[string]any:
		for _, e := range t {
			walkStrings(e, add)
		}
	case map[any]any:
		for _, e := range t {
			walkStrings(e, add)
		}
	}
}

// looksLikeDotenv reports whether every non-blank, non-comment line is a
// KEY=VALUE assignment with a shell-style variable name.
func looksLikeDotenv(b []byte) bool {
	seen := false
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, _, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok || !dotenvKeyRe.MatchString(strings.TrimSpace(key)) {
			return false
		}
		seen = true
	}
	return seen
}

var dotenvKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*$`)

func dotenvValues(b []byte) []string {
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		_, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out = append(out, dotenvValue(strings.TrimSpace(val)))
	}
	return out
}

func dotenvValue(v string) string {
	if v == "" {
		return ""
	}
	switch v[0] {
	case '"':
		// Find the closing quote, honouring backslash escapes.
		for i := 1; i < len(v); i++ {
			if v[i] == '\\' {
				i++
				continue
			}
			if v[i] == '"' {
				if u, err := strconv.Unquote(v[:i+1]); err == nil {
					return u
				}
				return v[1:i]
			}
		}
		return v[1:]
	case '\'':
		if i := strings.IndexByte(v[1:], '\''); i >= 0 {
			return v[1 : 1+i]
		}
		return v[1:]
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}
