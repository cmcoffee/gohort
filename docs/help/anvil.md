---
topic: Systems and code
order: 2
---
# Work on code with Anvil

Anvil is a coding assistant that works on a project with you: it reads the code, makes changes you can see and undo, and runs the project's check before it says it is done.

## Steps

1. Open **Anvil** and press **New project**. Start a new repository, open one of your apps (or one you maintain for someone else), or upload a repository bundle.
2. Ask for a change in the project's chat.
3. Each edit shows as a card you can revert. For a change across several files, Anvil first writes a short plan, one checklist it ticks as it goes.
4. When you are happy, **Commit** saves the work with a message.

## Good to know

On one of your apps, Anvil looks at the page as it works, and runs the app's checks (its `checks.json`) once the change is done, since each page check opens a browser and takes a while. With **Install on every save** on, it leaves them to the install, which runs them as its turn ends.

An app you maintain for someone else opens the same way, as its owner's app. **Install** puts in what a maintainer may change: its sections, wording, layout, notes and checks. Its scripts, page code, assets and settings stay the owner's, and an install that changes one of them is refused naming it. What the app owns (its agents and collections) and its history stay the owner's, and are not in the project; going back to an earlier version is the owner's too. If the owner takes you off, the project stays yours to read, and nothing in it installs.

The project's bar starts with the **Project** menu (its settings, what Anvil learned, permissions, copying the session), then **Changes**, then what the project does with its work: on an app, **Preview**, **Install** and **History** (Install commits, so an app has no Commit); on a repository, **Commits**, **Commit** and **Publish**. **Download** is last.

Anvil never pushes on its own. **Publish** sends your commits elsewhere, where that is allowed, or you can download them.

Which model does Anvil's work is under a project's **Settings**, in **Model**: the same Lead model scale, reasoning and Private switch an agent has, for all your projects. A project's own **Reasoning** can override it for that project.

A project's **Settings** can add checks that run after its own: a command, or a **review**, where a model reads the change against rules you write and names the file and line of each place it breaks them. A review waits for a commit by default. One that cannot review (no model, too large a change) is shown as not reviewed at the end of a turn, and holds up a commit until it can, or until you commit with the checks skipped.
