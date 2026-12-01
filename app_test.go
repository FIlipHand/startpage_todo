package main

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 11, 5, 10, 0, 0, 0, time.Local) // a Thursday

func newTestApp(t *testing.T) *App {
	t.Helper()
	db, err := openDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tmpl := template.Must(template.New("").Funcs(funcs).ParseFS(templateFS, "templates/*.html"))
	return &App{db: db, tmpl: tmpl, now: func() time.Time { return fixedNow }}
}

func post(t *testing.T, a *App, path string, vals url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(vals.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST %s: %d %s", path, rec.Code, rec.Body)
	}
	return rec
}

func get(t *testing.T, a *App, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	if rec.Code != 200 {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	return rec
}

func task(t *testing.T, a *App, id int64) *Task {
	t.Helper()
	tasks, err := loadTasks(a.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range tasks {
		if x.ID == id {
			return x
		}
	}
	t.Fatalf("task %d not found", id)
	return nil
}

func TestQuickAdd(t *testing.T) {
	cases := []struct {
		in, title, deadline string
		prio                int
		tags                []string
		notes               string
	}{
		{"Write report #uni !3 @fri", "Write report", "2026-11-06", 3, []string{"uni"}, ""},
		{"Call mom @tomorrow", "Call mom", "2026-11-06", 0, nil, ""},
		{"Thing @thu", "Thing", "2026-11-05", 0, nil, ""}, // today counts
		{"Exam @20.11 #Uni #study", "Exam", "2026-11-20", 0, []string{"Uni", "study"}, ""},
		{"Old @1.1", "Old", "2027-01-01", 0, nil, ""}, // past date rolls to next year
		{"In a week @+1w !low", "In a week", "2026-11-12", 1, nil, ""},
		{"email me@example.com !wow", "email me@example.com !wow", "", 0, nil, ""},
		{`Buy milk #home !2 \ the 2% one, #not-a-tag @fri stays text`, "Buy milk", "", 2, []string{"home"},
			"the 2% one, #not-a-tag @fri stays text"},
		{`Read paper @fri\pages 3-7 \ really`, "Read paper", "2026-11-06", 0, nil, `pages 3-7 \ really`},
		{`Just a title \   `, "Just a title", "", 0, nil, ""},
	}
	for _, c := range cases {
		title, tags, prio, dl, notes := parseQuickAdd(c.in, fixedNow)
		if title != c.title || dl != c.deadline || prio != c.prio || notes != c.notes ||
			strings.Join(tags, ",") != strings.Join(c.tags, ",") {
			t.Errorf("%q → %q %v %d %q %q", c.in, title, tags, prio, dl, notes)
		}
	}
}

func TestSubtasksGroupAndSplitAcrossColumns(t *testing.T) {
	a := newTestApp(t)
	post(t, a, "/tasks", url.Values{"text": {"Task 1 #work"}, "status": {"todo"}}) // 1
	post(t, a, "/tasks", url.Values{"text": {"Sub 1"}, "parent_id": {"1"}})        // 2
	post(t, a, "/tasks", url.Values{"text": {"Sub 2"}, "parent_id": {"1"}})        // 3
	post(t, a, "/tasks", url.Values{"text": {"Subsub 1"}, "parent_id": {"2"}})     // 4
	if task(t, a, 4).Status != "todo" {
		t.Fatal("subtask should inherit the parent's column")
	}

	b, _ := a.loadBoard(0)
	todo := b.Columns[0]
	if len(todo.Cards) != 1 || len(todo.Cards[0].Kids) != 2 || len(todo.Cards[0].Kids[0].Kids) != 1 {
		t.Fatalf("expected one tile with nested tree, got %+v", todo.Cards)
	}

	// Drag only Sub 1 to "doing" (shift held): it leaves the tile, shows a breadcrumb,
	// and its own subtask stays behind in To do with a breadcrumb too.
	post(t, a, "/tasks/move", url.Values{"id": {"2"}, "status": {"doing"}, "parent": {"root"}, "order": {"2"}, "only": {"1"}})
	if task(t, a, 2).ParentID != 1 {
		t.Fatal("moving to another column must keep the logical link")
	}
	b, _ = a.loadBoard(0)
	if len(b.Columns[0].Cards) != 2 || b.Columns[0].Cards[1].CrumbTitle != "Sub 1" {
		t.Fatalf("todo: %+v", b.Columns[0].Cards)
	}
	if c := b.Columns[1].Cards; len(c) != 1 || c[0].CrumbTitle != "Task 1" {
		t.Fatalf("doing: %+v", c)
	}
	if p := b.Columns[0].Cards[0]; p.KidsTotal != 2 || p.KidsDone != 0 || len(p.Kids) != 1 {
		t.Fatalf("progress: %+v", p)
	}
}

func TestDragWholeTileMovesNestedGroup(t *testing.T) {
	a := newTestApp(t)
	post(t, a, "/tasks", url.Values{"text": {"A"}, "status": {"todo"}})
	post(t, a, "/tasks", url.Values{"text": {"B"}, "parent_id": {"1"}})
	post(t, a, "/tasks", url.Values{"text": {"C"}, "parent_id": {"2"}})
	post(t, a, "/tasks/move", url.Values{"id": {"1"}, "status": {"doing"}, "parent": {"root"}, "order": {"1"}})
	for id := int64(1); id <= 3; id++ {
		if s := task(t, a, id).Status; s != "doing" {
			t.Fatalf("task %d status %s, want doing", id, s)
		}
	}
}

func TestDraggingNeverUnlinks(t *testing.T) {
	a := newTestApp(t)
	post(t, a, "/tasks", url.Values{"text": {"A"}, "status": {"todo"}})
	post(t, a, "/tasks", url.Values{"text": {"B"}, "parent_id": {"1"}})
	post(t, a, "/tasks/move", url.Values{"id": {"2"}, "status": {"todo"}, "parent": {"root"}, "order": {"2,1"}})
	if task(t, a, 2).ParentID != 1 {
		t.Fatal("dropping a subtask loose in its parent's column must keep the link")
	}
	rec := post(t, a, "/tasks/2/detach", nil)
	if task(t, a, 2).ParentID != 0 || !strings.Contains(rec.Header().Get("HX-Trigger"), "closeModal") {
		t.Fatal("detach should unlink and close the dialog")
	}
}

func TestDateAndTimeInput(t *testing.T) {
	dates := map[string]string{
		"": "", "06/11/2026": "2026-11-06", "6/11/2026": "2026-11-06", "6.11.2026": "2026-11-06",
		"20/11": "2026-11-20", "fri": "2026-11-06", "2026-11-06": "2026-11-06",
	}
	for in, want := range dates {
		if got, ok := parseUserDate(in, fixedNow); !ok || got != want {
			t.Errorf("date %q → %q %v, want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"31/02/2026", "11/31/2026", "soon"} {
		if _, ok := parseUserDate(bad, fixedNow); ok {
			t.Errorf("date %q should be rejected", bad)
		}
	}
	times := map[string]string{"": "", "9": "09:00", "930": "09:30", "0930": "09:30", "9:30": "09:30", "21.05": "21:05"}
	for in, want := range times {
		if got, ok := parseUserTime(in); !ok || got != want {
			t.Errorf("time %q → %q %v, want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"25:00", "9am", "12:61"} {
		if _, ok := parseUserTime(bad); ok {
			t.Errorf("time %q should be rejected", bad)
		}
	}
	if dmy("2026-11-06") != "06/11/2026" {
		t.Error("dmy")
	}
}

func TestEditEvent(t *testing.T) {
	a := newTestApp(t)
	post(t, a, "/events", url.Values{"date": {"2026-11-06"}, "time": {"14"}, "note": {"Dentist"}})
	form := get(t, a, "/events/1/edit").Body.String()
	if !strings.Contains(form, `value="06/11/2026"`) || !strings.Contains(form, `value="14:00"`) || !strings.Contains(form, "Dentist") {
		t.Fatalf("edit form: %s", form)
	}
	rec := post(t, a, "/events/1", url.Values{"date": {"03/12/2026"}, "time": {"9:15"}, "note": {"Dentist\nbring card"}})
	if !strings.Contains(rec.Body.String(), "December 2026") || !strings.Contains(rec.Header().Get("HX-Trigger"), "closeModal") {
		t.Fatal("calendar should jump to the event's new month and close the dialog")
	}
	var date, tm, note string
	a.db.QueryRow(`SELECT date, time, note FROM events WHERE id = 1`).Scan(&date, &tm, &note)
	if date != "2026-12-03" || tm != "09:15" || note != "Dentist\nbring card" {
		t.Fatalf("saved %q %q %q", date, tm, note)
	}
	cal := get(t, a, "/calendar?m=2026-12&d=2026-12-03").Body.String()
	if !strings.Contains(cal, "<b>09:15</b> Dentist</span>") {
		t.Fatal("calendar cell should show only the first line of the note")
	}
	if !strings.Contains(cal, `title="Dentist`) || !strings.Contains(cal, `>Dentist <span class="chip more">`) {
		t.Fatal("day view should show only the first line, with a marker for the rest")
	}
	if strings.Count(cal, ">Dentist\nbring card<") != 0 || strings.Contains(cal, "bring card</") {
		t.Fatal("second line must not be visible as text")
	}
	// a bad date shows an inline error instead of saving
	rec = post(t, a, "/events/1", url.Values{"date": {"31/02/2026"}, "note": {"x"}})
	if rec.Header().Get("HX-Retarget") != "#form-error" {
		t.Fatal("expected inline error")
	}
}

func TestNoCycles(t *testing.T) {
	a := newTestApp(t)
	post(t, a, "/tasks", url.Values{"text": {"A"}, "status": {"todo"}})
	post(t, a, "/tasks", url.Values{"text": {"B"}, "parent_id": {"1"}})
	post(t, a, "/tasks", url.Values{"text": {"C"}, "parent_id": {"2"}})
	// drop A into C's subtask list
	post(t, a, "/tasks/move", url.Values{"id": {"1"}, "status": {"todo"}, "parent": {"3"}, "order": {"1"}})
	if task(t, a, 1).ParentID != 0 {
		t.Fatal("cycle was created by drag")
	}
	// via the edit form
	post(t, a, "/tasks/1", url.Values{"title": {"A"}, "status": {"todo"}, "priority": {"0"}, "parent_id": {"3"}})
	if task(t, a, 1).ParentID != 0 {
		t.Fatal("cycle was created by edit")
	}
	// the parent picker must not offer A's descendants
	for _, o := range parentOptions(mustTasks(t, a), 1) {
		if o.ID == 2 || o.ID == 3 || o.ID == 1 {
			t.Fatalf("picker offers %d", o.ID)
		}
	}
}

func mustTasks(t *testing.T, a *App) []*Task {
	tasks, err := loadTasks(a.db)
	if err != nil {
		t.Fatal(err)
	}
	return tasks
}

func TestDeleteReparentsOrDeletesTree(t *testing.T) {
	a := newTestApp(t)
	post(t, a, "/tasks", url.Values{"text": {"A"}, "status": {"todo"}})
	post(t, a, "/tasks", url.Values{"text": {"B"}, "parent_id": {"1"}})
	post(t, a, "/tasks", url.Values{"text": {"C"}, "parent_id": {"2"}})
	post(t, a, "/tasks/2/delete", nil)
	if task(t, a, 3).ParentID != 1 {
		t.Fatal("C should move up to A")
	}
	post(t, a, "/tasks/1/delete", url.Values{"tree": {"1"}})
	if n := len(mustTasks(t, a)); n != 0 {
		t.Fatalf("%d tasks left", n)
	}
}

func TestTagsCalendarBookmarksAndPage(t *testing.T) {
	a := newTestApp(t)
	post(t, a, "/tasks", url.Values{"text": {"Report #work @fri !3"}, "status": {"todo"}})
	post(t, a, "/events", url.Values{"date": {"2026-11-06"}, "time": {"14:00"}, "note": {"Dentist"}, "m": {"2026-11"}})
	cal := get(t, a, "/calendar?m=2026-11&d=2026-11-06").Body.String()
	if !strings.Contains(cal, "Dentist") || !strings.Contains(cal, "Report") {
		t.Fatal("calendar is missing the event or the deadline")
	}

	post(t, a, "/bookmarks/groups", url.Values{"name": {"Uni"}})
	post(t, a, "/bookmarks", url.Values{"group_id": {"1"}, "url": {"upel.agh.edu.pl"}})
	post(t, a, "/bookmarks", url.Values{"group_id": {"1"}, "url": {"javascript:alert(1)"}})
	bms, _ := loadBookmarks(a.db)
	if len(bms[0].Links) != 1 || bms[0].Links[0].URL != "https://upel.agh.edu.pl" || bms[0].Links[0].Title != "upel.agh.edu.pl" {
		t.Fatalf("bookmarks: %+v", bms[0].Links)
	}

	page := get(t, a, "/").Body.String()
	for _, want := range []string{"Report", "#work", "Uni", "upel.agh.edu.pl", "November 2026"} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	edit := get(t, a, "/tasks/1/edit").Body.String()
	if !strings.Contains(edit, `value="work"`) || !strings.Contains(edit, `value="06/11/2026"`) {
		t.Error("edit form missing tag or deadline")
	}
}

func TestUnknownRoutes(t *testing.T) {
	a := newTestApp(t)
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, httptest.NewRequest("GET", "/tasks/abc/edit", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestFilterGroups(t *testing.T) {
	a := newTestApp(t)
	post(t, a, "/tasks", url.Values{"text": {"Report #Work #meetings"}, "status": {"todo"}})
	post(t, a, "/filter-groups", url.Values{"name": {"  Work  "}, "tags": {"Work meetings work"}, "exclude_tags": {"Later later"}})
	gs, _ := loadFilterGroups(a.db)
	if len(gs) != 1 || gs[0].Name != "Work" || strings.Join(gs[0].Tags, ",") != "work,meetings" || strings.Join(gs[0].ExcludeTags, ",") != "later" {
		t.Fatalf("saved: %+v", gs)
	}
	// same name (any case) replaces the tags (and excluded tags) instead of adding a second group;
	// a tag listed in both is kept only in exclude_tags.
	board := post(t, a, "/filter-groups", url.Values{"name": {"work"}, "tags": {"uni blocked"}, "exclude_tags": {"blocked"}}).Body.String()
	gs, _ = loadFilterGroups(a.db)
	if len(gs) != 1 || strings.Join(gs[0].Tags, ",") != "uni" || strings.Join(gs[0].ExcludeTags, ",") != "blocked" {
		t.Fatalf("replaced: %+v", gs)
	}
	if !strings.Contains(board, `data-group-tags="uni"`) || !strings.Contains(board, `data-group-exclude="blocked"`) ||
		!strings.Contains(board, `Show only #uni · hide #blocked`) || !strings.Contains(board, `data-tags="meetings work"`) {
		t.Fatalf("board should render the group with excluded tags and lowercase card tags: %s", board)
	}
	// a group with only excluded tags is valid
	board = post(t, a, "/filter-groups", url.Values{"name": {"No Later"}, "exclude_tags": {"later"}}).Body.String()
	gs, _ = loadFilterGroups(a.db)
	if len(gs) != 2 || len(gs[1].Tags) != 0 || strings.Join(gs[1].ExcludeTags, ",") != "later" {
		t.Fatalf("exclude-only group: %+v", gs)
	}
	if !strings.Contains(board, `data-group-tags="" data-group-exclude="later"`) || !strings.Contains(board, `Hide #later`) {
		t.Fatal("board should render exclude-only group")
	}
	for _, bad := range []url.Values{{"name": {""}, "tags": {"x"}}, {"name": {"Empty"}, "tags": {"  "}, "exclude_tags": {" "}}} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/filter-groups", strings.NewReader(bad.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		a.routes().ServeHTTP(rec, req)
		if rec.Code != 400 {
			t.Fatalf("%v accepted: %d", bad, rec.Code)
		}
	}
	post(t, a, "/filter-groups/1/delete", nil)
	if gs, _ = loadFilterGroups(a.db); len(gs) != 1 || gs[0].Name != "No Later" {
		t.Fatal("not deleted")
	}
}
