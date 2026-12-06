package image

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// internal/testdata/images/expected.json is image_service.inspect_archive's output for
// each archive writeFixtures builds.
func TestInspectMatchesPython(t *testing.T) {
	dir := t.TempDir()
	writeFixtures(t, dir)
	data, err := os.ReadFile("../../testdata/images/expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]struct {
		Info  json.RawMessage `json:"info"`
		Error string          `json:"error"`
	}
	json.Unmarshal(data, &want)
	for name, w := range want {
		info, err := Inspect(filepath.Join(dir, name))
		if w.Error != "" {
			var ue *UserError
			if !errors.As(err, &ue) || ue.Msg != w.Error {
				t.Errorf("%s: err = %v, want %q", name, err, w.Error)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got, _ := json.Marshal(info)
		var a, b any
		json.Unmarshal(got, &a)
		json.Unmarshal(w.Info, &b)
		ga, _ := json.Marshal(a)
		gb, _ := json.Marshal(b)
		if string(ga) != string(gb) {
			t.Errorf("%s:\n got  %s\n want %s", name, ga, gb)
		}
	}
}
