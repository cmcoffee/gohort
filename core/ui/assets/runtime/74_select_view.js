  // select_view: a dropdown over a set, with the chosen one's contents below
  // (see ui.SelectView). The chosen value fills {param} in every URL of the
  // body and actions, which are mounted again when the choice changes.

  // selectViewPick is the option to show after the options (re)load: one
  // that was not among those before is the one just made; else the one
  // already chosen, while it is still there; else the first.
  function selectViewPick(before, values, current) {
    if (before) {
      for (var i = 0; i < values.length; i++) {
        if (before.indexOf(values[i]) < 0) return values[i];
      }
    }
    if (current != null && values.indexOf(current) >= 0) return current;
    return values.length ? values[0] : null;
  }

  // selectViewFill copies a declared component with {param} filled in its
  // strings; placeholders it cannot fill stay for the component's own rows.
  function selectViewFill(c, param, value) {
    var copy = JSON.parse(JSON.stringify(c));
    var rec = {};
    rec[param] = value;
    (function walk(o) {
      for (var k in o) {
        if (typeof o[k] === 'string' && o[k].indexOf('{') >= 0) o[k] = substitute(o[k], rec, true);
        else if (o[k] && typeof o[k] === 'object') walk(o[k]);
      }
    })(copy);
    return copy;
  }

  components.select_view = function(cfg) {
    var wrap = el('div', {class: 'ui-select-view'});
    var bar = el('div', {class: 'ui-select-view-bar'});
    var sel = el('select', {class: 'ui-select-view-select'});
    var actionsEl = el('div', {class: 'ui-select-view-actions'});
    var bodyEl = el('div', {class: 'ui-select-view-body'}, [uiLoading()]);
    if (cfg.label) {
      sel.setAttribute('aria-label', cfg.label);
      bar.appendChild(el('span', {class: 'ui-select-view-label'}, [cfg.label]));
    }
    bar.appendChild(sel);
    bar.appendChild(actionsEl);
    bar.style.display = 'none';
    wrap.appendChild(bar);
    wrap.appendChild(bodyEl);
    var values = null, current = null, shown;

    function show() {
      shown = current;
      bodyEl.innerHTML = '';
      actionsEl.innerHTML = '';
      if (current == null) {
        bar.style.display = 'none';
        if (cfg.empty) mountComponent(cfg.empty, bodyEl);
        else bodyEl.appendChild(el('div', {class: 'ui-table-empty'}, [cfg.empty_text || 'Nothing here yet.']));
        return;
      }
      bar.style.display = '';
      (cfg.actions || []).forEach(function(a) { mountComponent(selectViewFill(a, cfg.param, current), actionsEl); });
      if (cfg.body) mountComponent(selectViewFill(cfg.body, cfg.param, current), bodyEl);
    }

    function load() {
      fetchJSON(cfg.options_source).then(function(d) {
        var opts = Array.isArray(d) ? d : (d && (d.records || d.items || d.options)) || [];
        var next = opts.map(function(o) { return String(o.value); });
        current = selectViewPick(values, next, current);
        values = next;
        sel.innerHTML = '';
        opts.forEach(function(o) {
          var opt = el('option', {value: String(o.value)}, [o.label || String(o.value)]);
          if (String(o.value) === current) opt.selected = true;
          sel.appendChild(opt);
        });
        // A reload that leaves the choice where it was keeps what is shown:
        // the body's own tables refresh themselves, and remounting would
        // throw away a search or a scroll position for nothing.
        if (current !== shown || shown === undefined) show();
      }).catch(function(e) {
        bodyEl.innerHTML = '';
        bodyEl.appendChild(el('div', {class: 'ui-table-empty'}, ['Could not load: ' + (e && e.message || e)]));
      });
    }

    sel.addEventListener('change', function() {
      current = sel.value;
      show();
    });
    window.addEventListener('ui-data-changed', function(ev) {
      if (wrap.isConnected && window.uiSourceHit(ev.detail && ev.detail.sources, cfg.options_source)) load();
    });
    load();
    return wrap;
  };
