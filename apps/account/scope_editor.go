package account

// scopeEditorJS is the key editor's scope picker: the choices for one kind
// of key, as script. The Account page's key panel and the consent page an
// OAuth client's sign-in shows (client_signin.go) both carry it, so a key
// made either way is chosen with the same picker and starts the same.
//
// It expects, in the script around it: CAT (the api/token-targets answer),
// KINDS (the kinds of key, with their tone), el and chk.
const scopeEditorJS = `  // The choices for one kind of key, coloured with it. selected = the key's
  // scope, or null for a new key. Returns {node, collect()} where collect()
  // reads what is ticked as {kind, scope}; the server adds the kind's door.
  function scopeEditor(selected, kind){
    selected = selected || {features:[], targets:[]};
    var selF = {}, selT = {};
    (selected.features||[]).forEach(function(f){ selF[f]=true; });
    (selected.targets||[]).forEach(function(t){ selT[t]=true; });
    var boxes = { features: [], targets: [], tools: [] };
    var wrap = el('div',{class:'acct-tok-scope'});
    wrap.style.setProperty('--tone', (KINDS[kind]||{}).tone || 'var(--border)');
    var feats = CAT.features || [];
    function addFeature(grp, f, label){ var c=chk(label||f.label||f.key, f.key, !!selF[f.key]); boxes.features.push(c); grp.appendChild(c.row); return c; }
    function addTarget(grp, t){ var c=chk(t.label||t.value, t.value, !!selT[t.value]); boxes.targets.push(c); grp.appendChild(c.row); return c; }
    function group(title, note){
      wrap.appendChild(el('h4',{text:title}));
      if(note) wrap.appendChild(el('div',{class:'acct-tok-scope-note',text:note}));
      var g = el('div',{class:'acct-tok-scope-grp'}); wrap.appendChild(g); return g;
    }
    var byGroup = {};
    (CAT.targets||[]).forEach(function(t){ var g=t.group||'Other'; (byGroup[g]=byGroup[g]||[]).push(t); });
    function agentsGroup(note){
      var agents = byGroup['Agents'] || [];
      var ag = group('Your agents', agents.length ? note : 'You have no agents to offer yet.');
      agents.forEach(function(t){ addTarget(ag, t); });
    }

    var toolsTouched = false;
    if(kind === 'agents'){
      agentsGroup('Only the ticked ones.');
      if((byGroup['Channels']||[]).length){
        var cg = group('Channels', 'Join a conversation one of your agents serves.');
        byGroup['Channels'].forEach(function(t){ addTarget(cg, t); });
      }
    } else if(kind === 'mcp'){
      agentsGroup('Only the ticked ones.');
      var mine = byGroup['Apps'] || [];
      if(mine.length){
        var yg = group('Apps', 'Your apps: what each ticked one offers beyond its page, and no other app; none of them ticked, every one you may use here, yours and those shared with you whose owners offer them. An app that takes requests is reached only when it is ticked. Apps ticked and no agent: the key reaches those apps and nothing else.');
        mine.forEach(function(t){ addTarget(yg, t); });
      }
      // A key with no explicit tool list is NOT narrowed (every exposed tool),
      // which is why an untouched editor sends no tools rather than an empty
      // list: an empty list means "none", and the two must not be the same
      // value on the wire.
      if(CAT.tools && CAT.tools.length){
        var selTools = selected.tools; // null/undefined = not narrowed
        var narrowed = !!selTools;
        var sel = {}; (selTools||[]).forEach(function(n){ sel[n]=true; });
        var mg = group('Tools it may call', null);
        var note = el('div',{class:'acct-tok-scope-note',text: narrowed ? 'Only the ticked tools.' : 'Not narrowed: every exposed tool. Untick any to restrict it.'});
        mg.parentNode.insertBefore(note, mg);
        CAT.tools.forEach(function(t){
          var c = chk(t.label||t.name, t.name, narrowed ? !!sel[t.name] : true);
          c.box.addEventListener('change', function(){ toolsTouched = true; note.textContent='Only the ticked tools.'; });
          boxes.tools.push(c); mg.appendChild(c.row);
        });
      }
    } else if(kind === 'desktop'){
      wrap.appendChild(el('div',{class:'acct-tok-scope-note',text:'Nothing to choose. The desktop app now makes its own key when you sign in to it, so this one is only needed by an app that still uses it.'}));
    } else if(kind === 'outside'){
      agentsGroup('Only agents set to serve external contacts answer, and only the ticked ones.');
      wrap.appendChild(el('div',{class:'acct-tok-scope-note',text:'Every call names the person it is for, in the X-End-User header or the request\'s user field, and each person gets their own memory and conversations, apart from yours and from each other\'s. Never put this key in a browser or an app people can open: whoever holds it can speak as anyone.'}));
    }

    function collect(){
      var f=[], t=[], m=[];
      boxes.features.forEach(function(c){ if(c.box.checked) f.push(c.box.getAttribute('data-v')); });
      boxes.targets.forEach(function(c){ if(c.box.checked) t.push(c.box.getAttribute('data-v')); });
      boxes.tools.forEach(function(c){ if(c.box.checked) m.push(c.box.getAttribute('data-v')); });
      var scope = { features: f, targets: t };
      // Only send a tools list once the user has touched it, or when the key
      // already had one, so a key never narrowed stays un-narrowed instead of
      // being pinned to today's tool set.
      if(kind === 'mcp' && (toolsTouched || selected.tools)){ scope.tools = m; }
      return { kind: kind, scope: scope };
    }
    return { node: wrap, collect: collect };
  }
`

