---
topic: Getting started
order: 1
---
# Make your personal assistant

Your assistant is the agent you talk to. It answers questions, uses tools, and hands bigger jobs to other agents you add later.

## Steps

1. Open **Agents**.
2. If you have no agent yet, a short setup opens on its own: Welcome, Personality, Purpose, About you, Name, Create. Nothing is made until you press **Create**.
3. Ask it something that needs a tool, such as "What time is it in Tokyo?". The **tools** button under the reply shows what it looked up.

## Good to know

- You can change anything later: open the agent's menu and choose **Agent › Edit**.
- To make another agent, press **New agent** in the agents list.
- Set your timezone on **Account** so "today" and schedules use your time, not the server's.
- **Live** at the top of the page lists the work running now. Click a job to watch it over the page you are on, as on the dashboard; **Go to** takes you to the agent or app doing it, and **Close** brings you back.
- Your agent can read pages on the internet and on your network, but not on the machine gohort itself runs on (localhost, 127.0.0.1): only an administrator's agent reads there. To reach a service on that machine, use its address on your network.
- A page on the internet is read only if its certificate checks out, so nobody on the way can swap in a page of their own. Servers on your network are not checked. If a public site your agent needs has a broken certificate, an administrator can except it under **Admin > Oversight > Sites Whose Certificate Is Not Checked**.
- **Private** in the chat keeps a conversation off the internet: tools that reach outside are taken away for it. A tool that also works locally stays, without its outside parts. The workspace keeps its files, so the agent can still read, write and attach them, but it cannot run commands or have a picture described.

## Related

[What your agent remembers](memory.md), [Have an agent do something on a schedule](schedule.md)
