package core

// The plugin install wizard: a plugin whose plugin.json says "wizard": true has an
// install.sh that declares its questions (`install.sh questions`, JSON), checks a set of
// answers on the host (`install.sh validate`, answers in ANSWER_<NAME> env vars) and then
// runs its pre phase from those answers without prompting (FH_WIZARD=1). The web UI renders
// the questions as a form, fhcli asks them in the terminal. The full contract is
// plugins/INSTALL_SH.md. Fields share cmd.sh's parameter vocabulary (CmdParam).

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// InstallProtocol is the install wizard protocol version this server speaks.
const InstallProtocol = 1

const (
	installScriptTimeout = 60 * time.Second
	pendingAnswersTTL    = time.Hour
)

// InstallQuestions is what `install.sh questions` prints.
type InstallQuestions struct {
	Protocol int        `json:"protocol"`
	Title    string     `json:"title,omitempty"`
	Intro    string     `json:"intro,omitempty" doc:"Markdown shown above the form."`
	Fields   []CmdParam `json:"fields"`
}

// ParseInstallQuestions decodes and validates `install.sh questions` output.
func ParseInstallQuestions(out string) (*InstallQuestions, error) {
	var q InstallQuestions
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &q); err != nil {
		return nil, fmt.Errorf("install.sh questions did not print valid JSON: %v", err)
	}
	if q.Protocol != InstallProtocol {
		return nil, fmt.Errorf("unsupported install wizard protocol %d (this server speaks %d)", q.Protocol, InstallProtocol)
	}
	if q.Fields == nil {
		q.Fields = []CmdParam{}
	}
	if err := validateParamDecls(q.Fields); err != nil {
		return nil, fmt.Errorf("install.sh questions: %v", err)
	}
	return &q, nil
}

// AnswerEnvName is the environment variable an answer reaches install.sh in.
func AnswerEnvName(field string) string { return "ANSWER_" + strings.ToUpper(field) }

// fieldMessage drops the "parameter 'x' " prefix paramErr adds: a form shows the
// message under the field already.
func fieldMessage(name string, err error) string {
	return strings.TrimPrefix(err.Error(), "parameter '"+name+"' ")
}

// CheckInstallAnswers validates answers against the declared fields. A field the caller
// left out takes its default; a field hidden by show_if is dropped. It returns the
// ANSWER_* environment for install.sh and the per-field errors (empty when all is well).
// An answer for an undeclared field is an error on that name.
func CheckInstallAnswers(fields []CmdParam, answers map[string]any) ([]string, map[string]string) {
	errs := map[string]string{}
	byName := map[string]CmdParam{}
	for _, f := range fields {
		byName[f.Name] = f
	}
	for k := range answers {
		if _, ok := byName[k]; !ok {
			errs[k] = "is not a question of this install"
		}
	}
	// Raw values first (defaults filled), so show_if can look at any field.
	raw := map[string]any{}
	given := map[string]bool{}
	for _, f := range fields {
		if v, ok := answers[f.Name]; ok {
			raw[f.Name], given[f.Name] = v, true
		} else if f.Default != nil {
			raw[f.Name], given[f.Name] = f.Default, true
		}
	}
	shown := map[string]bool{}
	var visible func(f CmdParam, depth int) bool
	visible = func(f CmdParam, depth int) bool {
		if depth > len(fields) {
			return false
		}
		for dep, vals := range f.ShowIf {
			d := byName[dep]
			if !visible(d, depth+1) {
				return false
			}
			loose := d // its value as given: an empty or invalid one simply matches nothing
			loose.Required, loose.Pattern = false, ""
			cur, _, err := paramValue(loose, raw[dep], given[dep])
			if err != nil {
				return false
			}
			match := false
			for _, v := range vals {
				if v == cur {
					match = true
					break
				}
			}
			if !match {
				return false
			}
		}
		return true
	}
	var env []string
	for _, f := range fields {
		if !visible(f, 0) {
			continue
		}
		shown[f.Name] = true
		val, present, err := paramValue(f, raw[f.Name], given[f.Name])
		if err != nil {
			msg := fieldMessage(f.Name, err)
			if strings.HasPrefix(msg, "does not match") && f.Help != "" {
				msg = "is not valid: " + f.Help
			}
			errs[f.Name] = msg
			continue
		}
		if present {
			env = append(env, AnswerEnvName(f.Name)+"="+val)
		}
	}
	return env, errs
}

