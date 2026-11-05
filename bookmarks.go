package main

import (
	"net/url"
	"strings"
)

type Bookmark struct {
	ID      int64
	GroupID int64
	Title   string
	URL     string
	Favicon string
}

type BookmarkGroup struct {
	ID    int64
	Name  string
	Links []Bookmark
}

func loadBookmarks(q querier) ([]*BookmarkGroup, error) {
	rows, err := q.Query(`SELECT id, name FROM bookmark_groups ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	var groups []*BookmarkGroup
	byID := map[int64]*BookmarkGroup{}
	for rows.Next() {
		g := &BookmarkGroup{}
		if err := rows.Scan(&g.ID, &g.Name); err != nil {
			rows.Close()
			return nil, err
		}
		groups = append(groups, g)
		byID[g.ID] = g
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = q.Query(`SELECT id, group_id, title, url FROM bookmarks ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b Bookmark
		if err := rows.Scan(&b.ID, &b.GroupID, &b.Title, &b.URL); err != nil {
			return nil, err
		}
		b.Favicon = faviconURL(b.URL)
		if g := byID[b.GroupID]; g != nil {
			g.Links = append(g.Links, b)
		}
	}
	return groups, rows.Err()
}

// normalizeURL adds https:// when no scheme is given and rejects anything that
// isn't http(s) (so a bookmark can never be a javascript: link).
func normalizeURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	return u.String(), true
}

func faviconURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/favicon.ico"
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return strings.TrimPrefix(u.Hostname(), "www.")
}
