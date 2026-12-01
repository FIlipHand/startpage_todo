package main

import (
	"context"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func init() { scryptWorkFactor = 10 } // fast passphrase hashing in tests

// memRemote is a fake server: one file in memory, shared by two "machines".
type memRemote struct {
	data   []byte
	exists bool
	puts   int
}

func (m *memRemote) Fetch(context.Context) ([]byte, bool, error) {
	return append([]byte(nil), m.data...), m.exists, nil
}
func (m *memRemote) Put(_ context.Context, d []byte) error {
	m.data, m.exists = append([]byte(nil), d...), true
	m.puts++
	return nil
}

const pass = "correct horse battery staple"

func newMachine(t *testing.T, srv *memRemote) *App {
	a := newTestApp(t)
	a.dataDir = t.TempDir()
	a.newRemote = func(host, path string) Remote { return srv }
	return a
}

func startSync(t *testing.T, a *App, extra url.Values) string {
	t.Helper()
	v := url.Values{"host": {"myserver"}, "path": {"startpage.sync"}, "passphrase": {pass}}
	for k, x := range extra {
		v[k] = x
	}
	return post(t, a, "/sync/start", v).Body.String()
}

func review(t *testing.T, a *App) *MergeResult {
	t.Helper()
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	s := a.syncSess
	if s == nil {
		t.Fatal("no sync in progress")
	}
	return merge(s.base, s.local, s.remote, s.dec)
}

func findTask(t *testing.T, a *App, title string) (string, Record) {
	t.Helper()
	snap, err := exportSnapshot(a.db)
	if err != nil {
		t.Fatal(err)
	}
	for uid, r := range snap.Tables["tasks"] {
		if r["title"] == title {
			return uid, r
		}
	}
	t.Fatalf("task %q not found", title)
	return "", nil
}

func taskID(t *testing.T, a *App, title string) string {
	t.Helper()
	var id int64
	if err := a.db.QueryRow(`SELECT id FROM tasks WHERE title = ?`, title).Scan(&id); err != nil {
		t.Fatalf("task %q: %v", title, err)
	}
	return strconv.FormatInt(id, 10)
}

func TestSyncTwoMachines(t *testing.T) {
	srv := &memRemote{}
	A := newMachine(t, srv)
	B := newMachine(t, srv)

	// --- machine A has some data and syncs first; the file doesn't exist yet ---
	post(t, A, "/tasks", url.Values{"text": {"Thesis #uni !3 @fri \\ first notes"}, "status": {"todo"}})
	post(t, A, "/tasks", url.Values{"text": {"Read papers"}, "parent_id": {"1"}})
	post(t, A, "/tasks", url.Values{"text": {"Old thing"}, "status": {"todo"}})
	post(t, A, "/events", url.Values{"date": {"2026-11-28"}, "time": {"18"}, "note": {"Dinner"}})
	post(t, A, "/bookmarks/groups", url.Values{"name": {"Uni"}})
	post(t, A, "/bookmarks", url.Values{"group_id": {"1"}, "url": {"upel.agh.edu.pl"}})
	post(t, A, "/filter-groups", url.Values{"name": {"Uni"}, "tags": {"uni"}, "exclude_tags": {"done-later"}})
	if rec := uploadPin(t, A, tinyPNG(), map[string]string{"anchor": "main", "x": "0.5", "y": "10", "w": "200", "rot": "1"}); rec.Code != 200 {
		t.Fatal(rec.Body)
	}

	body := startSync(t, A, nil)
	if !strings.Contains(body, `name="confirm"`) || srv.exists {
		t.Fatal("the first sync must ask for the passphrase twice before creating the file")
	}
	body = startSync(t, A, url.Values{"confirm": {"typo"}})
	if !strings.Contains(body, "passphrases don&#39;t match") {
		t.Fatal("mismatched confirmation must be refused")
	}
	body = startSync(t, A, url.Values{"confirm": {pass}})
	if !strings.Contains(body, "Synced ✓") || !srv.exists || strings.Contains(string(srv.data), "Thesis") {
		t.Fatalf("A's first sync should upload an encrypted file directly: %s", body)
	}

	// --- machine B joins: wrong passphrase first ---
	body = startSync(t, B, url.Values{"passphrase": {"nope"}})
	if !strings.Contains(body, "wrong passphrase") {
		t.Fatal("wrong passphrase must be reported")
	}
	startSync(t, B, nil)
	res := review(t, B)
	if res.Pending() != 0 || len(res.Changes) < 8 {
		t.Fatalf("B should get A's rows as solved additions, got %d changes, %d pending", len(res.Changes), res.Pending())
	}
	if body := post(t, B, "/sync/apply", nil).Body.String(); !strings.Contains(body, "Synced ✓") {
		t.Fatal(body)
	}
	_, sub := findTask(t, B, "Read papers")
	thesisUID, thesis := findTask(t, B, "Thesis")
	if sub["parent"] != thesisUID || thesis["tags"] != "uni" || thesis["notes"] != "first notes" || thesis["priority"] != "3" {
		t.Fatalf("B's copy is wrong: %v / %v", thesis, sub)
	}
	snapB, _ := exportSnapshot(B.db)
	if len(snapB.Tables["events"]) != 1 || len(snapB.Tables["bookmarks"]) != 1 || len(snapB.Tables["pins"]) != 1 ||
		len(snapB.Tables["filter_groups"]) != 1 {
		t.Fatalf("B is missing rows: %+v", snapB.Tables)
	}
	gsB, _ := loadFilterGroups(B.db)
	if len(gsB) != 1 || strings.Join(gsB[0].Tags, ",") != "uni" || strings.Join(gsB[0].ExcludeTags, ",") != "done-later" {
		t.Fatalf("B filter group mismatch: %+v", gsB)
	}

	// --- both machines edit, offline ---
	idA := taskID(t, A, "Thesis")
	post(t, A, "/tasks/move", url.Values{"id": {idA}, "status": {"doing"}, "parent": {"root"}, "order": {idA}, "only": {"1"}})
	post(t, A, "/tasks/"+idA, url.Values{"title": {"Thesis"}, "status": {"doing"}, "priority": {"3"}, "deadline": {"fri"},
		"tags": {"uni, writing"}, "notes": {"first notes\nA: ask supervisor"}})
	post(t, A, "/tasks/"+taskID(t, A, "Old thing")+"/delete", nil)

	idB := taskID(t, B, "Thesis")
	post(t, B, "/tasks/"+idB, url.Values{"title": {"Thesis draft"}, "status": {"todo"}, "priority": {"3"}, "deadline": {"fri"},
		"tags": {"uni, deep-work"}, "notes": {"first notes\nB: chapter 2"}})
	post(t, B, "/tasks", url.Values{"text": {"New on B"}, "status": {"todo"}})

	// A syncs: nothing new remotely, its changes go up
	if body := startSync(t, A, nil); !strings.Contains(body, "Synced ✓") {
		t.Fatalf("A should sync without review: %s", body)
	}

	// B syncs: status + deletion are automatic, notes conflict, tags merge
	startSync(t, B, nil)
	res = review(t, B)
	var notesConflict *Change
	auto := map[string]bool{}
	for _, c := range res.Changes {
		if c.Pending() {
			if c.FieldLabel != "notes" {
				t.Fatalf("unexpected conflict: %+v", c)
			}
			notesConflict = c
		} else {
			auto[c.Kind+":"+c.FieldLabel] = true
		}
	}
	if notesConflict == nil || !auto["edit:status"] || !auto["delete:"] || !auto["edit:tags"] || res.Pending() != 1 {
		t.Fatalf("got changes %v, conflict %v", auto, notesConflict)
	}
	if !strings.Contains(notesConflict.Suggest, "A: ask supervisor") || !strings.Contains(notesConflict.Suggest, "B: chapter 2") {
		t.Fatalf("merge suggestion should contain both lines: %q", notesConflict.Suggest)
	}
	if body := post(t, B, "/sync/apply", nil).Body.String(); !strings.Contains(body, "Resolve the remaining conflicts") {
		t.Fatal("apply must be refused while a conflict is open")
	}
	page := post(t, B, "/sync/decide", url.Values{"id": {notesConflict.ID}, "choice": {"custom"},
		"custom": {"first notes\r\nA: ask supervisor\r\nB: chapter 2 (merged)"}}).Body.String()
	if !strings.Contains(page, "Apply &amp; upload") {
		t.Fatal("after resolving, apply should be enabled")
	}
	if body := post(t, B, "/sync/apply", nil).Body.String(); !strings.Contains(body, "Synced ✓") {
		t.Fatal(body)
	}
	_, thesisB := findTask(t, B, "Thesis draft")
	if thesisB["status"] != "doing" || thesisB["notes"] != "first notes\nA: ask supervisor\nB: chapter 2 (merged)" ||
		thesisB["tags"] != "deep-work uni writing" {
		t.Fatalf("merged on B: %v", thesisB)
	}
	if _, r := findTaskMaybe(B, "Old thing"); r != nil {
		t.Fatal("deletion from A should have reached B")
	}

	// A syncs again: gets B's title, merged notes, tags and new task without conflicts
	startSync(t, A, nil)
	if res := review(t, A); res.Pending() != 0 {
		t.Fatalf("A should have no conflicts: %+v", res.Changes)
	}
	post(t, A, "/sync/apply", nil)
	snapA, _ := exportSnapshot(A.db)
	snapB, _ = exportSnapshot(B.db)
	if snapshotHashSubstance(snapA) != snapshotHashSubstance(snapB) {
		t.Fatal("after both synced, the machines should hold the same data")
	}
}

func findTaskMaybe(a *App, title string) (string, Record) {
	snap, _ := exportSnapshot(a.db)
	for uid, r := range snap.Tables["tasks"] {
		if r["title"] == title {
			return uid, r
		}
	}
	return "", nil
}

// snapshotHashSubstance ignores layout-only fields (positions may legitimately differ).
func snapshotHashSubstance(s *Snapshot) string {
	cp := newSnapshot()
	for _, t := range syncTables {
		for uid, r := range s.Tables[t.Name] {
			c := Record{}
			for _, f := range t.Fields {
				if !f.Cosmetic {
					c[f.Key] = r[f.Key]
				}
			}
			cp.Tables[t.Name][uid] = c
		}
	}
	return snapshotHash(cp)
}

func TestSyncGuards(t *testing.T) {
	srv := &memRemote{}
	A := newMachine(t, srv)
	B := newMachine(t, srv)
	post(t, A, "/tasks", url.Values{"text": {"One"}, "status": {"todo"}})
	startSync(t, A, url.Values{"confirm": {pass}})

	// local edit during review → refused
	startSync(t, B, nil)
	post(t, B, "/tasks", url.Values{"text": {"typed during review"}, "status": {"todo"}})
	if body := post(t, B, "/sync/apply", nil).Body.String(); !strings.Contains(body, "changed on this machine during the review") {
		t.Fatal(body)
	}

	// the other machine syncs during review → refused
	startSync(t, B, nil)
	post(t, A, "/tasks", url.Values{"text": {"Two"}, "status": {"todo"}})
	startSync(t, A, nil)
	if body := post(t, B, "/sync/apply", nil).Body.String(); !strings.Contains(body, "other machine synced in the meantime") {
		t.Fatal(body)
	}

	// cancel leaves everything untouched
	startSync(t, B, nil)
	puts := srv.puts
	post(t, B, "/sync/cancel", nil)
	if B.syncSess != nil || srv.puts != puts {
		t.Fatal("cancel should drop the session and upload nothing")
	}

	// bad host/path never reach ssh
	body := post(t, B, "/sync/start", url.Values{"host": {"-oProxyCommand=evil"}, "path": {"x"}, "passphrase": {pass}}).Body.String()
	if !strings.Contains(body, "host can only contain") {
		t.Fatal("option-like host must be rejected")
	}
	body = post(t, B, "/sync/start", url.Values{"host": {"srv"}, "path": {"a;rm -rf ~"}, "passphrase": {pass}}).Body.String()
	if !strings.Contains(body, "file path can only contain") {
		t.Fatal("shell characters in the path must be rejected")
	}
	if getSetting(B.db, "sync_host") != "myserver" {
		t.Fatal("host details should be remembered from the last valid sync")
	}
}

func TestSyncRemoteFileMissingAfterwards(t *testing.T) {
	srv := &memRemote{}
	A := newMachine(t, srv)
	post(t, A, "/tasks", url.Values{"text": {"Keep me"}, "status": {"todo"}})
	startSync(t, A, url.Values{"confirm": {pass}})
	srv.data, srv.exists = nil, false // someone deleted the file on the server
	body := startSync(t, A, nil)
	if !strings.Contains(body, "Synced ✓") || !srv.exists {
		t.Fatalf("a missing file must not look like 'everything was deleted': %s", body)
	}
	findTask(t, A, "Keep me")
}

func TestMergeSetAndCycles(t *testing.T) {
	if got := mergeSet("a b c", "a b d", "b c e"); got != "b d e" {
		t.Fatalf("mergeSet = %q", got)
	}
	if got := mergeSet("", "Work", "work"); got != "Work" {
		t.Fatalf("case-insensitive: %q", got)
	}
	// Machine 1 put X under Y, machine 2 put Y under X.
	base := newSnapshot()
	base.Tables["tasks"]["x"] = Record{"title": "X", "status": "todo", "parent": ""}
	base.Tables["tasks"]["y"] = Record{"title": "Y", "status": "todo", "parent": ""}
	local, remote := newSnapshot(), newSnapshot()
	local.Tables["tasks"]["x"] = Record{"title": "X", "status": "todo", "parent": "y"}
	local.Tables["tasks"]["y"] = Record{"title": "Y", "status": "todo", "parent": ""}
	remote.Tables["tasks"]["x"] = Record{"title": "X", "status": "todo", "parent": ""}
	remote.Tables["tasks"]["y"] = Record{"title": "Y", "status": "todo", "parent": "x"}
	res := merge(base, local, remote, nil)
	x, y := res.Merged.Tables["tasks"]["x"], res.Merged.Tables["tasks"]["y"]
	if x["parent"] == "y" && y["parent"] == "x" {
		t.Fatal("cycle not broken")
	}
	found := false
	for _, c := range res.Changes {
		if c.Kind == "note" && strings.Contains(c.Message, "nested tasks inside each other") {
			found = true
		}
	}
	if !found {
		t.Fatal("breaking a cycle should be reported")
	}

	// Machine 1 included #x, machine 2 excluded #x in the same filter group: exclude wins.
	base = newSnapshot()
	base.Tables["filter_groups"]["g1"] = Record{"name": "Work", "tags": "work", "exclude_tags": ""}
	local, remote = newSnapshot(), newSnapshot()
	local.Tables["filter_groups"]["g1"] = Record{"name": "Work", "tags": "work x", "exclude_tags": ""}
	remote.Tables["filter_groups"]["g1"] = Record{"name": "Work", "tags": "work", "exclude_tags": "x"}
	res = merge(base, local, remote, nil)
	g1 := res.Merged.Tables["filter_groups"]["g1"]
	if g1["tags"] != "work" || g1["exclude_tags"] != "x" {
		t.Fatalf("filter group overlap not resolved: %+v", g1)
	}
}

func TestSyncBaseFileIsPrivate(t *testing.T) {
	srv := &memRemote{}
	A := newMachine(t, srv)
	startSync(t, A, url.Values{"confirm": {pass}})
	if _, err := loadBase(filepath.Join(A.dataDir, "sync-base.json.gz")); err != nil {
		t.Fatal(err)
	}
}
