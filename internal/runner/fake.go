package runner

import (
	"strings"
	"sync"
)

// Fake is a Runner for tests: it records every command and answers from a list of
// rules, first match wins. A command no rule matches succeeds with empty output.
type Fake struct {
	mu    sync.Mutex
	Calls []Cmd
	rules []fakeRule
}

type fakeRule struct {
	prefix string
	result Result
}

// On makes commands whose space-joined argv starts with prefix return result.
func (f *Fake) On(prefix string, result Result) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = append(f.rules, fakeRule{prefix, result})
	return f
}

// Run implements Runner.
func (f *Fake) Run(c Cmd) Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, c)
	line := strings.Join(c.Argv, " ")
	for _, r := range f.rules {
		if strings.HasPrefix(line, r.prefix) {
			return r.result
		}
	}
	return Result{}
}

// Lines returns every recorded command as a space-joined string.
func (f *Fake) Lines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.Calls))
	for i, c := range f.Calls {
		out[i] = strings.Join(c.Argv, " ")
	}
	return out
}

// Install makes f the Default runner and returns a function restoring the old one.
func (f *Fake) Install() func() {
	old := Default
	Default = f
	return func() { Default = old }
}
