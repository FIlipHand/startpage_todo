package main

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
)

// Pin is a picture pinned onto the page, drawn as a polaroid.
//
// It is positioned relative to an Anchor: a named page element it sits on (a board
// column, the calendar, …). X is its center as a fraction of the anchor's width and
// Y the center in px below the anchor's top, so the pin follows that element when
// the window is resized or the layout reflows. An empty Anchor is the old scheme
// (fraction of page width / px from page top); the browser converts those on load.
// W is the photo width in px. Key changes with every upload and busts image caches.
type Pin struct {
	ID     int64
	X      float64
	Y      float64
	W      float64
	Rot    float64
	Z      int
	Anchor string
	Key    string
}

const maxPinUpload = 10 << 20 // the browser downscales first, so this is generous

var pinTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

func loadPins(q querier) ([]Pin, error) {
	rows, err := q.Query(`SELECT id, x, y, w, rot, z, anchor, img_key FROM pins ORDER BY z, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Pin
	for rows.Next() {
		var p Pin
		if err := rows.Scan(&p.ID, &p.X, &p.Y, &p.W, &p.Rot, &p.Z, &p.Anchor, &p.Key); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

var anchorName = regexp.MustCompile(`^[a-z-]{0,20}$`)

// pinGeometry reads and sanity-clamps x, y, w, rot and the anchor name from the form.
func pinGeometry(r *http.Request) (x, y, w, rot float64, anchor string, ok bool) {
	f := func(name string) (float64, bool) {
		v, err := strconv.ParseFloat(r.FormValue(name), 64)
		return v, err == nil && !math.IsNaN(v) && !math.IsInf(v, 0)
	}
	var ok1, ok2, ok3, ok4 bool
	x, ok1 = f("x")
	y, ok2 = f("y")
	w, ok3 = f("w")
	rot, ok4 = f("rot")
	anchor = r.FormValue("anchor")
	if !(ok1 && ok2 && ok3 && ok4) || !anchorName.MatchString(anchor) {
		return 0, 0, 0, 0, "", false
	}
	x = math.Min(math.Max(x, -1), 2) // a pin may hang over its anchor's edge
	y = math.Min(math.Max(y, -5000), 100000)
	w = math.Min(math.Max(w, 60), 2000)
	rot = math.Mod(rot, 360)
	return x, y, w, rot, anchor, true
}

func (a *App) createPin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxPinUpload+1<<20)
	if err := r.ParseMultipartForm(maxPinUpload); err != nil {
		http.Error(w, "image too large", http.StatusRequestEntityTooLarge)
		return
	}
	file, _, err := r.FormFile("image")
	if err != nil {
		http.Error(w, "missing image", http.StatusBadRequest)
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxPinUpload+1))
	if err != nil || len(data) > maxPinUpload {
		http.Error(w, "image too large", http.StatusRequestEntityTooLarge)
		return
	}
	mime := http.DetectContentType(data) // trust the bytes, not the client's label
	if !pinTypes[mime] {
		http.Error(w, "not a supported image (png, jpeg, gif, webp)", http.StatusUnsupportedMediaType)
		return
	}
	x, y, pw, rot, anchor, ok := pinGeometry(r)
	if !ok {
		http.Error(w, "bad geometry", http.StatusBadRequest)
		return
	}
	res, err := a.db.Exec(`INSERT INTO pins (mime, data, x, y, w, rot, anchor, img_key, z)
		VALUES (?, ?, ?, ?, ?, ?, ?, lower(hex(randomblob(8))), (SELECT COALESCE(MAX(z), 0) + 1 FROM pins))`,
		mime, data, x, y, pw, rot, anchor)
	if err != nil {
		serverError(w, err)
		return
	}
	id, _ := res.LastInsertId()
	var out struct {
		ID  int64  `json:"id"`
		Z   int    `json:"z"`
		Key string `json:"key"`
	}
	out.ID = id
	if err := a.db.QueryRow(`SELECT z, img_key FROM pins WHERE id = ?`, id).Scan(&out.Z, &out.Key); err != nil {
		serverError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func (a *App) pinImage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var mime string
	var data []byte
	if err := a.db.QueryRow(`SELECT mime, data FROM pins WHERE id = ?`, id).Scan(&mime, &data); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable") // a pin's image never changes
	w.Write(data)
}

func (a *App) updatePin(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	x, y, pw, rot, anchor, ok := pinGeometry(r)
	if !ok {
		http.Error(w, "bad geometry", http.StatusBadRequest)
		return
	}
	z, _ := strconv.Atoi(r.FormValue("z"))
	if _, err := a.db.Exec(`UPDATE pins SET x = ?, y = ?, w = ?, rot = ?, z = ?, anchor = ? WHERE id = ?`,
		x, y, pw, rot, z, anchor, id); err != nil {
		serverError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) deletePin(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, err := a.db.Exec(`DELETE FROM pins WHERE id = ?`, id); err != nil {
		serverError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
