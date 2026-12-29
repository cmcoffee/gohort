// Package apppage is what an app's page can call: window.app, the helper
// apps/customapps puts at the top of every frame a page renders in. The
// reference is here, apart from the helper, so a package the app host's
// tests import (orchestrate, for Builder's help) can name it too.
package apppage

// API is what window.app offers a page, one call a line.
const API = `app.data(name, params)        GET a data source, its JSON
app.action(name, body, opts)  POST an action, {message, saved, records, result}.
                              A slow one keeps running on the server; the
                              promise resolves when it ends, and
                              opts.onProgress(line) hears its latest output
                              meanwhile (show it: it is how a person knows
                              a five-minute download is alive)
app.cancelAction(name)        stop this person's running action of that name
app.work()                    this person's work in the app, newest first:
                              each {job, kind: "action"|"ask", name,
                              running, progress, done, outcome, started}.
                              Work keeps going when the page is closed; call
                              this as the page loads and follow what runs,
                              or show how it ended (kept 30 minutes)
app.follow(job, opts)         a job from work(), resolving as action or ask
                              would when it ends; opts.onProgress as for
                              action. The same action called again with the
                              same body while it runs joins that run
app.database.user.get(table, key)
                              this person's row under key in a table of
                              theirs, its value (null when none). A table
                              is a name of the app's: lower case, a letter
                              first, letters, digits and underscores
app.database.user.set(table, key, value)
                              keep value (an object, or any JSON) under key;
                              key null or "" makes a new one. Resolves to the
                              row as stored: an object keeps its fields with
                              id set to the key
app.database.user.unset(table, key)  remove the row under key
app.database.user.keys(table) the table's keys
app.database.user.list(table, query) its rows: {where, order, limit, after}
                              as records.list takes; .next pages on
app.database.user.count(table, where) how many rows meet where
app.database.global.get / set / unset / keys / list / count
                              the same over a global table: rows every user
                              of the app reads, declared in app.json
                              (global: [{"table": "board", "write": "page"}]).
                              The page writes only a table declared
                              "write": "page", and a row only when the person
                              wrote it, or is a manager or the owner; any
                              other is written by the app's actions. Each
                              row carries by (its writer's id) and updated
app.database.settings.all()   the app's settings: the owner's, and the
                              person's own (scope user). A secret is only
                              {set: true|false}: its value reaches scripts,
                              never the page
app.database.settings.get(name)  one of them
app.database.settings.set(name, value)  one of the person's own (scope
                              user); the owner's are set on the Settings page
app.records.list(query)       this person's rows in the app's own database
                              (its records), oldest first, or the
                              part query asks for: {where: {field: value or
                              {op: value}}, order: "field" or "-field",
                              limit, after}, op one of = != < <= > >= in
                              contains; the list's .next is the key to pass
                              as after for the page after (limit at most 500)
app.records.count(where)      how many records meet where
app.records.save(record)      create, or update by the record key
app.records.remove(id)        delete the record whose key (record_key) is id
app.shared(name, query)       a shared collection's records, or the part
                              query asks for, as records.list
app.me()                      who is using the app: {id, username, name,
                              email, role, groups, admin}. id is theirs in
                              this app (a script's caller), role owner,
                              manager or user, email "" when the username is
                              not one, groups their groups among those the
                              app is shared with ([{id, name}]), admin
                              whether they administer this gohort. The app
                              decides what it keeps about them, in their
                              records or a shared collection. On a test load
                              (try_page, a page check) it is a stand-in,
                              Test Person, test.person@example.com
app.notify(title, body)       tell the person using the app something, in
                              gohort's notifications (the bell), and by
                              email or phone if they chose that: title is
                              what happened, in a line. The same title again
                              folds into one notice with a count; at most 20
                              an hour; a test load sends nothing
app.ask(prompt, {json})       a question to the app's agent, its text. A
                              long answer keeps coming when the page is
                              closed: work() finds it
app.asset(name)               the URL of one of the app's assets; a
                              script or stylesheet the page adds itself
                              loads only from this URL, not "assets/..."
app.files.list(id)            the files a record keeps (a song's takes),
                              each {name, title, type, size, added, url}
app.files.url(id, name)       the URL that plays or opens one
app.files.add(id, file, title) keep a file the person picked (an
                              <input type=file>'s file) on the record:
                              a photo, a recording, a PDF; 64 MiB each.
                              Resolves to {name, title, type, size, url}
app.files.remove(id, name)    take one off the record and the disk
                              (an action script keeps one by naming it
                              in its reply: files:[{record, file, title}])
app.coauthor(textarea, opts)  a document the person writes with the app's
                              agent (coauthor below)
app.propose(doc, prompt, o)   the agent asked for a change to doc,
                              {reply, edit?: {find, replace, summary}};
                              o.selection {text, start}, o.history
app.onChange(fn)              fn() whenever records or shared data change
                              (anyone's), until the returned stop() is called
app.confirm(msg)              a question, true or false
app.alert(msg)                a notice, resolved when read
app.prompt(msg, default)      a line of text, or null`

