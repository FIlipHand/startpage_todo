package main

import (
	"sort"
	"time"
)

type CalItem struct {
	Kind     string // "deadline" | "event"
	ID       int64  // task id or event id
	Title    string
	Time     string
	Priority int
	Done     bool
}

type CalDay struct {
	Date     string
	Day      int
	InMonth  bool
	Today    bool
	Selected bool
	Items    []CalItem
}

type Calendar struct {
	Month         string // 2006-01
	Label         string
	Prev, Next    string
	Weeks         [][]CalDay
	Selected      string
	SelectedLabel string
	DayItems      []CalItem
}

var weekdayHeaders = []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}

func calendarItems(q querier, from, to string) (map[string][]CalItem, error) {
	items := map[string][]CalItem{}

	rows, err := q.Query(`SELECT id, date, time, note FROM events
		WHERE date BETWEEN ? AND ? ORDER BY date, time = '', time, id`, from, to)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var it CalItem
		var date string
		if err := rows.Scan(&it.ID, &date, &it.Time, &it.Title); err != nil {
			rows.Close()
			return nil, err
		}
		it.Kind = "event"
		items[date] = append(items[date], it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = q.Query(`SELECT id, title, deadline, priority, status FROM tasks
		WHERE deadline BETWEEN ? AND ? AND archived = 0
		ORDER BY status = 'done', priority DESC, position`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var it CalItem
		var date, status string
		if err := rows.Scan(&it.ID, &it.Title, &date, &it.Priority, &status); err != nil {
			return nil, err
		}
		it.Kind = "deadline"
		it.Done = status == "done"
		items[date] = append(items[date], it)
	}
	return items, rows.Err()
}

func buildCalendar(q querier, month, sel, now time.Time) (*Calendar, error) {
	first := time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.Local)
	last := first.AddDate(0, 1, -1)
	start := first.AddDate(0, 0, -((int(first.Weekday()) + 6) % 7)) // back to Monday
	end := last.AddDate(0, 0, 6-(int(last.Weekday())+6)%7)          // forward to Sunday

	const f = "2006-01-02"
	items, err := calendarItems(q, start.Format(f), end.Format(f))
	if err != nil {
		return nil, err
	}

	c := &Calendar{
		Month:         first.Format("2006-01"),
		Label:         first.Format("January 2006"),
		Prev:          first.AddDate(0, -1, 0).Format("2006-01"),
		Next:          first.AddDate(0, 1, 0).Format("2006-01"),
		Selected:      sel.Format(f),
		SelectedLabel: sel.Format("Monday, 02/01/2006"),
	}
	today := dateOnly(now).Format(f)
	var week []CalDay
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		ds := d.Format(f)
		week = append(week, CalDay{
			Date:     ds,
			Day:      d.Day(),
			InMonth:  d.Month() == first.Month(),
			Today:    ds == today,
			Selected: ds == c.Selected,
			Items:    items[ds],
		})
		if len(week) == 7 {
			c.Weeks = append(c.Weeks, week)
			week = nil
		}
	}

	if dayItems, ok := items[c.Selected]; ok {
		c.DayItems = dayItems
	} else if sel.Before(start) || sel.After(end) {
		other, err := calendarItems(q, c.Selected, c.Selected)
		if err != nil {
			return nil, err
		}
		c.DayItems = other[c.Selected]
	}
	// In the day view, show deadlines first, then events by time.
	sort.SliceStable(c.DayItems, func(i, j int) bool {
		return c.DayItems[i].Kind == "deadline" && c.DayItems[j].Kind != "deadline"
	})
	return c, nil
}
