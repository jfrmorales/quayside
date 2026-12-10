package config

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Problem is a single validation or parsing issue with a precise location.
//
// Location is a dotted path into the document (for example
// "projects.shop.secrets[0].mode") or, for problems found while decoding the
// YAML, "line N".
type Problem struct {
	Location string
	Message  string
}

func (p Problem) String() string {
	if p.Location == "" {
		return p.Message
	}
	return p.Location + ": " + p.Message
}

// Problems is a list of problems. It implements error so that a loader can
// return it directly.
type Problems []Problem

func (ps Problems) Error() string {
	lines := make([]string, len(ps))
	for i, p := range ps {
		lines[i] = p.String()
	}
	return strings.Join(lines, "\n")
}

func (ps *Problems) add(loc, format string, args ...any) {
	*ps = append(*ps, Problem{Location: loc, Message: fmt.Sprintf(format, args...)})
}

var yamlLineErr = regexp.MustCompile(`^line (\d+): (.*)$`)
var unknownField = regexp.MustCompile(`^field (\S+) not found in type `)

// fromYAMLErrors converts the messages of a yaml.TypeError into Problems.
func fromYAMLErrors(msgs []string) Problems {
	var ps Problems
	for _, m := range msgs {
		sub := yamlLineErr.FindStringSubmatch(m)
		if sub == nil {
			ps = append(ps, Problem{Message: m})
			continue
		}
		line, _ := strconv.Atoi(sub[1])
		msg := sub[2]
		if f := unknownField.FindStringSubmatch(msg); f != nil {
			msg = fmt.Sprintf("unknown field %q", f[1])
		}
		ps = append(ps, Problem{Location: fmt.Sprintf("line %d", line), Message: msg})
	}
	return ps
}
