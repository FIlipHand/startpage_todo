package main

import (
	"embed"
	"flag"
	"hash/fnv"
	"html/template"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

var tagColors = []string{"aqua", "blue", "purple", "green", "orange", "yellow", "red"}

var funcs = template.FuncMap{
	"join":  strings.Join,
	"lower": strings.ToLower,
	"tagColor": func(name string) string {
		h := fnv.New32a()
		h.Write([]byte(strings.ToLower(name)))
		return tagColors[h.Sum32()%uint32(len(tagColors))]
	},
	"indent": func(depth int) string {
		if depth == 0 {
			return ""
		}
		return strings.Repeat("   ", depth) + "↳ "
	},
	"weekdays": func() []string { return weekdayHeaders },
	"dmy":      dmy,
	"firstLine": func(s string) string {
		line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
		return strings.TrimSpace(line)
	},
	"kv": func(kv ...any) map[string]any { // build a map to pass several values to a sub-template
		m := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	},
	"initial": func(s string) string {
		for _, r := range s {
			return string(r)
		}
		return "?"
	},
}

func defaultDBPath() string {
	dir := os.Getenv("XDG_DATA_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "startpage.db"
		}
		dir = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dir, "startpage", "startpage.db")
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address (keep it on 127.0.0.1 — there is no login)")
	dbPath := flag.String("db", defaultDBPath(), "path to the SQLite database")
	flag.Parse()

	db, err := openDB(*dbPath)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()

	tmpl := template.Must(template.New("").Funcs(funcs).ParseFS(templateFS, "templates/*.html"))
	app := &App{db: db, tmpl: tmpl, now: time.Now, ver: strconv.FormatInt(time.Now().Unix(), 36),
		dataDir: filepath.Dir(*dbPath), newRemote: newSCPRemote,
		favicons: newFaviconCache(filepath.Join(filepath.Dir(*dbPath), "favicons"), nil)}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("startpage on http://%s  (db: %s)", *addr, *dbPath)
	log.Fatal(srv.ListenAndServe())
}