// InstallValidation is what `install.sh validate` prints.
type InstallValidation struct {
	OK      bool              `json:"ok"`
	Message string            `json:"message"`
	Errors  map[string]string `json:"errors"`
}

func installRun(h host.Host, script, dir string, env []string, phase string) runner.Result {
	return h.Run(runner.Cmd{Argv: []string{"bash", script, phase}, Dir: dir, Env: env, Timeout: installScriptTimeout})
}

func scriptFailure(phase string, r runner.Result) error {
	msg := strings.TrimSpace(r.Stderr)
	if msg == "" {
		msg = strings.TrimSpace(r.Stdout)
	}
	if r.TimedOut() {
		msg = "timed out"
	}
	if msg == "" {
		msg = fmt.Sprintf("exit code %d", r.Code)
	}
	return &CmdParamError{Msg: fmt.Sprintf("install.sh %s failed: %s", phase, msg)}
}

// RunInstallQuestions runs `install.sh questions` on the project's host. A script that
// refuses (exit non-zero, e.g. a missing prerequisite) is a *CmdParamError carrying its
// message, which the API reports as a 400.
func RunInstallQuestions(h host.Host, script, dir string, env []string) (*InstallQuestions, error) {
	r := installRun(h, script, dir, append(env, "FH_WIZARD=1"), "questions")
	if err := unreachable(r); err != nil {
		return nil, err
	}
	if !r.OK() {
		return nil, scriptFailure("questions", r)
	}
	return ParseInstallQuestions(r.Stdout)
}

// RunInstallValidate runs `install.sh validate` with the answer environment and returns
// its per-field errors; a message that belongs to no field is filed under "".
func RunInstallValidate(h host.Host, script, dir string, env, answerEnv []string) (map[string]string, error) {
	full := append(append(append([]string{}, env...), answerEnv...), "FH_WIZARD=1")
	r := installRun(h, script, dir, full, "validate")
	if err := unreachable(r); err != nil {
		return nil, err
	}
	var v InstallValidation
	if json.Unmarshal([]byte(strings.TrimSpace(r.Stdout)), &v) != nil {
		if !r.OK() {
			return nil, scriptFailure("validate", r)
		}
		return nil, fmt.Errorf("install.sh validate did not print valid JSON")
	}
	errs := map[string]string{}
	for k, m := range v.Errors {
		errs[k] = m
	}
	if !v.OK && len(errs) == 0 {
		msg := v.Message
		if msg == "" {
			msg = "the answers were refused"
		}
		errs[""] = msg
	} else if v.Message != "" && !v.OK {
		errs[""] = v.Message
	}
	return errs, nil
}

// SortedErrorFields lists the fields of an error map in a stable order, "" last.
func SortedErrorFields(errs map[string]string) []string {
	keys := make([]string, 0, len(errs))
	for k := range errs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if (keys[i] == "") != (keys[j] == "") {
			return keys[j] == ""
		}
		return keys[i] < keys[j]
	})
	return keys
}

// Pending answers: accepted by POST …/answers, used by the install WebSocket's pre phase.
// Kept in memory only (they carry passwords), for an hour; a server restart drops them and
// the client submits the form again.
type pendingAnswers struct {
	env []string
	at  time.Time
}

var (
	pendingMu sync.Mutex
	pending   = map[string]pendingAnswers{}
)

// SetPendingAnswers stores the ANSWER_* environment for the project's next install run.
func SetPendingAnswers(project string, env []string) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	now := time.Now()
	for k, v := range pending {
		if now.Sub(v.at) > pendingAnswersTTL {
			delete(pending, k)
		}
	}
	pending[project] = pendingAnswers{env: append([]string{}, env...), at: now}
}

// PendingAnswers returns the stored answer environment, if any and not expired.
func PendingAnswers(project string) ([]string, bool) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	v, ok := pending[project]
	if !ok || time.Since(v.at) > pendingAnswersTTL {
		delete(pending, project)
		return nil, false
	}
	return append([]string{}, v.env...), true
}

// DropPendingAnswers forgets the project's answers (after a successful pre phase, or a
// teardown).
func DropPendingAnswers(project string) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	delete(pending, project)
}
