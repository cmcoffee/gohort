# Bedrock billing by person: each person's model calls tagged on the AWS bill

Status: steps 1-3 built (0.9.1142 signing as a tagged session, 0.9.1143 the
tier section and per-person Billing tag, 0.9.1144 untagged calls counted on
the Cost page and told to the administrators). Step 4, the real-account check,
is not done yet. Rewritten 2026-12-17 around IAM session tags,
after AWS's documentation showed application inference profiles do not reach
the Messages-API endpoint (see "Why session tags" below). No data migration:
every setting here is new and optional, and a deployment that sets none
behaves exactly as today.

## The goal

A deployment on one AWS account wants the Bedrock bill split by person (or
charged back to their department) without each person handing gohort their own
AWS credentials. gohort already knows who each call is for and caps what they
spend; what it cannot do today is make AWS's own bill say so.

## Why session tags

AWS offers three ways to attribute Bedrock spend. What its documentation says
about each, as of 2026-12-17:

| | Application inference profiles | Projects | IAM principal attribution |
|---|---|---|---|
| InvokeModel, Converse (`bedrock-runtime`) | yes | default project only | yes |
| Messages API (`bedrock-mantle`, gohort's default) | not offered there | yes, but only shown for the OpenAI-compatible APIs | yes |
| Per model | one profile per model per person | no | no |
| Needs gohort to | send an ARN as the model | send a project id | sign as a tagged role session |

IAM principal attribution is the one that covers every API gohort speaks and
every model, with nothing to create per person in AWS. Bedrock records the
caller of every request; when the caller is a role session carrying a session
tag, that tag can be activated as a cost-allocation tag and the bill splits by
it. AWS's own pattern for a shared role is exactly this: assume the role once
per user with a session tag, and reuse the credentials for the session's
lifetime.

Its one limit: it needs signed AWS credentials. A tier that signs in with a
Bedrock API key (a bearer token) cannot use it; see "Not in the first version".

## What already exists

- Who pays rides the context: `costledger.WithSpender` is set where work starts
  for someone (a signed-in request, the owner of a key, a run, a schedule, a
  pipeline, a session), and the first person set stays however deep the work
  goes. `costledger.SpenderFrom(ctx).Person` is the person at any model call.
- Model cost is priced from the tier's configured rates (`chargeModelUse`,
  `priceResponse`), not from who signed the call, so gohort's own spend figures
  and caps are unchanged.
- All three Bedrock clients sign with one `bedrockCreds` (`core/llm_bedrock.go`),
  which resolves an AWS profile and refreshes ahead of expiry. The SigV4 signer
  is gohort's own and can sign an STS request as well as a Bedrock one.

What does not exist: gohort never assumes a role today.

## Shape

### On the AWS side (the administrator, once)

1. One role for gohort's model calls, say `gohort-bedrock`:
   - its permissions: the Bedrock actions the tier needs (`bedrock:InvokeModel`
     and `bedrock:InvokeModelWithResponseStream` for InvokeModel and Converse,
     `bedrock-mantle:CreateInference` for the Messages API);
   - its trust policy: lets the principal gohort already signs as call
     `sts:AssumeRole` AND `sts:TagSession` on it.
2. The principal gohort signs as gets `sts:AssumeRole` on that role.
3. In Billing, from the payer account: activate the session tag key (say
   `gohort-person`) as a cost-allocation tag, of type IAM principal.
4. A CUR 2.0 export created with the caller identity included (an older export
   does not gain it). Cost Explorer can group by the tag once it is active.
   Figures appear about a day later and are not retroactive.

### In gohort

**On the Bedrock tier** (Admin > Models), a "Bill each person separately"
section:
- the role ARN;
- the tag key (default `gohort-person`);
- the value for work with no person behind it (default `shared`);
- a Test button: assumes the role tagged as the administrator and makes one
  tiny call, then says what it saw.

It is only offered when the tier signs with AWS credentials; with a Bedrock API
key it says why it is not available.

**Per person** (on their row of the Spending page, beside their cap), an
optional "Billing tag": the value their calls carry. Blank means their
username. Set it to a department or cost-centre code to group people, or to an
opaque id to keep names off the AWS bill.

**At call time**, a Bedrock client asks for the signer to use:

