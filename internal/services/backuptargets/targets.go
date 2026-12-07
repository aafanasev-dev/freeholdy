// Package backuptargets ships backup archives to remote destinations declared in the
// server's .env: the Go port of app/services/backup_targets.py.
//
// Credentials never reach the database or an API response, so a target is a named block
// of keys in freeholdy's own .env and the DB stores only its name:
//
//	BACKUP_TARGET_offsite_TYPE=rsync
//	BACKUP_TARGET_offsite_HOST=backup.example.com
//	BACKUP_TARGET_offsite_USER=freeholdy
//	BACKUP_TARGET_offsite_SSH_KEY=/root/.ssh/backup_ed25519
//	BACKUP_TARGET_offsite_PATH=/srv/backups
//
// The settings loader ignores these keys, so the file is read here (process environment
// wins). Two transports: rsync over ssh (shelling out) and ftp/ftps.
//
// A third kind needs no declaration: every registered FreeholdyNode is a target named
// `node:<name>` (node.go), supplied by core through the NodeTargets hook. The node's
// agent is the transport, so there are no credentials to keep.
package backuptargets

import (
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jlaffaye/ftp"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
)

// Fields of a target block.
var Fields = []string{"TYPE", "HOST", "PORT", "USER", "PASSWORD", "SSH_KEY", "PATH", "TLS"}

var keyRE = regexp.MustCompile(`^BACKUP_TARGET_(.+?)_(` + strings.Join(Fields, "|") + `)$`)

var types = map[string]bool{"rsync": true, "ftp": true, "ftps": true}

// Target is one declared destination.
type Target struct {
	Name, Type, Host, Port, User, Password, SSHKey, Path string
	TLS                                                  bool
	// Node is the agent of a `node` target; Online whether it answered recently.
	Node   host.Host
	Online bool
}

// Public is the API form: no secrets.
type Public struct {
	Name        string  `json:"name"`
	Type        string  `json:"type"`
	Host        string  `json:"host"`
	Port        *string `json:"port"`
	User        *string `json:"user"`
	Path        *string `json:"path"`
	HasPassword bool    `json:"has_password"`
	HasSSHKey   bool    `json:"has_ssh_key"`
	// Online is set for node targets only.
	Online *bool `json:"online,omitempty"`
}

func orNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Public strips the secrets.
func (t *Target) Public() Public {
	pub := Public{Name: t.Name, Type: t.Type, Host: t.Host, Port: orNil(t.Port), User: orNil(t.User),
		Path: orNil(t.Path), HasPassword: t.Password != "", HasSSHKey: t.SSHKey != ""}
	if t.Type == "node" {
		online := t.Online
		pub.Online = &online
	}
	return pub
}

// EnvFilePath is the .env targets are read from (BACKUP_ENV_FILE overrides).
func EnvFilePath() string {
	if p := os.Getenv("BACKUP_ENV_FILE"); p != "" {
		return p
	}
	return config.S.EnvFile
}

func rawValues() map[string]string {
	values := map[string]string{}
	content, _ := os.ReadFile(EnvFilePath())
	pairs, _ := env.Parse(string(content))
	for _, p := range pairs {
		if strings.HasPrefix(p.Key, "BACKUP_TARGET_") {
			values[p.Key] = p.Value
		}
	}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "BACKUP_TARGET_") {
			values[k] = v
		}
	}
	return values
}

// Load returns every declared target; blocks with a missing or unknown TYPE are dropped.
func Load() map[string]*Target {
	grouped := map[string]map[string]string{}
	for k, v := range rawValues() {
		m := keyRE.FindStringSubmatch(k)
		if m == nil {
			continue
		}
		if grouped[m[1]] == nil {
			grouped[m[1]] = map[string]string{}
		}
		grouped[m[1]][strings.ToLower(m[2])] = v
	}
	out := map[string]*Target{}
	for name, f := range grouped {
		kind := strings.ToLower(strings.TrimSpace(f["type"]))
		if !types[kind] {
			continue
		}
		tlsVal := strings.ToLower(strings.TrimSpace(f["tls"]))
		out[name] = &Target{
			Name: name, Type: kind,
			Host: strings.TrimSpace(f["host"]), Port: strings.TrimSpace(f["port"]),
			User: strings.TrimSpace(f["user"]), Password: f["password"],
			SSHKey: strings.TrimSpace(f["ssh_key"]), Path: strings.TrimSpace(f["path"]),
			TLS: tlsVal == "1" || tlsVal == "true" || tlsVal == "yes" || tlsVal == "on",
		}
	}
	if NodeTargets != nil {
		for _, t := range NodeTargets() {
			out[t.Name] = t // a .env key cannot contain ':', so these never collide
		}
	}
	return out
}

