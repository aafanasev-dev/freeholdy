package db

import (
	"database/sql/driver"
	"fmt"
	"strings"
	"time"
)

// Time is a naive UTC timestamp stored and serialized exactly as the Python server did:
//
//   - in SQLite, SQLAlchemy's format "2006-01-02 15:04:05.000000" (six fractional
//     digits, no zone). Rows written by migrate_db.sh's CURRENT_TIMESTAMP have no
//     fraction; both are read.
//   - in JSON, pydantic's ISO form "2006-01-02T15:04:05.123456", with the fraction
//     left out when it is zero and no zone suffix. Clients append "Z" themselves.
//
// The zero value is NULL in the database and null in JSON.
type Time struct{ time.Time }

const (
	storeLayout = "2006-01-02 15:04:05.000000"
)

var parseLayouts = []string{
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02T15:04:05.999999999-07:00",
	time.RFC3339Nano,
}

// Now is the current UTC time at microsecond precision (what datetime.utcnow() gives).
func Now() Time { return Time{time.Now().UTC().Truncate(time.Microsecond)} }

// ParseTime reads any of the stored forms.
func ParseTime(s string) (Time, error) {
	s = strings.TrimSpace(s)
	for _, l := range parseLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return Time{t.UTC()}, nil
		}
	}
	return Time{}, fmt.Errorf("unrecognized timestamp %q", s)
}

// Valid reports whether the time is set (not NULL).
func (t Time) Valid() bool { return !t.Time.IsZero() }

// Scan implements sql.Scanner.
func (t *Time) Scan(v any) error {
	switch x := v.(type) {
	case nil:
		*t = Time{}
		return nil
	case time.Time:
		*t = Time{x.UTC()}
		return nil
	case string:
		if x == "" {
			*t = Time{}
			return nil
		}
		p, err := ParseTime(x)
		*t = p
		return err
	case []byte:
		return t.Scan(string(x))
	}
	return fmt.Errorf("cannot scan %T into db.Time", v)
}

// Value implements driver.Valuer: SQLAlchemy's text form, or NULL.
func (t Time) Value() (driver.Value, error) {
	if !t.Valid() {
		return nil, nil
	}
	return t.UTC().Format(storeLayout), nil
}

// ISO is pydantic's rendering of a naive datetime.
func (t Time) ISO() string {
	u := t.UTC()
	if u.Nanosecond()/1000 == 0 {
		return u.Format("2006-01-02T15:04:05")
	}
	return u.Format("2006-01-02T15:04:05.000000")
}

// MarshalJSON renders the pydantic form, or null.
func (t Time) MarshalJSON() ([]byte, error) {
	if !t.Valid() {
		return []byte("null"), nil
	}
	return []byte(`"` + t.ISO() + `"`), nil
}

// UnmarshalJSON accepts what MarshalJSON writes (and RFC 3339).
func (t *Time) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		*t = Time{}
		return nil
	}
	p, err := ParseTime(s)
	*t = p
	return err
}
