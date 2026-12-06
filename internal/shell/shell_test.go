package shell

import (
	"reflect"
	"testing"
)

// Expected values are Python's shlex.quote / shlex.split output.
func TestQuoteMatchesShlex(t *testing.T) {
	for in, want := range map[string]string{
		"":                       "''",
		"freeholdy_web:v3":       "freeholdy_web:v3",
		"/srv/data/env/a/_p.env": "/srv/data/env/a/_p.env",
		"has space":              "'has space'",
		"it's":                   `'it'"'"'s'`,
		"a$b":                    "'a$b'",
		"--volumes-from x":       "'--volumes-from x'",
		"ünïcode":                "'ünïcode'",
		"user@host:path,1+2=3%":  "user@host:path,1+2=3%",
	} {
		if got := Quote(in); got != want {
			t.Errorf("Quote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestSplitMatchesShlex(t *testing.T) {
	for in, want := range map[string][]string{
		`python manage.py shell`:  {"python", "manage.py", "shell"},
		`sh -c 'echo "hi there"'`: {"sh", "-c", `echo "hi there"`},
		`echo "a \"b\" $x"`:       {"echo", `a "b" $x`},
		`a\ b c`:                  {"a b", "c"},
		``:                        nil,
		`''`:                      {""},
	} {
		got, err := Split(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("Split(%q) = %#v, %v; want %#v", in, got, err, want)
		}
	}
	if _, err := Split(`echo 'open`); err == nil {
		t.Error("unbalanced quote should fail")
	}
}
