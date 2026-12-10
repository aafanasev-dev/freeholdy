package core

import (
	"strings"
	"testing"
)

func TestParseInstallQuestions(t *testing.T) {
	q, err := ParseInstallQuestions(`{"protocol":1,"title":"PG","fields":[
		{"name":"mode","type":"select","options":["sni","port"],"default":"sni"},
		{"name":"public_port","type":"int","show_if":{"mode":["port"]}}]}`)
	if err != nil || len(q.Fields) != 2 || q.Fields[1].ShowIf["mode"][0] != "port" {
		t.Fatalf("parse: %v %+v", err, q)
	}
	for _, bad := range []string{
		`{"protocol":2,"fields":[]}`,
		`not json`,
		`{"protocol":1,"fields":[{"name":"a"},{"name":"a"}]}`,
		`{"protocol":1,"fields":[{"name":"a","show_if":{"nope":["x"]}}]}`,
		`{"protocol":1,"fields":[{"name":"a","show_if":{"a":["x"]}}]}`,
		`{"protocol":1,"fields":[{"name":"a","type":"select"}]}`,
		`{"protocol":1,"fields":[{"name":"A"}]}`,
	} {
		if _, err := ParseInstallQuestions(bad); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func TestCheckInstallAnswers(t *testing.T) {
	q, err := ParseInstallQuestions(`{"protocol":1,"fields":[
		{"name":"user","required":true,"default":"admin","pattern":"^[a-z]+$","help":"lowercase letters"},
		{"name":"password","type":"password"},
		{"name":"rspamd","type":"bool","default":false},
		{"name":"mode","type":"select","options":["sni","port","both"],"default":"sni"},
		{"name":"public_port","type":"int","required":true,"show_if":{"mode":["port","both"]}},
		{"name":"confirm","required":true,"show_if":{"public_port":["1"]}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	env, errs := CheckInstallAnswers(q.Fields, map[string]any{"rspamd": true})
	got := strings.Join(env, " ")
	// Defaults fill what was left out; a hidden required field is not asked for; an
	// empty optional one is not passed; a bool always is.
	if len(errs) != 0 || got != "ANSWER_USER=admin ANSWER_RSPAMD=true ANSWER_MODE=sni" {
		t.Fatalf("defaults: %q %v", got, errs)
	}
	_, errs = CheckInstallAnswers(q.Fields, map[string]any{"user": "Bad", "mode": "port", "extra": "x"})
	if errs["user"] != "is not valid: lowercase letters" || errs["public_port"] != "is required" || errs["extra"] == "" {
		t.Fatalf("errors: %v", errs)
	}
	_, errs = CheckInstallAnswers(q.Fields, map[string]any{"mode": "both", "public_port": "x"})
	if errs["public_port"] != "must be an integer" {
		t.Fatalf("int: %v", errs)
	}
	// show_if chains: confirm depends on public_port, which depends on mode.
	env, errs = CheckInstallAnswers(q.Fields, map[string]any{"mode": "sni", "public_port": "1"})
	if len(errs) != 0 || strings.Contains(strings.Join(env, " "), "PUBLIC_PORT") {
		t.Fatalf("hidden chain: %v %v", env, errs)
	}
	if _, errs = CheckInstallAnswers(q.Fields, map[string]any{"mode": "port", "public_port": 1.0}); errs["confirm"] != "is required" {
		t.Fatalf("visible chain: %v", errs)
	}
	if _, errs = CheckInstallAnswers(q.Fields, map[string]any{"mode": "bogus"}); !strings.HasPrefix(errs["mode"], "must be one of") {
		t.Fatalf("select: %v", errs)
	}
}

func TestPendingAnswers(t *testing.T) {
	SetPendingAnswers("p", []string{"ANSWER_A=1"})
	if env, ok := PendingAnswers("p"); !ok || env[0] != "ANSWER_A=1" {
		t.Fatalf("pending: %v %v", env, ok)
	}
	DropPendingAnswers("p")
	if _, ok := PendingAnswers("p"); ok {
		t.Fatal("still pending after drop")
	}
}
