package account

// The consent page an MCP client's OAuth sign-in lands on (core/oauthsrv):
// who is asking, where the access goes, and what it may reach, chosen with the
// key editor's own picker, starting where a new MCP key does. Approve mints
// an ordinary MCP key, listed and revoked with the others on this page, and
// sends the browser back to the client with a code for it.

import (
	"encoding/json"
	"html"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/cmcoffee/gohort/apps/customapps"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/oauthsrv"
	"github.com/cmcoffee/gohort/core/ui"
)

// clientSigninInfo is what the consent page shows, handed to its script.
type clientSigninInfo struct {
	Req    string `json:"req"`
	Client string `json:"client"`
	Host   string `json:"host"`
	// DescribedAt is the host that published a metadata-document client's
	// description; "" for a client that registered.
	DescribedAt string `json:"described_at,omitempty"`
	ThisDevice  bool   `json:"this_device"`
	MCPOpen     bool   `json:"mcp_open"`
	// App is the one app a sign-in at an app's address reaches; AppMissing
	// when that app is not offered to this person.
	App        *ExternalTarget `json:"app,omitempty"`
	AppMissing bool            `json:"app_missing,omitempty"`
}

// serveClientSignin is the consent page: GET /account/client-signin?req=.
func (T *Account) serveClientSignin(w http.ResponseWriter, r *http.Request) {
	user, _, ok := RequireUser(w, r, T.DB)
	if !ok {
		return
	}
	q, ok := oauthsrv.Pending(r.URL.Query().Get("req"), user)
	if !ok {
		clientSigninPage(w, r, ui.Card{HTML: `<p>This sign-in has ended or expired, or was started by someone else. Start it again from your MCP client.</p>`})
		return
	}
	info := clientSigninInfo{Req: q.ID, Client: q.ClientName, Host: q.RedirectHost(), DescribedAt: q.DescribedAt, ThisDevice: q.ToThisComputer(),
		MCPOpen: slices.Contains(keyKinds(user), KeyKindMCP)}
	if q.AppSlug != "" {
		if t, ok := appTargetFor(user, q.AppSlug); ok {
			info.App = &t
		} else {
			info.AppMissing = true
		}
	}
	b, _ := json.Marshal(info)
	clientSigninPage(w, r, ui.Card{HTML: `<div id="cs-root" data-info="` + html.EscapeString(string(b)) + `"></div>` + tokensCSS + clientSigninCSS +
		"<script>\n(function(){\n" + clientSigninHelpersJS + scopeEditorJS + clientSigninJS + "})();\n</script>"})
}

func clientSigninPage(w http.ResponseWriter, r *http.Request, body ui.Card) {
	w.Header().Set("Cache-Control", "no-store")
	ui.Page{
		Title:     "Sign In an MCP Client",
		ShowTitle: true,
		BackURL:   "/",
		MaxWidth:  "640px",
		Sections:  []ui.Section{{Body: body}},
	}.ServeHTTP(w, r)
}

// appTargetFor is the app at slug as this person's key would name it: their
// own app by that slug first, else one shared with them that its owner offers
// over MCP, as the app's MCP address resolves it (apps/mcpserver).
func appTargetFor(user, slug string) (ExternalTarget, bool) {
	var shared *ExternalTarget
	for _, t := range appTargets(user) {
		rest := strings.TrimPrefix(t.Value, customapps.AppToolsTarget)
		if rest == slug {
			return t, true
		}
		if i := strings.Index(rest, "/"); i >= 0 && rest[i+1:] == slug && shared == nil {
			t := t
			shared = &t
		}
	}
	if shared != nil {
		return *shared, true
	}
	return ExternalTarget{}, false
}

// clientSigninBody is the person's answer.
type clientSigninBody struct {
	Req         string      `json:"req"`
	Approve     bool        `json:"approve"`
	Scope       *TokenScope `json:"scope"`
	ExpiresDays *int        `json:"expires_days,omitempty"`
}

