package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"
)

// FilterGroup is a named, saved set of tags ("Work", "Personal project") that
// filters the board to those tags in one click. Tags are stored lowercase.
type FilterGroup struct {
	ID   int64
	Name string
	Tags []string
}

func loadFilterGroups(q querier) ([]FilterGroup, error) {
	rows, err := q.Query(`SELECT id, name, tags FROM filter_groups ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FilterGroup
	for rows.Next() {
		var g FilterGroup
		var tags string
		if err := rows.Scan(&g.ID, &g.Name, &tags); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(tags), &g.Tags); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// renderBoard re-renders the board without announcing a task change
// (filter groups don't affect the calendar).
func (a *App) renderBoard(w http.ResponseWriter) {
	b, err := a.loadBoard(0)
	if err != nil {
		serverError(w, err)
		return
	}
	a.render(w, "board", b)
}

// saveFilterGroup creates a group, or replaces the tags of the group with the
// same name (case-insensitive). Form: name, tags (space-separated).
func (a *App) saveFilterGroup(w http.ResponseWriter, r *http.Request) {
	name := strings.Join(strings.Fields(r.FormValue("name")), " ")
	var tags []string
	seen := map[string]bool{}
	for _, t := range strings.Fields(r.FormValue("tags")) {
		t = strings.ToLower(normalizeTag(t))
		if t != "" && !seen[t] {
			seen[t] = true
			tags = append(tags, t)
		}
	}
	if name == "" || utf8.RuneCountInString(name) > 40 || len(tags) == 0 {
		http.Error(w, "a group needs a name (up to 40 characters) and at least one tag", http.StatusBadRequest)
		return
	}
	js, _ := json.Marshal(tags)
	if _, err := a.db.Exec(`INSERT INTO filter_groups (name, tags, position)
		VALUES (?, ?, (SELECT COALESCE(MAX(position), 0) + 1 FROM filter_groups))
		ON CONFLICT(name) DO UPDATE SET name = excluded.name, tags = excluded.tags`, name, string(js)); err != nil {
		serverError(w, err)
		return
	}
	a.renderBoard(w)
}

func (a *App) deleteFilterGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, err := a.db.Exec(`DELETE FROM filter_groups WHERE id = ?`, id); err != nil {
		serverError(w, err)
		return
	}
	a.renderBoard(w)
}
