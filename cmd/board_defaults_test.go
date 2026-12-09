package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcus/td/internal/boarddefaults"
	"github.com/marcus/td/internal/db"
)

func runTDIn(t *testing.T, dir, home string, args ...string) (string, string) {
	t.Helper()
	child := exec.Command(buildTD(t), args...)
	child.Dir = dir
	child.Env = append(os.Environ(), "TD_FEATURE_SYNC_AUTOSYNC=false", "TD_FEATURE_SYNC_CLI=false", "TD_CONTEXT_ID=test-board-defaults", "HOME="+home)
	var stdout, stderr bytes.Buffer
	child.Stdout, child.Stderr = &stdout, &stderr
	if err := child.Run(); err != nil {
		t.Fatalf("td %v: %v\nstdout: %s\nstderr: %s", args, err, stdout.String(), stderr.String())
	}
	return stdout.String(), stderr.String()
}

func TestBoardDefaultsInitAndReapply(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".config", "td")
	if err := os.MkdirAll(cfg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "boards.json"), []byte(`[
		{"name": "Ready", "query": "status = open"},
		{"name": "Triage", "query": "priority <= P1", "view_mode": "backlog"},
		{"name": "Broken", "query": "status = = ("}
	]`), 0o644); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()

	runTDIn(t, project, home, "init")

	database, err := db.Open(project)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := database.GetBoardByName("Ready")
	if err != nil {
		t.Fatalf("init did not create Ready: %v", err)
	}
	triage, err := database.GetBoardByName("Triage")
	if err != nil || triage.ViewMode != "backlog" {
		t.Fatalf("init Triage = %+v, %v", triage, err)
	}
	if _, err := database.GetBoardByName("Broken"); err == nil {
		t.Fatal("invalid default board was created")
	}
	if err := database.DeleteBoardLogged(ready.ID, "ses_test"); err != nil {
		t.Fatal(err)
	}
	_ = database.Close()

	out, _ := runTDIn(t, project, home, "board", "defaults", "--json")
	var res boarddefaults.Result
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if len(res.Created) != 1 || res.Created[0].Name != "Ready" {
		t.Fatalf("created = %+v", res.Created)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Name != "Triage" || len(res.Invalid) != 1 {
		t.Fatalf("skipped = %+v invalid = %+v", res.Skipped, res.Invalid)
	}
}

func TestBoardDefaultsInitWithBrokenFileStillSucceeds(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".config", "td")
	if err := os.MkdirAll(cfg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "boards.json"), []byte(`not json`), 0o644); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()

	_, stderr := runTDIn(t, project, home, "init")
	if _, err := os.Stat(filepath.Join(project, ".todos")); err != nil {
		t.Fatalf("init did not create .todos: %v (stderr %s)", err, stderr)
	}
	if !strings.Contains(stderr, "default boards not applied") {
		t.Fatalf("missing warning, stderr: %s", stderr)
	}
}