// tokensCSS is the key panel's look, carried by the Account page and the
// consent page alike, so the picker reads the same on both.
const tokensCSS = `<style>
.acct-tokens { display:flex; flex-direction:column; gap:0.55rem; }
.acct-tok { border:1px solid var(--border); border-radius:8px; padding:0.55rem 0.75rem; display:flex; align-items:center; gap:0.6rem; }
.acct-tok-meta { flex:1; min-width:0; }
.acct-tok-name { font-weight:600; color:var(--text); }
.acct-tok-sub { font-size:var(--fs-xs, 0.75rem); color:var(--text-mute); margin-top:0.1rem; }
.acct-tok-code { font-family:ui-monospace,SFMono-Regular,Menlo,monospace; }
.acct-tok-btn { cursor:pointer; background:var(--bg-2); color:var(--text-mute); border:1px solid var(--border); border-radius:var(--btn-radius, 6px); padding:0.3rem 0.7rem; font:inherit; font-size:var(--fs-sm, 0.8rem); }
@media (pointer: coarse) { .acct-tok-btn { min-height:var(--btn-h-sm, 2.25rem); } }
.acct-tok-btn:hover { color:var(--danger); border-color:var(--danger); }
.acct-tok-input { flex:1; background:var(--bg-0); color:var(--text); border:1px solid var(--border); border-radius:var(--btn-radius, 6px); padding:0.4rem 0.55rem; font:inherit; font-size:var(--fs-sm, 0.85rem); }
.acct-tok-reveal { border:1px solid var(--accent); border-radius:8px; padding:0.7rem 0.8rem; background:var(--bg-2); }
.acct-tok-reveal code { font-family:ui-monospace,SFMono-Regular,Menlo,monospace; font-size:var(--fs-sm, 0.82rem); color:var(--text); word-break:break-all; display:block; margin-top:0.3rem; }
.acct-tok-empty { color:var(--text-mute); font-style:italic; padding:0.4rem 0; }
.acct-tok-badge { font-size:var(--fs-2xs, 0.72rem); font-weight:600; padding:0.08rem 0.45rem; border-radius:999px; margin-left:0.4rem; }
.acct-tok-badge.warn { background:rgba(220,160,40,0.18); color:#c88a1e; }
.acct-tok-scope { border:1px solid var(--border); border-radius:8px; padding:0.6rem 0.75rem; margin-top:0.35rem; background:var(--bg-2); display:flex; flex-direction:column; gap:0.5rem; }
.acct-tok-scope h4 { margin:0; font-size:var(--fs-2xs, 0.72rem); text-transform:uppercase; letter-spacing:0.03em; color:var(--text-mute); }
.acct-tok-scope-grp { display:flex; flex-direction:column; gap:0.2rem; }
.acct-tok-chk { display:flex; align-items:center; gap:0.45rem; font-size:var(--fs-sm, 0.83rem); color:var(--text); }
.acct-tok-chk input { margin:0; }
.acct-tok-scope-note { font-size:var(--fs-xs, 0.75rem); color:var(--text-mute); font-style:italic; }
.acct-tok-scope-sub { font-size:var(--fs-xs, 0.75rem); color:var(--text); font-weight:600; margin-top:0.2rem; }
.acct-tok-scope-block { display:flex; flex-direction:column; gap:0.5rem; }
.acct-tok-scope-actions { display:flex;flex-wrap:wrap; gap:0.5rem; align-items:center; }
/* A key's kind, in its colour: the pill on its row, the edge of the row and
   of its editor, the card that chose it. */
.acct-tok { border-left:3px solid var(--tone, var(--border)); }
.acct-tok-kind { display:inline-block; white-space:nowrap; font-size:var(--fs-2xs, 0.72rem); font-weight:600; padding:0.08rem 0.5rem; border-radius:999px; margin-left:0.45rem;
  color:var(--tone); border:1px solid color-mix(in srgb, var(--tone) 45%, transparent); background:color-mix(in srgb, var(--tone) 12%, transparent); }
.acct-tok-scope { border-left:3px solid var(--tone, var(--border)); background:linear-gradient(155deg, color-mix(in srgb, var(--tone, var(--border)) 8%, var(--bg-2)) 0%, var(--bg-2) 55%); }
.acct-tok-edit { display:flex; flex-direction:column; gap:0.55rem; margin-top:0.35rem; padding:0.6rem 0.75rem; border:1px dashed var(--border); border-radius:8px; }
.acct-tok-newbtn { align-self:flex-start; margin-top:0.3rem; }
.acct-tok-newform { display:flex; flex-direction:column; gap:0.6rem; }
.acct-tok-kinds { display:grid; grid-template-columns:repeat(auto-fill, minmax(min(190px, 100%), 1fr)); gap:0.5rem; }
.acct-tok-kindcard { --tone: var(--accent); display:flex; flex-direction:column; gap:0.25rem; text-align:left; cursor:pointer; font:inherit;
  padding:0.6rem 0.7rem; border-radius:8px; color:var(--text); background:var(--bg-2);
  border:1px solid var(--border); border-left:3px solid var(--tone); }
.acct-tok-kindcard:hover { border-color:color-mix(in srgb, var(--tone) 55%, var(--border)); border-left-color:var(--tone); }
.acct-tok-kindcard[aria-checked="true"] { border-color:var(--tone); background:color-mix(in srgb, var(--tone) 12%, var(--bg-2)); box-shadow:0 0 0 1px var(--tone) inset; }
.acct-tok-kindcard:focus-visible { outline:2px solid var(--accent); outline-offset:2px; }
.acct-tok-kindcard-name { font-weight:600; font-size:var(--fs-sm, 0.85rem); color:var(--text-hi, var(--text)); }
.acct-tok-kindcard-desc { font-size:var(--fs-xs, 0.75rem); color:var(--text-mute); line-height:1.4; }
</style>
`
