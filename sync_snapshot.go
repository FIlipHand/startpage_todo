package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"filippo.io/age"
)

// A Snapshot is the whole synced state in a machine-independent form: every row
// is keyed by its uid and references other rows by uid. It is what gets
// encrypted and stored on the server, and what is kept locally as the "base"
// (the state both machines agreed on at the last sync).
type Snapshot struct {
	Version int                          `json:"version"`
	Tables  map[string]map[string]Record `json:"tables"`
	Blobs   map[string][]byte            `json:"blobs,omitempty"` // picture data by sha256
}

// Record holds one row's fields as canonical strings, so comparing is just ==.
type Record map[string]string

const snapshotVersion = 1

func newSnapshot() *Snapshot {
	s := &Snapshot{Version: snapshotVersion, Tables: map[string]map[string]Record{}, Blobs: map[string][]byte{}}
	for _, t := range syncTables {
		s.Tables[t.Name] = map[string]Record{}
	}
	return s
}

// ---------- schema of what is synced ----------

type fieldKind int

const (
	kText     fieldKind = iota // short text, can be hand-edited in a conflict
	kLongText                  // multi-line text, gets the 3-way editor
	kStatus
	kPriority
	kDate
	kTime
	kBool
	kSet // space-separated set (tags); merged per element
	kRef // uid of a row in Ref
	kHidden
)

type fieldSpec struct {
	Key, Label string
	Kind       fieldKind
	Ref        string
	Cosmetic   bool // layout only (order, collapsed, picture placement): merged silently
}

type tableSpec struct {
	Name, Noun string
	Fields     []fieldSpec
}

func fld(key, label string, kind fieldKind) fieldSpec {
	return fieldSpec{Key: key, Label: label, Kind: kind}
}
func ref(key, label, table string) fieldSpec {
	return fieldSpec{Key: key, Label: label, Kind: kRef, Ref: table}
}
func cosmetic(key string) fieldSpec { return fieldSpec{Key: key, Kind: kHidden, Cosmetic: true} }

// In dependency order (groups before their bookmarks).
var syncTables = []tableSpec{
	{"bookmark_groups", "bookmark group", []fieldSpec{fld("name", "name", kText), cosmetic("position")}},
	{"bookmarks", "bookmark", []fieldSpec{
		ref("group", "group", "bookmark_groups"), fld("title", "title", kText), fld("url", "URL", kText), cosmetic("position")}},
	{"tasks", "task", []fieldSpec{
		fld("title", "title", kText), fld("notes", "notes", kLongText), fld("status", "status", kStatus),
		fld("priority", "priority", kPriority), fld("deadline", "deadline", kDate), fld("tags", "tags", kSet),
		ref("parent", "part of", "tasks"), fld("archived", "archived", kBool),
		cosmetic("position"), cosmetic("collapsed")}},
	{"events", "event", []fieldSpec{fld("date", "date", kDate), fld("time", "time", kTime), fld("note", "note", kLongText)}},
	{"filter_groups", "tag group", []fieldSpec{
		fld("name", "name", kText), fld("tags", "tags", kSet), fld("exclude_tags", "excluded tags", kSet), cosmetic("position")}},
	{"pins", "picture", []fieldSpec{
		{Key: "img", Kind: kHidden}, {Key: "mime", Kind: kHidden},
		cosmetic("x"), cosmetic("y"), cosmetic("w"), cosmetic("rot"), cosmetic("z"), cosmetic("anchor")}},
}

func tableByName(name string) tableSpec {
	for _, t := range syncTables {
		if t.Name == name {
			return t
		}
	}
	panic("unknown sync table " + name)
}

