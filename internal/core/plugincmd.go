package core

// The plugin command interface: a container labelled freeholdy.cmd ships /cmd.sh, which
// describes its own commands (`/cmd.sh capabilities`, JSON) and runs them
// (`/cmd.sh <command> --<param> <value> …`, one JSON object on stdout). The full contract
// is plugins/CMD_SH.md. Nothing is stored: the containers are found from the project's
// rows and their labels on every request, like volumes.

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
)

// CmdPath is where the script lives inside the container.
const CmdPath = "/cmd.sh"

// CmdProtocol is the capabilities protocol version this server speaks.
const CmdProtocol = 1

const (
	cmdTimeout   = 120 * time.Second
	cmdMaxOutput = 1 << 20
)

// CmdParam is one declared parameter of a command.
type CmdParam struct {
	Name     string   `json:"name"`
	Label    string   `json:"label,omitempty"`
	Type     string   `json:"type" doc:"string | password | text | int | bool | select"`
	Required bool     `json:"required,omitempty"`
	Pattern  string   `json:"pattern,omitempty"`
	Default  any      `json:"default,omitempty"`
	Help     string   `json:"help,omitempty"`
	Options  []string `json:"options,omitempty"`
	// ShowIf hides the field unless every named field has one of the listed values
	// (install wizard; cmd.sh may use it too).
	ShowIf map[string][]string `json:"show_if,omitempty"`
	// Section is an optional heading the field is grouped under (install wizard).
	Section string `json:"section,omitempty"`
}

// CmdRowAction is a button on each row of a table result: it runs Command with the
// params filled from the row's columns (param name → column name).
type CmdRowAction struct {
	Command string            `json:"command"`
	Label   string            `json:"label,omitempty"`
	Params  map[string]string `json:"params,omitempty"`
}

// CmdSpec is one command a /cmd.sh offers.
type CmdSpec struct {
	Name        string         `json:"name"`
	Group       string         `json:"group,omitempty"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description,omitempty"`
	Params      []CmdParam     `json:"params"`
	Confirm     string         `json:"confirm,omitempty"`
	Output      string         `json:"output,omitempty" doc:"message | table | object"`
	Auto        bool           `json:"auto,omitempty"`
	RowActions  []CmdRowAction `json:"row_actions,omitempty"`
}

// CmdCapabilities is what `/cmd.sh capabilities` prints.
type CmdCapabilities struct {
	Protocol int       `json:"protocol"`
	Title    string    `json:"title,omitempty"`
	Commands []CmdSpec `json:"commands"`
}

// CmdResult is the outcome of one command run.
type CmdResult struct {
	OK       bool            `json:"ok"`
	ExitCode int             `json:"exit_code"`
	Message  string          `json:"message"`
	Data     json.RawMessage `json:"data" doc:"As the script printed it (key order kept): a table is {columns, rows}."`
	Secret   []string        `json:"secret"`
	Output   string          `json:"output" doc:"message | table | object"`
	Stderr   string          `json:"stderr"`
}

// CmdTarget is a container of the project that may offer commands.
type CmdTarget struct {
	Service   string // "" for a dockerfile project
	Container string
}

// CmdTargets lists the project's containers: the active one of a dockerfile project,
// every service's of a compose project.
func CmdTargets(p *models.Project) ([]CmdTarget, error) {
	if p.DeployMode == "compose" {
		services, err := models.ListServices(DB, p.ID)
		if err != nil {
			return nil, err
		}
		out := make([]CmdTarget, 0, len(services))
		for _, s := range services {
			out = append(out, CmdTarget{Service: s.Name, Container: s.ContainerName})
		}
		return out, nil
	}
	if c := models.Deref(p.ContainerName); c != "" {
		return []CmdTarget{{Container: c}}, nil
	}
	return nil, nil
}

var (
	cmdNameRe   = regexp.MustCompile(`^[a-z][a-z0-9_-]*(\.[a-z][a-z0-9_-]*)*$`)
	paramNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	paramTypes  = map[string]bool{"string": true, "password": true, "text": true, "int": true, "bool": true, "select": true}
	outputKinds = map[string]bool{"": true, "message": true, "table": true, "object": true}
)