// Work is how a page treats work that outlives it, said once for everyone
// who writes a page: Builder, the folder guide, Anvil.
const Work = "WORK THAT OUTLIVES THE PAGE: an action or an ask keeps running on the server when the person closes or leaves the page, and they are told how it went if nobody was watching. " +
	"So call app.work() as the page loads, and app.follow(job) for what is still running, or show how it ended. " +
	"Do work of several steps (fetch, then summarize, then save) in ONE action script, which can ask the agent (gohort.ask) and report progress as it goes, not as calls chained in the page: those stop the moment the page closes, and the steps after it never run."

// Contract is what a gohort app gets from gohort: who is using it, its
// database, the model and agents, tools and MCP, APIs, stores, schedules and
// roles, and how it offers itself. An app is part of gohort as an agent is,
// and an assistant porting or building one was told none of this in one
// place: it ported a SQLite app as if it had no database, and asked people
// to type their own name. Said once here, for Builder, the folder guide and
// Anvil; a test holds every call it names to the helpers that exist.
const Contract = `WHAT A GOHORT APP GETS. An app is part of gohort, as an agent is, and has what gohort gives one.

WHO IS USING IT: the page's app.me() and a script's me() give {id, username, name, email, role, groups, admin}, and every script also gets them as caller, caller_username, caller_name, caller_email, caller_role, caller_groups (JSON) and caller_admin, set by gohort so nothing a page sends can change them. id is the person's own in this app and never changes, so key their data on it; name is their display name (their username when they set none); email is "" when their username is not an email address; role is owner, manager or user: managers are the people the owner names to run the app with them (on the app's Settings page), and what the app keeps for managers (managers_only) only they reach. groups is their groups among those the app is shared with ([{id, name}]), so each team can have its own part; admin is whether they administer this gohort, for something only an administrator should see, never for who runs the app. A scheduled run is its owner's. On a test load (try_page, a page check) the name and email are a stand-in, Test Person and test.person@example.com, with the owner's id and role, and app.ask answers with a stand-in: seeing them means the page reads who is using it correctly. The app decides what it keeps about the person, and where.

ITS DATABASE: every app has its own database, with nothing to set up, in the three tiers gohort keeps its own data in. In the page, app.database; in a script, from gohort import database:
  - user: the person's own rows. app.database.user.get(table, key), set(table, key, value), unset(table, key), keys(table), list(table, query), count(table, where). In a script, database.user, the same calls.
  - global: rows every user of the app reads, such as a message board. Declare each table in app.json, global: [{"table": "board", "write": "page"}]. The app's actions write it; with "write": "page" the page writes it too, each row only by whoever wrote it, a manager or the owner. Each row carries by (its writer's id) and updated. app.database.global, the same calls; database.global_ in a script (global is a Python keyword).
  - settings: the app's declared settings (settings in app.json: the owner's, scope "owner", and each person's own, scope "user"; type "secret" for a token or key, kept encrypted). app.database.settings.get(name) / all() in the page, which sees a secret only as set or not; set(name, value) for the person's own. database.settings.get(name) in a script, a secret's value included.
A table is a name of the app's (lower case, a letter first, then letters, digits and underscores); a row is any JSON under a key, an object keeping its fields with id set to the key (an id already naming the key is kept as it is). A query is {where, order, limit, after}: where holds each field to a value or one comparison (= != < <= > >= in contains), order is one field (- first for descending), limit is at most 500, and after pages on. Anything kept between visits (a person's preferences, where they left off) is a row in their user tables. A data source reads; an action writes, as it goes or by its reply. Files a person adds are kept on a record (app.files); data the app ships with goes in assets/. app.records and app.shared are the older names for the user rows and the global tables, kept for older apps.

PORTING FROM SQLITE, OR ANY DATABASE: each table becomes a table of the same name: a per-person table a user table, a table every user shares a global table (declared in app.json). Its primary key is the row's key; a row, a row; a foreign key, a field holding the other row's key; WHERE, ORDER BY and LIMIT, a query. A join or an aggregate is a data source that reads the tables it needs: for heavy SQL, load them into an in-memory sqlite3 inside the script and query that, within the run. Bring existing rows over with an import action: the page picks the .db file (<input type=file>) and sends it, the action opens it with sqlite3 and writes each row with database.user.set or database.global_.set. An id that names its row's key is kept as written, so an integer id stays an integer (id 7 under key "7").

PORTING ITS USERS: the app's own users, members or accounts table and its sign-in, sign-up and log-out are not ported. Whoever opens the app is signed in to gohort already, and app.me() in the page and me() in a script say who. What was a person's goes in their user tables, or in a global table keyed or marked by their me() id (a global row's by is who wrote it). An import of the old rows keeps who each belonged to as a field naming the old user, never the person running the import, and a person who joins later gets their own rows by their me() id. Never ask people who they are, in a field, a setting or an input: a page can send anything, so an input naming the person lets anyone act as anyone. A script takes who is acting from me() (caller) alone. To link an old user to a gohort person, match their me() username or email with the old table's username or email when they first open the app, and keep the old id on a row keyed by their me() id; one that matches nobody is left for the owner to link, on a part of the page only the owner sees (role owner).

THE MODEL AND AGENTS: app.ask in the page; ask(), run_agent() and run_pipeline() in a script (declare ask, run_agent or run_pipeline in its capabilities). An app with a chat agent lets it press the app's buttons for the person.

TOOLS, MCP AND APIS: call_tool(name, ...) runs one of the owner's tools or an MCP tool (declare tool:<name>), for tools that never stop to ask first. A tool of the deployment's MCP servers runs as the person using the app, so a server with a sign-in per person answers with what that person may see. A tool of one of the owner's own MCP servers (one they added for themselves) runs as the owner: always when the owner uses the app, and for anyone else only when the owner lends it under What it reaches on the app's Settings page. fetch_url reaches the web; fetch_via(credential, url) reaches an API behind one of the owner's credentials, which the owner lends to the app's users as a shared agent does.

FILES, STORES AND KNOWLEDGE: store_path, store_command, store_action, store_pull and store_space (how full a store is) work on file stores an administrator grants the app; knowledge_add keeps one of the app's own collections current.

RUNNING ON ITS OWN: an action with a schedule runs unattended; notify(title, body) in an action, or app.notify(title, body) in the page, tells the person in gohort's notifications (the bell); an action or ask keeps going when the page closes (app.work finds it).

SETTINGS AND ROLES: settings, the owner's or each user's, on the app's Settings page; managers_only on a data source or action; caller_role in a script.

OFFERING ITSELF: an action or data source marked expose becomes a tool the owner's agents can use, and the app an MCP server of its own at /mcp/app/<slug>/.`

// Database is the app's database and who is using it, in a few lines, for an
// assistant that always has them in front of it (Anvil's project context):
// the whole account is in Contract, read only when an assistant asks for it,
// and one that never did ported a SQLite app as if it had no database.
const Database = `THE APP'S DATABASE: every app has its own database, with nothing to set up, in gohort's three tiers. app.database.user is each person's own rows and app.database.global the rows every user reads (a message board; declared in app.json, global: [{"table": "board", "write": "page"}]): get, set, unset and keys by table and key, list and count with a query. app.database.settings is the app's settings, the owner's and each person's own, with secrets kept encrypted and never sent to the page. A script has the same as from gohort import database (database.user, database.global_, database.settings); a data source reads, an action writes. A SQLite table becomes a table of the same name, and an import action can read an existing .db with sqlite3 and write its rows; its users table and sign-in are not ported, since whoever opens the app is signed in already (app.me()), and a script takes who is acting from me() (caller), never from an input the page sends, which anyone can set; app_guide has the whole recipe. Anything kept between visits is a row in the person's user tables. WHO IS USING IT: app.me() in the page and me() in a script give their id, username, name, email and role.`
