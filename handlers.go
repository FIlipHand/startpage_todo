package main

import (
	"bytes"
	"database/sql"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type App struct {
	db   *sql.DB
	tmpl *template.Template
	now  func() time.Time
	ver  string // cache-buster for static assets

	dataDir   string                         // where the sync base is kept (next to the database)
	newRemote func(host, path string) Remote // the server storage (scp; a fake in tests)
	syncMu    sync.Mutex
	syncSess  *syncSession

	favicons *faviconCache // bookmark icons, fetched by the server
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheFor(http.FileServerFS(static))))

	mux.HandleFunc("GET /{$}", a.index)

	mux.HandleFunc("POST /tasks", a.createTask)
	mux.HandleFunc("POST /tasks/move", a.moveTask)
	mux.HandleFunc("POST /tasks/archive-done", a.archiveDone)
	mux.HandleFunc("GET /tasks/{id}/edit", a.editTask)
	mux.HandleFunc("GET /tasks/{id}/subform", a.subform)
	mux.HandleFunc("POST /tasks/{id}", a.updateTask)
	mux.HandleFunc("POST /tasks/{id}/delete", a.deleteTask)
	mux.HandleFunc("POST /tasks/{id}/detach", a.detachTask)
	mux.HandleFunc("POST /tasks/{id}/toggle", a.toggleTask)

	mux.HandleFunc("POST /filter-groups", a.saveFilterGroup)
	mux.HandleFunc("POST /filter-groups/{id}/delete", a.deleteFilterGroup)

	mux.HandleFunc("GET /sync", a.syncOpen)
	mux.HandleFunc("POST /sync/start", a.syncStart)
	mux.HandleFunc("POST /sync/decide", a.syncDecide)
	mux.HandleFunc("POST /sync/apply", a.syncApply)
	mux.HandleFunc("POST /sync/cancel", a.syncCancel)

	mux.HandleFunc("GET /calendar", a.calendar)
	mux.HandleFunc("POST /events", a.createEvent)
	mux.HandleFunc("GET /events/{id}/edit", a.editEvent)
	mux.HandleFunc("POST /events/{id}", a.updateEvent)
	mux.HandleFunc("POST /events/{id}/delete", a.deleteEvent)

	mux.HandleFunc("POST /pins", a.createPin)
	mux.HandleFunc("GET /pins/{id}/img", a.pinImage)
	mux.HandleFunc("POST /pins/{id}", a.updatePin)
	mux.HandleFunc("POST /pins/{id}/delete", a.deletePin)

	mux.HandleFunc("POST /bookmarks", a.createBookmark)
	mux.HandleFunc("POST /bookmarks/move", a.moveBookmark)
	mux.HandleFunc("GET /bookmarks/{id}/favicon", a.bookmarkFavicon)
	mux.HandleFunc("POST /bookmarks/{id}/rename", a.renameBookmark)
	mux.HandleFunc("POST /bookmarks/{id}/delete", a.deleteBookmark)
	mux.HandleFunc("POST /bookmarks/groups", a.createGroup)
	mux.HandleFunc("POST /bookmarks/groups/move", a.moveGroups)
	mux.HandleFunc("POST /bookmarks/groups/{id}/rename", a.renameGroup)
	mux.HandleFunc("POST /bookmarks/groups/{id}/delete", a.deleteGroup)
	return mux
}

func cacheFor(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		h.ServeHTTP(w, r)
	})
}

// ---------- helpers ----------

func (a *App) render(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := a.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		serverError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(buf.Bytes())
}