// ParseCapabilities decodes and validates `/cmd.sh capabilities` output.
func ParseCapabilities(out string) (*CmdCapabilities, error) {
	var c CmdCapabilities
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &c); err != nil {
		return nil, fmt.Errorf("capabilities are not valid JSON: %v", err)
	}
	if c.Protocol != CmdProtocol {
		return nil, fmt.Errorf("unsupported cmd.sh protocol %d (this server speaks %d)", c.Protocol, CmdProtocol)
	}
	seen := map[string]bool{}
	for i := range c.Commands {
		cmd := &c.Commands[i]
		if !cmdNameRe.MatchString(cmd.Name) || cmd.Name == "capabilities" || cmd.Name == "help" {
			return nil, fmt.Errorf("invalid command name %q", cmd.Name)
		}
		if seen[cmd.Name] {
			return nil, fmt.Errorf("command %q is declared twice", cmd.Name)
		}
		seen[cmd.Name] = true
		if !outputKinds[cmd.Output] {
			return nil, fmt.Errorf("command %q: unknown output %q", cmd.Name, cmd.Output)
		}
		if cmd.Output == "" {
			cmd.Output = "message"
		}
		if cmd.Group == "" {
			cmd.Group, _, _ = strings.Cut(cmd.Name, ".")
		}
		if cmd.Params == nil {
			cmd.Params = []CmdParam{}
		}
		if err := validateParamDecls(cmd.Params); err != nil {
			return nil, fmt.Errorf("command %q: %v", cmd.Name, err)
		}
	}
	if c.Commands == nil {
		c.Commands = []CmdSpec{}
	}
	return &c, nil
}

// validateParamDecls checks a list of declared parameters (a command's params, or an
// install wizard's fields) and fills in the default type.
func validateParamDecls(params []CmdParam) error {
	pseen := map[string]bool{}
	for j := range params {
		p := &params[j]
		if !paramNameRe.MatchString(p.Name) {
			return fmt.Errorf("invalid parameter name %q", p.Name)
		}
		if pseen[p.Name] {
			return fmt.Errorf("parameter %q is declared twice", p.Name)
		}
		pseen[p.Name] = true
		if p.Type == "" {
			p.Type = "string"
		}
		if !paramTypes[p.Type] {
			return fmt.Errorf("parameter %q has unknown type %q", p.Name, p.Type)
		}
		if p.Type == "select" && len(p.Options) == 0 {
			return fmt.Errorf("select parameter %q has no options", p.Name)
		}
		if p.Pattern != "" {
			if _, err := regexp.Compile(p.Pattern); err != nil {
				return fmt.Errorf("parameter %q has an invalid pattern: %v", p.Name, err)
			}
		}
	}
	for _, p := range params {
		for dep := range p.ShowIf {
			if dep == p.Name || !pseen[dep] {
				return fmt.Errorf("parameter %q: show_if names unknown parameter %q", p.Name, dep)
			}
		}
	}
	return nil
}

// unreachable turns a host transport failure into an error the API maps to a 503.
func unreachable(r runner.Result) error {
	if r.Err != nil && errors.Is(r.Err, host.ErrUnreachable) {
		return r.Err
	}
	return nil
}

// Capabilities runs `/cmd.sh capabilities` in the container.
func Capabilities(h host.Host, container string) (*CmdCapabilities, error) {
	r := h.Run(runner.Cmd{Argv: []string{"docker", "exec", container, CmdPath, "capabilities"}, Timeout: cmdTimeout})
	if err := unreachable(r); err != nil {
		return nil, err
	}
	if !r.OK() {
		msg := strings.TrimSpace(r.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(r.Stdout)
		}
		if r.TimedOut() {
			msg = "timed out"
		}
		return nil, fmt.Errorf("%s capabilities failed (exit %d): %s", CmdPath, r.Code, msg)
	}
	return ParseCapabilities(r.Stdout)
}

// Find returns the named command, or nil.
func (c *CmdCapabilities) Find(name string) *CmdSpec {
	for i := range c.Commands {
		if c.Commands[i].Name == name {
			return &c.Commands[i]
		}
	}
	return nil
}

// CmdParamError is a parameter the caller got wrong (the API's 400).
type CmdParamError struct{ Msg string }

func (e *CmdParamError) Error() string { return e.Msg }

func paramErr(format string, a ...any) error { return &CmdParamError{fmt.Sprintf(format, a...)} }

// paramString renders a JSON value as the string the script receives.
func paramString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), true
	case json.Number:
		return x.String(), true
	case int:
		return strconv.Itoa(x), true
	case bool:
		return strconv.FormatBool(x), true
	}
	return "", false
}

// CmdArgv validates params against the command's declaration and builds the argument
// list after the command name: declared order, only declared params, bools as bare flags.
func CmdArgv(spec *CmdSpec, params map[string]any) ([]string, error) {
	for k := range params {
		found := false
		for _, p := range spec.Params {
			if p.Name == k {
				found = true
				break
			}
		}
		if !found {
			return nil, paramErr("unknown parameter '%s' for command '%s'", k, spec.Name)
		}
	}
	var argv []string
	for _, p := range spec.Params {
		v, given := params[p.Name]
		val, present, err := paramValue(p, v, given)
		if err != nil {
			return nil, err
		}
		if p.Type == "bool" {
			if val == "true" {
				argv = append(argv, "--"+p.Name)
			}
			continue
		}
		if !present {
			continue
		}
		argv = append(argv, "--"+p.Name, val)
	}
	return argv, nil
}

