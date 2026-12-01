package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"
)

// FilterGroup is a named, saved set of included and/or excluded tags ("Work",
// "Personal project") that filters the board in one click. Tags are stored lowercase.
type FilterGroup struct {
	ID          int64
	Name        string
	Tags        []string
	ExcludeTags []string
}

func (g FilterGroup) Tooltip() string {
	var parts []string
	if len(g.Tags) > 0 {
		parts = append(parts, "Show only #"+strings.Join(g.Tags, ", #"))
	}
	if len(g.ExcludeTags) > 0 {
		prefix := "Hide #"
		if len(parts) > 0 {
			prefix = "hide #"
		}
		parts = append(parts, prefix+strings.Join(g.ExcludeTags, ", #"))
	}
	return strings.Join(parts, " · ") + " (click again to show everything)"
}

func loadFilterGroups(q querier) ([]FilterGroup, error) {
	rows, err := q.Query(`SELECT id, name, tags, exclude_tags FROM filter_groups ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FilterGroup
	for rows.Next() {
		var g FilterGroup
		var tags, excludeTags string
		if err := rows.Scan(&g.ID, &g.Name, &tags, &excludeTags); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(tags), &g.Tags); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(excludeTags), &g.ExcludeTags); err != nil {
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

func parseGroupTags(raw string, skip map[string]bool) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, t := range strings.Fields(raw) {
		t = strings.ToLower(normalizeTag(t))
		if t != "" && !seen[t] && !skip[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// saveFilterGroup creates a group, or replaces the tags of the group with the
// same name (case-insensitive). Form: name, tags, exclude_tags (space-separated).
func (a *App) saveFilterGroup(w http.ResponseWriter, r *http.Request) {
	name := strings.Join(strings.Fields(r.FormValue("name")), " ")
	excludeTags := parseGroupTags(r.FormValue("exclude_tags"), nil)
	excluded := make(map[string]bool, len(excludeTags))
	for _, t := range excludeTags {
		excluded[t] = true
	}
	tags := parseGroupTags(r.FormValue("tags"), excluded)
	if name == "" || utf8.RuneCountInString(name) > 40 || (len(tags) == 0 && len(excludeTags) == 0) {
		http.Error(w, "a group needs a name (up to 40 characters) and at least one tag", http.StatusBadRequest)
		return
	}
	tagsJS, _ := json.Marshal(tags)
	excludeJS, _ := json.Marshal(excludeTags)
	if _, err := a.db.Exec(`INSERT INTO filter_groups (name, tags, exclude_tags, position)
		VALUES (?, ?, ?, (SELECT COALESCE(MAX(position), 0) + 1 FROM filter_groups))
		ON CONFLICT(name) DO UPDATE SET name = excluded.name, tags = excluded.tags, exclude_tags = excluded.exclude_tags`,
		name, string(tagsJS), string(excludeJS)); err != nil {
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
