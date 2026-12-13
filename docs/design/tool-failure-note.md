# When "looks broken" fires

Status: BUILT 0.9.1054 (2026-12-12) as recommended: a server-explained 4xx never draws the Builder offer; read on 400, 409 and 422 (403 left to its lent-key note). No stored shape changes, no migration.

## What happened

The Moltbook Engagement Agent's follow-up fires (fire 421 and the next one,
2026-12-12) got these notes on calls that failed because of what the agent sent.
The moltbook tool itself was not at fault.

- Round 1: `upvote_post` on its own post, twice. Moltbook answered 400 with
  "You can't vote on your own post". The second 400 drew:
  "Note: moltbook looks broken rather than your call (it failed again)... Say
  plainly in your reply that moltbook is failing and offer to have Builder fix it."
- Round 2: `verify_content` with a wrong answer, twice. Moltbook answered 400
  "Incorrect answer" with the hint "Double-check your math". The agent's own
  notes show one answer was a misread: it sent 96.00 for a challenge built on
  23 and 14. The same "looks broken" note came back.
- Every one of those 400s also carried the shape note: "A 400 means the PATH,
  QUERY PARAMS, or BODY are wrong FOR THIS ENDPOINT, iterate the request..."

The agent then wrote into its saved task notes that "Verify grader still
mis-400s correct sums". That belief now rides into every later fire. In the
same run `verify_content` had already verified a comment (30.00, first try),
so the tool was demonstrably working.

## Where it comes from

- `tools/temptool/agent_tool_defs.go` `toolRunFailure`: a 5xx, crash, timeout
  or cut output is a failure with a why, advised at once. Any other non-2xx
  status is a failure with no why ("can be a bad argument"), and
  `apps/orchestrate/tool_failure_advice.go` advises on its second occurrence
  per tool per run.
- `core/secure_api.go`: 400, 404, 405 and 422 get `secureAPIShapeNote` unless
  `contentRefusal` matched the body, in which case they get
  `secureAPIRefusalNote`, whose fixed phrase REFUSED THE CONTENT is what
  `toolRunFailure` reads to say "not a failure".

Two carve-outs already exist for the same reason: a content refusal, and a
call refused before it ran for a missing or wrong argument
(`groupedCallRefused`). Both were added after an agent was told its own
mistake meant the tool was broken. This is the third case of that pattern.

## Proposal

One idea: **when the server says in words why it refused, the refusal belongs
to the call.** A 404, a 405, an HTML error page or a bare 400 with no reason
still reads as possibly the tool's path, as today.

1. **Spot the server's reason.** In `core/secure_api.go`, beside
   `contentRefusal`, add `serverReason(body) string`: from a JSON body, the
   first non-empty `message`, `error`, `detail` or `error_description`
   string, provided it is more than the status phrase (not just "Bad
   Request", "Not Found", "Unprocessable Entity"). Only 400, 403, 409 and 422
   are read this way. 404 and 405 keep pointing at the path.

2. **A different note for that case.** In place of the shape note:

   > [The server answered HTTP 400 and said why, in its own words above.
   > Read that first. If it is about what you sent (a wrong value, something
   > the service does not allow), change that and do not resend the same
   > thing. If it names a parameter or a path, fix the request. The tool
   > reached the service, so it is not broken.]

   The note carries a fixed phrase (for example SERVER SAID WHY), the way
   the refusal note carries REFUSED THE CONTENT. The note is also added to
   the toolscan exclusions next to the shape note (`core/toolscan.go`), or
   the injection scan reads it as planted instructions.

3. **Not counted.** `toolRunFailure` treats that phrase like REFUSED THE
   CONTENT: not a failure to advise on. The run still sees the 400 and the
   server's words. It just isn't told to blame the tool and offer Builder.

Against the two observed cases: "You can't vote on your own post" and
"Incorrect answer" are both carried in `message`, so neither would have drawn
"looks broken", and neither would have been told to change its path.

## What it gives up

A tool whose own template sends a wrong field, where the server says so in
words ("body.foo is required"), no longer gets the Builder offer on the
second try. The agent still sees the server's words, and the note tells it
to fix a named parameter. When the parameter is fixed inside the tool, it
can't. Options, my recommendation first:

- **Accept it.** The words come back on every call, and the agent says in
  its reply what failed. Simple, and no counting.
- **Count it at a higher bar:** the same server reason three times in a
  run. This would still have fired on a Moltbook run that burned three
  verifies, which is the case being fixed, so I don't recommend it.

## Considered, not proposed

- **Exempt an action that already succeeded this run.** This would have
  covered round 2 (verify_content worked first), but not round 1
  (upvote_post never had a success). It needs per-action bookkeeping that
  the advice function does not have (it sees the tool name only). The
  server's-words rule covers both alone.
- **Changing the "looks broken" text.** Its wording is right for a broken
  tool. The fault is in when it fires.

## Questions

1. Accept that a server-explained 4xx never draws the Builder offer?
2. Include 403 and 409, or only 400 and 422? 403 also has the lent-key
   wording path in `secure_api.go` that would need to stay ahead of this.
3. The agent's saved notes already carry the "grader is broken" belief.
   Leave it to wear off, or tell the owner to clear that line from the
   task's notes?
