package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Three-way merge of base (state at the last sync), local (this machine) and
// remote (the other machine, as stored on the server):
//
//   - changed on one side only → take that change (remote ones are listed for review)
//   - changed the same way on both → nothing to do
//   - changed differently on both → a conflict the user resolves
//
// Every incoming change is a *Change the user can flip; conflicts must be decided.

type Decision struct {
	Choice string // "local", "remote" or "custom"
	Custom string // hand-merged text for "custom"
}

type Change struct {
	ID         string
	Kind       string // edit, add, delete, deleted-here, deleted-there, note
	Table      string
	Noun       string // "task"
	Label      string // which row: the task title, …
	FieldLabel string // which field, for edits
	LongText   bool   // multi-line field: gets the 3-way editor
	Editable   bool   // short text the user may type a merged value for

	// Display values (formatted), and the raw values behind them.
	Base, Local, Remote          string
	BaseRaw, LocalRaw, RemoteRaw string
	Suggest                      string // pre-filled hand merge for long text

	Conflict bool   // changed differently on both machines
	Choice   string // decided outcome; "" = still open (only for conflicts)
	Custom   string
	ByUser   bool   // decided by the user rather than automatically
	Message  string // for Kind "note"
}

func (c *Change) Pending() bool { return c.Conflict && c.Choice == "" }

// Why explains a conflict in a few words.
func (c *Change) Why() string {
	switch c.Kind {
	case "deleted-here":
		return "deleted here, but changed on the other machine"
	case "deleted-there":
		return "changed here, but deleted on the other machine"
	}
	return "changed differently on both machines"
}

// Outcome describes what applying this change will do on this machine.
func (c *Change) Outcome() string {
	switch c.Kind {
	case "note":
		return c.Message
	case "add":
		if c.Choice == "local" {
			return "skipped: won't be added here (and will be removed on the other machine)"
		}
		return "new from the other machine" + prefixed(": ", c.Remote)
	case "delete":
		if c.Choice == "local" {
			return "kept here (it comes back on the other machine)"
		}
		return "deleted on the other machine, will be deleted here"
	case "deleted-here":
		if c.Choice == "remote" {
			return "restored, with the other machine's changes"
		}
		return "stays deleted"
	case "deleted-there":
		if c.Choice == "remote" {
			return "deleted"
		}
		return "kept, with this machine's changes"
	}
	switch c.Choice {
	case "local":
		if c.Conflict {
			return "kept this machine's: " + short(c.Local)
		}
		return "keeping " + short(c.Local) + " (other machine had " + short(c.Remote) + ")"
	case "custom":
		return "hand-merged: " + short(c.Custom)
	}
	if c.Conflict {
		return "took the other machine's: " + short(c.Remote)
	}
	if c.Message != "" { // tag sets: show what is added/removed
		return c.Message
	}
	return short(c.Local) + " → " + short(c.Remote)
}

func prefixed(p, s string) string {
	if s == "" {
		return ""
	}
	return p + s
}

func short(s string) string {
	line, _, more := strings.Cut(s, "\n")
	if r := []rune(line); len(r) > 80 {
		line, more = string(r[:80]), true
	}
	if more {
		line += " …"
	}
	return line
}

type MergeResult struct {
	Merged   *Snapshot
	Changes  []*Change // incoming changes, conflicts and notes
	Outgoing []string  // what this machine changed (uploaded as is)
}

func (m *MergeResult) Pending() int {
	n := 0
	for _, c := range m.Changes {
		if c.Pending() {
			n++
		}
	}
	return n
}

type merger struct {
	base, local, remote *Snapshot
	dec                 map[string]Decision
	res                 *MergeResult
}

