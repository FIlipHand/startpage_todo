# startpage

A small browser start page: a board with nested tasks, a calendar, and bookmarks.
It's one Go binary with a SQLite database and no build step for the frontend.

**Stack:** Go standard library (`net/http`, `html/template`, `embed`), SQLite via
`modernc.org/sqlite` (pure Go, no cgo), [htmx](https://htmx.org) for interactions,
[SortableJS](https://sortablejs.github.io/Sortable/) for drag & drop, and plain CSS with
the Gruvbox palette. Both JS libraries are vendored in `static/vendor/`, so it works offline.

## Run

```sh
go build -o startpage .
./startpage                      # http://127.0.0.1:8080
./startpage -addr 127.0.0.1:9000 -db ~/somewhere/else.db
```

Data lives in `~/.local/share/startpage/startpage.db` by default. To back it up, copy that file.

There is **no login**, so keep it on `127.0.0.1` until auth is added.

### Start at login (systemd user service)

```sh
mkdir -p ~/.config/systemd/user
cp startpage.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now startpage
```

After rebuilding, run `systemctl --user restart startpage`.

### Make it your start page

- **Homepage:** in browser settings, set the home page to `http://127.0.0.1:8080`.
- **New tab:** browsers don't allow a custom URL here without an extension. Use
  "New Tab Override" (Firefox / Chrome) and point it at the same URL.

## Using it

### Board

- **Quick add:** type in the box at the top of any column. Inline shortcuts:
  - `#uni`: tag
  - `!1` `!2` `!3` (or `!low` `!med` `!high`): priority
  - `@today` `@tomorrow` `@fri` `@20/11` `@20/11/2026` `@20.11` `@+3d` `@+2w`: deadline
  - `\`: everything after the first backslash goes into the notes, word for word

  Example: `Thesis draft #uni !3 @20.11 \ ask the supervisor about chapter 2`
- **Click a title** to edit it: notes, status, priority, deadline, tags, and *Part of* (its parent).
- Dates are shown and typed as **dd/mm/yyyy** and times as **24h HH:MM**. Date fields also accept
  `fri`, `tomorrow`, `20/11`, `+3d`, and the 📅 button opens a picker.
- **Tag groups:** click tags in the filter row to include them, or right-click to exclude them
  (shown with a red border). Press **+ Save group** and name it (e.g. "Work"). The groups sit
  centered above the columns. Click one to apply its filter, click it again to show everything,
  and use its **×** to delete it. Saving under an existing name replaces that group's tags.
- **`+` on a card** adds a subtask. Enter adds it and keeps the input open for the next one, Esc closes it.
- **`▾` / `▸`** collapses or expands a group.
- Press **`n`** to jump to "add task", **`t`** to toggle the theme.
- **archive** in the Done column hides finished tasks.

### How subtasks behave

Subtasks are a *logical link*, not a cage:

- Any depth: a task can have subtasks, which can have their own subtasks, and so on.
- When a task and its subtasks are in the same column, they render as one tile with a tree line.
- Each subtask can still go its own way. Drag it to another column and it becomes its own
  card there, with a `↳ Parent` breadcrumb (click it to open the parent). The link remains.
- The parent shows progress as `☑ 2/3`. It's green when all subtasks are done and yellow
  if the parent is marked done while subtasks are still open. Nothing is ever blocked.
- **Graduate** a subtask into a standalone task from its edit dialog: press **⇱ Detach from "…"**
  or set *Part of* to "nothing". Dragging never breaks a link. If you drop a subtask loose
  in its parent's column, it snaps back into the parent's tile.
- **Re-parent:** while dragging, drop zones appear under every card. Drop a card there to
  make it a subtask of that card. Or pick a parent in the editor.
- **Dragging a tile** moves the parent together with the subtasks nested in it.
  **Hold Shift while dropping** to move just the parent card.
- **Deleting** a task moves its subtasks up one level. "Delete with subtasks" removes the whole branch.

### Calendar

Shows task deadlines (colored by priority) and events. Click a day to see what's on it and
to add an event (an optional time and a note). In the day view, click an event (or ✎) to open
**Edit event**, where you can change the date, time or a multi-line note, or delete it. Click a
deadline to open its task.

### Bookmarks

Press **edit** to add or rename groups and links, and to drag them around (links can move
between groups). Press **done** to go back to the normal view. URLs without a scheme get `https://`.
Links open in a new tab.

Icons are looked up by the server: it reads the bookmarked page, uses the icon declared there
(`<link rel="icon">`), or falls back to `/favicon.ico`. Found icons are cached for 30 days in
`~/.local/share/startpage/favicons/` (delete that folder to refetch). A site with no icon, or one
that can't be reached (e.g. intranet sites when you're off the network), shows its first letter
and is tried again after 6 hours.

### Pinned pictures

Drop an image file anywhere on the page, or copy an image and press **Ctrl+V**. A pasted image
appears where your mouse is. It's pinned as a polaroid, at most about 240 px wide by default.

- **Move:** drag the picture.
- **Resize:** drag the square in its bottom-right corner. The frame scales with the picture.
- **Rotate:** drag the round handle above it. Hold **Shift** to snap to 15°, double-click the
  handle to straighten it.
- **Remove:** the **×** in the top-right corner.

Whatever you touch last comes to the front. The handles only show when you hover over a picture.
Pictures stick to the page and scroll with it. Big photos are downscaled in the browser
(longest side 1600 px) and stored in the same SQLite file. From another website, drag-and-drop
usually doesn't carry the actual file, so use right-click → *Copy Image*, then Ctrl+V.

### Sync between machines

Run the app on each machine and keep one encrypted file on any server you can `scp` to.
Nothing runs on the server: the app only uploads/downloads the file (and renames the upload
into place).

1. Press **⇅ Sync** (top right). Enter the host (a name from `~/.ssh/config` works, so ports
   and jump hosts are handled there) and the file path relative to your home. Both are remembered.
2. Enter the passphrase. It is never saved, and it must be the same on both machines. The very
   first sync creates the file and asks for it twice.
3. The review window lists what changed on the other machine:
   - **Conflicts**: things changed differently on both machines (or deleted on one, edited on
     the other). Pick a side; for titles you can type your own, and for notes you get
     *this machine | merged (editable) | other machine*.
   - **Solved**: changes taken automatically (new tasks/events/bookmarks/pictures, a status
     changed on one side, deletions, tag additions/removals) and conflicts you resolved.
     Check them over; **keep mine** / **skip** / **change** flips any of them.
   - Changes made on this machine are uploaded as they are.
4. **Apply & upload** (enabled once no conflicts are left) updates this machine and uploads
   the result. If either machine changed something during the review, it asks you to sync again.

How it decides: each machine keeps the state from the last sync (`sync-base.json.gz` next
to the database). Something changed on one side only is taken from that side; changed on both
sides differently is a conflict. Order of cards, collapsed groups and picture placement merge
silently. Your SSH key must be usable without a prompt (loaded in your SSH agent).

**Second machine:** start with an empty app (or only new data) and sync. Everything from the
server shows up under *Solved* as new.

## Development

```sh
go test ./...
go vet ./...
```

Layout: `main.go` (flags, templates), `handlers.go` (routes), `tasks.go` (board logic,
quick-add parser), `calendar.go`, `bookmarks.go`, `pins.go` (pictures; client side in
`static/pins.js`), `db.go` (schema and migrations),
`templates/`, `static/`.

To change the schema, **append** a migration to `migrations` in `db.go`. Never edit an existing one.
