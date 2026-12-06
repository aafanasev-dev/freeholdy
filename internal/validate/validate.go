// Package validate holds the field validators of app/models/schemas.py whose messages
// clients see verbatim.
package validate

import (
	"fmt"
	"regexp"
	"strings"
)

var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[a-z0-9]$`)

// pyMatch mimics re.match with a trailing `$`, which also matches before one final "\n".
func pyMatch(re *regexp.Regexp, s string) bool {
	return re.MatchString(s) || (strings.HasSuffix(s, "\n") && re.MatchString(s[:len(s)-1]))
}

// Slug checks a project (or compose service) name: a DNS-safe slug, because it becomes a
// subdomain label and part of container names. Like the Python validator it lets any
// single character through.
func Slug(v string) error {
	if pyMatch(slugRE, v) || len([]rune(v)) <= 1 {
		return nil
	}
	var problems []string
	if v != strings.ToLower(v) {
		problems = append(problems, "no uppercase letters")
	}
	if strings.Contains(v, "_") {
		problems = append(problems, "no underscores (use '-')")
	}
	if strings.Contains(v, " ") {
		problems = append(problems, "no spaces (use '-')")
	}
	if strings.HasPrefix(v, "-") || strings.HasSuffix(v, "-") {
		problems = append(problems, "no leading/trailing hyphen")
	}
	detail := fmt.Sprintf("name '%s' is not a valid project name — it must be a DNS-safe slug: "+
		"lowercase letters, digits and hyphens only", v)
	if len(problems) > 0 {
		detail += " (" + strings.Join(problems, "; ") + ")"
	}
	return fmt.Errorf("%s", detail)
}
