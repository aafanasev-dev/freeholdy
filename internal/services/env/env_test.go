package env

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/pyfmt"
)

type goldenCase struct {
	In         string      `json:"in"`
	Pairs      [][2]string `json:"pairs"`
	Errors     []string    `json:"errors"`
	Keys       []string    `json:"keys"`
	Normalized string      `json:"normalized"`
}

// internal/testdata/golden/env_parse.json was produced by the Python env_service.
func TestParseMatchesPython(t *testing.T) {
	data, err := os.ReadFile("../../testdata/golden/env_parse.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []goldenCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		pairs, errs := Parse(c.In)
		got := [][2]string{}
		for _, p := range pairs {
			got = append(got, [2]string{p.Key, p.Value})
		}
		if c.Pairs == nil {
			c.Pairs = [][2]string{}
		}
		if errs == nil {
			errs = []string{}
		}
		if c.Errors == nil {
			c.Errors = []string{}
		}
		if !reflect.DeepEqual(got, c.Pairs) || !reflect.DeepEqual(errs, c.Errors) {
			t.Errorf("Parse(%q)\n got  %q %q\n want %q %q", c.In, got, errs, c.Pairs, c.Errors)
		}
		if k := Keys(c.In); !reflect.DeepEqual(k, c.Keys) && !(len(k) == 0 && len(c.Keys) == 0) {
			t.Errorf("Keys(%q) = %q, want %q", c.In, k, c.Keys)
		}
		if n := Normalized(c.In); n != c.Normalized {
			t.Errorf("Normalized(%q) = %q, want %q", c.In, n, c.Normalized)
		}
	}
}

func TestReprMatchesPython(t *testing.T) {
	data, _ := os.ReadFile("../../testdata/golden/py_repr.json")
	var cases []struct{ In, Repr string }
	json.Unmarshal(data, &cases)
	if len(cases) == 0 {
		t.Fatal("no repr cases")
	}
	for _, c := range cases {
		if got := pyfmt.Repr(c.In); got != c.Repr {
			t.Errorf("Repr(%q) = %s, want %s", c.In, got, c.Repr)
		}
	}
}
