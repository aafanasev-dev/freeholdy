package core

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

const pgCaps = `{"protocol": 1, "title": "PostgreSQL", "commands": [
 {"name": "databases.list", "output": "table", "auto": true},
 {"name": "databases.create", "title": "Create", "output": "object",
  "params": [{"name": "name", "required": true, "pattern": "^[a-z_][a-z0-9_-]{0,62}$"},
             {"name": "size", "type": "int"},
             {"name": "kind", "type": "select", "options": ["a", "b"]},
             {"name": "force", "type": "bool"},
             {"name": "note", "type": "text"}]}]}`

func TestParseCapabilities(t *testing.T) {
	c, err := ParseCapabilities(pgCaps)
	if err != nil {
		t.Fatal(err)
	}
	list := c.Find("databases.list")
	if list == nil || list.Group != "databases" || list.Params == nil || list.Output != "table" {
		t.Fatalf("defaults: %+v", list)
	}
	if p := c.Find("databases.create").Params[0]; p.Type != "string" {
		t.Fatalf("param type default: %+v", p)
	}
	for _, bad := range []string{
		`not json`,
		`{"protocol": 2, "commands": []}`,
		`{"protocol": 1, "commands": [{"name": "a.b"}, {"name": "a.b"}]}`,
		`{"protocol": 1, "commands": [{"name": "Bad Name"}]}`,
		`{"protocol": 1, "commands": [{"name": "capabilities"}]}`,
		`{"protocol": 1, "commands": [{"name": "a.b", "output": "chart"}]}`,
		`{"protocol": 1, "commands": [{"name": "a.b", "params": [{"name": "x", "type": "file"}]}]}`,
		`{"protocol": 1, "commands": [{"name": "a.b", "params": [{"name": "x", "type": "select"}]}]}`,
		`{"protocol": 1, "commands": [{"name": "a.b", "params": [{"name": "x", "pattern": "("}]}]}`,
		`{"protocol": 1, "commands": [{"name": "a.b", "params": [{"name": "x"}, {"name": "x"}]}]}`,
	} {
		if _, err := ParseCapabilities(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestCmdArgv(t *testing.T) {
	c, _ := ParseCapabilities(pgCaps)
	spec := c.Find("databases.create")
	argv, err := CmdArgv(spec, map[string]any{"force": true, "size": float64(3), "name": "app-1", "kind": "b", "note": "x\ny"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--name", "app-1", "--size", "3", "--kind", "b", "--force", "--note", "x\ny"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %q, want %q", argv, want)
	}
	argv, err = CmdArgv(spec, map[string]any{"name": "a", "force": false, "size": ""})
	if err != nil || !reflect.DeepEqual(argv, []string{"--name", "a"}) {
		t.Fatalf("optional params: %q %v", argv, err)
	}
	for _, bad := range []map[string]any{
		{},
		{"name": ""},
		{"name": "Bad"},
		{"name": "a", "size": "x"},
		{"name": "a", "kind": "c"},
		{"name": "a", "force": "maybe"},
		{"name": "a", "other": "1"},
		{"name": "a\nb"},
		{"name": "a", "note": "x\x00"},
		{"name": []any{"a"}},
	} {
		_, err := CmdArgv(spec, bad)
		if _, ok := err.(*CmdParamError); !ok {
			t.Errorf("params %v: err = %v", bad, err)
		}
	}
}

func TestParseCmdResult(t *testing.T) {
	spec := &CmdSpec{Name: "users.add", Output: "object"}
	r := ParseCmdResult(spec, runner.Result{Stdout: `{"ok": true, "message": "done", "data": {"password": "p"}, "secret": ["password"]}`})
	if !r.OK || r.Message != "done" || string(r.Data) != `{"password": "p"}` || r.Secret[0] != "password" || r.Output != "object" {
		t.Fatalf("ok result: %+v", r)
	}
	r = ParseCmdResult(spec, runner.Result{Code: 1, Stdout: `{"ok": false, "error": "exists"}`})
	if r.OK || r.Message != "exists" || r.ExitCode != 1 {
		t.Fatalf("error result: %+v", r)
	}
	r = ParseCmdResult(spec, runner.Result{Code: 0, Stdout: "plain text\n"})
	if !r.OK || r.Message != "plain text" || r.Output != "message" {
		t.Fatalf("text result: %+v", r)
	}
	r = ParseCmdResult(spec, runner.Result{Code: 2, Stderr: "boom\n"})
	if r.OK || r.Message != "boom" {
		t.Fatalf("stderr result: %+v", r)
	}
	r = ParseCmdResult(spec, runner.Result{Code: -1, Err: context.DeadlineExceeded})
	if r.OK || !strings.Contains(r.Message, "timed out") {
		t.Fatalf("timeout result: %+v", r)
	}
}
