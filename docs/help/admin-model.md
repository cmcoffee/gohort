---
topic: For administrators
order: 1
admin: yes
---
# Connect a language model (administrators)

Nothing runs until gohort has a model. The model that does most of the work is the **worker**; an optional, stronger **lead** helps with harder turns.

## Steps

1. Open **Administrator**. On a fresh install, **Connect a language model** opens on its own.
2. Choose the provider. A local server (Ollama, llama.cpp, vLLM) needs its address; a hosted one (Anthropic, OpenAI, Gemini, AWS Bedrock) needs a key.
3. Pick the model. gohort tries it before saving.

## Good to know

- Pick a model that can call tools: agents work by calling them.
- Change models later under **Administrator › Models**, where you can also add the lead.
