# Scribe: documents with pages (a wiki on a subject)

Status: agreed 2026-12-14 (all five decisions at the end, as proposed). Phase 1 being built.

## Why it exists

Scribe documents are flat. A document is a list of sections, and the only thing joining two
documents is a source (Consult, or Distill to follow it). That serves a guide, a runbook, a training
course: one piece of reading, start to end.

It does not serve "everything we know about X". That is many pieces of reading that each stand
alone, are read in any order, point at each other, and change one at a time. Written as one
document today it becomes a forty-section scroll where updating one part means the Author reads all
of it, and there is no way to link from one part to another.

A wiki on a subject is the case this is for. A short guide stays one document.

## What it is

### 1. One field: what a document is part of

`Guide.Parent` (`parent` in JSON) is the id of the document it sits under, or empty for a document
at the top of the library. A document with documents under it is a wiki; its top document is the
wiki's front page. A page can have pages of its own.

No new kind of record, no table, no attach step: a page is an ordinary document that says where it
belongs. Everything a document has (sections, history, Revise, sharing, export) a page has.

- **No migration.** Every existing document has no parent and stays at the top.
- **Same owner only.** A page and the document it is under have one owner. A shared document can't
  be made someone else's page.
- **No loops.** Setting a parent that is the document itself or one of its own pages is refused.
- **Depth.** Up to four levels (front page and three under it). Generation makes two.

Set by hand in Settings ("Part of", a picker of the person's documents) and by the generation flow
below.

### 2. What a page takes from its wiki

Taken at read time, not copied, so a change on the front page reaches every page at once:

- **Privacy.** A page of a private wiki is private, whatever its own switch says (the switch shows
  as set and locked). Fails closed: the stricter of the two wins.
- **Who can open it.** A person who may open the wiki may open its pages, read or edit as the wiki
  grants. A page shared further than its wiki is not narrowed by it: its own share still applies.
- **Sources.** The Author working on a page sees the page's own sources and the wiki's. Distill
  stays per document: a source distilled into the wiki files its findings to the wiki, and the
  Curator places each in the page it belongs in (see 6).
- **Brief.** The Author is given the wiki's brief (what the wiki is for, who reads it, house style)
  and then the page's own (what this page covers). A page with no brief of its own works from the
  wiki's and its title.

### 3. Links between pages

`[[Page title]]` in a page links to the page of that title in the same wiki; `[[Page title|the
words shown]]` links with other words. Resolved when the page is drawn (renderGuideHTML), so
renaming a page is the only thing that breaks a link, and a rename offers to update the links to it
across the wiki.

A link to a page that doesn't exist draws as a gap (a dashed underline with the title), which says
what is missing. Clicking it offers "Write this page".

Exported as HTML, links become links between the exported pages. Exported as one Markdown file,
they become plain text.

### 4. Seeing it

- **The library list nests.** A wiki shows as its front page with its pages folded under it, opened
  with a disclosure arrow. This is a generic list option in core/ui (`WorkbenchPanel.ParentField`:
  rows carrying a parent id are drawn under that row), not something Scribe draws itself.
- **A page shows where it is.** A line over the page (Wiki > Section > Page), each step a link.
- **The front page lists its pages.** A Pages block after its own sections, generated when drawn,
  each with its subtitle. Not stored, so it can't go stale.

### 5. Making one

New gets a third way to start: **New wiki**. Same dialog as today (Start from, Kind, ✨ Auto-fill),
with Kind offering the wiki outlines (a subject reference, a team handbook, a product's docs).

1. **The outline.** The Author proposes the pages: a title and one line each, in order, grouped if
   the subject asks for it. It's shown as a list to edit (rename, remove, add, reorder), with
   ✨ to ask for changes in words. Nothing is written yet.
2. **Writing.** Approved, the wiki and its pages are made at once (empty, each with its one line
   as its brief), and a job writes them one page at a time. Each page is its own Author run, scoped
   to that page, with the wiki's sources and the outline so it links to its siblings by title
   rather than repeating them.
   - Runs as a job, like distill: off the request's context (`context.WithoutCancel`), on the
     Monitor, with a Stop, and rejoined by a page opened mid-way.
   - Progress: "page 4 of 12 - Installing - 2m 10s", and its own ending ("12 pages written, 1
     could not be: Networking"). A page that fails is left with its one line and marked, and the
     rest go on.
   - The front page is written last: what the wiki covers and a way in, linking to its pages.
3. **After.** The front page opens. Each page is an ordinary document from here: Revise, history,
   the chat. A page added later (by hand or "Write this page") joins the wiki the same way.

Started from another document, the wiki's sources hold it set to Distill, as for one document
today.

### 6. Keeping it up to date

- **The Curator places a finding in a page.** A finding for a wiki is placed in the page whose
  brief and sections fit it best, or a new page proposed if none does (shown in its digest, undoable
  like every Curator change).
- **Check it** runs on the open page, as now. **Check the wiki** (on the front page's Revise) runs
  it over every page as a job with progress, and reports per page.
- **Update from sources** on the front page offers "this page" or "every page" (a job, as above).

### 7. Removing pages

Deleting a document with pages asks which: delete it and its pages, or delete only it and lift its
pages up a level (a front page's pages become top-level documents). Moving a page to another wiki
is Settings > Part of.

## Agent tools

When the Author works on a page of a wiki it also gets:

- `list_pages`: the wiki's pages, nested, with each one's one-line brief.
- `read_page(title)`: another page of the same wiki, read-only.
- `add_page(title, brief, under?)`: a new empty page in this wiki. It asks first, like every change
  that makes something.

It writes links as `[[Title]]` and is told so in its instructions only when the document is part of
a wiki.

## Building it, in order

1. **Parent and seeing it.** The field and its rules (same owner, no loops, depth), Settings >
   Part of, inherited privacy and access, the nested list (core/ui `ParentField`), the line over a
   page, the front page's Pages block, delete's choice. Useful alone: wikis by hand.
2. **Links and the Author.** `[[...]]` drawn, gaps and "Write this page", rename updating links,
   inherited sources and brief, the three tools.
3. **Generating one.** New wiki, the outline to edit, the writing job with progress and Stop.
4. **Upkeep and export.** The Curator placing in pages, Check the wiki, every-page Update from
   sources, export of the wiki as linked HTML pages and to publishing targets.

Each part is tested where it is built, with mutants over its rules (inheritance and access first).

## Decided (owner, 2026-12-14: yes to all five as proposed)

1. **Names.** The field `parent`; "Part of" in Settings; "New wiki" on New; "Pages" on the front
   page. Or call the whole thing something other than wiki?
2. **Link syntax.** `[[Page title]]`, the wiki convention, or a plain Markdown link to a page?
3. **Access.** A page open to whoever may open its wiki (proposed), or each page shared on its own?
4. **Depth.** Four levels by hand and two from generation, or one level only (front page and
   pages)?
5. **Outline review.** Always shown before writing (proposed), or an option to write straight away?
