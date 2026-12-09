// Package boarddefaults reads the user's global default boards from
// ~/.config/td/boards.json and applies them to a project.
package boarddefaults

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/marcus/td/internal/db"
	"github.com/marcus/td/internal/syncconfig"
)

// FileName is kept apart from config.json because it may be a read-only
// symlink (e.g. home-manager), while td rewrites config.json.
const FileName = "boards.json"

// Board is one entry in boards.json.
type Board struct {
	Name     string `json:"name"`
	Query    string `json:"query"`
	ViewMode string `json:"view_mode,omitempty"`
}

// Invalid is an entry that failed validation and was skipped.
type Invalid struct {
	Index int    `json:"index"`
	Name  string `json:"name"`
	Error string `json:"error"`
}

// Created is a board that Apply created.
type Created struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Query    string `json:"query"`
	ViewMode string `json:"view_mode"`
}

// Skipped is a default whose name already exists in the project.
type Skipped struct {
	Name     string `json:"name"`
	Existing string `json:"existing_id"`
}

// Failed is a default that could not be created.
type Failed struct {
	Name  string `json:"name"`
	Error string `json:"error"`
}

// Result reports what Apply did with each default.
type Result struct {
	Created []Created `json:"created"`
	Skipped []Skipped `json:"skipped"`
	Invalid []Invalid `json:"invalid"`
	Failed  []Failed  `json:"failed"`
}

// Path returns the boards.json path without creating the config directory.
func Path() (string, error) {
	dir, err := syncconfig.ConfigDirPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, FileName), nil
}

// Load reads boards.json. A missing file yields no defaults. Entries that
// fail validation are returned as Invalid rather than failing the load.
func Load() ([]Board, []Invalid, error) {
	path, err := Path()
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}
	return Parse(data)
}

// Parse decodes and validates the contents of boards.json.
func Parse(data []byte) ([]Board, []Invalid, error) {
	var entries []Board
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", FileName, err)
	}
	var valid []Board
	var invalid []Invalid
	for i, b := range entries {
		b.Name = strings.TrimSpace(b.Name)
		if err := validate(b); err != nil {
			invalid = append(invalid, Invalid{Index: i, Name: b.Name, Error: err.Error()})
			continue
		}
		valid = append(valid, b)
	}
	return valid, invalid, nil
}

func validate(b Board) error {
	if b.Name == "" {
		return errors.New("name is required")
	}
	switch b.ViewMode {
	case "", "swimlanes", "backlog":
	default:
		return fmt.Errorf("invalid view_mode %q (must be 'swimlanes' or 'backlog')", b.ViewMode)
	}
	if err := db.ValidateBoardQuery(b.Query); err != nil {
		return fmt.Errorf("invalid query: %w", err)
	}
	return nil
}

// Apply creates each default whose name does not already resolve to a board
// in the project, through the same logged paths `td board create` and
// `td board edit --view-mode` use.
func Apply(database *db.DB, boards []Board, sessionID string) Result {
	var res Result
	for _, def := range boards {
		if existing, err := database.GetBoardByName(def.Name); err == nil {
			res.Skipped = append(res.Skipped, Skipped{Name: def.Name, Existing: existing.ID})
			continue
		}
		board, err := database.CreateBoardLogged(def.Name, def.Query, sessionID)
		if err != nil {
			res.Failed = append(res.Failed, Failed{Name: def.Name, Error: err.Error()})
			continue
		}
		if def.ViewMode != "" && def.ViewMode != board.ViewMode {
			if err := database.UpdateBoardViewMode(board.ID, def.ViewMode); err != nil {
				res.Failed = append(res.Failed, Failed{Name: def.Name, Error: fmt.Sprintf("set view mode: %v", err)})
				continue
			}
			board.ViewMode = def.ViewMode
			if err := database.UpdateBoardLogged(board, sessionID); err != nil {
				res.Failed = append(res.Failed, Failed{Name: def.Name, Error: fmt.Sprintf("set view mode: %v", err)})
				continue
			}
		}
		res.Created = append(res.Created, Created{ID: board.ID, Name: board.Name, Query: board.Query, ViewMode: board.ViewMode})
	}
	return res
}

// LoadAndApply loads boards.json and applies it. Invalid entries are folded
// into the result.
func LoadAndApply(database *db.DB, sessionID string) (Result, error) {
	boards, invalid, err := Load()
	if err != nil {
		return Result{}, err
	}
	res := Apply(database, boards, sessionID)
	res.Invalid = invalid
	return res, nil
}
