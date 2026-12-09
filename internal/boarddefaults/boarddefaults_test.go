package boarddefaults

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/marcus/td/internal/db"
	"github.com/marcus/td/internal/query"
)

func withQueryValidator(t *testing.T) {
	t.Helper()
	prev := db.QueryValidator
	db.QueryValidator = func(q string) error {
		_, err := query.Parse(q)
		return err
	}
	t.Cleanup(func() { db.QueryValidator = prev })
}

func TestBoardDefaultsParseValidates(t *testing.T) {
	withQueryValidator(t)
	data := []byte(`[
		{"name": "Ready", "query": "status = open"},
		{"name": "Backlog", "query": "priority <= P1", "view_mode": "backlog"},
		{"name": "  ", "query": "status = open"},
		{"name": "Broken", "query": "status = = ("},
		{"name": "Odd", "query": "", "view_mode": "grid"}
	]`)
	boards, invalid, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(boards) != 2 || boards[0].Name != "Ready" || boards[1].ViewMode != "backlog" {
		t.Fatalf("valid boards = %+v", boards)
	}
	if len(invalid) != 3 || invalid[0].Index != 2 || invalid[1].Name != "Broken" || invalid[2].Name != "Odd" {
		t.Fatalf("invalid = %+v", invalid)
	}
}

func TestBoardDefaultsParseRejectsMalformedJSON(t *testing.T) {
	if _, _, err := Parse([]byte(`{"name": "x"}`)); err == nil {
		t.Fatal("expected error for non-array JSON")
	}
}

func TestBoardDefaultsLoadMissingFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	boards, invalid, err := Load()
	if err != nil || boards != nil || invalid != nil {
		t.Fatalf("Load() = %v, %v, %v", boards, invalid, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".config")); !os.IsNotExist(err) {
		t.Fatalf("Load created the config dir: %v", err)
	}
}

func TestBoardDefaultsApply(t *testing.T) {
	withQueryValidator(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, ".config", "td")
	if err := os.MkdirAll(cfg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, FileName), []byte(`[
		{"name": "Ready", "query": "status = open"},
		{"name": "Triage", "query": "priority <= P1", "view_mode": "backlog"},
		{"name": "Broken", "query": "status = = ("}
	]`), 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Initialize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	if _, err := database.CreateBoardLogged("ready", "", "ses_test"); err != nil {
		t.Fatal(err)
	}

	res, err := LoadAndApply(database, "ses_test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Created) != 1 || res.Created[0].Name != "Triage" || res.Created[0].ViewMode != "backlog" {
		t.Fatalf("created = %+v", res.Created)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Name != "Ready" {
		t.Fatalf("skipped = %+v", res.Skipped)
	}
	if len(res.Invalid) != 1 || res.Invalid[0].Name != "Broken" || len(res.Failed) != 0 {
		t.Fatalf("invalid = %+v failed = %+v", res.Invalid, res.Failed)
	}

	triage, err := database.GetBoardByName("Triage")
	if err != nil {
		t.Fatal(err)
	}
	if triage.ViewMode != "backlog" || triage.Query != "priority <= P1" {
		t.Fatalf("stored board = %+v", triage)
	}
	var logged int
	if err := database.Conn().QueryRow(`SELECT COUNT(*) FROM action_log WHERE entity_id = ? AND session_id = ?`, triage.ID, "ses_test").Scan(&logged); err != nil {
		t.Fatal(err)
	}
	if logged != 2 {
		t.Fatalf("action_log rows for created board = %d, want create + view-mode update", logged)
	}

	again, err := LoadAndApply(database, "ses_test")
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Created) != 0 || len(again.Skipped) != 2 {
		t.Fatalf("second apply = %+v", again)
	}
}
