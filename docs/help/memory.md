---
topic: Your agents
order: 1
---
# What your agent remembers

An agent can remember things between conversations: your preferences, names, and what it has worked out. What it learns while you use it is yours alone.

## Tell it

Just say it: "remember that I use metric units", or "forget what you saved about the old server".

## See and tidy what it remembers

1. Open the agent's chat.
2. Choose **Configure › Memory**.
3. Search what it has saved, delete a note that is wrong, or add one yourself.

## Lists it keeps exactly: the key-value store

Some things an agent has to look up exactly rather than recall, such as the posts it has already answered or ids to leave alone for a week. It keeps those in its **key-value store**: named lists of entries, each found by its key. Its chats and all its scheduled tasks share one key-value store, so two of its tasks never answer the same post twice. An entry can expire, and then it is gone.

1. Open the agent's chat.
2. Choose **Configure › Memory**, then **Open key-value store**. This is the one place to see it: its scheduled tasks use the same store, so their **View** in the **Scheduler** does not show it.
3. Pick a list. Each entry shows what it says, when it was set and by whom (you, or the agent and which task), and when it expires. Edit or delete an entry, add one, start a list, or clear one.

## Choose how much it remembers

On **Agent › Edit**, in the **Memory** section:

- **Memory mode**: an assistant remembers things about you; a specialist keeps only lessons about its job.
- **Session recall**: lets it find earlier conversations and link you back to them.
- **Pinned notes** and **Searchable memory**: turn either kind of memory off.
- **Key-Value Store**: turn it off for an agent with nothing to keep track of. What the key-value store holds is kept, and turning it back on brings it back.

## A conversation that leaves nothing behind

Start a **New incognito session** (beside New session). Nothing from memory comes in, and nothing is saved.

## Related

[Give an agent your documents](knowledge.md)