func serverError(w http.ResponseWriter, err error) {
	log.Printf("error: %v", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := mustID(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

// formError shows msg inside the element #targetID of the submitting form,
// leaving everything the user typed in place.
func formError(w http.ResponseWriter, targetID, msg string) {
	w.Header().Set("HX-Retarget", "#"+targetID)
	w.Header().Set("HX-Reswap", "innerHTML")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, template.HTMLEscapeString(msg))
}

// withTx runs fn in a transaction. With one DB connection, everything inside
// fn must go through tx.
func (a *App) withTx(fn func(tx *sql.Tx) error) error {
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// errNoop aborts a transaction without it being an error (e.g. a rejected move).
var errNoop = errors.New("noop")

// ---------- page ----------

type pageData struct {
	Board     Board
	Bookmarks []*BookmarkGroup
	Calendar  *Calendar
	Pins      []Pin
	V         string
}

func (a *App) index(w http.ResponseWriter, r *http.Request) {
	now := a.now()
	board, err := a.loadBoard(0)
	if err != nil {
		serverError(w, err)
		return
	}
	bms, err := loadBookmarks(a.db)
	if err != nil {
		serverError(w, err)
		return
	}
	cal, err := buildCalendar(a.db, now, now, now)
	if err != nil {
		serverError(w, err)
		return
	}
	pins, err := loadPins(a.db)
	if err != nil {
		serverError(w, err)
		return
	}
	a.render(w, "index", pageData{board, bms, cal, pins, a.ver})
}

// ---------- tasks ----------

func (a *App) loadBoard(openSub int64) (Board, error) {
	tasks, err := loadTasks(a.db)
	if err != nil {
		return Board{}, err
	}
	tags, err := activeTags(a.db)
	if err != nil {
		return Board{}, err
	}
	b := buildBoard(tasks, tags, a.now(), openSub)
	if b.Groups, err = loadFilterGroups(a.db); err != nil {
		return Board{}, err
	}
	return b, nil
}

// boardChanged re-renders the board and tells the page that tasks changed
// (so the calendar refreshes its deadlines). Extra triggers are sent too.
func (a *App) boardChanged(w http.ResponseWriter, openSub int64, triggers ...string) {
	b, err := a.loadBoard(openSub)
	if err != nil {
		serverError(w, err)
		return
	}
	w.Header().Set("HX-Trigger", strings.Join(append([]string{"tasksChanged"}, triggers...), ", "))
	a.render(w, "board", b)
}

func (a *App) createTask(w http.ResponseWriter, r *http.Request) {
	title, tags, prio, deadline, notes := parseQuickAdd(r.FormValue("text"), a.now())
	parentID, _ := strconv.ParseInt(r.FormValue("parent_id"), 10, 64)
	status := r.FormValue("status")
	if title == "" {
		a.boardChanged(w, parentID)
		return
	}
	err := a.withTx(func(tx *sql.Tx) error {
		if parentID != 0 {
			var ps string
			err := tx.QueryRow(`SELECT status FROM tasks WHERE id = ?`, parentID).Scan(&ps)
			if err == sql.ErrNoRows {
				parentID = 0
			} else if err != nil {
				return err
			} else if !validStatus(status) {
				status = ps
			}
		}
		if !validStatus(status) {
			status = "todo"
		}
		var pos float64
		if err := tx.QueryRow(`SELECT COALESCE(MAX(position), 0) + 1 FROM tasks`).Scan(&pos); err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT INTO tasks (parent_id, title, notes, status, priority, deadline, position, done_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, CASE WHEN ? = 'done' THEN CURRENT_TIMESTAMP END)`,
			nullID(parentID), title, notes, status, prio, nullStr(deadline), pos, status)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		if parentID != 0 { // make sure the new subtask is visible
			if _, err := tx.Exec(`UPDATE tasks SET collapsed = 0 WHERE id = ?`, parentID); err != nil {
				return err
			}
		}
		return setTaskTags(tx, id, tags)
	})
	if err != nil {
		serverError(w, err)
		return
	}
	a.boardChanged(w, parentID)
}

func (a *App) subform(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var t Task
	err := a.db.QueryRow(`SELECT id, status FROM tasks WHERE id = ?`, id).Scan(&t.ID, &t.Status)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	a.render(w, "subform", t)
}

// moveTask handles a drag & drop. Form values:
//
//	id      the dragged task
//	status  column it was dropped into
//	parent  "root" (dropped loose in a column: the parent link is kept) or the id
//	        of the task whose subtask list it landed in (becomes its new parent)
//	order   comma-separated ids of the destination list, in their new order
//	only    "1" = move just this card, not the subtasks nested in its tile
func (a *App) moveTask(w http.ResponseWriter, r *http.Request) {
	id, err := mustID(r.FormValue("id"))
	status := r.FormValue("status")
	if err != nil || !validStatus(status) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	err = a.withTx(func(tx *sql.Tx) error {
		var curStatus string
		var curParent int64
		if err := tx.QueryRow(`SELECT status, COALESCE(parent_id, 0) FROM tasks WHERE id = ?`, id).
			Scan(&curStatus, &curParent); err != nil {
			return err
		}

		// Dragging never breaks a link; unlinking is done in the edit dialog.
		newParent := curParent
		if p := r.FormValue("parent"); p != "root" {
			pid, err := mustID(p)
			if err != nil {
				return err
			}
			cycle, err := isAncestor(tx, id, pid)
			if err != nil {
				return err
			}
			if cycle {
				return errNoop
			}
			newParent = pid
		}

		ids := []int64{id}
		if r.FormValue("only") != "1" && status != curStatus {
			members, err := groupMembers(tx, id, curStatus)
			if err != nil {
				return err
			}
			ids = append(ids, members...)
		}
		for _, mid := range ids {
			if err := setStatus(tx, mid, status); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`UPDATE tasks SET parent_id = ? WHERE id = ?`, nullID(newParent), id); err != nil {
			return err
		}
		for i, oid := range parseIDList(r.FormValue("order")) {
			if _, err := tx.Exec(`UPDATE tasks SET position = ? WHERE id = ?`, i, oid); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil && err != errNoop {
		serverError(w, err)
		return
	}
	a.boardChanged(w, 0)
}

type editData struct {
	Task       *Task
	Parents    []parentOption
	HasKids    bool
	ParentName string
	Statuses   []statusDef
	Priorities any
	AllTags    []string
}

func (a *App) editTask(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	tasks, err := loadTasks(a.db)
	if err != nil {
		serverError(w, err)
		return
	}
	d := editData{Statuses: statuses, Priorities: priorities}
	for _, t := range tasks {
		if t.ID == id {
			d.Task = t
		}
		if t.ParentID == id {
			d.HasKids = true
		}
	}
	if d.Task == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	for _, t := range tasks {
		if t.ID == d.Task.ParentID {
			d.ParentName = t.Title
		}
	}
	d.Parents = parentOptions(tasks, id)
	d.AllTags, _ = activeTags(a.db)
	a.render(w, "task-edit", d)
}

func (a *App) updateTask(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	status := r.FormValue("status")
	prio, _ := strconv.Atoi(r.FormValue("priority"))
	parentID, _ := strconv.ParseInt(r.FormValue("parent_id"), 10, 64)
	if title == "" || !validStatus(status) || prio < 0 || prio > 3 {
		formError(w, "form-error", "Title can't be empty.")
		return
	}
	deadline, ok := parseUserDate(r.FormValue("deadline"), a.now())
	if !ok {
		formError(w, "form-error", "Couldn't read the deadline. Use dd/mm/yyyy.")
		return
	}
	err := a.withTx(func(tx *sql.Tx) error {
		if parentID != 0 {
			cycle, err := isAncestor(tx, id, parentID)
			if err != nil {
				return err
			}
			if cycle {
				parentID = 0
			}
		}
		if _, err := tx.Exec(`UPDATE tasks SET title = ?, notes = ?, priority = ?, deadline = ?, parent_id = ? WHERE id = ?`,
			title, strings.TrimSpace(r.FormValue("notes")), prio, nullStr(deadline), nullID(parentID), id); err != nil {
			return err
		}
		if err := setStatus(tx, id, status); err != nil {
			return err
		}
		return setTaskTags(tx, id, strings.Split(r.FormValue("tags"), ","))
	})
	if err != nil {
		serverError(w, err)
		return
	}
	a.boardChanged(w, 0, "closeModal")
}

func (a *App) deleteTask(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	err := a.withTx(func(tx *sql.Tx) error {
		if r.FormValue("tree") == "1" {
			if _, err := tx.Exec(`WITH RECURSIVE sub(id) AS (
					SELECT ? UNION ALL SELECT t.id FROM tasks t JOIN sub ON t.parent_id = sub.id)
				DELETE FROM tasks WHERE id IN (SELECT id FROM sub)`, id); err != nil {
				return err
			}
		} else {
			// Subtasks move up one level instead of becoming orphans.
			if _, err := tx.Exec(`UPDATE tasks SET parent_id = (SELECT parent_id FROM tasks WHERE id = ?)
				WHERE parent_id = ?`, id, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM tasks WHERE id = ?`, id); err != nil {
				return err
			}
		}
		return cleanupTags(tx)
	})
	if err != nil {
		serverError(w, err)
		return
	}
	a.boardChanged(w, 0, "closeModal")
}

func (a *App) detachTask(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, err := a.db.Exec(`UPDATE tasks SET parent_id = NULL WHERE id = ?`, id); err != nil {
		serverError(w, err)
		return
	}
	a.boardChanged(w, 0, "closeModal")
}

func (a *App) toggleTask(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, err := a.db.Exec(`UPDATE tasks SET collapsed = 1 - collapsed WHERE id = ?`, id); err != nil {
		serverError(w, err)
		return
	}
	a.boardChanged(w, 0)
}

func (a *App) archiveDone(w http.ResponseWriter, r *http.Request) {
	if _, err := a.db.Exec(`UPDATE tasks SET archived = 1 WHERE status = 'done' AND archived = 0`); err != nil {
		serverError(w, err)
		return
	}
	a.boardChanged(w, 0)
}

// ---------- calendar ----------

func (a *App) calendar(w http.ResponseWriter, r *http.Request) {
	a.renderCalendar(w, r.FormValue("m"), r.FormValue("d"))
}

func (a *App) renderCalendar(w http.ResponseWriter, m, d string) {
	now := a.now()
	today := dateOnly(now)
	sel, errD := time.ParseInLocation("2006-01-02", d, time.Local)
	month, errM := time.ParseInLocation("2006-01", m, time.Local)
	switch {
	case errM != nil && errD != nil:
		month, sel = today, today
	case errM != nil:
		month = sel
	case errD != nil:
		if month.Year() == today.Year() && month.Month() == today.Month() {
			sel = today
		} else {
			sel = month
		}
	}
	cal, err := buildCalendar(a.db, month, sel, now)
	if err != nil {
		serverError(w, err)
		return
	}
	a.render(w, "calendar", cal)
}

func (a *App) createEvent(w http.ResponseWriter, r *http.Request) {
	date := r.FormValue("date")
	note := strings.TrimSpace(r.FormValue("note"))
	if _, err := time.Parse("2006-01-02", date); err != nil {
		http.Error(w, "bad date", http.StatusBadRequest)
		return
	}
	tm, ok := parseUserTime(r.FormValue("time"))
	if !ok {
		formError(w, "event-add-error", "Time should be HH:MM, e.g. 14:30.")
		return
	}
	if note != "" || tm != "" {
		if _, err := a.db.Exec(`INSERT INTO events (date, time, note) VALUES (?, ?, ?)`, date, tm, note); err != nil {
			serverError(w, err)
			return
		}
	}
	a.renderCalendar(w, r.FormValue("m"), date)
}

func (a *App) deleteEvent(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, err := a.db.Exec(`DELETE FROM events WHERE id = ?`, id); err != nil {
		serverError(w, err)
		return
	}
	w.Header().Set("HX-Trigger", "closeModal")
	a.renderCalendar(w, r.FormValue("m"), r.FormValue("d"))
}

type Event struct {
	ID               int64
	Date, Time, Note string
}

func (a *App) editEvent(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	e := Event{ID: id}
	err := a.db.QueryRow(`SELECT date, time, note FROM events WHERE id = ?`, id).Scan(&e.Date, &e.Time, &e.Note)
	if err == sql.ErrNoRows {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	a.render(w, "event-edit", e)
}

func (a *App) updateEvent(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	date, ok := parseUserDate(r.FormValue("date"), a.now())
	if !ok || date == "" {
		formError(w, "form-error", "Couldn't read the date. Use dd/mm/yyyy.")
		return
	}
	tm, ok := parseUserTime(r.FormValue("time"))
	if !ok {
		formError(w, "form-error", "Time should be HH:MM, e.g. 14:30.")
		return
	}
	note := strings.TrimSpace(r.FormValue("note"))
	if note == "" && tm == "" {
		formError(w, "form-error", "Add a time or a note (or delete the event).")
		return
	}
	if _, err := a.db.Exec(`UPDATE events SET date = ?, time = ?, note = ? WHERE id = ?`, date, tm, note, id); err != nil {
		serverError(w, err)
		return
	}
	// Jump the calendar to wherever the event now is.
	w.Header().Set("HX-Trigger", "closeModal")
	a.renderCalendar(w, date[:7], date)
}

// ---------- bookmarks ----------

func (a *App) renderBookmarks(w http.ResponseWriter) {
	groups, err := loadBookmarks(a.db)
	if err != nil {
		serverError(w, err)
		return
	}
	a.render(w, "bookmarks", groups)
}

func (a *App) bookmarkExec(w http.ResponseWriter, query string, args ...any) {
	if _, err := a.db.Exec(query, args...); err != nil {
		serverError(w, err)
		return
	}
	a.renderBookmarks(w)
}

func (a *App) createGroup(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		a.renderBookmarks(w)
		return
	}
	a.bookmarkExec(w, `INSERT INTO bookmark_groups (name, position)
		VALUES (?, (SELECT COALESCE(MAX(position), 0) + 1 FROM bookmark_groups))`, name)
}

func (a *App) renameGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.Header.Get("HX-Prompt"))
	if name == "" {
		a.renderBookmarks(w)
		return
	}
	a.bookmarkExec(w, `UPDATE bookmark_groups SET name = ? WHERE id = ?`, name, id)
}