// handleClientSignin takes the answer: POST /account/api/client-signin.
// Approve mints the key and answers where to send the browser with its code;
// deny answers where to send it with the refusal.
func (T *Account) handleClientSignin(c *jsonapi.Call, b *clientSigninBody) (any, error) {
	if b == nil || strings.TrimSpace(b.Req) == "" {
		return nil, jsonapi.BadRequest("which sign-in?")
	}
	q, ok := oauthsrv.Pending(b.Req, c.User)
	if !ok {
		return nil, jsonapi.Status(http.StatusGone, "this sign-in has ended or expired: start it again from your MCP client")
	}
	if !b.Approve {
		to, err := oauthsrv.Deny(q.ID, c.User)
		if err != nil {
			return nil, jsonapi.Status(http.StatusGone, err.Error())
		}
		return map[string]any{"redirect": to}, nil
	}
	var scope *TokenScope
	if q.AppSlug != "" {
		t, ok := appTargetFor(c.User, q.AppSlug)
		if !ok {
			return nil, jsonapi.BadRequest("that app is not offered to you over MCP")
		}
		if !kindOpen(c.User, KeyKindMCP) {
			return nil, jsonapi.BadRequest("MCP keys are not open to you: an administrator grants them under Feature Access")
		}
		scope = T.grantableScope(c.User, &TokenScope{Features: KeyKindDoors(KeyKindMCP), Targets: []string{t.Value}})
	} else {
		var err error
		if scope, err = T.kindScope(c.User, KeyKindMCP, b.Scope); err != nil {
			return nil, err
		}
	}
	scope.AgentsBindMCP = true // as every new MCP key: born bound
	ttl := AccountKeyLifetime()
	if b.ExpiresDays != nil {
		if d := *b.ExpiresDays; d < 0 || d > 3650 {
			return nil, jsonapi.BadRequest("expires_days is a number of days from 0 (no expiry) to 3650")
		}
		ttl = time.Duration(*b.ExpiresDays) * 24 * time.Hour
	}
	name := q.ClientName + " (signed in " + time.Now().Format("2006-01-02") + ")"
	key := MintAccountTokenExpiring(c.User, name, scope, ttl)
	// The span chosen is how long the client may go unused: each time it
	// renews its tokens, the key's end moves that far out again
	// (AccountToken.Renew), as a pasted key's does not.
	if ends, err := time.Parse(time.RFC3339, key.Expires); err == nil {
		if days := int(time.Until(ends).Round(24*time.Hour) / (24 * time.Hour)); days > 0 {
			if err := key.KeepAlive(days); err != nil {
				Log("[account] the sign-in key %s does not renew: %v", key.ID, err)
			}
		}
	}
	to, err := oauthsrv.Approve(q.ID, c.User, key)
	if err != nil {
		RevokeAccountToken(c.User, key.ID)
		return nil, jsonapi.Status(http.StatusGone, err.Error())
	}
	return map[string]any{"redirect": to}, nil
}

const clientSigninCSS = `<style>
.cs-who { font-size:var(--fs-md, 0.95rem); line-height:1.5; }
.cs-who b { color:var(--text-hi, var(--text)); }
.cs-note { font-size:var(--fs-sm, 0.85rem); color:var(--text-mute); line-height:1.5; margin-top:0.35rem; }
.cs-dest { font-family:ui-monospace,SFMono-Regular,Menlo,monospace; color:var(--text); }
.cs-summary { margin-top:0.8rem; padding:0.55rem 0.75rem; border:1px solid var(--accent); border-radius:8px; background:var(--bg-2); font-size:var(--fs-sm, 0.88rem); line-height:1.5; }
.cs-actions { display:flex; flex-wrap:wrap; gap:0.5rem; align-items:center; margin-top:0.8rem; }
.cs-msg { font-size:var(--fs-sm, 0.85rem); color:var(--danger); }
.cs-root { display:flex; flex-direction:column; gap:0.6rem; }
</style>`

// clientSigninHelpersJS is what the shared picker expects around it.
const clientSigninHelpersJS = `
  var root = document.getElementById('cs-root');
  if (!root) return;
  root.className = 'cs-root';
  var info = JSON.parse(root.getAttribute('data-info') || '{}');
  var CAT = null;
  var KINDS = { mcp: {label:'MCP', tone:'var(--accent-2, var(--accent))'} };
  function el(tag, attrs, kids){ var n=document.createElement(tag); if(attrs) for(var k in attrs){ if(k==='text') n.textContent=attrs[k]; else n.setAttribute(k,attrs[k]); } (kids||[]).forEach(function(c){ n.appendChild(typeof c==='string'?document.createTextNode(c):c); }); return n; }
  function chk(label, value, on){ var box=el('input',{type:'checkbox'}); if(on) box.checked=true; box.setAttribute('data-v',value); return { row: el('label',{class:'acct-tok-chk'},[box, document.createTextNode(label)]), box: box }; }
`

