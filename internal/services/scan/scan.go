// Package scan greps project manifests: the Go port of app/services/scan.py.
//
// Two things are looked for in the Dockerfile / docker-compose.yml text (never the build
// context): WebSocket usage, which turns on nginx's Upgrade headers, and the EXPOSEd
// port, which becomes a dockerfile project's container port. The EXPOSE scan is
// stage-aware — the image that runs is the last stage (no --target), so only that stage's
// EXPOSE, or one inherited along its FROM chain, describes it.
package scan

import (
	"regexp"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/pyfmt"
)

var (
	wsRE      = regexp.MustCompile(`(?i)websocket|ws://|socket\.io`)
	commentRE = regexp.MustCompile(`^\s*#`)
	fromRE    = regexp.MustCompile(`(?is)^FROM\s+(.+)$`)
	exposeRE  = regexp.MustCompile(`(?is)^EXPOSE\s+(.+)$`)
)

// UsesWebsocket reports whether manifest text looks like it serves WebSockets.
func UsesWebsocket(text string) bool { return text != "" && wsRE.MatchString(text) }

// instructions joins continuations and drops comment lines (even mid-continuation).
func instructions(text string) []string {
	var logical []string
	pending := ""
	for _, raw := range pyfmt.Splitlines(text) {
		if commentRE.MatchString(raw) {
			continue
		}
		line := strings.TrimSpace(raw)
		if pending != "" {
			line = pending + " " + line
			pending = ""
		}
		if strings.HasSuffix(line, `\`) {
			pending = strings.TrimRightFunc(line[:len(line)-1], isSpace)
			continue
		}
		if line != "" {
			logical = append(logical, line)
		}
	}
	if pending != "" {
		logical = append(logical, pending)
	}
	return logical
}

func isSpace(r rune) bool { return strings.TrimSpace(string(r)) == "" }

type stage struct {
	name  string // lowercased AS label, "" when none
	base  string
	ports []int
}

func stagePorts(arg string) []int {
	var ports []int
	for _, tok := range strings.Fields(arg) {
		port, _, _ := strings.Cut(tok, "/")
		if n, ok := pyfmt.DigitsInt(port); ok {
			ports = append(ports, n)
		}
	}
	return ports
}

func parseStages(text string) []*stage {
	var stages []*stage
	for _, line := range instructions(text) {
		if m := fromRE.FindStringSubmatch(line); m != nil {
			var toks []string
			for _, t := range strings.Fields(m[1]) {
				if !strings.HasPrefix(t, "--") {
					toks = append(toks, t)
				}
			}
			st := &stage{}
			if len(toks) > 0 {
				st.base = strings.ToLower(toks[0])
			}
			if len(toks) >= 3 && strings.ToLower(toks[len(toks)-2]) == "as" {
				st.name = strings.ToLower(toks[len(toks)-1])
			}
			stages = append(stages, st)
			continue
		}
		if m := exposeRE.FindStringSubmatch(line); m != nil && len(stages) > 0 {
			last := stages[len(stages)-1]
			last.ports = append(last.ports, stagePorts(m[1])...)
		}
	}
	return stages
}

// ExposedPort is the first numeric port EXPOSEd by the stage docker build produces,
// following its FROM chain through earlier named stages. 0 when none can be determined
// (no EXPOSE, a build-arg port, or a port inherited from a base image).
func ExposedPort(text string) int {
	if text == "" {
		return 0
	}
	stages := parseStages(text)
	if len(stages) == 0 {
		return 0
	}
	index := len(stages) - 1
	seen := map[int]bool{}
	for index >= 0 && !seen[index] {
		seen[index] = true
		st := stages[index]
		if len(st.ports) > 0 {
			return st.ports[0]
		}
		next := -1
		for i := 0; i < index; i++ {
			if stages[i].name != "" && stages[i].name == st.base {
				next = i
				break
			}
		}
		index = next
	}
	return 0
}
