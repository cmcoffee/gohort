---
topic: Connecting things
order: 1
---
# Connect your accounts and keys

Your agents can use services on your behalf: an API, an MCP server, a messaging service. You connect each one once, and its key or sign-in is kept for you.

## Add a service

1. Open **Extensions**.
2. Under **Integrations**, press **Add an Integration** and choose what you are connecting. Its form follows.

## Keys and sign-ins

**Extensions › Connected Accounts** lists every key and sign-in your integrations use. Connect, replace a key, or reconnect one here.

## Good to know

- Keys are stored for you and never shown to an agent.
- A key's address, and the address it signs in at, can be on the internet or on your network, but not the machine gohort itself runs on (localhost, 127.0.0.1): only an administrator's may be there. Use the machine's address on your network, or ask an administrator to add it.
- The same goes for a connection or an MCP server you set up: its calls, and its test, reach the internet and your network, not the machine gohort runs on. Once an administrator approves an MCP server, it may be there.
- If someone shared an agent with you that uses their account, connecting your own here makes its calls go out as you.
- An MCP server an administrator added may say an administrator connects it first. That happens once, on a site with no External URL: ask an administrator to press **Connect** on it in **Admin › MCP Servers**, then connect yours.

## Related

[Share an agent, collection or tool](share.md)
