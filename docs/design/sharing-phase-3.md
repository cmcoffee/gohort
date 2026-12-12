# Sharing, phase 3: Everyone as a team

Status: agreed (the four recommendations), building. Done: the API slice
(hand-over buttons gone, hand-made lend pickers replaced by a "Lent to" list
with Take back, 0.9.1034); Everyone in the tool and skill pickers
(apps/extensions/everyone_share.go, 0.9.1035); Everyone in the collection
share list (0.9.1037). All three slices are built. Part of
`sharing-people-and-teams.md`, whose phase list this fills in.

## The rule

Every kind is shared from one picker: people, teams you are on, and
Everyone. Naming people or a team is the owner's own call and applies at
once. Everyone is a request an administrator approves (an administrator's own
applies at once), and what Everyone runs is the approved version: the owner's
later edits change their own copy until an update is approved. Taking
Everyone away is always the owner's and applies at once.

A key is never in that picker. Others reach a key only through the tools
shared with them, under the per-API choice built in phase 2.

## What already works this way

Agents, pipelines and machines (Orchestrate), guides, and apps already offer
Everyone in their share picker through `promotion.EveryoneAsk`. Nothing
changes there.

## The finding that keeps this small

The three "deployment-wide" kinds Extensions still offers are already
Everyone in all but name:

| Kind | Stored today when published | Owner kept | Approved version |
| --- | --- | --- | --- |
| Tool | the owner's tool plus a catalog release | yes | yes (releases, Request update) |
| Skill | a row in `deployment_skills` | yes (`Owner`) | yes (request snapshot, Edits) |
| Collection | the record moved to deployment scope | yes | no (documents added later are in it, as today) |

So "Everyone" for these is the same storage behind a different control. No
new record, no migration now, and nothing to remove in 0.10 for them. The
design doc listed the global catalog and deployment skills as deprecated;
this outline proposes reading them as Everyone instead, which is one path
per job rather than two.

## Changes, by surface

### Extensions: tools
- The share picker (`toolSharePickerJSON`) offers Everyone, worded
  "Everyone (an administrator approves)" for a non-admin. Picking it files the
  existing `tool` request; removing it withdraws the request or unpublishes.
- Removed: "Request to publish" and the admin's "Publish to the deployment
  catalog" row buttons.
- Kept: "What changed", "Request update", "Accept update" and the Global
  tools list (taking someone's tool is still an offer, never a push). Copy
  says "shared with everyone" instead of "the deployment catalog".

### Extensions: skills
- The skill's "Shared with" picker offers Everyone the same way, filing the
  existing `skill` request.
- Removed: "Publish deployment-wide" (both the request and the admin's
  direct button).
- One behaviour to note, not change: publishing today drops the skill's named
  list (they have it through everybody). Taking Everyone away afterwards
  leaves no named shares. Kept as is; it is narrowing, which is safe.

### Collections (Orchestrate's collection page)
- Its scope choice (mine / deployment) becomes Everyone in its share picker,
  filing the existing `collection` request. Same approver, same storage.
- Built: the Knowledge page's "Shared with" list offers Everyone, worded for
  where the collection stands; its chip has no level, because Everyone reads
  only. Taking Everyone out brings the collection back to its owner, with the
  names saved alongside it. The PATCH `scope` field still works, for any
  caller that sends it.

### Extensions: APIs (credentials)
- Removed: both "Hand to the deployment" row buttons (the request and the
  admin's direct one). Handing a key on becomes phase 5's "hand ownership
  to a person or an administrator".
- Removed from Security: the "Lent for reads" and "Lent for writes"
  pickers, the hand-made lends tied to no share. Lending now happens only
  when an agent, app or tool is shared (phase 2). Existing hand-made lends
  keep working and show in Security as a short list with Take back, hidden
  when empty, so nobody loses a lend they cannot see.
- Kept in Security: the security form (agents, ask first, lending policy),
  the calls that only read, Who has it.

### Admin
- API Credentials: "Add credential" STAYS. Building showed it is more than
  ownerless keys: it is the only place OAuth2 credentials and "each user
  connects their own account" integrations are made, which Extensions
  cannot create. Retiring its shared-key case waits for phase 5.
- Requests to share, Shared with everyone, and the take-back: unchanged;
  they already list every kind.

### Requests already waiting
Every approver stays registered, so a hand-over, tool, skill or collection
request already in the queue can still be approved or denied.

## What stays deprecated (removed in 0.10)
- Credentials handed to the deployment.
- Deployment credentials with no owner.
- Hand-made lends.

## Tests
- Each kind's picker offers Everyone, and a non-admin's pick files a request
  while an admin's applies.
- Removing Everyone unpublishes at once.
- The removed buttons are gone from the page JSON.
- Existing hand-made lends still resolve, and Take back removes one.

## Decisions for the owner
1. **Read the catalog, deployment skills and deployment collections as
   Everyone (no deprecation, no 0.10 removal)?** Recommended: yes.
2. **Which kinds need approval for Everyone?** The doc's open question.
   Recommended: all of them, as every kind already does today, so the rule is
   one sentence. (The doc had suggested collections and guides go straight
   through; guides were since built with approval.)
3. **Existing hand-made lends:** a list with Take back (recommended), or
   leave the pickers until 0.10.
4. **An admin's company keys:** their own Extensions (recommended, as
   settled), or keep admin "Add credential" until phase 5 lands. Agreed,
   then revised while building: admin "Add credential" stays (see Admin).