func fmtFloat(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
func fmtBool(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// joinSet canonicalises a tag set: deduplicated case-insensitively, sorted, space-joined.
func joinSet(items []string) string {
	seen := map[string]bool{}
	var out []string
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it != "" && !seen[strings.ToLower(it)] {
			seen[strings.ToLower(it)] = true
			out = append(out, it)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
	return strings.Join(out, " ")
}

func splitSet(s string) []string { return strings.Fields(s) }

// ---------- export: database → snapshot ----------

func exportSnapshot(q querier) (*Snapshot, error) {
	s := newSnapshot()
	scan := func(query string, fn func(rows *sql.Rows) error) error {
		rows, err := q.Query(query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := fn(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}

	err := scan(`SELECT uid, name, position FROM bookmark_groups`, func(r *sql.Rows) error {
		var uid, name string
		var pos float64
		if err := r.Scan(&uid, &name, &pos); err != nil {
			return err
		}
		s.Tables["bookmark_groups"][uid] = Record{"name": name, "position": fmtFloat(pos)}
		return nil
	})
	if err != nil {
		return nil, err
	}

	err = scan(`SELECT b.uid, g.uid, b.title, b.url, b.position FROM bookmarks b
		JOIN bookmark_groups g ON g.id = b.group_id`, func(r *sql.Rows) error {
		var uid, group, title, url string
		var pos float64
		if err := r.Scan(&uid, &group, &title, &url, &pos); err != nil {
			return err
		}
		s.Tables["bookmarks"][uid] = Record{"group": group, "title": title, "url": url, "position": fmtFloat(pos)}
		return nil
	})
	if err != nil {
		return nil, err
	}

	tags := map[string][]string{}
	err = scan(`SELECT t.uid, tg.name FROM task_tags tt
		JOIN tags tg ON tg.id = tt.tag_id JOIN tasks t ON t.id = tt.task_id`, func(r *sql.Rows) error {
		var uid, name string
		if err := r.Scan(&uid, &name); err != nil {
			return err
		}
		tags[uid] = append(tags[uid], name)
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = scan(`SELECT t.uid, COALESCE(p.uid, ''), t.title, t.notes, t.status, t.priority,
		COALESCE(t.deadline, ''), t.position, t.collapsed, t.archived
		FROM tasks t LEFT JOIN tasks p ON p.id = t.parent_id`, func(r *sql.Rows) error {
		var uid, parent, title, notes, status, deadline string
		var prio int
		var pos float64
		var collapsed, archived bool
		if err := r.Scan(&uid, &parent, &title, &notes, &status, &prio, &deadline, &pos, &collapsed, &archived); err != nil {
			return err
		}
		s.Tables["tasks"][uid] = Record{
			"title": title, "notes": notes, "status": status, "priority": strconv.Itoa(prio),
			"deadline": deadline, "tags": joinSet(tags[uid]), "parent": parent, "archived": fmtBool(archived),
			"position": fmtFloat(pos), "collapsed": fmtBool(collapsed),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	err = scan(`SELECT uid, date, time, note FROM events`, func(r *sql.Rows) error {
		var uid, date, tm, note string
		if err := r.Scan(&uid, &date, &tm, &note); err != nil {
			return err
		}
		s.Tables["events"][uid] = Record{"date": date, "time": tm, "note": note}
		return nil
	})
	if err != nil {
		return nil, err
	}

	err = scan(`SELECT uid, name, tags, exclude_tags, position FROM filter_groups`, func(r *sql.Rows) error {
		var uid, name, tagJSON, excludeJSON string
		var pos float64
		if err := r.Scan(&uid, &name, &tagJSON, &excludeJSON, &pos); err != nil {
			return err
		}
		var list, excludeList []string
		json.Unmarshal([]byte(tagJSON), &list)
		json.Unmarshal([]byte(excludeJSON), &excludeList)
		s.Tables["filter_groups"][uid] = Record{
			"name": name, "tags": joinSet(list), "exclude_tags": joinSet(excludeList), "position": fmtFloat(pos),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	err = scan(`SELECT uid, mime, data, x, y, w, rot, z, anchor FROM pins`, func(r *sql.Rows) error {
		var uid, mime, anchor string
		var data []byte
		var x, y, w, rot float64
		var z int
		if err := r.Scan(&uid, &mime, &data, &x, &y, &w, &rot, &z, &anchor); err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		img := hex.EncodeToString(sum[:])
		s.Blobs[img] = data
		s.Tables["pins"][uid] = Record{"img": img, "mime": mime, "x": fmtFloat(x), "y": fmtFloat(y),
			"w": fmtFloat(w), "rot": fmtFloat(rot), "z": strconv.Itoa(z), "anchor": anchor}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// ---------- apply: merged snapshot → database ----------

// applySnapshot makes the database match `merged`. `local` is what the database
// held when the sync started; rows that are unchanged are left untouched.
func applySnapshot(tx *sql.Tx, local, merged *Snapshot) error {
	ids := func(table string) (map[string]int64, error) {
		rows, err := tx.Query(`SELECT uid, id FROM ` + table)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		m := map[string]int64{}
		for rows.Next() {
			var uid string
			var id int64
			if err := rows.Scan(&uid, &id); err != nil {
				return nil, err
			}
			m[uid] = id
		}
		return m, rows.Err()
	}
	deleteMissing := func(table string) error {
		m, err := ids(table)
		if err != nil {
			return err
		}
		for uid, id := range m {
			if _, keep := merged.Tables[table][uid]; !keep {
				if _, err := tx.Exec(`DELETE FROM `+table+` WHERE id = ?`, id); err != nil {
					return err
				}
			}
		}
		return nil
	}
	changed := func(table, uid string) bool {
		l, ok := local.Tables[table][uid]
		return !ok || !recordsEqual(l, merged.Tables[table][uid])
	}
	num := func(s string) float64 { f, _ := strconv.ParseFloat(s, 64); return f }

	// Deletions first where nothing depends on the row. Bookmark groups go last:
	// deleting one cascades to its bookmarks, which may have moved elsewhere.
	for _, t := range []string{"filter_groups", "events", "pins", "tasks", "bookmarks"} {
		if err := deleteMissing(t); err != nil {
			return err
		}
	}

	// bookmark groups, then bookmarks
	for uid, r := range merged.Tables["bookmark_groups"] {
		if !changed("bookmark_groups", uid) {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO bookmark_groups (uid, name, position) VALUES (?, ?, ?)
			ON CONFLICT(uid) DO UPDATE SET name = excluded.name, position = excluded.position`,
			uid, r["name"], num(r["position"])); err != nil {
			return err
		}
	}
	groupIDs, err := ids("bookmark_groups")
	if err != nil {
		return err
	}
	for uid, r := range merged.Tables["bookmarks"] {
		if !changed("bookmarks", uid) {
			continue
		}
		gid, ok := groupIDs[r["group"]]
		if !ok {
			return fmt.Errorf("bookmark %q: missing group", r["title"])
		}
		if _, err := tx.Exec(`INSERT INTO bookmarks (uid, group_id, title, url, position) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(uid) DO UPDATE SET group_id = excluded.group_id, title = excluded.title,
				url = excluded.url, position = excluded.position`,
			uid, gid, r["title"], r["url"], num(r["position"])); err != nil {
			return err
		}
	}
	if err := deleteMissing("bookmark_groups"); err != nil {
		return err
	}

	// tasks: rows first, then parent links (a parent may be inserted after its child)
	for uid, r := range merged.Tables["tasks"] {
		if !changed("tasks", uid) {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO tasks (uid, title, notes, status, priority, deadline, position, collapsed, archived, done_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, CASE WHEN ? = 'done' THEN CURRENT_TIMESTAMP END)
			ON CONFLICT(uid) DO UPDATE SET title = excluded.title, notes = excluded.notes, status = excluded.status,
				priority = excluded.priority, deadline = excluded.deadline, position = excluded.position,
				collapsed = excluded.collapsed, archived = excluded.archived,
				done_at = CASE WHEN excluded.status = 'done' THEN COALESCE(tasks.done_at, CURRENT_TIMESTAMP) END`,
			uid, r["title"], r["notes"], r["status"], num(r["priority"]), nullStr(r["deadline"]),
			num(r["position"]), r["collapsed"] == "1", r["archived"] == "1", r["status"]); err != nil {
			return err
		}
	}
	taskIDs, err := ids("tasks")
	if err != nil {
		return err
	}
	for uid, r := range merged.Tables["tasks"] {
		l, existed := local.Tables["tasks"][uid]
		if existed && l["parent"] == r["parent"] && l["tags"] == r["tags"] {
			continue
		}
		var parent any
		if pid, ok := taskIDs[r["parent"]]; ok {
			parent = pid
		}
		if _, err := tx.Exec(`UPDATE tasks SET parent_id = ? WHERE id = ?`, parent, taskIDs[uid]); err != nil {
			return err
		}
		if !existed || l["tags"] != r["tags"] {
			if err := setTaskTags(tx, taskIDs[uid], splitSet(r["tags"])); err != nil {
				return err
			}
		}
	}

	for uid, r := range merged.Tables["events"] {
		if !changed("events", uid) {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO events (uid, date, time, note) VALUES (?, ?, ?, ?)
			ON CONFLICT(uid) DO UPDATE SET date = excluded.date, time = excluded.time, note = excluded.note`,
			uid, r["date"], r["time"], r["note"]); err != nil {
			return err
		}
	}

	for uid, r := range merged.Tables["filter_groups"] {
		if !changed("filter_groups", uid) {
			continue
		}
		lowerSet := func(s string) string {
			out := []string{}
			for _, t := range splitSet(s) {
				out = append(out, strings.ToLower(t))
			}
			js, _ := json.Marshal(out)
			return string(js)
		}
		if _, err := tx.Exec(`INSERT INTO filter_groups (uid, name, tags, exclude_tags, position) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(uid) DO UPDATE SET name = excluded.name, tags = excluded.tags, exclude_tags = excluded.exclude_tags, position = excluded.position`,
			uid, r["name"], lowerSet(r["tags"]), lowerSet(r["exclude_tags"]), num(r["position"])); err != nil {
			return err
		}
	}

	for uid, r := range merged.Tables["pins"] {
		if !changed("pins", uid) {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO pins (uid, mime, data, x, y, w, rot, z, anchor, img_key)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, lower(hex(randomblob(8))))
			ON CONFLICT(uid) DO UPDATE SET x = excluded.x, y = excluded.y, w = excluded.w,
				rot = excluded.rot, z = excluded.z, anchor = excluded.anchor`,
			uid, r["mime"], merged.Blobs[r["img"]], num(r["x"]), num(r["y"]), num(r["w"]),
			num(r["rot"]), num(r["z"]), r["anchor"]); err != nil {
			return err
		}
	}
	return cleanupTags(tx)
}

func recordsEqual(a, b Record) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// ---------- encoding & encryption ----------

func encodeSnapshot(s *Snapshot) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(s); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeSnapshot(b []byte) (*Snapshot, error) {
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("not a sync file: %w", err)
	}
	var s Snapshot
	if err := json.NewDecoder(zr).Decode(&s); err != nil {
		return nil, fmt.Errorf("damaged sync file: %w", err)
	}
	if s.Version > snapshotVersion {
		return nil, fmt.Errorf("the sync file was written by a newer version of the app; update this machine first")
	}
	full := newSnapshot()
	for name, rows := range s.Tables {
		if _, ok := full.Tables[name]; ok && rows != nil {
			full.Tables[name] = rows
		}
	}
	for k, v := range s.Blobs {
		full.Blobs[k] = v
	}
	return full, nil
}

// snapshotHash identifies a state; json.Marshal sorts map keys, so it is stable.
func snapshotHash(s *Snapshot) string {
	b, _ := json.Marshal(s)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// scryptWorkFactor sets how slow (= brute-force resistant) the passphrase is. 18 ≈ 1s.
var scryptWorkFactor = 18

var errBadPassphrase = errors.New("couldn't decrypt the sync file: wrong passphrase?")

func encryptBytes(plain []byte, passphrase string) ([]byte, error) {
	r, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		return nil, err
	}
	r.SetWorkFactor(scryptWorkFactor)
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, r)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(plain); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decryptBytes(ct []byte, passphrase string) ([]byte, error) {
	id, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		return nil, err
	}
	r, err := age.Decrypt(bytes.NewReader(ct), id)
	if err != nil {
		return nil, errBadPassphrase
	}
	return io.ReadAll(r)
}

// ---------- the local base (state at the last successful sync) ----------

func loadBase(path string) (*Snapshot, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeSnapshot(b)
}

func saveBase(path string, s *Snapshot) error {
	b, err := encodeSnapshot(s)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