// Get returns one target, or nil.
func Get(name string) *Target {
	if name == "" {
		return nil
	}
	return Load()[name]
}

// List is every target's public form, by name.
func List() []Public {
	ts := Load()
	names := make([]string, 0, len(ts))
	for n := range ts {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]Public, 0, len(names))
	for _, n := range names {
		out = append(out, ts[n].Public())
	}
	return out
}

// ── rsync ───────────────────────────────────────────────────────────────────

func (t *Target) sshCommand() []string {
	parts := []string{"ssh"}
	if t.SSHKey != "" {
		parts = append(parts, "-i", t.SSHKey)
	}
	if t.Port != "" {
		parts = append(parts, "-p", t.Port)
	}
	// accept-new pins the host key on first contact but refuses a changed one.
	return append(parts, "-o", "StrictHostKeyChecking=accept-new", "-o", "BatchMode=yes")
}

func (t *Target) sshHost() string {
	if t.User != "" {
		return t.User + "@" + t.Host
	}
	return t.Host
}

func (t *Target) remotePath(name string) string {
	if base := strings.TrimRight(t.Path, "/"); base != "" {
		return base + "/" + name
	}
	return name
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func notFound(r runner.Result) bool { return errors.Is(r.Err, exec.ErrNotFound) }

func (t *Target) rsyncUpload(local, remote string) (bool, string) {
	dest := t.sshHost() + ":" + t.remotePath(remote)
	timeout := time.Duration(config.S.BackupTransferTimeout) * time.Second
	r := runner.RunCmd(runner.Cmd{Argv: []string{"rsync", "-a", "--partial", "-e",
		strings.Join(t.sshCommand(), " "), local, dest}, Timeout: timeout})
	switch {
	case notFound(r):
		return false, "rsync is not installed on this server"
	case r.TimedOut():
		return false, fmt.Sprintf("rsync timed out after %ds", config.S.BackupTransferTimeout)
	case r.Err != nil:
		return false, r.Err.Error()
	case r.Code != 0:
		return false, "rsync failed: " + strings.TrimSpace(firstNonEmpty(r.Stderr, r.Stdout))
	}
	return true, dest
}

func (t *Target) sshRun(remoteCmd string) runner.Result {
	argv := append(strings.Fields(strings.Join(t.sshCommand(), " ")), t.sshHost(), remoteCmd)
	return runner.RunCmd(runner.Cmd{Argv: argv, Timeout: 60 * time.Second})
}

func (t *Target) rsyncList() (bool, []string, string) {
	base := strings.TrimRight(t.Path, "/")
	if base == "" {
		base = "."
	}
	r := t.sshRun("ls -1 " + base)
	if r.Err != nil {
		return false, nil, r.Err.Error()
	}
	if r.Code != 0 {
		return false, nil, strings.TrimSpace(firstNonEmpty(r.Stderr, r.Stdout))
	}
	var names []string
	for _, l := range strings.Split(r.Stdout, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			names = append(names, l)
		}
	}
	return true, names, ""
}

func (t *Target) rsyncDelete(remote string) (bool, string) {
	path := t.remotePath(remote)
	// Single-quoted; remote names are freeholdy-generated slugs and timestamps.
	r := t.sshRun("rm -f '" + path + "'")
	if r.Err != nil {
		return false, r.Err.Error()
	}
	if r.Code != 0 {
		return false, strings.TrimSpace(firstNonEmpty(r.Stderr, r.Stdout))
	}
	return true, "removed " + path
}

// ── FTP ─────────────────────────────────────────────────────────────────────