func merge(base, local, remote *Snapshot, dec map[string]Decision) *MergeResult {
	m := &merger{base: base, local: local, remote: remote, dec: dec,
		res: &MergeResult{Merged: newSnapshot()}}
	for _, t := range syncTables {
		uids := map[string]bool{}
		for _, s := range []*Snapshot{base, local, remote} {
			for uid := range s.Tables[t.Name] {
				uids[uid] = true
			}
		}
		sorted := make([]string, 0, len(uids))
		for uid := range uids {
			sorted = append(sorted, uid)
		}
		sort.Strings(sorted)
		for _, uid := range sorted {
			m.record(t, uid, base.Tables[t.Name][uid], local.Tables[t.Name][uid], remote.Tables[t.Name][uid])
		}
	}
	m.sanitize()
	// pictures' image data
	for _, r := range m.res.Merged.Tables["pins"] {
		for _, s := range []*Snapshot{local, remote, base} {
			if b, ok := s.Blobs[r["img"]]; ok {
				m.res.Merged.Blobs[r["img"]] = b
				break
			}
		}
	}
	sort.SliceStable(m.res.Changes, func(i, j int) bool {
		return tableIndex(m.res.Changes[i].Table) < tableIndex(m.res.Changes[j].Table)
	})
	return m.res
}

func tableIndex(name string) int {
	for i, t := range syncTables {
		if t.Name == name {
			return i
		}
	}
	return len(syncTables)
}

func (m *merger) put(t tableSpec, uid string, r Record) {
	cp := Record{}
	for k, v := range r {
		cp[k] = v
	}
	m.res.Merged.Tables[t.Name][uid] = cp
}

// change registers an incoming change and applies the user's decision, if any.
func (m *merger) change(c *Change, defaultChoice string) *Change {
	if d, ok := m.dec[c.ID]; ok && (d.Choice == "local" || d.Choice == "remote" || (d.Choice == "custom" && (c.LongText || c.Editable))) {
		c.Choice, c.Custom, c.ByUser = d.Choice, d.Custom, true
	} else {
		c.Choice = defaultChoice
	}
	m.res.Changes = append(m.res.Changes, c)
	return c
}

func (m *merger) outgoing(format string, args ...any) {
	m.res.Outgoing = append(m.res.Outgoing, fmt.Sprintf(format, args...))
}

func sameSubstance(t tableSpec, a, b Record) bool {
	for _, f := range t.Fields {
		if !f.Cosmetic && !fieldEqual(f, a[f.Key], b[f.Key]) {
			return false
		}
	}
	return true
}

