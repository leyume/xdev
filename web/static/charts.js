// Metrics charts. One renderer draws every chart (dashboard, app overview) in
// whichever style this browser picked, showing CPU, memory or both; each
// choice applies to every chart at once. The styles:
//   smooth   averaged over short time slices; the band is each slice's typical
//            range (10th–90th percentile: one spike doesn't stretch it to 0–100)
//   line     every sample, as recorded
//   bars     the slice averages as columns
//   summary  the numbers (latest, average, peak) with a sparkline
// Every style starts the y axis at zero, so a flat line reads as flat instead
// of a 1% wobble filling the chart, and a readout above it names the values
// (the latest, or wherever the pointer is).
//
// spec: { t: [unix s], series: [{ key: 'cpu'|'mem', label, unit, color, data }],
//         height, from, to, max }   from/to pin the x window, max the y top.
// A chart left with no series to show (the app page's memory chart, with CPU
// picked) hides itself.
(function () {
  // Per-browser choices; the first value of each is the default.
  var PREFS = { style: ['smooth', 'line', 'bars', 'summary'], show: ['both', 'cpu', 'mem'] };

  function get(name) {
    try { var v = localStorage.getItem('xdev.chart.' + name); if (PREFS[name].indexOf(v) >= 0) return v; } catch (e) {}
    return PREFS[name][0];
  }

  function set(name, v) {
    try { localStorage.setItem('xdev.chart.' + name, v); } catch (e) {}
    redraw();
    window.dispatchEvent(new CustomEvent('chart-pref', { detail: { name: name, value: v } }));
  }

  function redraw() {
    document.querySelectorAll('[data-xchart]').forEach(function (el) { if (el._xc) draw(el, el._xc); });
  }

  // Fill the browser window with a chart's card, and back: its button, or Esc.
  // Expanded, each chart takes its share of the window's height (see draw).
  function expand(btn, on) {
    var card = btn.closest('.card');
    if (on == null) on = !card.classList.contains('is-expanded');
    card.classList.toggle('is-expanded', on);
    document.body.classList.toggle('modal-open', on);
    btn.setAttribute('aria-pressed', on);
    redraw();
  }
  document.addEventListener('keydown', function (e) {
    var btn = e.key === 'Escape' && document.querySelector('.is-expanded [data-expand]');
    if (btn) expand(btn, false);
  });

  // A value with as many decimals as its size needs: 81, 32.4, 1.25, 0.013.
  function num(v) {
    if (v == null || isNaN(v)) return '—';
    var a = Math.abs(v);
    var s = v.toFixed(a >= 100 ? 0 : a >= 10 ? 1 : a >= 1 ? 2 : a >= 0.01 ? 3 : a > 0 ? 4 : 0);
    return s.indexOf('.') >= 0 ? s.replace(/0+$/, '').replace(/\.$/, '') : s;
  }

  // Axis labels share the decimals of their step, so 0.0005 steps never print
  // as "0.001, 0.001".
  function ticks(u, splits) {
    var step = splits.length > 1 ? Math.abs(splits[1] - splits[0]) : 1, d = 0;
    while (d < 6 && Math.abs(Math.round(step * Math.pow(10, d)) - step * Math.pow(10, d)) > 1e-6) d++;
    return splits.map(function (v) { return v.toFixed(d); });
  }

  function clock(ts, withDay) {
    var d = new Date(ts * 1000), p = function (n) { return String(n).padStart(2, '0'); };
    var hm = p(d.getHours()) + ':' + p(d.getMinutes());
    return withDay ? d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' }) + ' ' + hm : hm;
  }

  // Average and typical range (10th–90th percentile) of the samples in each
  // of n equal time slices (null where a slice has none: drawn as a gap).
  function slices(t, data, from, to, n) {
    var step = (to - from) / n, out = { t: [], avg: [], lo: [], hi: [] }, vals = [], k;
    for (k = 0; k < n; k++) vals[k] = [];
    for (var i = 0; i < t.length; i++) {
      if (data[i] == null) continue;
      k = Math.min(n - 1, Math.floor((t[i] - from) / step));
      if (k >= 0) vals[k].push(data[i]);
    }
    for (k = 0; k < n; k++) {
      var a = vals[k].sort(function (x, y) { return x - y; }), m = a.length;
      var at = function (p) { return a[Math.round(p * (m - 1))]; };
      out.t.push(from + step * (k + 0.5));
      out.avg.push(m ? a.reduce(function (x, y) { return x + y; }, 0) / m : null);
      out.lo.push(m ? at(0.1) : null);
      out.hi.push(m ? at(0.9) : null);
    }
    return out;
  }

  function unit(u) { return u === '%' ? u : ' ' + u; }

  function lastIndex(arr) {
    for (var i = arr.length - 1; i >= 0; i--) if (arr[i] != null) return i;
    return -1;
  }

  function dot(color) { return '<i class="xc-dot" style="background:' + color + '"></i>'; }

  function draw(el, spec) {
    el._xc = spec;
    el.setAttribute('data-xchart', '');
    if (el._plot) { el._plot.destroy(); el._plot = null; }
    el.innerHTML = '';
    var show = get('show');
    spec = Object.assign({}, spec, { series: spec.series.filter(function (sr) { return show === 'both' || sr.key === show; }) });
    el.hidden = !spec.series.length;
    if (el.hidden) return;
    var w = el.clientWidth || 600;
    el._w = w;
    // Expanded, the card is a column the height of the window and the chart's
    // box a flex share of it, so its height is set by the layout, not by what
    // is drawn in it; collapsed, height follows the content and isn't watched.
    el._h = el.closest('.is-expanded') ? el.clientHeight : 0;
    if (!el._ro && window.ResizeObserver) {
      el._ro = new ResizeObserver(function () {
        var nw = el.clientWidth;
        if (nw > 0 && (Math.abs(nw - el._w) > 2 || (el._h && Math.abs(el.clientHeight - el._h) > 2))) draw(el, el._xc);
      });
      el._ro.observe(el);
    }
    var t = spec.t, n = t.length;
    if (!n) return;
    var from = spec.from != null ? spec.from : t[0];
    var to = spec.to != null ? spec.to : t[n - 1];
    if (to <= from) to = from + 60;
    var long = to - from > 86400, s = get('style');
    if (s === 'summary') return summary(el, spec, from, to, long);

    // Slices at least 30s wide (samples come every 10–15s), so none sit empty
    // between two samples and break the line.
    var count = Math.max(1, Math.min(Math.floor(w / (s === 'bars' ? 12 : 5)), Math.floor((to - from) / 30)));
    var data = [], series = [{}], bands = [], rows = [];
    if (s === 'line') {
      data.push(t);
      spec.series.forEach(function (sr) {
        rows.push({ sr: sr, v: data.length });
        data.push(sr.data);
        series.push({ stroke: sr.color, width: 1.5, fill: spec.series.length === 1 ? sr.color + '1f' : undefined });
      });
    } else {
      var sl = spec.series.map(function (sr) { return slices(t, sr.data, from, to, count); });
      data.push(sl[0].t);
      spec.series.forEach(function (sr, i) {
        var row = { sr: sr, v: data.length };
        data.push(sl[i].avg);
        if (s === 'bars') {
          var two = spec.series.length > 1;
          series.push({ fill: sr.color + 'cc', stroke: sr.color, width: 0,
            paths: uPlot.paths.bars({ size: [two ? 0.42 : 0.7, 40], align: two ? (i === 0 ? -1 : 1) : 0 }) });
        } else {
          series.push({ stroke: sr.color, width: 2, paths: uPlot.paths.spline() });
          row.hi = data.length; data.push(sl[i].hi); series.push({ stroke: 'transparent' });
          row.lo = data.length; data.push(sl[i].lo); series.push({ stroke: 'transparent' });
          bands.push({ series: [row.hi, row.lo], fill: sr.color + '29' });
        }
        rows.push(row);
      });
    }

    var read = document.createElement('div');
    read.className = 'xc-read';
    el.appendChild(read);
    function readout(idx) {
      var latest = idx == null;
      if (latest) idx = lastIndex(data[rows[0].v]);
      if (idx < 0) { read.textContent = ''; return; }
      var when = latest ? 'Latest' : (s === 'line' ? '' : 'Around ') + clock(data[0][idx], long);
      read.innerHTML = '<span class="xc-when">' + when + '</span>' + rows.map(function (r) {
        var v = data[r.v][idx], extra = '';
        if (r.hi && v != null) extra = ' <span class="xc-range">(typically ' + num(data[r.lo][idx]) + '–' + num(data[r.hi][idx]) + ')</span>';
        return '<span>' + dot(r.sr.color) + r.sr.label + ' <b>' + num(v) + '</b>' + unit(r.sr.unit) + extra + '</span>';
      }).join('');
    }

    var axis = { stroke: cssVar('--muted'), grid: { stroke: 'rgba(150,144,159,0.15)', width: 1 }, ticks: { stroke: 'rgba(150,144,159,0.15)', width: 1 } };
    el._plot = new uPlot({
      width: w, height: el._h ? Math.max(140, el._h - read.offsetHeight - 6) : spec.height || 180,
      scales: {
        x: { time: true, range: [from, to] },
        y: { range: function (u, lo, hi) { return [0, spec.max || (hi > 0 ? hi * 1.15 : 1)]; } },
      },
      axes: [axis, Object.assign({}, axis, { values: ticks, size: function (u, vals) {
        // Wide enough for the longest label ("0.0025"), at ~7px a character.
        return 18 + 7 * Math.max(3, Math.max.apply(null, (vals || []).map(function (v) { return String(v).length; })));
      } })],
      series: series.map(function (x, i) { if (i) x.points = { show: false }; return x; }),
      bands: bands,
      legend: { show: false },
      cursor: { y: false, points: { show: false } },
      hooks: { setCursor: [function (u) { readout(u.cursor.idx); }] },
    }, data, el);
    readout(null);
  }

  function summary(el, spec, from, to, long) {
    var html = spec.series.map(function (sr) {
      var t = spec.t, d = sr.data, sum = 0, cnt = 0, peak = -Infinity, peakAt = 0;
      for (var i = 0; i < d.length; i++) {
        if (d[i] == null) continue;
        sum += d[i]; cnt++;
        if (d[i] > peak) { peak = d[i]; peakAt = t[i]; }
      }
      var li = lastIndex(d);
      var sp = slices(t, d, from, to, 60).avg, top = spec.max || Math.max(peak, 0) * 1.1 || 1, path = '', pen = 'M';
      sp.forEach(function (v, k) {
        if (v == null) { pen = 'M'; return; }
        path += pen + (k * 100 / (sp.length - 1)).toFixed(2) + ' ' + (32 - v / top * 30).toFixed(2) + ' ';
        pen = 'L';
      });
      return '<div class="xc-tile">' +
        '<div class="xc-k">' + dot(sr.color) + sr.label + '</div>' +
        '<div class="xc-now">' + num(li >= 0 ? d[li] : null) + '<small>' + unit(sr.unit) + '</small></div>' +
        '<div class="xc-sub">latest · average ' + num(cnt ? sum / cnt : null) + ' · peak ' + num(cnt ? peak : null) +
        (cnt ? ' at ' + clock(peakAt, long) : '') + '</div>' +
        '<svg class="xc-spark" viewBox="0 0 100 32" preserveAspectRatio="none" aria-hidden="true">' +
        '<path d="' + path + '" fill="none" stroke="' + sr.color + '" stroke-width="1.5" vector-effect="non-scaling-stroke"/></svg>' +
        '</div>';
    }).join('');
    el.innerHTML = '<div class="xc-sum">' + html + '</div>';
  }

  window.xchart = { draw: draw, get: get, set: set, expand: expand };
})();
