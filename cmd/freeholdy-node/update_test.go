package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/nodeapi"
)

// inTempApp runs the test inside a scratch install dir with bin/freeholdy-node → old build.
func inTempApp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	wd, _ := os.Getwd()
	t.Cleanup(func() { os.Chdir(wd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(binDir, 0o755)
	os.WriteFile(filepath.Join(binDir, "freeholdy-node.1.0.0-old"), []byte("old"), 0o755)
	os.Symlink("freeholdy-node.1.0.0-old", filepath.Join(binDir, "freeholdy-node"))
	return dir
}

func TestSelfUpdate(t *testing.T) {
	app := inTempApp(t)
	savedCommit, savedSwitch := commit, switchAgent
	defer func() { commit, switchAgent = savedCommit, savedSwitch; lastAttempt.Store(nil) }()
	commit = "1.0.0-old"

	const want = "2.0.0-new"
	good := []byte("#!/bin/sh\necho " + want + "\n")
	served := good
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/nodes/1/agent-binary" || r.Header.Get("Authorization") != "Bearer s3cret" {
			http.Error(w, `{"detail":"no"}`, http.StatusUnauthorized)
			return
		}
		w.Write(served)
	}))
	defer srv.Close()
	cfg := &nodeConfig{API: srv.URL, NodeID: "1", Secret: "s3cret", AutoUpdate: true}
	offerFor := func(b []byte) *nodeapi.AgentUpdate {
		sum := sha256.Sum256(b)
		return &nodeapi.AgentUpdate{Version: want, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(b))}
	}

	var switched []string
	switchAgent = func(appDir, version, prev string) error {
		switched = []string{appDir, version, prev}
		return nil
	}

	// A wrong checksum is refused and nothing lands in bin/.
	bad := offerFor(good)
	bad.SHA256 = strings.Repeat("0", 64)
	if err := selfUpdate(context.Background(), cfg, bad); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("wrong checksum: %v", err)
	}
	// A binary that reports another version is refused.
	served = []byte("#!/bin/sh\necho 6.6.6-evil\n")
	if err := selfUpdate(context.Background(), cfg, offerFor(served)); err == nil || !strings.Contains(err.Error(), "reports") {
		t.Fatalf("wrong version: %v", err)
	}
	if _, err := os.Stat(filepath.Join(binDir, "freeholdy-node."+want)); err == nil || switched != nil {
		t.Fatal("a rejected binary was installed or switched to")
	}

	// The right one is installed and handed to the switch with the rollback target.
	served = good
	if err := selfUpdate(context.Background(), cfg, offerFor(good)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(binDir, "freeholdy-node."+want)); string(b) != string(good) {
		t.Fatal("new build not in bin/")
	}
	if len(switched) != 3 || switched[0] != app && !strings.HasSuffix(switched[0], filepath.Base(app)) ||
		switched[1] != want || switched[2] != "freeholdy-node.1.0.0-old" {
		t.Fatalf("switch called with %v", switched)
	}
}

func TestFailedSwitchIsReportedAndSkipped(t *testing.T) {
	inTempApp(t)
	savedCommit, savedSwitch := commit, switchAgent
	defer func() { commit, switchAgent = savedCommit, savedSwitch; lastAttempt.Store(nil) }()
	commit = "1.0.0-old"
	called := false
	switchAgent = func(string, string, string) error { called = true; return nil }

	// What the switch script leaves behind after a rollback.
	os.MkdirAll(runDir, 0o755)
	os.WriteFile(updateFailedFile, []byte("2.0.0-new\n"+strconv.FormatInt(time.Now().Unix(), 10)+"\nthe new agent did not stay up: panic\n"), 0o644)
	if e := updateError(); !strings.Contains(e, "2.0.0-new") || !strings.Contains(e, "did not stay up") {
		t.Fatalf("update error: %q", e)
	}
	cfg := &nodeConfig{AutoUpdate: true}
	maybeUpdate(context.Background(), cfg, &nodeapi.AgentUpdate{Version: "2.0.0-new"})
	time.Sleep(50 * time.Millisecond)
	if called || updating.Load() {
		t.Fatal("retried a failed version inside the back-off")
	}

	// The failed version itself, once running, clears the record.
	commit = "2.0.0-new"
	markHealthy()
	if _, err := os.Stat(updateFailedFile); err == nil {
		t.Fatal("failure record kept after the version came up")
	}
	if b, _ := os.ReadFile(agentOKFile); string(b) != "2.0.0-new" {
		t.Fatalf("agent-ok: %q", b)
	}
}

func TestPruneBuildsKeepsCurrentAndThreeNewest(t *testing.T) {
	inTempApp(t)
	now := time.Now()
	for i, v := range []string{"a", "b", "c", "d", "e"} {
		p := filepath.Join(binDir, "freeholdy-node."+v)
		os.WriteFile(p, []byte(v), 0o755)
		os.Chtimes(p, now, now.Add(time.Duration(i)*time.Minute)) // e newest
	}
	pruneBuilds()
	var left []string
	entries, _ := os.ReadDir(binDir)
	for _, e := range entries {
		left = append(left, e.Name())
	}
	got := strings.Join(left, ",")
	want := "freeholdy-node,freeholdy-node.1.0.0-old,freeholdy-node.c,freeholdy-node.d,freeholdy-node.e"
	if got != want {
		t.Fatalf("left %s, want %s", got, want)
	}
}