// paramValue validates one value against its declaration and renders it as the string
// the script receives. A bool is "true" or "false" (always present); any other type is
// absent when empty, which is an error only when it is required.
func paramValue(p CmdParam, v any, given bool) (string, bool, error) {
	if given && v == nil {
		given = false
	}
	if p.Type == "bool" {
		b := false
		if given {
			switch x := v.(type) {
			case bool:
				b = x
			case string:
				switch strings.ToLower(x) {
				case "true", "1", "yes", "on":
					b = true
				case "false", "0", "no", "off", "":
				default:
					return "", false, paramErr("parameter '%s' must be true or false", p.Name)
				}
			default:
				return "", false, paramErr("parameter '%s' must be true or false", p.Name)
			}
		}
		return strconv.FormatBool(b), true, nil
	}
	s := ""
	if given {
		var ok bool
		if s, ok = paramString(v); !ok {
			return "", false, paramErr("parameter '%s' must be a %s", p.Name, p.Type)
		}
	}
	if s == "" {
		if p.Required {
			return "", false, paramErr("parameter '%s' is required", p.Name)
		}
		return "", false, nil
	}
	if strings.ContainsRune(s, 0) {
		return "", false, paramErr("parameter '%s' contains a NUL byte", p.Name)
	}
	if p.Type != "text" && strings.ContainsAny(s, "\r\n") {
		return "", false, paramErr("parameter '%s' must be a single line", p.Name)
	}
	switch p.Type {
	case "int":
		if _, err := strconv.ParseInt(s, 10, 64); err != nil {
			return "", false, paramErr("parameter '%s' must be an integer", p.Name)
		}
	case "select":
		okOpt := false
		for _, o := range p.Options {
			if o == s {
				okOpt = true
				break
			}
		}
		if !okOpt {
			return "", false, paramErr("parameter '%s' must be one of: %s", p.Name, strings.Join(p.Options, ", "))
		}
	}
	if p.Pattern != "" {
		re, err := regexp.Compile(p.Pattern)
		if err != nil || !re.MatchString(s) {
			return "", false, paramErr("parameter '%s' does not match %s", p.Name, p.Pattern)
		}
	}
	return s, true, nil
}

// ParseCmdResult turns a run's exit code and output into a CmdResult.
func ParseCmdResult(spec *CmdSpec, r runner.Result) *CmdResult {
	res := &CmdResult{ExitCode: r.Code, Output: spec.Output, Stderr: strings.TrimSpace(r.Stderr), Secret: []string{}}
	if r.TimedOut() {
		res.ExitCode = -1
		res.Message = fmt.Sprintf("%s %s timed out after %s", CmdPath, spec.Name, cmdTimeout)
		return res
	}
	if r.Err != nil && r.Code == 0 {
		res.ExitCode = -1
		res.Message = r.Err.Error()
		return res
	}
	out := strings.TrimSpace(r.Stdout)
	if len(out) > cmdMaxOutput {
		res.Message = fmt.Sprintf("output is larger than %d bytes", cmdMaxOutput)
		return res
	}
	var j struct {
		OK      *bool           `json:"ok"`
		Message string          `json:"message"`
		Error   string          `json:"error"`
		Data    json.RawMessage `json:"data"`
		Secret  []string        `json:"secret"`
	}
	if out != "" && json.Unmarshal([]byte(out), &j) == nil {
		res.OK = r.Code == 0 && (j.OK == nil || *j.OK)
		res.Message = j.Message
		if !res.OK && j.Error != "" {
			res.Message = j.Error
		}
		if len(j.Data) > 0 && string(j.Data) != "null" {
			res.Data = j.Data
		}
		if j.Secret != nil {
			res.Secret = j.Secret
		}
	} else {
		res.OK = r.Code == 0
		res.Output = "message"
		res.Message = out
	}
	if !res.OK && res.Message == "" {
		res.Message = res.Stderr
		if res.Message == "" {
			res.Message = fmt.Sprintf("%s %s failed with exit code %d", CmdPath, spec.Name, r.Code)
		}
	}
	return res
}

// RunCmd runs one declared command in the container. Parameter values are never logged:
// they may be passwords.
func RunCmd(h host.Host, container string, spec *CmdSpec, params map[string]any) (*CmdResult, error) {
	args, err := CmdArgv(spec, params)
	if err != nil {
		return nil, err
	}
	argv := append([]string{"docker", "exec", container, CmdPath, spec.Name}, args...)
	r := h.Run(runner.Cmd{Argv: argv, Timeout: cmdTimeout})
	if err := unreachable(r); err != nil {
		return nil, err
	}
	return ParseCmdResult(spec, r), nil
}

// CmdState is ContainerState for a command target.
func CmdState(h host.Host, container string) (status string, cmd bool) {
	return docker.ContainerState(h, container)
}
