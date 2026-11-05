package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func uploadPin(t *testing.T, a *App, data []byte, geo map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("image", "pin")
	fw.Write(data)
	for k, v := range geo {
		mw.WriteField(k, v)
	}
	mw.Close()
	req := httptest.NewRequest("POST", "/pins", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)
	return rec
}

func tinyPNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 4, 3))
	img.Set(1, 1, color.RGBA{250, 189, 47, 255})
	var buf bytes.Buffer
	png.Encode(&buf, img)
	return buf.Bytes()
}

func TestPins(t *testing.T) {
	a := newTestApp(t)
	geo := map[string]string{"anchor": "calendar", "x": "0.8", "y": "120", "w": "240", "rot": "-2.5"}

	rec := uploadPin(t, a, tinyPNG(), geo)
	if rec.Code != 200 {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	var created struct {
		ID, Z int64
		Key   string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID != 1 || created.Z != 1 || len(created.Key) != 16 {
		t.Fatalf("response %s", rec.Body)
	}
	firstKey := created.Key

	img := get(t, a, "/pins/1/img")
	if img.Header().Get("Content-Type") != "image/png" || !bytes.Equal(img.Body.Bytes(), tinyPNG()) {
		t.Fatal("image not served back intact")
	}
	page := get(t, a, "/").Body.String()
	if !strings.Contains(page, `data-id="1" data-anchor="calendar" data-x="0.8" data-y="120" data-w="240" data-rot="-2.5"`) ||
		!strings.Contains(page, `src="/pins/1/img?k=`+firstKey+`"`) {
		t.Fatal("pin missing from the page")
	}

	// move / resize / rotate; out-of-range values get clamped
	vals := url.Values{"anchor": {"col-todo"}, "x": {"9"}, "y": {"-99999"}, "w": {"10"}, "rot": {"30"}, "z": {"5"}}
	req := httptest.NewRequest("POST", "/pins/1", strings.NewReader(vals.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	upd := httptest.NewRecorder()
	a.routes().ServeHTTP(upd, req)
	if upd.Code != 204 {
		t.Fatalf("update: %d %s", upd.Code, upd.Body)
	}
	pins, _ := loadPins(a.db)
	if p := pins[0]; p.Anchor != "col-todo" || p.X != 2 || p.Y != -5000 || p.W != 60 || p.Rot != 30 || p.Z != 5 {
		t.Fatalf("after update: %+v", p)
	}

	// a second pin lands on top
	rec = uploadPin(t, a, tinyPNG(), geo)
	json.Unmarshal(rec.Body.Bytes(), &created)
	if created.Z != 6 {
		t.Fatalf("new pin z = %d, want 6", created.Z)
	}

	// anything that isn't really an image is refused, whatever it claims to be
	if rec := uploadPin(t, a, []byte("<script>alert(1)</script>"), geo); rec.Code != 415 {
		t.Fatalf("non-image upload: %d", rec.Code)
	}
	if rec := uploadPin(t, a, tinyPNG(), map[string]string{"x": "NaN", "y": "1", "w": "1", "rot": "0"}); rec.Code != 400 {
		t.Fatalf("bad geometry: %d", rec.Code)
	}
	if rec := uploadPin(t, a, tinyPNG(), map[string]string{"anchor": `"><script>`, "x": "0", "y": "1", "w": "1", "rot": "0"}); rec.Code != 400 {
		t.Fatalf("bad anchor: %d", rec.Code)
	}

	post2 := httptest.NewRecorder()
	a.routes().ServeHTTP(post2, httptest.NewRequest("POST", "/pins/1/delete", nil))
	if post2.Code != 204 {
		t.Fatalf("delete: %d", post2.Code)
	}
	if pins, _ := loadPins(a.db); len(pins) != 1 || pins[0].ID != 2 {
		t.Fatalf("after delete: %+v", pins)
	}
}

// SQLite hands a deleted last row's id to the next insert. The image URL must
// still change, or the browser shows the old (cached) picture.
func TestPinReusedIDGetsNewImageURL(t *testing.T) {
	a := newTestApp(t)
	geo := map[string]string{"anchor": "main", "x": "0.5", "y": "10", "w": "200", "rot": "0"}
	var first, second struct {
		ID  int64
		Key string
	}
	json.Unmarshal(uploadPin(t, a, tinyPNG(), geo).Body.Bytes(), &first)
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, httptest.NewRequest("POST", "/pins/1/delete", nil))
	json.Unmarshal(uploadPin(t, a, tinyPNG(), geo).Body.Bytes(), &second)
	if first.ID != second.ID {
		t.Skip("id not reused; nothing to check")
	}
	if first.Key == second.Key || second.Key == "" {
		t.Fatalf("image key reused: %q", second.Key)
	}
}

func TestMigrationGivesOldPinsAKey(t *testing.T) {
	a := newTestApp(t)
	// simulate a pin created before migration 3
	if _, err := a.db.Exec(`INSERT INTO pins (mime, data, x, y, w) VALUES ('image/png', x'00', 0.5, 10, 200)`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`UPDATE pins SET img_key = lower(hex(randomblob(8)))`); err != nil { // what migration 3 runs
		t.Fatal(err)
	}
	pins, _ := loadPins(a.db)
	if len(pins[0].Key) != 16 || pins[0].Anchor != "" {
		t.Fatalf("%+v", pins[0])
	}
}
