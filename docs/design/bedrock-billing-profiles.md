# Bedrock billing profiles: each person's model calls on their own line of the AWS bill

Status: design agreed, not built. No data migration: every setting here is new and
optional, and a deployment that sets none behaves exactly as today.

## The goal

A deployment on one AWS account wants the Bedrock bill split by person (or
charged back to their department) without each person handing gohort their own
AWS credentials. gohort already knows who each call is for and caps what they
spend; what it cannot do today is make AWS's own bill say so.

AWS's answer is the application inference profile: a named copy of a model (or
of a cross-region system profile) with its own ARN and its own tags. Calls made
through it are the same model at the same price, and the bill can be split by a
cost-allocation tag on the profile. gohort's part is to send each person's
calls through that person's profile.

## What already exists

- Who pays rides the context: `costledger.WithSpender` is set where work starts
  for someone (a signed-in request, the owner of a key, a run, a schedule, a
  pipeline, a session), and the first person set stays however deep the work
  goes. `costledger.SpenderFrom(ctx).Person` is the person at any model call.
- Model cost is priced from the tier's configured rates (`chargeModelUse`,
  `priceResponse`), not from the model id on the wire. Swapping the id changes
  nothing in gohort's own spend figures or caps.
- `bedrockModelID` already passes an `arn:` id through untouched, so an
  application profile ARN is a valid model for all three Bedrock clients as
  far as gohort is concerned.

## Shape

### On the AWS side (the administrator, once per person)

1. Create an application inference profile copying the same model the
   Bedrock tier uses (copy the cross-region system profile, `us.anthropic...`,
   if the tier uses one, so routing stays the same), tagged with the person:

   ```
   aws bedrock create-inference-profile \
     --inference-profile-name gohort-<person> \
     --model-source copyFrom=<ARN of the model or system profile> \
     --tags key=gohort-person,value=<person>
   ```

2. Activate `gohort-person` as a cost-allocation tag in AWS Billing (once per
   account; split figures appear about a day later).

3. The IAM principal gohort signs with needs `bedrock:InvokeModel` (and the
   streaming action) on the profile ARNs, plus `bedrock:GetInferenceProfile`
   for the check below.

### In gohort

**A per-person setting**, on the person's row in Admin > Users, beside their
spending cap: one "Billing profile" ARN field per Bedrock tier that is configured
(labelled by tier, "Lead model" and "Worker model"). Only tiers whose provider is
Bedrock show a field. Stored in the cost ledger's settings beside the cap
overrides, keyed by person and by the tier's BASE model id, so changing a
tier's model does not silently send people through profiles of the old one
(see Failure below).

**A deployment default** per tier, under Admin > Models on the Bedrock tier:
the profile used for work with no person behind it. Blank means the tier's
model as today.

**At save**, the field is checked: `ValidateModelID` for the shape, then
`GetInferenceProfile` to confirm it exists and that its model is the tier's
model. A Test button makes one tiny call through it.

**At call time**, each Bedrock client asks one resolver for the id to send:

```
wire id = profileFor(SpenderFrom(ctx).Person, base model)
          else the tier's deployment default
          else the base model (today)
```

Only the id on the wire changes. Context size, capabilities, request overrides,
effort tables and pricing all stay keyed to the base model. The resolver is a
hook set by the admin app (core reads `costledger`, it does not import admin),
the same way `costledger.OnWarn` is wired.

### Which Bedrock API

Converse and InvokeModel take a profile ARN as the model id; that is
documented. The Messages-API endpoint (`bedrock-mantle`, the tier's default
"messages" setting) is NOT verified to accept an application profile ARN.
Step 1 checks it against a real account; if it does not, the field shows on a
tier using that API with a one-line note saying to switch the tier to Converse.

## Who pays for what

| Work | Billed to |
|---|---|
| A person's chat, their agents, delegations they started | that person |
| Their schedules, monitors, standing agents, channel wakes | that person (the owner) |
| A debate or research run | whoever started it, even when others read it |
| A call through an outside key (`/v1`, MCP) | the key's owner |
| Knowledge-collection upkeep, re-embedding, admin jobs, system checks | deployment default |
| A peer instance borrowing this machine's model | deployment default |

This is the same rule gohort's own ledger already follows, so the Cost page
and the AWS bill agree person by person.

## Failure

A profile can be deleted in AWS, lose its IAM grant, or belong to an old model
after the tier changes. Decided (owner, 2026-12-17): fall back and flag.

- **Chosen:** send the call on the base model, count it as "not billed to
  a profile" for that person, and tell the administrator once a day (a notice
  naming the person and the reason). The person's work never stops for a
  billing tag.
- **Not chosen:** refuse the call until the profile is fixed.

Either way the Cost page shows, per person, how much went through their profile
and how much did not, so a gap is visible rather than silent.

## Things to know before turning it on

- **Rate limits are the account's.** Profiles split the bill, not the quota:
  every person still shares the account's tokens-per-minute for that model.
- **Prompt caching may not be shared across profiles.** If the cache is scoped
  per profile, the common prefix (tool definitions, about 30k tokens) is cached
  once per person instead of once for everyone. Most turns are one person's
  own conversation, so the effect is likely small; step 1 measures it.
- **gohort's caps stay the control.** The AWS split lags a day and cannot stop
  anything; gohort's monthly caps still stop work before it costs money.

## Not in the first version

- Profiles per team (a person in two teams makes "which one" a question).
- gohort creating the profiles itself (a "Create for this person" button that
  calls `CreateInferenceProfile` and `TagResource`; needs those IAM actions).
- Each person's own AWS credentials (the bring-your-own option; much more to
  look after, see the discussion that led here).
- A profile per peer key.

## Steps

1. Core: the resolver hook and the id swap in the three Bedrock clients, with
   tests that a call for a person sends their ARN and a call for nobody sends
   the default. Verify against a real account: the Messages-API endpoint with
   an ARN, and whether caching holds per profile.
2. Admin: the per-person fields, the deployment default, the save check and
   the Test button.
3. Cost page: per person, billed through a profile vs not; the daily notice.
4. Help text on the fields, with the AWS steps above.

## Decided

- The field is called "Billing profile".
- A broken profile falls back to the base model and is flagged (see Failure).

## Still open

- Should a person see their own profile's name on their Spending page?
