# An app's database: user, global, settings

Status: built (0.9.853, 2026-12-03). The open questions were settled as in Decisions, at the end.

## Why

A gohort app is meant to be an extension of gohort, with what a native app
gets. gohort keeps its own data in three tiers:

| Tier | gohort itself | Calls |
|---|---|---|
| Per person | `UserDB(db, user)`, a store scoped to one person | `Get/Set/Unset/Keys(table, key)` |
| Global | `RootDB`, the deployment's store | the same |
| Settings | tunables and `WebTable` keys, admin-set or per person; secrets with `CryptSet` | `TuneBool`, `TuneInt`, `Get` |

An app has the same three, but scattered under names that do not say so:

- **Per person:** `app.records`, rows under one key field, with a `kind`
  field standing in for tables. Anvil read the name and concluded the app
  had no database, and ported a SQLite app as if it had none.
- **Global:** shared collections (`app.shared(name)` to read, an action's
  `{"shared": ...}` to write). A message board needs a "post" action,
  since a page cannot write one directly.
- **Settings:** declared in `app.json`, edited on the app's Settings page and
  handed to scripts, but the page cannot read them, and there is no secret
  setting: a webhook token or licence key has nowhere to go but a
  credential.

The storage is all there, encrypted at rest (an app's own database file or
its bucket of the shared store, both opened as secure databases). What is
missing is one name, the same shape gohort uses, page writes to a global
table where the app allows them, settings in the page, and secret settings.

## The shape

One namespace, `app.database`, with the three tiers and the same small
key-value surface in each, plus list and count with the existing query
language (`docs/design/app-record-queries.md`):

```js
app.database.user.get(table, key)          // this person's
app.database.user.set(table, key, value)   // value: any JSON object
app.database.user.unset(table, key)
app.database.user.keys(table)
app.database.user.list(table, query)       // {where, order, limit, after}
app.database.user.count(table, where)

app.database.global.get / set / unset / keys / list / count   // everyone's, same arguments

app.database.settings.get(name)            // the app's settings
app.database.settings.all()
app.database.settings.set(name, value)     // a person's own (scope "user") only
```

A script gets the same, for the run's person, from the gohort module:

```python
from gohort import database
prefs = database.user.get("prefs", "display")
database.global_.set("board", post_id, post)   # global_: global is a Python keyword
token = database.settings.get("webhook_token") # a secret's value, in a script only
```

A **table** is a name the app chooses (`prefs`, `calls`, `board`), letters,
digits and underscores. It replaces the `kind` field: what a ported SQLite
table becomes.

## Who may do what

