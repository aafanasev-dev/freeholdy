package cron

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// internal/testdata/golden/cron.json is croniter's is_valid / get_prev output.
func TestMatchesCroniter(t *testing.T) {
	data, err := os.ReadFile("../testdata/golden/cron.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Expr  string  `json:"expr"`
		Now   string  `json:"now"`
		Valid bool    `json:"valid"`
		Prev  *string `json:"prev"`
	}
	json.Unmarshal(data, &cases)
	const layout = "2006-01-02T15:04:05"
	for _, c := range cases {
		s, err := Parse(c.Expr)
		if (err == nil) != c.Valid {
			t.Errorf("Parse(%q) err = %v, want valid=%v", c.Expr, err, c.Valid)
			continue
		}
		if c.Prev == nil || err != nil {
			continue
		}
		now, _ := time.Parse(layout, c.Now)
		if got := s.Prev(now).Format(layout); got != *c.Prev {
			t.Errorf("Prev(%q, %s) = %s, want %s", c.Expr, c.Now, got, *c.Prev)
		}
	}
}
