package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadEnvFileAndOverrides(t *testing.T) {
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	os.WriteFile(env, []byte(`# comment
BASE_DOMAIN=example.org
export PORT=8123
DEBUG=true
CORS_ORIGINS=["https://extra.example"]
CERTBOT_EMAIL="ops@example.org"
DATA_DIR=/srv/data # inline comment
`), 0o600)
	t.Setenv("PORT_RANGE_START", "9100")
	if err := Load(env); err != nil {
		t.Fatal(err)
	}
	s := S
	if s.BaseDomain() != "example.org" || s.Port != 8123 || !s.Debug || s.CertbotEmail != "ops@example.org" ||
		s.DataDir != "/srv/data" || s.PortRangeStart != 9100 {
		t.Fatalf("loaded %+v (domain %s)", s, s.BaseDomain())
	}
	got := s.CORSOrigins()
	want := []string{"https://example.org", "https://ui.example.org", "https://extra.example"}
	if len(got) != len(want) {
		t.Fatalf("CORS = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("CORS = %v, want %v", got, want)
		}
	}
}