| | Page | Script |
|---|---|---|
| user: read and write | the person's own rows | the run's person's rows |
| global: read | everyone using the app | yes |
| global: write | only a table declared `"write": "page"`, and then only rows the person wrote unless they are a manager or the owner | yes, as now (the owner's code validates) |
| settings: read | owner-scope and the person's own; never a secret's value | all, secrets included |
| settings: write | the person's own (scope `user`) | no |

Global tables are declared in `app.json`, as shared collections are today:

```json
"global": [
  {"table": "board", "write": "page"},
  {"table": "scores"}
]
```

A table without `"write"` is written by actions only, as a shared collection
is now. Every global row is stamped with `by` (the writer's id in this app)
and `updated`, as shared rows are; a row written from the page can be
changed or removed by the person who wrote it, a manager, or the owner.
Limits as today: 5000 rows a table, 32 KiB a row.

Settings stay declared in `app.json` (`settings`), with one new type:

```json
{"name": "webhook_token", "type": "secret", "label": "Webhook token", "scope": "owner"}
```

A secret is stored encrypted on top of the database's own encryption, like
gohort's `CryptSet`. The Settings page shows it as set or not set, with
Replace and Clear; it is never sent to a page, and `settings.get` in a page
answers `{"set": true}`. Scripts get the value.

Who sets the owner's settings is unchanged: the owner on the Settings page.

## How it maps onto what is stored, with no migration

- **user tables:** each table is a kvlite table of its own in the person's
  store (or the app's own file): `custom_records:<slug>#<table>`. Today's
  `app.records` is the table with no name, `custom_records:<slug>`, so every
  record an installed app holds stays where it is and reads as before.
- **global tables:** a global table is a shared collection under the same
  name, `custom_shared:<slug>:<table>`. A declared `shared_collections` name
  is a global table already.
- **settings:** unchanged storage; a secret's value is stored encrypted under
  its name.

Nothing is moved. A new app uses `app.database`; an installed one keeps
working.

## Compatibility

- `app.records`, `app.shared`, `records()`, the `shared` variable and an
  action's `{"records": ...}` / `{"shared": ...}` replies keep working and
  are no longer taught, as `app.state` was retired. `app.records` is
  `app.database.user` on the table with no name.
- The contract (`apppage.Contract`), the page API reference, Anvil's always-on
  context (`apppage.Database`), Builder's help and the folder guide teach
  `app.database` only.
- A test load (try_page, a page check) works on scratch copies of the user
  and global tables, as records and shared collections do now; a secret
  setting reads as a stand-in value there.

## Steps

1. Page API and storage: `app.database.user` and `.global` (get, set, unset,
   keys, list, count) over named tables, `app.records` as the unnamed one.
2. Global writes from the page: the `global` declaration, `write: "page"`,
   the by-stamp, and who may change a row.
3. Settings in the page: `settings.get/all/set`, and the `secret` type, stored
   encrypted, shown as set or not set.
4. Scripts: `from gohort import database`, the same three, reading and
   writing during the run.
5. Teach it: contract, page API, Anvil's context, Builder's help, folder
   guide, and a SQLite recipe in tables rather than kinds.
6. Checks and test loads: scratch tables, stand-in secrets.

## Decisions (2026-12-03)

The owner took the proposed defaults:

1. **Scripts write during a run.** An action writes as it goes
   (`database.user.set`) as well as through its reply; a data source only
   reads (`gohort.database` refuses its writes).
2. **Only the owner** changes owner-scope settings, on the Settings page. A
   page sets only a person's own (scope `user`).
3. **Old kinds are not tables.** A record with `kind: "prefs"` stays in the
   unnamed table; an app moves it when it wants it in `prefs`.
4. **Global tables are actions-only** unless declared `"write": "page"`. That
   holds for every caller from the page, the owner included: the owner's and
   a manager's extra reach is over other people's rows in a page-written
   table.

## Tried on a throwaway instance

A two-person app (owner and one shared user), seeded by bundle import and
driven over HTTP and in headless Chromium through the frame shim: user rows
kept apart per person, a page post to a page-written table stamped with its
writer, a page write to an actions-only table refused, another person's post
not changeable, settings with the secret only as set, a person's own setting
set and the owner's refused, a data source reading and refused a write, an
action writing a global row and the person's own row mid-run. It found two
bugs, fixed before the commit: an action that ran long had no database, and
a scalar row answered with the store's marker.

## Ported by Anvil (0.9.854)

Anvil ported a small Flask and SQLite app (members, books, ratings, a
username sign-in) into an app on a throwaway instance. The port worked in
three turns and its import matched the SQLite data, and it found what this
release changes:

- **The page's jobs lacked the app being run.** A preview or test load of an
  app not yet installed (or a working copy adding a table) refused every
  `database.global_` call: the data source and action jobs fell back to the
  installed app, which declared no such table. They now carry the spec being
  run.
- **A row keeps an id that names its key.** Every id was rewritten as the
  key's string, so a ported `max(ids) + 1` failed on a str. An object's `id`
  is kept when it already names the key (`7` under `"7"`), else set to the
  key, as before. No stored row changes: rows written before kept the string.
- **Its users are not ported.** The port kept the old sign-in and stamped
  every imported member with the importer. The porting recipe now says a
  users table and its sign-in become `app.me()` / `me()`, and an import keeps
  each row's old owner as a field.
- **Anvil is told to start the app** on a project of code (not empty, not an
  app) and gets the database note there; `app_checks`, `try_page` and
  `app_guide` come with `start_app`, since a turn's tools are fixed and the
  first turn otherwise built against a stand-in module.
- **Approvals.** App tool cards offer Allow for this session; a command
  reading a quoted heredoc is granted by its command. The confirm summary now
  carries each value whole: the check read only a value's first line and
  first 200 characters, so a command on a later line ran on a grant (or as a
  look around) for the first.

## Checks reach the database, and the port again (0.9.858)

Two more ports of the same app on a throwaway instance. The second called
start_app and ran app_checks, but every install was refused on checks.json:
a check could not seed a table or see what an action wrote, so the
assistant invented keys (`globals`, a `page` key, code in `script`) and was
told only what was missing. It also took the person from a setting the page
sent, so anyone could rate as anyone. Changed:

- A check seeds tables, `"database": {"user": {...}, "global": {...}}`, and
  an expectation tests a table as the run left it, `{"table":
  "global.members", "count": 3}`. In both, the check's caller name
  (`inputs.caller`, "sam") stands for their id as the script sees it.
- A key no check, expectation or step takes is refused by name; a script
  that is not one of the app's is refused listing theirs.
- The porting recipe: never ask people who they are; a script takes the
  person from me() alone; an old user is linked by username or email match,
  or by the owner.
- An asset an install would drop (a `.db`) is refused by name at app_checks
  and the end of the turn, rather than dropped at install with no word.

The third port then installed with 7 passing checks, an import that matched
the SQLite data, a second person linked to their old member by username, an
owner-only link to a chosen member, and the person taken from me()
throughout.
