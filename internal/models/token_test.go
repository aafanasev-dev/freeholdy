package models

import (
	"path/filepath"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/db"
)

func TestHashTokenMatchesPython(t *testing.T) {
	// hashlib.sha256(b"freeholdy-test-token").hexdigest()
	const want = "bd7f44cc8f3aba9d54e91b7f35f839a65a3f5cc3c1e7244db58d1aff79bfca8f"
	if got := HashToken("freeholdy-test-token"); got != want {
		t.Fatalf("HashToken = %s, want %s", got, want)
	}
	s, err := NewTokenSecret()
	if err != nil || len(s) != 43 {
		t.Fatalf("NewTokenSecret = %q (%d chars), err %v; want 43 chars like token_urlsafe(32)", s, len(s), err)
	}
}

func TestTokenLifecycle(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := db.Prepare(conn, nil); err != nil {
		t.Fatal(err)
	}
	conn.Exec(`INSERT INTO projects (id, name, type, deploy_mode, backup_limit, version_counter, display_order)
		VALUES (7, 'web', 'user', 'pending', 5, 0, 0)`)

	id, err := CreateToken(conn, "ci", HashToken("secret"), RoleGuest, []int64{7})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := FindActiveToken(conn, "secret")
	if err != nil || tok == nil || tok.ID != id || tok.Role != RoleGuest || len(tok.Projects) != 1 || tok.Projects[0] != "web" {
		t.Fatalf("FindActiveToken = %+v, %v", tok, err)
	}
	if tok.IsAdmin() {
		t.Fatal("guest reported as admin")
	}
	if !(*Token)(nil).IsAdmin() {
		t.Fatal("nil (DEBUG) token must count as admin")
	}
	if err := RevokeToken(conn, id); err != nil {
		t.Fatal(err)
	}
	if tok, _ := FindActiveToken(conn, "secret"); tok != nil {
		t.Fatal("revoked token still resolves")
	}
}