func (a *App) deleteGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	a.bookmarkExec(w, `DELETE FROM bookmark_groups WHERE id = ?`, id)
}

func (a *App) moveGroups(w http.ResponseWriter, r *http.Request) {
	err := a.withTx(func(tx *sql.Tx) error {
		for i, id := range parseIDList(r.FormValue("order")) {
			if _, err := tx.Exec(`UPDATE bookmark_groups SET position = ? WHERE id = ?`, i, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		serverError(w, err)
		return
	}
	a.renderBookmarks(w)
}

func (a *App) createBookmark(w http.ResponseWriter, r *http.Request) {
	groupID, err := mustID(r.FormValue("group_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	u, ok := normalizeURL(r.FormValue("url"))
	if !ok {
		a.renderBookmarks(w)
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	if title == "" {
		title = hostOf(u)
	}
	a.bookmarkExec(w, `INSERT INTO bookmarks (group_id, title, url, position)
		VALUES (?, ?, ?, (SELECT COALESCE(MAX(position), 0) + 1 FROM bookmarks))`, groupID, title, u)
}

func (a *App) renameBookmark(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	title := strings.TrimSpace(r.Header.Get("HX-Prompt"))
	if title == "" {
		a.renderBookmarks(w)
		return
	}
	a.bookmarkExec(w, `UPDATE bookmarks SET title = ? WHERE id = ?`, title, id)
}

func (a *App) deleteBookmark(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	a.bookmarkExec(w, `DELETE FROM bookmarks WHERE id = ?`, id)
}

func (a *App) moveBookmark(w http.ResponseWriter, r *http.Request) {
	id, err1 := mustID(r.FormValue("id"))
	groupID, err2 := mustID(r.FormValue("group_id"))
	if err1 != nil || err2 != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	err := a.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE bookmarks SET group_id = ? WHERE id = ?`, groupID, id); err != nil {
			return err
		}
		for i, oid := range parseIDList(r.FormValue("order")) {
			if _, err := tx.Exec(`UPDATE bookmarks SET position = ? WHERE id = ?`, i, oid); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		serverError(w, err)
		return
	}
	a.renderBookmarks(w)
}
