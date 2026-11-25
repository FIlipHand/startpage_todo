(() => {
  'use strict';
  const $ = (sel, root = document) => root.querySelector(sel);
  const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];
  const store = {
    get(k, d) { try { const v = localStorage.getItem(k); return v === null ? d : JSON.parse(v); } catch { return d; } },
    set(k, v) { try { localStorage.setItem(k, JSON.stringify(v)); } catch { /* private mode etc. */ } },
  };

  // ---------- clock ----------
  function tick() {
    const now = new Date();
    const pad = (n) => String(n).padStart(2, '0');
    $('#clock-hm').textContent = `${pad(now.getHours())}:${pad(now.getMinutes())}`;
    $('#clock-sec').textContent = `:${pad(now.getSeconds())}`;
    $('#clock-date').textContent = now.toLocaleDateString('en-GB', { weekday: 'long' }) +
      `, ${pad(now.getDate())}/${pad(now.getMonth() + 1)}/${now.getFullYear()}`;
  }
  (function loop() { // re-arm on each full second so the seconds never skip or lag
    tick();
    setTimeout(loop, 1000 - (Date.now() % 1000) + 5);
  })();

  // ---------- theme ----------
  function toggleTheme() {
    const t = document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark';
    document.documentElement.dataset.theme = t;
    try { localStorage.setItem('theme', t); } catch { /* ignore */ }
  }

  // ---------- modal ----------
  const modal = $('#modal');
  document.body.addEventListener('htmx:afterSwap', (e) => {
    if (e.detail.target.id === 'modal-body') {
      if (!modal.open) modal.showModal();
      $('[autofocus]', modal)?.focus();
    }
  });
  document.body.addEventListener('closeModal', () => modal.open && modal.close());
  modal.addEventListener('click', (e) => { if (e.target === modal) modal.close(); }); // backdrop click
  // After a sync, the page shows stale data until reloaded.
  modal.addEventListener('close', () => { if ($('.sync-done.ok', modal)) location.reload(); });

  // ---------- drag & drop on the board ----------
  // Hold Shift while dropping to move only the card itself and leave the
  // subtasks nested in its tile where they are.
  let shift = false;
  addEventListener('keydown', (e) => { if (e.key === 'Shift') shift = true; });
  addEventListener('keyup', (e) => { if (e.key === 'Shift') shift = false; });
  addEventListener('blur', () => { shift = false; });

  const idsIn = (list) => [...list.children].map((c) => c.dataset.id).filter(Boolean).join(',');

  function initBoard(root) {
    $$('.task-list', root).forEach((el) => {
      if (Sortable.get(el)) return;
      Sortable.create(el, {
        group: 'tasks',
        animation: 150,
        fallbackOnBody: true,
        swapThreshold: 0.65,
        emptyInsertThreshold: 10,
        filter: 'input, textarea, select, button',
        preventOnFilter: false,
        ghostClass: 'drag-ghost',
        chosenClass: 'drag-chosen',
        onStart: () => document.body.classList.add('dragging'),
        onEnd: (evt) => {
          document.body.classList.remove('dragging');
          if (evt.from === evt.to && evt.oldIndex === evt.newIndex) return;
          htmx.ajax('POST', '/tasks/move', {
            target: '#board', swap: 'outerHTML',
            values: {
              id: evt.item.dataset.id,
              status: evt.to.dataset.status,
              parent: evt.to.dataset.parent,
              order: idsIn(evt.to),
              only: shift ? '1' : '',
            },
          });
        },
      });
    });
  }

  // ---------- tag filter ----------
  // Tags are compared lowercase (the server treats them case-insensitively).
  let activeTags = new Set(store.get('tagFilter', []).map((t) => t.toLowerCase()));
  const groupTags = (g) => g.dataset.groupTags.split(' ').filter(Boolean);
  const saveFilter = () => store.set('tagFilter', [...activeTags]);

  function applyFilter() {
    const board = $('#board');
    if (!board) return;
    const groups = $$('.fgroup', board);
    // Drop tags that no longer exist anywhere (a group's tags count even with no tasks).
    const known = new Set([...$$('.tag-filter [data-tag]', board).map((b) => b.dataset.tag), ...groups.flatMap(groupTags)]);
    activeTags = new Set([...activeTags].filter((t) => known.has(t)));
    $$('.tag-filter [data-tag]', board).forEach((b) => b.classList.toggle('active', activeTags.has(b.dataset.tag)));
    board.classList.toggle('filtering', activeTags.size > 0);

    // A group lights up when the selection is exactly its tags.
    let groupActive = false;
    for (const g of groups) {
      const tags = groupTags(g);
      const on = tags.length === activeTags.size && tags.every((t) => activeTags.has(t));
      g.classList.toggle('active', on);
      groupActive ||= on;
    }
    board.classList.toggle('group-active', groupActive);

    const cards = $$('.card', board);
    if (!activeTags.size) {
      cards.forEach((c) => c.classList.remove('f-hide', 'f-dim'));
      return;
    }
    // A card matches if it, or a card it is nested under, has an active tag.
    const matches = new Map();
    for (const c of cards) { // document order: parents before children
      const own = (c.dataset.tags || '').split(' ').some((t) => activeTags.has(t));
      const parent = c.parentElement.closest('.card');
      matches.set(c, own || (parent ? matches.get(parent) : false));
    }
    // Non-matching cards stay (dimmed) when something inside them matches.
    for (const c of cards.reverse()) { // children before parents
      const kidVisible = !!c.querySelector(':scope > .kids > .card:not(.f-hide)');
      c.classList.toggle('f-hide', !matches.get(c) && !kidVisible);
      c.classList.toggle('f-dim', !matches.get(c) && kidVisible);
    }
  }

  function saveGroup() {
    if (!activeTags.size) return;
    const tags = [...activeTags];
    const name = (prompt(`Name for a group with #${tags.join(' #')}:`) || '').trim();
    if (!name) return;
    const same = $$('#board .fgroup-apply').find((b) => b.textContent.trim().toLowerCase() === name.toLowerCase());
    if (same && !confirm(`Replace the tags of the group “${same.textContent.trim()}”?`)) return;
    htmx.ajax('POST', '/filter-groups', {
      target: '#board', swap: 'outerHTML', values: { name, tags: tags.join(' ') },
    });
  }

  // ---------- bookmarks ----------
  const bmEditing = () => document.body.classList.contains('bm-editing');

  function initBookmarks(root) {
    $$('.bm-links', root).forEach((el) => {
      if (Sortable.get(el)) return;
      Sortable.create(el, {
        group: 'bookmarks', animation: 150, disabled: !bmEditing(),
        filter: 'button', preventOnFilter: false, ghostClass: 'drag-ghost',
        onEnd: (evt) => {
          if (evt.from === evt.to && evt.oldIndex === evt.newIndex) return;
          htmx.ajax('POST', '/bookmarks/move', {
            target: '#bookmarks', swap: 'outerHTML',
            values: { id: evt.item.dataset.id, group_id: evt.to.dataset.group, order: idsIn(evt.to) },
          });
        },
      });
    });
    $$('.bm-groups', root).forEach((el) => {
      if (Sortable.get(el)) return;
      Sortable.create(el, {
        animation: 150, disabled: !bmEditing(), handle: '.bm-group-head h3', ghostClass: 'drag-ghost',
        onEnd: (evt) => {
          if (evt.oldIndex === evt.newIndex) return;
          htmx.ajax('POST', '/bookmarks/groups/move', {
            target: '#bookmarks', swap: 'outerHTML', values: { order: idsIn(evt.to) },
          });
        },
      });
    });
  }

  function toggleBookmarkEdit() {
    document.body.classList.toggle('bm-editing');
    $$('.bm-links, .bm-groups').forEach((el) => Sortable.get(el)?.option('disabled', !bmEditing()));
  }

  // ---------- dd/mm/yyyy date fields ----------
  // The visible input is plain text (dd/mm/yyyy); the 📅 button opens the browser's
  // native picker on a hidden <input type="date"> and copies the result back.
  function openDatePicker(btn) {
    const field = btn.closest('.date-field');
    const text = $('input[name]', field);
    const picker = $('.date-picker', field);
    const m = text.value.trim().match(/^(\d{1,2})[\/.-](\d{1,2})[\/.-](\d{4})$/);
    picker.value = m ? `${m[3]}-${m[2].padStart(2, '0')}-${m[1].padStart(2, '0')}` : '';
    try { picker.showPicker(); } catch { picker.focus(); picker.click(); }
  }
  document.addEventListener('change', (e) => {
    if (!e.target.matches('.date-picker') || !e.target.value) return;
    const [y, mo, d] = e.target.value.split('-');
    $('input[name]', e.target.closest('.date-field')).value = `${d}/${mo}/${y}`;
  });

  // ---------- click delegation ----------
  document.addEventListener('click', (e) => {
    const t = e.target;
    if (t.closest('#theme-toggle')) return toggleTheme();
    if (t.closest('[data-bm-edit]')) return toggleBookmarkEdit();
    if (t.closest('[data-close-modal]')) return modal.close();
    if (t.closest('[data-reload]')) return location.reload();
    const pick = t.closest('[data-pick-date]');
    if (pick) return openDatePicker(pick);

    const tagBtn = t.closest('.tag-filter [data-tag]');
    if (tagBtn) {
      const tag = tagBtn.dataset.tag;
      activeTags.has(tag) ? activeTags.delete(tag) : activeTags.add(tag);
      saveFilter();
      return applyFilter();
    }
    if (t.closest('[data-clear-filter]')) {
      activeTags.clear();
      saveFilter();
      return applyFilter();
    }
    const applyGroup = t.closest('[data-apply-group]');
    if (applyGroup) { // click a group to filter by it; click it again to show everything
      const g = applyGroup.closest('.fgroup');
      activeTags = g.classList.contains('active') ? new Set() : new Set(groupTags(g));
      saveFilter();
      return applyFilter();
    }
    if (t.closest('[data-save-group]')) return saveGroup();
    const addTag = t.closest('[data-add-tag]');
    if (addTag) {
      const input = $('#edit-tags');
      const tags = input.value.split(',').map((s) => s.trim()).filter(Boolean);
      if (!tags.some((x) => x.toLowerCase() === addTag.dataset.addTag.toLowerCase())) tags.push(addTag.dataset.addTag);
      input.value = tags.join(', ');
    }
  });

  // ---------- keyboard ----------
  document.addEventListener('keydown', (e) => {
    const typing = e.target.closest('input, textarea, select, [contenteditable]');
    if (e.key === 'Escape' && typing) {
      const sub = e.target.closest('.subform');
      if (sub) { sub.parentElement.innerHTML = ''; return; }
      if (!modal.open) e.target.blur();
      return;
    }
    if (typing || e.ctrlKey || e.metaKey || e.altKey || modal.open) return;
    if (e.key === 'n') { e.preventDefault(); $('#qa-todo')?.focus(); }
    if (e.key === 't') toggleTheme();
  });

  // ---------- (re)initialise after every htmx swap ----------
  // Filter on afterSwap, not onLoad: htmx fires load only after its settle delay
  // (~20ms), by which time the browser has already painted the unfiltered board.
  document.body.addEventListener('htmx:afterSwap', applyFilter);
  htmx.onLoad((el) => {
    initBoard(el);
    initBookmarks(el);
    applyFilter(); // initial page load
  });
})();