```
person := SpenderFrom(ctx).Person
value  := person's Billing tag, else person, else the shared value
creds  := the cached role session for value, assuming the role if none is
          live (RoleSessionName gohort-<value>, Tags [{key, value}], 1 hour)
```

Sessions are cached per value and refreshed ahead of expiry with the same
margin `bedrockCreds` already uses, so STS sees about one call per active
person per hour. Values are cleaned to what AWS allows in a tag value and a
session name before use. The control-plane lookups (model windows, profile
models) stay on the base credentials; only model calls are signed as the
person's session.

### Who pays for what

| Work | Tagged as |
|---|---|
| A person's chat, their agents, delegations they started | that person |
| Their schedules, monitors, standing agents, channel wakes | that person (the owner) |
| A debate or research run | whoever started it, even when others read it |
| A call through an outside key (`/v1`, MCP) | the key's owner |
| Knowledge-collection upkeep, re-embedding, admin jobs, system checks | the shared value |
| A peer instance borrowing this machine's model | the shared value |

This is the rule gohort's own ledger already follows, so the Cost page and the
AWS bill agree person by person.

## Failure

Decided (owner, 2026-12-17): fall back and flag. If assuming the role fails
(trust policy changed, role deleted, STS unreachable), the call is signed with
the base credentials as today, counted as "not tagged" for that person, and
the administrator gets one notice a day naming who and why. Nobody's work stops
over a billing tag. The failed assume is retried on the next call after a short
back-off, not on every call.

The Cost page shows, per person, how much went out tagged and how much did not,
so a gap is visible rather than silent.

## Things to know before turning it on

- **Rate limits are the account's.** Tagging splits the bill, not the quota:
  everyone still shares the account's tokens-per-minute for each model.
- **Prompt caching across sessions is not documented.** AWS says a cache entry
  is read when the same server handles the request; it does not say whether a
  different principal can read it. If not, the common prefix (tool definitions,
  about 30k tokens) is cached per person instead of once for everyone. Most
  turns are one person's own conversation, so the effect is likely small; the
  real-account check measures it.
- **Names reach AWS.** The tag value and session name appear in the bill and in
  CloudTrail (invocation logs show the session's ARN, not its tags). A
  deployment that does not want usernames there sets Billing tags.
- **gohort's caps stay the control.** The AWS split lags a day and cannot stop
  anything; gohort's monthly caps still stop work before it costs money.

## Not in the first version

- **Tiers that sign with a Bedrock API key.** Session tags cannot apply. The
  option for them is application inference profiles on InvokeModel or Converse
  (send a per-person profile ARN as the model id; `bedrockModelID` already
  passes ARNs through, and `bedrockControl.profileModel` / `listProfiles`
  already read them). Built only if a deployment asks.
- Projects on the Messages-API endpoint, until AWS documents how the Anthropic
  Messages API names one.
- Each person's own AWS credentials.
- A tag per peer key.

## Steps

1. Core: AssumeRole with a session tag (a signed STS POST, XML reply), the
   per-value session cache, and the signer choice in the three Bedrock
   clients. Tests against a fake STS and fake Bedrock: a call for a person is
   signed as their session, a call for nobody as the shared value, a failed
   assume falls back to the base credentials and is counted.
2. Admin: the tier section, the Test button, the per-person Billing tag.
3. Cost page: tagged vs not, per person; the daily notice.
4. Real-account check (the owner, with a test role): all three APIs signed as
   a tagged session, the tag showing in Cost Explorer a day later, and prompt
   caching hit rates with two sessions against one.

## Decided

- A broken tag falls back and is flagged (see Failure).
- The per-person value is called "Billing tag". ("Billing profile", agreed for
  the earlier design, named an AWS profile ARN this design no longer uses.)

## Still open

- The tier section's name; proposed "Bill each person separately".
- Should a person see their own Billing tag on their Spending page?

## Sources

- AWS, Application inference profiles:
  https://docs.aws.amazon.com/bedrock/latest/userguide/cost-mgmt-application-inference-profiles.html
- AWS, IAM principal cost tracking:
  https://docs.aws.amazon.com/bedrock/latest/userguide/cost-mgmt-iam-principal-tracking.html
- AWS, Projects:
  https://docs.aws.amazon.com/bedrock/latest/userguide/cost-mgmt-projects.html
- AWS, Inference endpoints:
  https://docs.aws.amazon.com/bedrock/latest/userguide/endpoints.html
- AWS, Prompt caching:
  https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html