// clientSigninJS lays out the page and sends the answer.
const clientSigninJS = `
  var who = el('div',{class:'cs-who'},[el('b',{text: info.client}), ' wants to use gohort as you, over MCP.']);
  root.appendChild(who);
  var dest = el('div',{class:'cs-note'},['That name is how the client describes itself; gohort cannot check it. What you can rely on is where the access goes: ',
    el('span',{class:'cs-dest',text: info.host}), info.this_device ? ', a program on this computer.' : '.']);
  root.appendChild(dest);
  if(info.described_at){
    root.appendChild(el('div',{class:'cs-note'},['It describes itself in a document published at ', el('span',{class:'cs-dest',text: info.described_at}), ', which gohort read.']));
  }

  var editor = null, lifeSel = null, summary = null;
  var msg = el('div',{class:'cs-msg'});
  var approve = el('button',{class:'ui-row-btn primary',text:'Approve'});
  var deny = el('button',{class:'ui-row-btn',text:'Deny'});

  function names(values){
    var by = {}; ((CAT && CAT.targets) || []).forEach(function(t){ by[t.value] = t.label || t.value; });
    return values.map(function(v){ return by[v] || v; });
  }
  function describe(){
    if(!summary) return;
    var days = lifeSel ? parseInt(lifeSel.value,10) : 0;
    var life = days ? ' It stops working after '+(days === 1 ? '1 day' : days+' days')+' without use.' : ' It does not expire.';
    var reach;
    if(info.app){
      reach = info.app.label + ', and nothing else';
    } else {
      var s = editor.collect().scope, t = s.targets || [];
      var agents = t.filter(function(v){ return v.indexOf('agent:') === 0; });
      var apps = t.filter(function(v){ return v.indexOf('apptools:') === 0; });
      var a = agents.length ? names(agents).join(', ') : 'no agents';
      var p = apps.length ? names(apps).join(', ') : 'every app you can use';
      var tools = !s.tools ? 'all tools' : (s.tools.length ? s.tools.length+(s.tools.length === 1 ? ' tool' : ' tools') : 'no tools');
      reach = a + '; ' + p + '; ' + tools;
    }
    summary.textContent = 'Approve lets '+info.client+' use: '+reach+'.'+life+' You can revoke it any time under API keys on your Account page.';
  }
  function lifeChoices(){
    var max = (CAT && CAT.max_days) || 0, out = [];
    [[30,'30 days'],[90,'90 days'],[180,'180 days'],[365,'1 year']].forEach(function(o){ if(!max || o[0] <= max) out.push(o); });
    if(max && (!out.length || out[out.length-1][0] < max)) out.push([max, max === 1 ? '1 day' : max+' days']);
    if(!max) out.push([0,'Never']);
    return out;
  }
  function send(yes){
    approve.disabled = deny.disabled = true; msg.textContent = '';
    var body = { req: info.req, approve: yes };
    if(yes){
      if(editor) body.scope = editor.collect().scope;
      if(lifeSel) body.expires_days = parseInt(lifeSel.value,10);
    }
    fetch('api/client-signin', {method:'POST', credentials:'same-origin', headers:{'Content-Type':'application/json'}, body: JSON.stringify(body)})
      .then(function(r){ return r.ok ? r.json() : r.text().then(function(t){ throw new Error(t || ('Error '+r.status)); }); })
      .then(function(d){ if(d && d.redirect) window.location.href = d.redirect; })
      .catch(function(e){ approve.disabled = deny.disabled = false; msg.textContent = (e && e.message) || String(e); });
  }
  approve.addEventListener('click', function(){ send(true); });
  deny.addEventListener('click', function(){ send(false); });

  function finish(canApprove){
    var actions = el('div',{class:'cs-actions'});
    if(canApprove) actions.appendChild(approve);
    actions.appendChild(deny); actions.appendChild(msg);
    root.appendChild(actions);
  }
  if(!info.mcp_open){
    root.appendChild(el('div',{class:'cs-note',text:'MCP keys are not open to your account. An administrator grants them under Feature Access.'}));
    finish(false); return;
  }
  if(info.app_missing){
    root.appendChild(el('div',{class:'cs-note',text:'The app this client asked for is not offered to you over MCP, so there is nothing to approve.'}));
    finish(false); return;
  }
  fetch('api/token-targets',{credentials:'same-origin'}).then(function(r){ return r.json(); })
    .then(function(d){ CAT = d || {}; }).catch(function(){ CAT = {features:[],targets:[],tools:[]}; })
    .then(function(){
      if(info.app){
        root.appendChild(el('div',{class:'cs-note'},['It will reach one app, ', el('b',{text: info.app.label}), ', as you would on its page, and nothing else.']));
      } else {
        root.appendChild(el('div',{class:'cs-note',text:'Choose what it may reach. This is the same as making an MCP key on your Account page, and the key will be listed there.'}));
        editor = scopeEditor(null, 'mcp');
        root.appendChild(editor.node);
        editor.node.addEventListener('change', describe);
      }
      var maxDays = (CAT && CAT.max_days) || 0;
      lifeSel = el('select',{class:'acct-tok-input'});
      lifeChoices().forEach(function(o){ var op = el('option',{value:String(o[0]),text:o[1]}); if(o[0] === (maxDays || 365)) op.selected = true; lifeSel.appendChild(op); });
      lifeSel.addEventListener('change', describe);
      root.appendChild(el('label',{class:'cs-note'},['Stops working after ', lifeSel, ' unused']));
      summary = el('div',{class:'cs-summary'});
      root.appendChild(summary);
      describe();
      finish(true);
    });
`