func fieldEqual(f fieldSpec, a, b string) bool {
	if f.Kind == kSet {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func (m *merger) record(t tableSpec, uid string, B, L, R Record) {
	label := m.label(t.Name, uid)
	base := &Change{Table: t.Name, Noun: t.Noun, Label: label}
	with := func(id, kind string) *Change {
		c := *base
		c.ID, c.Kind = id, kind
		return &c
	}

	switch {
	case L == nil && R == nil: // never existed here, or deleted on both
		return

	case B == nil && L == nil: // created on the other machine
		c := with(t.Name+"/"+uid, "add")
		c.Remote = m.summary(t.Name, R)
		if m.change(c, "remote").Choice == "remote" {
			m.put(t, uid, R)
		}

	case B == nil && R == nil: // created here
		m.put(t, uid, L)
		m.outgoing("new %s “%s”", t.Noun, label)

	case L == nil: // deleted here
		if sameSubstance(t, R, B) {
			m.outgoing("deleted %s “%s”", t.Noun, label)
			return
		}
		c := with(t.Name+"/"+uid, "deleted-here")
		c.Conflict = true
		c.Local, c.Remote = "deleted", m.diffSummary(t, B, R)
		if m.change(c, "").Choice == "remote" {
			m.put(t, uid, R)
		}

	case R == nil: // deleted on the other machine
		if sameSubstance(t, L, B) {
			c := with(t.Name+"/"+uid, "delete")
			if m.change(c, "remote").Choice == "local" {
				m.put(t, uid, L)
			}
			return
		}
		c := with(t.Name+"/"+uid, "deleted-there")
		c.Conflict = true
		c.Local, c.Remote = m.diffSummary(t, B, L), "deleted"
		if m.change(c, "").Choice != "remote" {
			m.put(t, uid, L)
		}

	default: // present on both: merge field by field
		if B == nil {
			B = Record{}
		}
		out := Record{}
		var mine []string
		for _, f := range t.Fields {
			b, l, r := B[f.Key], L[f.Key], R[f.Key]
			out[f.Key] = l
			switch {
			case fieldEqual(f, l, r):
			case f.Cosmetic: // layout: one-sided change wins, a clash keeps this machine's
				if fieldEqual(f, l, b) {
					out[f.Key] = r
				}
			case f.Kind == kSet:
				merged := mergeSet(b, l, r)
				if fieldEqual(f, merged, l) {
					mine = append(mine, f.Label) // only this machine changed it
					continue
				}
				c := m.fieldChange(t, uid, f, b, l, r)
				c.Remote, c.RemoteRaw = m.display(f, merged), merged
				c.Message = setDelta(l, merged)
				if m.change(c, "remote").Choice == "remote" {
					out[f.Key] = merged
				}
			case fieldEqual(f, l, b): // only the other machine changed it
				c := m.fieldChange(t, uid, f, b, l, r)
				if m.change(c, "remote").Choice == "remote" {
					out[f.Key] = r
				}
			case fieldEqual(f, r, b): // only this machine changed it
				mine = append(mine, f.Label)
			default: // both changed it, differently
				c := m.fieldChange(t, uid, f, b, l, r)
				c.Conflict = true
				if c.LongText {
					c.Suggest = suggestMerge(l, r)
				}
				switch m.change(c, "").Choice {
				case "remote":
					out[f.Key] = r
				case "custom":
					out[f.Key] = c.Custom
				}
			}
		}
		m.put(t, uid, out)
		if len(mine) > 0 {
			m.outgoing("%s “%s”: %s", t.Noun, label, strings.Join(mine, ", "))
		}
	}
}

func (m *merger) fieldChange(t tableSpec, uid string, f fieldSpec, b, l, r string) *Change {
	return &Change{
		ID: t.Name + "/" + uid + "/" + f.Key, Kind: "edit", Table: t.Name, Noun: t.Noun,
		Label: m.label(t.Name, uid), FieldLabel: f.Label,
		LongText: f.Kind == kLongText, Editable: f.Kind == kText,
		Base: m.display(f, b), Local: m.display(f, l), Remote: m.display(f, r),
		BaseRaw: b, LocalRaw: l, RemoteRaw: r,
	}
}

// mergeSet merges tag sets element by element: an element added on either side is
// added, one removed on either side is removed. It never conflicts.
func mergeSet(b, l, r string) string {
	lower := func(s string) map[string]string {
		m := map[string]string{}
		for _, x := range splitSet(s) {
			m[strings.ToLower(x)] = x
		}
		return m
	}
	B, L, R := lower(b), lower(l), lower(r)
	var out []string
	for k, v := range L {
		_, inB := B[k]
		_, inR := R[k]
		if inR || !inB { // kept by the other side, or newly added here
			out = append(out, v)
		}
	}
	for k, v := range R {
		_, inB := B[k]
		_, inL := L[k]
		if !inL && !inB { // newly added there
			out = append(out, v)
		}
	}
	return joinSet(out)
}

func setDelta(from, to string) string {
	have := map[string]bool{}
	for _, x := range splitSet(from) {
		have[strings.ToLower(x)] = true
	}
	want := map[string]bool{}
	var parts []string
	for _, x := range splitSet(to) {
		want[strings.ToLower(x)] = true
		if !have[strings.ToLower(x)] {
			parts = append(parts, "+#"+x)
		}
	}
	for _, x := range splitSet(from) {
		if !want[strings.ToLower(x)] {
			parts = append(parts, "−#"+x)
		}
	}
	return strings.Join(parts, " ")
}

// suggestMerge pre-fills the hand-merge box: this machine's text plus the other
// machine's lines that aren't in it.
func suggestMerge(l, r string) string {
	if strings.Contains(l, r) {
		return l
	}
	if strings.Contains(r, l) {
		return r
	}
	have := map[string]bool{}
	for _, line := range strings.Split(l, "\n") {
		have[strings.TrimSpace(line)] = true
	}
	out := strings.TrimRight(l, "\n")
	for _, line := range strings.Split(r, "\n") {
		if !have[strings.TrimSpace(line)] {
			out += "\n" + line
		}
	}
	return out
}

// ---------- labels & display ----------

func (m *merger) find(table, uid string) Record {
	for _, s := range []*Snapshot{m.local, m.remote, m.base} {
		if r, ok := s.Tables[table][uid]; ok {
			return r
		}
	}
	return nil
}

func (m *merger) label(table, uid string) string {
	r := m.find(table, uid)
	if r == nil {
		return "?"
	}
	switch table {
	case "tasks", "bookmarks":
		return r["title"]
	case "events":
		return strings.TrimSpace(dmy(r["date"]) + " " + r["time"] + " " + firstLineOf(r["note"]))
	case "bookmark_groups", "filter_groups":
		return r["name"]
	case "pins":
		return "picture"
	}
	return uid
}

func firstLineOf(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

func (m *merger) display(f fieldSpec, v string) string {
	switch f.Kind {
	case kStatus:
		for _, st := range statuses {
			if st.Key == v {
				return st.Title
			}
		}
	case kPriority:
		p, _ := strconv.Atoi(v)
		for _, pr := range priorities {
			if pr.Val == p {
				return pr.Label
			}
		}
	case kDate:
		if v == "" {
			return "none"
		}
		return dmy(v)
	case kTime:
		if v == "" {
			return "all day"
		}
	case kBool:
		if v == "1" {
			return "yes"
		}
		return "no"
	case kSet:
		if v == "" {
			return "none"
		}
		return "#" + strings.Join(splitSet(v), " #")
	case kRef:
		if v == "" {
			return "nothing (top level)"
		}
		return "“" + m.label(f.Ref, v) + "”"
	}
	if v == "" {
		return "(empty)"
	}
	return v
}

// summary describes a whole row (for additions).
func (m *merger) summary(table string, r Record) string {
	t := tableByName(table)
	switch table {
	case "tasks":
		parts := []string{m.display(t.Fields[2], r["status"])}
		if r["deadline"] != "" {
			parts = append(parts, "due "+dmy(r["deadline"]))
		}
		if r["tags"] != "" {
			parts = append(parts, m.display(fieldSpec{Kind: kSet}, r["tags"]))
		}
		if r["parent"] != "" {
			parts = append(parts, "part of “"+m.label("tasks", r["parent"])+"”")
		}
		return strings.Join(parts, " · ")
	case "bookmarks":
		return r["url"] + " in “" + m.label("bookmark_groups", r["group"]) + "”"
	case "filter_groups":
		var parts []string
		if r["tags"] != "" {
			parts = append(parts, m.display(fieldSpec{Kind: kSet}, r["tags"]))
		}
		if r["exclude_tags"] != "" {
			parts = append(parts, "excluding "+m.display(fieldSpec{Kind: kSet}, r["exclude_tags"]))
		}
		if len(parts) == 0 {
			return "none"
		}
		return strings.Join(parts, " · ")
	case "events":
		if strings.Contains(strings.TrimSpace(r["note"]), "\n") {
			return "(with a longer note)"
		}
	}
	return ""
}

// diffSummary lists which fields differ from the base (for delete/edit conflicts).
func (m *merger) diffSummary(t tableSpec, b, r Record) string {
	var parts []string
	for _, f := range t.Fields {
		if !f.Cosmetic && !fieldEqual(f, b[f.Key], r[f.Key]) {
			parts = append(parts, f.Label+": "+short(m.display(f, r[f.Key])))
		}
	}
	if len(parts) == 0 {
		return "changed"
	}
	return "changed " + strings.Join(parts, "; ")
}

// ---------- after merging: keep the result consistent ----------

func (m *merger) note(table, msg string) {
	m.res.Changes = append(m.res.Changes, &Change{
		ID: "note/" + strconv.Itoa(len(m.res.Changes)), Kind: "note", Table: table,
		Noun: tableByName(table).Noun, Message: msg, Choice: "remote",
	})
}

func (m *merger) sanitize() {
	out := m.res.Merged.Tables

	// A bookmark whose group was deleted keeps the group alive.
	for _, b := range out["bookmarks"] {
		g := b["group"]
		if _, ok := out["bookmark_groups"][g]; ok {
			continue
		}
		if r := m.find("bookmark_groups", g); r != nil {
			m.put(tableByName("bookmark_groups"), g, r)
			m.note("bookmark_groups", fmt.Sprintf("kept bookmark group “%s”: the bookmark “%s” is still in it", r["name"], b["title"]))
		}
	}
	for uid, b := range out["bookmarks"] {
		if _, ok := normalizeURL(b["url"]); !ok {
			delete(out["bookmarks"], uid)
			m.note("bookmarks", fmt.Sprintf("dropped bookmark “%s”: invalid URL", b["title"]))
		}
	}

	// Tasks: parents must exist and must not form a loop.
	tasks := out["tasks"]
	for _, t := range tasks {
		if !validStatus(t["status"]) {
			t["status"] = "todo"
		}
		if p := t["parent"]; p != "" {
			if _, ok := tasks[p]; !ok {
				t["parent"] = ""
				m.note("tasks", fmt.Sprintf("“%s” moved to the top level: its parent task was deleted", t["title"]))
			}
		}
	}
	uids := make([]string, 0, len(tasks))
	for uid := range tasks {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	for _, uid := range uids {
		seen := map[string]bool{}
		for cur := uid; cur != ""; cur = tasks[cur]["parent"] {
			if seen[cur] {
				tasks[cur]["parent"] = ""
				m.note("tasks", fmt.Sprintf("“%s” moved to the top level: the two machines nested tasks inside each other", tasks[cur]["title"]))
				break
			}
			seen[cur] = true
		}
	}

	for uid, e := range out["events"] {
		if _, err := parseISODate(e["date"]); err != nil {
			delete(out["events"], uid)
			m.note("events", "dropped an event with an invalid date")
		}
	}

	// Tag group names are unique.
	names := map[string]bool{}
	fg := make([]string, 0, len(out["filter_groups"]))
	for uid := range out["filter_groups"] {
		fg = append(fg, uid)
	}
	sort.Strings(fg)
	for _, uid := range fg {
		g := out["filter_groups"][uid]
		if g["tags"] != "" && g["exclude_tags"] != "" {
			exc := map[string]bool{}
			for _, t := range splitSet(g["exclude_tags"]) {
				exc[strings.ToLower(t)] = true
			}
			var kept []string
			for _, t := range splitSet(g["tags"]) {
				if !exc[strings.ToLower(t)] {
					kept = append(kept, t)
				}
			}
			g["tags"] = joinSet(kept)
		}
		name := g["name"]
		for i := 2; names[strings.ToLower(name)]; i++ {
			name = fmt.Sprintf("%s (%d)", g["name"], i)
		}
		if name != g["name"] {
			m.note("filter_groups", fmt.Sprintf("renamed tag group “%s” to “%s”: both machines have one with that name", g["name"], name))
			g["name"] = name
		}
		names[strings.ToLower(name)] = true
	}

	for uid, p := range out["pins"] {
		if !pinTypes[p["mime"]] || m.findBlob(p["img"]) == nil {
			delete(out["pins"], uid)
			m.note("pins", "dropped a picture whose image data is missing")
		}
	}
}

func (m *merger) findBlob(img string) []byte {
	for _, s := range []*Snapshot{m.local, m.remote, m.base} {
		if b, ok := s.Blobs[img]; ok {
			return b
		}
	}
	return nil
}