func (t *Target) ftpConnect() (*ftp.ServerConn, error) {
	port := 21
	if t.Port != "" {
		n, err := strconv.Atoi(t.Port)
		if err != nil {
			return nil, fmt.Errorf("invalid literal for int() with base 10: '%s'", t.Port)
		}
		port = n
	}
	opts := []ftp.DialOption{ftp.DialWithTimeout(60 * time.Second)}
	if t.Type == "ftps" || t.TLS {
		// Explicit TLS (AUTH TLS) with a protected data channel, as ftplib.FTP_TLS +
		// prot_p(). Like ftplib's default context the certificate is not verified:
		// FTP servers with self-signed certs are the norm for this use.
		opts = append(opts, ftp.DialWithExplicitTLS(&tls.Config{ServerName: t.Host, InsecureSkipVerify: true}))
	}
	c, err := ftp.Dial(fmt.Sprintf("%s:%d", t.Host, port), opts...)
	if err != nil {
		return nil, err
	}
	user := t.User
	if user == "" {
		user = "anonymous"
	}
	if err := c.Login(user, t.Password); err != nil {
		c.Quit()
		return nil, err
	}
	if t.Path != "" {
		for _, seg := range strings.Split(strings.Trim(t.Path, "/"), "/") {
			if seg == "" {
				continue
			}
			if c.ChangeDir(seg) != nil { // no mkdir -p on FTP
				if err := c.MakeDir(seg); err != nil {
					c.Quit()
					return nil, err
				}
				if err := c.ChangeDir(seg); err != nil {
					c.Quit()
					return nil, err
				}
			}
		}
	}
	return c, nil
}

func (t *Target) ftpUpload(local, remote string) (bool, string) {
	c, err := t.ftpConnect()
	if err != nil {
		return false, "FTP connection failed: " + err.Error()
	}
	defer c.Quit()
	f, err := os.Open(local)
	if err != nil {
		return false, "FTP upload failed: " + err.Error()
	}
	defer f.Close()
	if err := c.Stor(remote, f); err != nil {
		return false, "FTP upload failed: " + err.Error()
	}
	if t.Path != "" {
		return true, strings.TrimRight(t.Path, "/") + "/" + remote
	}
	return true, remote
}

func (t *Target) ftpList() (bool, []string, string) {
	c, err := t.ftpConnect()
	if err != nil {
		return false, nil, "FTP connection failed: " + err.Error()
	}
	defer c.Quit()
	names, err := c.NameList("")
	if err != nil {
		return false, nil, "FTP list failed: " + err.Error()
	}
	var out []string
	for _, n := range names {
		if n != "." && n != ".." {
			out = append(out, n)
		}
	}
	return true, out, ""
}

func (t *Target) ftpDelete(remote string) (bool, string) {
	c, err := t.ftpConnect()
	if err != nil {
		return false, "FTP connection failed: " + err.Error()
	}
	defer c.Quit()
	if err := c.Delete(remote); err != nil {
		return false, "FTP delete failed: " + err.Error()
	}
	return true, "removed " + remote
}

// ── dispatch ────────────────────────────────────────────────────────────────

// Upload ships one archive: (ok, remote path or error).
func (t *Target) Upload(local, remote string) (bool, string) {
	if t.Type == "node" {
		return t.nodeUpload(local, remote)
	}
	if t.Type == "rsync" {
		return t.rsyncUpload(local, remote)
	}
	return t.ftpUpload(local, remote)
}

// ListRemote lists the destination: (ok, names, error).
func (t *Target) ListRemote() (bool, []string, string) {
	if t.Type == "node" {
		return t.nodeList()
	}
	if t.Type == "rsync" {
		return t.rsyncList()
	}
	return t.ftpList()
}

// DeleteRemote removes one archive at the destination.
func (t *Target) DeleteRemote(remote string) (bool, string) {
	if t.Type == "node" {
		return t.nodeDelete(remote)
	}
	if t.Type == "rsync" {
		return t.rsyncDelete(remote)
	}
	return t.ftpDelete(remote)
}

// CanDownload reports whether archives can be fetched back from this target.
func (t *Target) CanDownload() bool { return t.Type == "node" }

// Download fetches one archive back into local (written atomically).
func (t *Target) Download(remote, local string) (bool, string) {
	if t.Type == "node" {
		return t.nodeDownload(remote, local)
	}
	return false, fmt.Sprintf("fetching archives back is supported only from node targets, not %s target '%s'", t.Type, t.Name)
}

// Check probes connectivity with a listing.
func (t *Target) Check() (bool, string) {
	if t.Type == "node" {
		return t.nodeCheck()
	}
	ok, names, msg := t.ListRemote()
	if !ok {
		return false, msg
	}
	return true, fmt.Sprintf("%s target '%s' reachable (%d file(s) at destination)", t.Type, t.Name, len(names))
}
