package backuptargets

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

func TestLoadAndRsyncCommands(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(envFile, []byte(`BASE_DOMAIN=x
BACKUP_TARGET_my_box_TYPE=RSYNC
BACKUP_TARGET_my_box_HOST= backup.example.com
BACKUP_TARGET_my_box_USER=fh
BACKUP_TARGET_my_box_SSH_KEY=/root/.ssh/k
BACKUP_TARGET_my_box_PORT=2222
BACKUP_TARGET_my_box_PATH=/srv/backups/
BACKUP_TARGET_ftpbox_TYPE=ftp
BACKUP_TARGET_ftpbox_PASSWORD="s3cret"
BACKUP_TARGET_ftpbox_TLS=yes
BACKUP_TARGET_typo_TYPE=sftp
BACKUP_TARGET_notype_HOST=h
`), 0o600)
	config.Load(envFile)
	t.Setenv("BACKUP_ENV_FILE", "")
	t.Setenv("BACKUP_TARGET_ftpbox_HOST", "ftp.example.com")

	got, _ := json.Marshal(List())
	want := `[{"name":"ftpbox","type":"ftp","host":"ftp.example.com","port":null,"user":null,"path":null,"has_password":true,"has_ssh_key":false},` +
		`{"name":"my_box","type":"rsync","host":"backup.example.com","port":"2222","user":"fh","path":"/srv/backups/","has_password":false,"has_ssh_key":true}]`
	if string(got) != want {
		t.Fatalf("List =\n%s\nwant\n%s", got, want)
	}
	if !Get("ftpbox").TLS {
		t.Fatal("TLS flag not parsed")
	}

	f := (&runner.Fake{}).On("ssh", runner.Result{Stdout: "a.tar\n\n b.tar \n"})
	defer f.Install()()
	box := Get("my_box")
	if ok, dest := box.Upload("/data/x.tar", "x.tar"); !ok || dest != "fh@backup.example.com:/srv/backups/x.tar" {
		t.Fatalf("Upload = %v %q", ok, dest)
	}
	if ok, msg := box.Check(); !ok || msg != "rsync target 'my_box' reachable (2 file(s) at destination)" {
		t.Fatalf("Check = %v %q", ok, msg)
	}
	box.DeleteRemote("x.tar")
	lines := f.Lines()
	wantLines := []string{
		"rsync -a --partial -e ssh -i /root/.ssh/k -p 2222 -o StrictHostKeyChecking=accept-new -o BatchMode=yes /data/x.tar fh@backup.example.com:/srv/backups/x.tar",
		"ssh -i /root/.ssh/k -p 2222 -o StrictHostKeyChecking=accept-new -o BatchMode=yes fh@backup.example.com ls -1 /srv/backups",
		"ssh -i /root/.ssh/k -p 2222 -o StrictHostKeyChecking=accept-new -o BatchMode=yes fh@backup.example.com rm -f '/srv/backups/x.tar'",
	}
	if strings.Join(lines, "\n") != strings.Join(wantLines, "\n") {
		t.Fatalf("commands:\n%s", strings.Join(lines, "\n"))
	}
	if len(f.Calls[0].Argv) != 7 {
		t.Fatalf("the -e ssh command must be one argument: %q", f.Calls[0].Argv)
	}
}
