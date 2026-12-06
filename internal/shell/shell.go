// Package shell builds bash command text. Several jobs (blue/green deploys, restarts,
// restores) run generated bash scripts; Quote is Python's shlex.quote exactly, so the
// scripts are byte-identical to what the Python server generated.
package shell

import (
	"regexp"
	"strings"
)

var unsafe = regexp.MustCompile(`[^\w@%+=:,./-]`)

// Quote returns a shell-escaped version of s (shlex.quote). \w here is ASCII-only, like
// Python's re.ASCII flag that shlex uses.
func Quote(s string) string {
	if s == "" {
		return "''"
	}
	if !unsafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// Join quotes each argument and joins them with spaces (shlex.join).
func Join(args ...string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = Quote(a)
	}
	return strings.Join(q, " ")
}

// Split splits a command line like shlex.split (POSIX mode): whitespace separates words,
// single quotes are literal, double quotes allow \" \\ \$ \` escapes, and a backslash
// outside quotes escapes the next character. Unbalanced quotes are an error.
func Split(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		case c == '\\':
			inWord = true
			if i+1 < len(s) {
				i++
				if s[i] != '\n' {
					cur.WriteByte(s[i])
				}
			}
		case c == '\'':
			inWord = true
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, errNoClosing
			}
			cur.WriteString(s[i+1 : i+1+end])
			i += end + 1
		case c == '"':
			inWord = true
			i++
			closed := false
			for ; i < len(s); i++ {
				if s[i] == '"' {
					closed = true
					break
				}
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\\\"$`\n", s[i+1]) >= 0 {
					i++
					if s[i] != '\n' {
						cur.WriteByte(s[i])
					}
					continue
				}
				cur.WriteByte(s[i])
			}
			if !closed {
				return nil, errNoClosing
			}
		default:
			inWord = true
			cur.WriteByte(c)
		}
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out, nil
}

type splitError string

func (e splitError) Error() string { return string(e) }

const errNoClosing = splitError("No closing quotation")
