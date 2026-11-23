package main

import (
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Task struct {
	ID        int64
	ParentID  int64 // 0 = top level
	Title     string
	Notes     string
	Status    string
	Priority  int
	Deadline  string // YYYY-MM-DD or ""
	Position  float64
	Collapsed bool
	Archived  bool
	Tags      []string
}

type statusDef struct{ Key, Title string }

var statuses = []statusDef{
	{"todo", "To do"},
	{"doing", "In progress"},
	{"done", "Done"},
}

var priorities = []struct {
	Val   int
	Label string
}{{0, "None"}, {1, "Low"}, {2, "Medium"}, {3, "High"}}

func validStatus(s string) bool {
	for _, st := range statuses {
		if st.Key == s {
			return true
		}
	}
	return false
}

func loadTasks(q querier) ([]*Task, error) {
	rows, err := q.Query(`SELECT id, COALESCE(parent_id, 0), title, notes, status, priority,
		COALESCE(deadline, ''), position, collapsed, archived
		FROM tasks ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []*Task
	byID := map[int64]*Task{}
	for rows.Next() {
		t := &Task{}
		if err := rows.Scan(&t.ID, &t.ParentID, &t.Title, &t.Notes, &t.Status, &t.Priority,
			&t.Deadline, &t.Position, &t.Collapsed, &t.Archived); err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
		byID[t.ID] = t
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	trows, err := q.Query(`SELECT tt.task_id, tg.name FROM task_tags tt
		JOIN tags tg ON tg.id = tt.tag_id ORDER BY tg.name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer trows.Close()
	for trows.Next() {
		var id int64
		var name string
		if err := trows.Scan(&id, &name); err != nil {
			return nil, err
		}
		if t := byID[id]; t != nil {
			t.Tags = append(t.Tags, name)
		}
	}
	return tasks, trows.Err()
}

func activeTags(q querier) ([]string, error) {
	rows, err := q.Query(`SELECT DISTINCT tg.name FROM tags tg
		JOIN task_tags tt ON tt.tag_id = tg.id
		JOIN tasks t ON t.id = tt.task_id
		WHERE t.archived = 0 ORDER BY tg.name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func normalizeTag(s string) string {
	s = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(s), "#"))
	return strings.Join(strings.Fields(s), "-")
}

func setTaskTags(q querier, taskID int64, tags []string) error {
	if _, err := q.Exec(`DELETE FROM task_tags WHERE task_id = ?`, taskID); err != nil {
		return err
	}
	for _, raw := range tags {
		name := normalizeTag(raw)
		if name == "" {
			continue
		}
		if _, err := q.Exec(`INSERT INTO tags(name) VALUES (?) ON CONFLICT(name) DO NOTHING`, name); err != nil {
			return err
		}
		if _, err := q.Exec(`INSERT OR IGNORE INTO task_tags(task_id, tag_id)
			SELECT ?, id FROM tags WHERE name = ?`, taskID, name); err != nil {
			return err
		}
	}
	return cleanupTags(q)
}

func cleanupTags(q querier) error {
	_, err := q.Exec(`DELETE FROM tags WHERE id NOT IN (SELECT tag_id FROM task_tags)`)
	return err
}

// isAncestor reports whether anc is node itself or one of node's ancestors.
func isAncestor(q querier, anc, node int64) (bool, error) {
	cur := node
	for i := 0; cur != 0 && i < 10000; i++ {
		if cur == anc {
			return true, nil
		}
		var p sql.NullInt64
		err := q.QueryRow(`SELECT parent_id FROM tasks WHERE id = ?`, cur).Scan(&p)
		if err == sql.ErrNoRows {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		cur = p.Int64
	}
	return false, nil
}

// groupMembers returns the descendants of id that are visually nested inside its
// tile: children with the same status (and their same-status children, recursively).
func groupMembers(q querier, id int64, status string) ([]int64, error) {
	var out []int64
	queue := []int64{id}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		rows, err := q.Query(`SELECT id FROM tasks WHERE parent_id = ? AND status = ? AND archived = 0`, cur, status)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var kid int64
			if err := rows.Scan(&kid); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, kid)
			queue = append(queue, kid)
		}
		rows.Close()
	}
	return out, nil
}

func setStatus(q querier, id int64, status string) error {
	_, err := q.Exec(`UPDATE tasks SET status = ?,
		done_at = CASE WHEN ? = 'done' THEN COALESCE(done_at, CURRENT_TIMESTAMP) ELSE NULL END
		WHERE id = ?`, status, status, id)
	return err
}

// ---------- board view model ----------

type Card struct {
	*Task
	Kids       []*Card
	CrumbID    int64  // parent shown as a breadcrumb (it lives in another column)
	CrumbTitle string // empty when nested inside its parent's tile
	KidsDone   int
	KidsTotal  int
	DueLabel   string
	DueClass   string
	OpenSub    bool // render the "add subtask" input open
}

type Column struct {
	Status, Title string
	Count         int
	Cards         []*Card
}

type Board struct {
	Columns []Column
	Tags    []string
	Groups  []FilterGroup
}

func buildBoard(tasks []*Task, tags []string, now time.Time, openSub int64) Board {
	byID := map[int64]*Task{}
	children := map[int64][]*Task{}
	for _, t := range tasks {
		byID[t.ID] = t
	}
	for _, t := range tasks { // tasks arrive sorted by position
		if t.ParentID != 0 && byID[t.ParentID] != nil {
			children[t.ParentID] = append(children[t.ParentID], t)
		}
	}

	var mk func(t *Task, nested bool) *Card
	mk = func(t *Task, nested bool) *Card {
		c := &Card{Task: t, OpenSub: t.ID == openSub}
		if p := byID[t.ParentID]; p != nil && !nested {
			c.CrumbID, c.CrumbTitle = p.ID, p.Title
		}
		for _, k := range children[t.ID] {
			c.KidsTotal++
			if k.Status == "done" {
				c.KidsDone++
			}
			if k.Status == t.Status && !k.Archived {
				c.Kids = append(c.Kids, mk(k, true))
			}
		}
		c.DueLabel, c.DueClass = dueInfo(t.Deadline, t.Status == "done", now)
		return c
	}

	var b Board
	b.Tags = tags
	for _, st := range statuses {
		col := Column{Status: st.Key, Title: st.Title}
		for _, t := range tasks {
			if t.Archived || t.Status != st.Key {
				continue
			}
			col.Count++
			p := byID[t.ParentID]
			if p == nil || p.Status != t.Status || p.Archived {
				col.Cards = append(col.Cards, mk(t, false))
			}
		}
		b.Columns = append(b.Columns, col)
	}
	return b
}

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
}

func dueInfo(deadline string, done bool, now time.Time) (label, class string) {
	if deadline == "" {
		return "", ""
	}
	d, err := time.ParseInLocation("2006-01-02", deadline, time.Local)
	if err != nil {
		return deadline, ""
	}
	days := int(math.Round(d.Sub(dateOnly(now)).Hours() / 24))
	switch {
	case days == 0:
		label = "today"
	case days == 1:
		label = "tomorrow"
	case days == -1:
		label = "yesterday"
	case days > 1 && days < 7:
		label = d.Format("Mon")
	case d.Year() == now.Year():
		label = d.Format("02/01")
	default:
		label = d.Format("02/01/2006")
	}
	if !done {
		switch {
		case days < 0:
			class = "overdue"
		case days <= 2:
			class = "soon"
		}
	}
	return label, class
}

// ---------- quick add ----------

// parseQuickAdd understands: #tag  !1 !2 !3 (or !low !med !high)  @date  \ notes
// where date is today, tomorrow, mon..sun, +3d, 2026-11-20, 20.11 or 20.11.2026.
// Everything after the first backslash becomes the notes, verbatim.
func parseQuickAdd(s string, now time.Time) (title string, tags []string, prio int, deadline, notes string) {
	s, notes, _ = strings.Cut(s, `\`)
	notes = strings.TrimSpace(notes)
	var words []string
	for _, f := range strings.Fields(s) {
		switch {
		case len(f) > 1 && f[0] == '#':
			tags = append(tags, f[1:])
		case len(f) > 1 && f[0] == '!':
			if p, ok := parsePriority(f[1:]); ok {
				prio = p
			} else {
				words = append(words, f)
			}
		case len(f) > 1 && f[0] == '@':
			if d, ok := parseDate(f[1:], now); ok {
				deadline = d
			} else {
				words = append(words, f)
			}
		default:
			words = append(words, f)
		}
	}
	return strings.Join(words, " "), tags, prio, deadline, notes
}

func parsePriority(s string) (int, bool) {
	switch strings.ToLower(s) {
	case "1", "l", "low":
		return 1, true
	case "2", "m", "med", "medium":
		return 2, true
	case "3", "h", "high", "!":
		return 3, true
	}
	return 0, false
}

var weekdays = map[string]time.Weekday{
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
}

func parseDate(s string, now time.Time) (string, bool) {
	today := dateOnly(now)
	s = strings.ToLower(s)
	switch s {
	case "today", "tod":
		return today.Format("2006-01-02"), true
	case "tomorrow", "tom", "tmr":
		return today.AddDate(0, 0, 1).Format("2006-01-02"), true
	}
	if len(s) >= 3 {
		if wd, ok := weekdays[s[:3]]; ok {
			diff := (int(wd) - int(today.Weekday()) + 7) % 7
			return today.AddDate(0, 0, diff).Format("2006-01-02"), true
		}
	}
	if strings.HasPrefix(s, "+") {
		n, unit := s[1:], "d"
		if strings.HasSuffix(n, "d") || strings.HasSuffix(n, "w") {
			n, unit = n[:len(n)-1], n[len(n)-1:]
		}
		if k, err := strconv.Atoi(n); err == nil {
			if unit == "w" {
				k *= 7
			}
			return today.AddDate(0, 0, k).Format("2006-01-02"), true
		}
	}
	if t, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
		return t.Format("2006-01-02"), true
	}
	for _, layout := range []string{"2/1/2006", "2.1.2006", "2-1-2006"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.Format("2006-01-02"), true
		}
	}
	for _, layout := range []string{"2/1", "2.1"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			t = time.Date(today.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
			if t.Before(today) {
				t = t.AddDate(1, 0, 0)
			}
			return t.Format("2006-01-02"), true
		}
	}
	return "", false
}

// parseUserDate reads a date typed into a form field: dd/mm/yyyy, plus everything
// quick-add understands (fri, tomorrow, 20.11, +3d …). Empty input is valid (= no date).
func parseUserDate(s string, now time.Time) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", true
	}
	return parseDate(s, now)
}

// parseUserTime reads a 24h time: 9, 930, 0930, 9:30, 09.30, 21:05 → "HH:MM".
// Empty input is valid (= no time).
func parseUserTime(s string) (string, bool) {
	s = strings.TrimSpace(strings.Replace(s, ".", ":", 1))
	if s == "" {
		return "", true
	}
	if !strings.Contains(s, ":") {
		switch len(s) {
		case 1, 2:
			s += ":00"
		case 3, 4:
			s = s[:len(s)-2] + ":" + s[len(s)-2:]
		}
	}
	t, err := time.Parse("15:04", s)
	if err != nil {
		return "", false
	}
	return t.Format("15:04"), true
}

// dmy formats an ISO date (YYYY-MM-DD) as dd/mm/yyyy.
func dmy(iso string) string {
	t, err := time.Parse("2006-01-02", iso)
	if err != nil {
		return iso
	}
	return t.Format("02/01/2006")
}

// ---------- parent picker ----------

type parentOption struct {
	ID    int64
	Title string
	Depth int
}

// parentOptions lists every task that could become the parent of `self`
// (i.e. not self, not one of its descendants, not archived), in tree order.
func parentOptions(tasks []*Task, self int64) []parentOption {
	children := map[int64][]*Task{}
	byID := map[int64]*Task{}
	for _, t := range tasks {
		byID[t.ID] = t
	}
	for _, t := range tasks {
		pid := t.ParentID
		if byID[pid] == nil {
			pid = 0
		}
		children[pid] = append(children[pid], t)
	}
	for _, list := range children {
		sort.SliceStable(list, func(i, j int) bool {
			return statusRank(list[i].Status) < statusRank(list[j].Status)
		})
	}
	var out []parentOption
	var walk func(pid int64, depth int)
	walk = func(pid int64, depth int) {
		for _, t := range children[pid] {
			if t.ID == self || t.Archived {
				continue // skips the whole subtree of self, so no cycles possible
			}
			title := t.Title
			if t.Status == "done" {
				title += " ✓"
			}
			out = append(out, parentOption{t.ID, title, depth})
			walk(t.ID, depth+1)
		}
	}
	walk(0, 0)
	return out
}

func statusRank(s string) int {
	for i, st := range statuses {
		if st.Key == s {
			return i
		}
	}
	return len(statuses)
}

func parseIDList(s string) []int64 {
	var out []int64
	for _, p := range strings.Split(s, ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64); err == nil {
			out = append(out, id)
		}
	}
	return out
}

func mustID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("bad id %q", s)
	}
	return id, nil
}
