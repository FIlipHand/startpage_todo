// Pinned pictures: drop an image file on the page or paste one (Ctrl+V) to pin it
// as a polaroid. Drag to move, corner handle to resize, top handle to rotate.
//
// Each pin is attached to the page element it sits on (its "anchor"): x is the
// center as a fraction of the anchor's width, y the center in px below the
// anchor's top. Pins are re-placed whenever the layout changes, so they stay put
// relative to the board, calendar, etc. when the window is resized.
(() => {
  'use strict';
  const layer = document.getElementById('pin-layer');
  const MAX_SIDE = 1600;                 // longest side stored on the server
  const DEFAULT_W = 240, DEFAULT_H = 260; // default photo box for a new pin
  const MIN_W = 60, MAX_W = 2000;
  const clamp = (v, lo, hi) => Math.min(hi, Math.max(lo, v));
  let topZ = Math.max(0, ...[...layer.children].map((p) => +p.dataset.z || 0));

  // Most specific first: a pin attaches to the first one that contains its center.
  const ANCHORS = [
    ['col-todo', '.col-todo'], ['col-doing', '.col-doing'], ['col-done', '.col-done'],
    ['bookmarks', '#bookmarks'], ['calendar', '#calendar'],
    ['board', '#board'], ['lower', '.lower'], ['header', 'header.top'], ['main', 'main'],
  ];
  const anchorSel = Object.fromEntries(ANCHORS);

  // Anchor box in page coordinates (elements are looked up fresh: htmx replaces them).
  function anchorBox(key) {
    const el = anchorSel[key] && document.querySelector(anchorSel[key]);
    if (!el) return null;
    const r = el.getBoundingClientRect();
    return { left: r.left + scrollX, top: r.top + scrollY, width: r.width, height: r.height };
  }

  // Page coordinates of a pin's center.
  function centerOf(pin) {
    const d = pin.dataset;
    const a = anchorBox(d.anchor);
    if (!a) return { x: d.x * layer.clientWidth, y: +d.y }; // legacy / missing anchor
    return { x: a.left + d.x * a.width, y: a.top + +d.y };
  }

  // Express a page point relative to the best anchor under it.
  function anchorAt(px, py) {
    for (const [key] of ANCHORS) {
      const a = anchorBox(key);
      if (a && px >= a.left && px <= a.left + a.width && py >= a.top && py <= a.top + a.height) {
        return { anchor: key, x: (px - a.left) / a.width, y: py - a.top };
      }
    }
    const a = anchorBox('main'); // outside everything (e.g. the side margins)
    return { anchor: 'main', x: (px - a.left) / a.width, y: py - a.top };
  }

  function setCenter(pin, px, py) {
    const at = anchorAt(px, py);
    Object.assign(pin.dataset, { anchor: at.anchor, x: at.x, y: at.y });
  }

  function place(pin) {
    const { w, rot, z } = pin.dataset;
    const c = centerOf(pin);
    pin.style.setProperty('--pad', `${Math.max(6, w * 0.05)}px`); // the frame scales with the photo
    pin.style.left = `${clamp(c.x, 0, layer.clientWidth)}px`;      // never fully off-screen sideways
    pin.style.top = `${Math.max(0, c.y)}px`;
    pin.style.width = `${w}px`;
    pin.style.transform = `translate(-50%, -50%) rotate(${rot}deg)`;
    pin.style.zIndex = z;
  }
  const placeAll = () => layer.querySelectorAll('.pin').forEach(place);

  function save(pin) {
    const d = pin.dataset;
    fetch(`/pins/${d.id}`, {
      method: 'POST',
      body: new URLSearchParams({
        anchor: d.anchor, x: (+d.x).toFixed(5), y: Math.round(d.y),
        w: Math.round(d.w), rot: (+d.rot).toFixed(1), z: d.z,
      }),
    });
  }

  // Convert pins saved before anchors existed, then place everything.
  layer.querySelectorAll('.pin').forEach((pin) => {
    if (pin.dataset.anchor) return;
    const c = { x: pin.dataset.x * layer.clientWidth, y: +pin.dataset.y };
    setCenter(pin, c.x, c.y);
    save(pin);
  });
  placeAll();

  // Re-place on anything that can move the anchors: window resizes, the board or
  // calendar growing after an htmx swap, fonts loading, …
  let raf = 0;
  const schedule = () => { if (!raf) raf = requestAnimationFrame(() => { raf = 0; if (!op) placeAll(); }); };
  addEventListener('resize', schedule);
  new ResizeObserver(schedule).observe(document.querySelector('main'));
  document.body.addEventListener('htmx:afterSettle', schedule);

  // ---------- move / resize / rotate ----------
  let op = null;

  layer.addEventListener('pointerdown', (e) => {
    const pin = e.target.closest('.pin');
    if (!pin || e.button !== 0 || e.target.closest('.pin-del')) return;
    e.preventDefault();
    pin.dataset.z = ++topZ;
    place(pin);
    const r = pin.getBoundingClientRect();
    const cx = r.left + r.width / 2, cy = r.top + r.height / 2; // viewport coords
    const c = centerOf(pin);                                     // page coords
    const d = pin.dataset;
    op = {
      pin,
      kind: e.target.closest('.pin-rotate') ? 'rotate' : e.target.closest('.pin-resize') ? 'resize' : 'move',
      sx: e.clientX, sy: e.clientY, cx, cy, px: c.x, py: c.y,
      w: +d.w, rot: +d.rot,
      dist: Math.max(1, Math.hypot(e.clientX - cx, e.clientY - cy)),
      ang: Math.atan2(e.clientY - cy, e.clientX - cx),
    };
    pin.setPointerCapture(e.pointerId);
    pin.classList.add('active');
  });

  layer.addEventListener('pointermove', (e) => {
    if (!op) return;
    const d = op.pin.dataset;
    if (op.kind === 'move') {
      const px = clamp(op.px + e.clientX - op.sx, 0, layer.clientWidth);
      const py = Math.max(0, op.py + e.clientY - op.sy);
      setCenter(op.pin, px, py); // re-anchors to whatever it's now over
    } else if (op.kind === 'resize') {
      d.w = clamp(op.w * Math.hypot(e.clientX - op.cx, e.clientY - op.cy) / op.dist, MIN_W, MAX_W);
    } else {
      let rot = op.rot + (Math.atan2(e.clientY - op.cy, e.clientX - op.cx) - op.ang) * 180 / Math.PI;
      if (e.shiftKey) rot = Math.round(rot / 15) * 15;
      d.rot = ((rot % 360) + 540) % 360 - 180; // keep it in -180..180
    }
    place(op.pin);
  });

  function endGesture() {
    if (!op) return;
    op.pin.classList.remove('active');
    save(op.pin); // also persists the new stacking order
    op = null;
  }
  layer.addEventListener('pointerup', endGesture);
  layer.addEventListener('pointercancel', endGesture);

  layer.addEventListener('dblclick', (e) => {
    const handle = e.target.closest('.pin-rotate');
    if (!handle) return;
    const pin = handle.closest('.pin');
    pin.dataset.rot = 0;
    place(pin);
    save(pin);
  });

  layer.addEventListener('click', async (e) => {
    const del = e.target.closest('.pin-del');
    if (!del || !confirm('Remove this picture?')) return;
    const pin = del.closest('.pin');
    const res = await fetch(`/pins/${pin.dataset.id}/delete`, { method: 'POST' });
    if (res.ok) pin.remove();
  });

  // ---------- adding pictures ----------
  // Keep in sync with the markup in templates/index.html.
  const pinHTML = (id, key) => `<figure class="pin" data-id="${id}">
    <img src="/pins/${id}/img?k=${key}" alt="" draggable="false">
    <span class="pin-rotate" title="Rotate (Shift snaps to 15°, double-click resets)"></span>
    <span class="pin-resize" title="Resize"></span>
    <button type="button" class="pin-del" title="Remove picture">×</button>
  </figure>`;

  // Downscale big photos in the browser so the database stays small.
  async function prepare(file) {
    const bmp = await createImageBitmap(file);
    const nw = bmp.width, nh = bmp.height;
    const scale = Math.min(1, MAX_SIDE / Math.max(nw, nh));
    let blob = file;
    if (file.type !== 'image/gif' && (scale < 1 || file.size > 1.5e6)) { // keep GIFs animated
      const c = document.createElement('canvas');
      c.width = Math.round(nw * scale);
      c.height = Math.round(nh * scale);
      c.getContext('2d').drawImage(bmp, 0, 0, c.width, c.height);
      blob = await new Promise((res) => c.toBlob(res, 'image/webp', 0.88));
      if (!blob || blob.type !== 'image/webp') blob = await new Promise((res) => c.toBlob(res, 'image/jpeg', 0.88));
    }
    bmp.close?.();
    return { blob, nw, nh };
  }

  async function pinFile(file, pageX, pageY) {
    try {
      const { blob, nw, nh } = await prepare(file);
      const at = anchorAt(clamp(pageX, 0, layer.clientWidth), Math.max(0, pageY));
      const geo = {
        anchor: at.anchor,
        x: at.x.toFixed(5),
        y: Math.round(at.y),
        w: Math.round(clamp(Math.min(DEFAULT_W, nw, DEFAULT_H * nw / nh), MIN_W, MAX_W)),
        rot: (Math.random() * 6 - 3).toFixed(1), // a slightly crooked pin looks more natural
      };
      const fd = new FormData();
      fd.append('image', blob, 'pin');
      for (const [k, v] of Object.entries(geo)) fd.append(k, v);
      const res = await fetch('/pins', { method: 'POST', body: fd });
      if (!res.ok) throw new Error((await res.text()).trim());
      const { id, z, key } = await res.json();
      topZ = Math.max(topZ, z);
      layer.insertAdjacentHTML('beforeend', pinHTML(id, key));
      const pin = layer.lastElementChild;
      Object.assign(pin.dataset, geo, { z });
      place(pin);
    } catch (err) {
      alert(`Couldn't pin that image: ${err.message || err}`);
    }
  }

  // Paste: the picture appears where the mouse is (or mid-screen).
  let mouse = null;
  addEventListener('pointermove', (e) => { mouse = { x: e.pageX, y: e.pageY }; }, { passive: true });
  document.addEventListener('paste', (e) => {
    const item = [...(e.clipboardData?.items || [])].find((i) => i.kind === 'file' && i.type.startsWith('image/'));
    if (!item) return; // ordinary text paste
    e.preventDefault();
    const at = mouse || { x: scrollX + innerWidth / 2, y: scrollY + innerHeight / 2 };
    pinFile(item.getAsFile(), at.x, at.y);
  });

  // Drop files from the file manager. (Task drag & drop carries no files, so it's unaffected.)
  let depth = 0;
  const hasFiles = (e) => [...(e.dataTransfer?.types || [])].includes('Files');
  const hint = (on) => document.body.classList.toggle('file-over', on);
  document.addEventListener('dragenter', (e) => { if (hasFiles(e)) { depth++; hint(true); } });
  document.addEventListener('dragleave', (e) => { if (hasFiles(e) && --depth <= 0) { depth = 0; hint(false); } });
  document.addEventListener('dragover', (e) => { if (hasFiles(e)) e.preventDefault(); });
  document.addEventListener('drop', (e) => {
    if (!hasFiles(e)) return;
    e.preventDefault();
    depth = 0;
    hint(false);
    [...e.dataTransfer.files]
      .filter((f) => f.type.startsWith('image/'))
      .forEach((f, i) => pinFile(f, e.pageX + i * 30, e.pageY + i * 30));
  });
})();
