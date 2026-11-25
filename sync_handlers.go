package main

import (
	"bytes"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// A sync in progress: everything fetched at the start, plus the user's decisions.
// Kept in memory until it's applied or cancelled (one user, one sync at a time).
type syncSession struct {
	host, path, pass    string
	base, local, remote *Snapshot
	remoteRaw           []byte // the encrypted file as fetched, to detect a sync from elsewhere
	remoteExists        bool
	localHash           string // to detect local edits made during the review
	dec                 map[string]Decision
	notice              string
}

func (a *App) basePath() string { return filepath.Join(a.dataDir, "sync-base.json.gz") }

func parseISODate(s string) (time.Time, error) { return time.Parse("2006-01-02", s) }

type syncStartData struct {
	Host, Path, Error, LastSync string
	Confirm                     bool // first sync: ask for the passphrase twice
}

type syncReviewData struct {
	Host, Path, Notice, Error string
	Conflicts, Solved         []*Change
	Outgoing                  []string
}

type syncDoneData struct {
	Incoming, Outgoing int
	UpToDate           bool
	Error              string
}

func (a *App) syncStartForm(w http.ResponseWriter, d syncStartData) {
	if d.Host == "" && d.Path == "" {
		d.Host, d.Path = getSetting(a.db, "sync_host"), getSetting(a.db, "sync_path")
	}
	if t, err := time.Parse(time.RFC3339, getSetting(a.db, "sync_last")); err == nil {
		d.LastSync = t.Local().Format("02/01/2006 15:04")
	}
	a.render(w, "sync-start", d)
}

// GET /sync: the start form, or the review if a sync is waiting for decisions.
func (a *App) syncOpen(w http.ResponseWriter, r *http.Request) {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	if a.syncSess != nil {
		a.renderReview(w, a.syncSess, "")
		return
	}
	a.syncStartForm(w, syncStartData{})
}

func (a *App) syncStart(w http.ResponseWriter, r *http.Request) {
	host := strings.TrimSpace(r.FormValue("host"))
	path := strings.TrimSpace(r.FormValue("path"))
	pass, confirm := r.FormValue("passphrase"), r.FormValue("confirm")
	form := syncStartData{Host: host, Path: path}
	fail := func(msg string, needConfirm bool) {
		form.Error, form.Confirm = msg, needConfirm
		a.syncStartForm(w, form)
	}
	if err := checkRemoteTarget(host, path); err != nil {
		fail(err.Error(), false)
		return
	}
	if pass == "" {
		fail("Enter the passphrase.", confirm != "")
		return
	}
	if err := setSetting(a.db, "sync_host", host); err != nil {
		serverError(w, err)
		return
	}
	if err := setSetting(a.db, "sync_path", path); err != nil {
		serverError(w, err)
		return
	}

	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	a.syncSess = nil

	remote := a.newRemote(host, path)
	raw, exists, err := remote.Fetch(r.Context())
	if err != nil {
		fail(err.Error(), false)
		return
	}
	base, err := loadBase(a.basePath())
	if err != nil {
		fail("Couldn't read the local sync state: "+err.Error(), false)
		return
	}

	var remoteSnap *Snapshot
	notice := ""
	if exists {
		plain, err := decryptBytes(raw, pass)
		if err != nil {
			fail(err.Error(), false)
			return
		}
		if remoteSnap, err = decodeSnapshot(plain); err != nil {
			fail(err.Error(), false)
			return
		}
	} else if base == nil {
		// Very first sync: this creates the file. A typo here would lock the other
		// machine out, so the passphrase is asked for twice.
		if confirm == "" {
			fail("There's no sync file on the server yet, so this sync will create it. "+
				"Type the passphrase twice; use the same one on your other machine.", true)
			return
		}
		if confirm != pass {
			fail("The two passphrases don't match.", true)
			return
		}
	} else {
		notice = "The sync file wasn't on the server (deleted or moved?), so this machine's data will be uploaded as the new copy."
	}
	if base == nil {
		base = newSnapshot()
	}
	if remoteSnap == nil {
		remoteSnap = base // nothing changed "over there"
	}
	local, err := exportSnapshot(a.db)
	if err != nil {
		serverError(w, err)
		return
	}

	s := &syncSession{host: host, path: path, pass: pass, base: base, local: local, remote: remoteSnap,
		remoteRaw: raw, remoteExists: exists, localHash: snapshotHash(local),
		dec: map[string]Decision{}, notice: notice}
	if res := merge(base, local, remoteSnap, s.dec); len(res.Changes) == 0 {
		a.syncFinish(w, r, s, res) // nothing to review
		return
	}
	a.syncSess = s
	a.renderReview(w, s, "")
}

func (a *App) renderReview(w http.ResponseWriter, s *syncSession, errMsg string) {
	res := merge(s.base, s.local, s.remote, s.dec)
	d := syncReviewData{Host: s.host, Path: s.path, Notice: s.notice, Error: errMsg, Outgoing: res.Outgoing}
	for _, c := range res.Changes {
		if c.Pending() {
			d.Conflicts = append(d.Conflicts, c)
		} else {
			d.Solved = append(d.Solved, c)
		}
	}
	a.render(w, "sync-review", d)
}

// POST /sync/decide: id, choice (local | remote | custom | undo), custom.
func (a *App) syncDecide(w http.ResponseWriter, r *http.Request) {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	s := a.syncSess
	if s == nil {
		a.syncStartForm(w, syncStartData{Error: "No sync in progress."})
		return
	}
	id, choice := r.FormValue("id"), r.FormValue("choice")
	switch choice {
	case "undo":
		delete(s.dec, id)
	case "local", "remote", "custom":
		s.dec[id] = Decision{Choice: choice, Custom: strings.ReplaceAll(r.FormValue("custom"), "\r\n", "\n")}
	default:
		http.Error(w, "bad choice", http.StatusBadRequest)
		return
	}
	a.renderReview(w, s, "")
}

func (a *App) syncApply(w http.ResponseWriter, r *http.Request) {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	s := a.syncSess
	if s == nil {
		a.syncStartForm(w, syncStartData{Error: "No sync in progress."})
		return
	}
	res := merge(s.base, s.local, s.remote, s.dec)
	if n := res.Pending(); n > 0 {
		a.renderReview(w, s, "Resolve the remaining conflicts first.")
		return
	}
	a.syncFinish(w, r, s, res)
}

func (a *App) syncCancel(w http.ResponseWriter, r *http.Request) {
	a.syncMu.Lock()
	a.syncSess = nil
	a.syncMu.Unlock()
	w.Header().Set("HX-Trigger", "closeModal")
	w.WriteHeader(http.StatusOK)
}

// syncFinish applies the merge locally and uploads the result. Called with syncMu held.
func (a *App) syncFinish(w http.ResponseWriter, r *http.Request, s *syncSession, res *MergeResult) {
	restart := func(msg string) {
		a.syncSess = nil
		a.syncStartForm(w, syncStartData{Host: s.host, Path: s.path, Error: msg})
	}

	// Nothing may have changed underneath us: not here, not on the server.
	now, err := exportSnapshot(a.db)
	if err != nil {
		serverError(w, err)
		return
	}
	if snapshotHash(now) != s.localHash {
		restart("Something changed on this machine during the review. Sync again so it's included.")
		return
	}
	remote := a.newRemote(s.host, s.path)
	raw, exists, err := remote.Fetch(r.Context())
	if err != nil {
		a.renderReview(w, s, err.Error())
		return
	}
	if exists != s.remoteExists || !bytes.Equal(raw, s.remoteRaw) {
		restart("The other machine synced in the meantime. Sync again to include its changes.")
		return
	}

	tx, err := a.db.Begin()
	if err != nil {
		serverError(w, err)
		return
	}
	if err := applySnapshot(tx, s.local, res.Merged); err != nil {
		tx.Rollback()
		restart("Couldn't apply the changes (nothing was changed): " + err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		serverError(w, err)
		return
	}
	a.syncSess = nil

	incoming := 0
	for _, c := range res.Changes {
		if c.Kind != "note" {
			incoming++
		}
	}
	done := syncDoneData{Incoming: incoming, Outgoing: len(res.Outgoing)}

	// Upload what the database now actually holds; that's also the new base.
	final, err := exportSnapshot(a.db)
	if err != nil {
		serverError(w, err)
		return
	}
	if exists && snapshotHash(final) == snapshotHash(s.remote) {
		done.UpToDate = true // the server already has exactly this
	} else {
		plain, err := encodeSnapshot(final)
		if err == nil {
			var ct []byte
			if ct, err = encryptBytes(plain, s.pass); err == nil {
				err = remote.Put(r.Context(), ct)
			}
		}
		if err != nil {
			done.Error = "The changes were applied here, but the upload failed: " + err.Error() +
				". Nothing is lost; just sync again later."
			a.render(w, "sync-done", done)
			return
		}
	}
	if err := saveBase(a.basePath(), final); err != nil {
		done.Error = "Synced, but saving the local sync state failed: " + err.Error()
	}
	setSetting(a.db, "sync_last", time.Now().UTC().Format(time.RFC3339))
	a.render(w, "sync-done", done)
}
