---
topic: Your agents
order: 3
---
# Have an agent do something on a schedule

An agent can work without you starting it: every morning, every hour, or when something it watches changes.

## The easy way

Ask the agent: "every weekday at 8, check the release notes and tell me what changed". It sets up the schedule for you.

## See and change what is scheduled

1. Open the agent's chat.
2. Choose **Scheduler** in the sidebar.
3. Each schedule shows when it runs next and how its last run went. Open one to change it, pause it or delete it.

## What a task keeps between runs

Each scheduled task has short **notes** that every run reads first and can rewrite: what the next run needs to pick up, such as where it left off. They hold 1,500 characters. The items a run has handled, such as the posts it answered, go in the agent's **key-value store** instead, which all its tasks share. To see the notes, choose **View** on the task in the **Scheduler**; the key-value store is the agent's, under **Configure › Memory**. See [What your agent remembers](memory.md).

## Where the results go

A scheduled run reports in the agent's **Cortex**, its home thread at the top of the conversation list, not in the conversation where you asked for it. So say exactly what to check: name the page, the build or the repository, not "this".

## Waiting for a change

An agent can also watch something and wake only when it changes, such as a status page or a number crossing a line. Ask for it the same way: "tell me when the status page stops saying degraded". A watched address can be on the internet or on your network, but not the machine gohort itself runs on (localhost, 127.0.0.1) unless an administrator sets it up: use the machine's address on your network instead.
