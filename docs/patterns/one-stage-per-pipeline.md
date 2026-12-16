---
name: One pipeline, one stage
description: Qualify accounts in one pipeline and find their contacts in the next, handing off through a group, so each file ends on the type its stage is about
for: "You're about to write one pipeline that qualifies companies and then picks people at them, or you have one and every re-run of the account judgment redoes the contact work."
learn:
  - "where to split a campaign into stages, and what the group between them carries"
  - "why a pipeline changes entity type as little as it can"
  - "when going from companies to people and back inside one stage still fits the rule"
  - "what splitting costs"
order: 5
roles: [builder, agent]
links:
  - to: /concepts/groups
    type: depends-on
    description: A group is the handoff between the two stages, and this page assumes what a group and a handoff are
  - to: /concepts/types-and-traverse
    type: depends-on
    description: Types, relations, and the traverse step are the mechanism this pattern rations
  - to: /patterns/roll-up-in-sql
    type: relates-to
    description: The round trip from companies to people and back, which stays inside one stage because it starts and ends on companies
  - to: /guides/multi-stage
    type: relates-to
    description: Builds a two-stage campaign that needs no keys, with a person checking the group between the stages
  - to: /guides/traverse
    type: relates-to
    description: Adds a type change to a pipeline, for the stage whose job is the change
  - to: /concepts/campaign-is-a-folder
    type: example-of
    description: The account-shape and qualify-group-send bundles are both built one stage per pipeline
  - to: /decisions#adr-069
    type: decided-by
    description: The five pipeline patterns, of which this is the fifth
  - to: /decisions#adr-054
    type: decided-by
    description: Typed legs, the traverse role, and groups that carry a type
---

# One pipeline, one stage

**Qualify accounts in one pipeline, find their contacts in the next, and hand off through a group.** A [pipeline](/concepts/pipeline) changes [type](/concepts/types-and-traverse) as little as it can and ends on the type its stage is about.

## The pipeline

The `account-shape` [bundle](/concepts/campaign-is-a-folder) ships with gtme and is built this way. Its first stage, in the `1-qualify` folder, starts on companies and ends on them:

```yaml
name: accounts-qualify
version: 1
source:
  id: source
  use: csv/source
  with:
    entity_type: company
    path: companies.csv
steps:
  ...
group: qualified-accounts
```

Its steps check each company's size and ask a model about its fit. Every company that passes joins the [group](/concepts/groups) `qualified-accounts`. `gtme plan` says so in its last line:

```sh
gtme plan .
```

The output is similar to the following:

```
bundle accounts-qualify (frozen from run 01MA07EYFJA8M6639PSC90AZF5) — hashes verified
pipeline accounts-qualify (version 1)

1. source [source] — csv/source@1
     entity:    company
...
ends in group "qualified-accounts" as company (records that complete the run are added)
```

Armed, this stage calls a model and needs `ANTHROPIC_API_KEY`. The following [receipt](/concepts/runs-and-receipts) came from an armed run on a scratch [ledger](/concepts/ledger), with gtme's scripted test engine answering for the model, so it spent $0:

```sh
gtme run .
```

The output is similar to the following:

```
run 01MA07541T25ZJGVNZMTSWWQ7H — done
step          adapter     in  out  empty  cached  filtered  failed  cost  avoided
source        csv/source  0   4    -      0       -         -       $0    -
...
group "qualified-accounts": 3 record(s) added
total: $0 (estimated) spent
```

Four companies went in and three came out. Globex, with 450 people, didn't make it. The group line is the handoff: three companies now sit in the ledger as a decision the next stage can read.

The second stage, in `2-select`, works on people:

```yaml
name: people-select
version: 1
source:
  id: source
  use: csv/source
  with:
    path: people.csv
steps:
  - id: at-qualified-account
    use: sql/filter
    with:
      query: |
        SELECT r.from_id AS identity_id FROM relations r JOIN group_membership gm ON gm.identity_id = r.to_id AND gm.group_name = 'qualified-accounts' WHERE r.relation = 'works_at'
  - id: triage
    use: ai/filter
    with:
      template: |
        Keep people who own reporting or the budget for it: marketing, revenue operations, finance. Drop engineers and individual contributors.
    when: at-qualified-account.passed
    uses:
      - full_name
      - title
  - id: select
    use: group/deliver
    with:
      group: selected-people
    idempotency: email
    variables:
      name: full_name
```

Each row of `people.csv` carries a `company_domain`, and the runner writes a `works_at` relation from the person to that company. The `at-qualified-account` step keeps people whose company is in `qualified-accounts`. The `triage` step asks a model about each person's title, and `select` adds the people who pass to the group `selected-people` for the bundle's later stages.

[Simulate](/concepts/gate-ladder) it from the `2-select` folder. It reads recorded responses only, so it spends nothing and sends nothing:

```sh
gtme run . --simulate
```

The output is similar to the following:

```
run 01MA07542V473BQBBAZHRSP9QE — done (SIMULATED — recorded responses only; nothing sent, nothing persisted)
step                  adapter        in  out  empty  cached  filtered  failed  cost  avoided
source                csv/source     0   8    -      0       -         -       $0    -
at-qualified-account  sql/filter     8   6    -      0       2         -       $0    -
triage                ai/filter      6   6    -      0       -         -       $0    -
select                group/deliver  6   0    -      0       -         -       $0    -
select: 6 record(s) would be handed off to group "selected-people" (held back — simulated run)
...
total: $0 (estimated) spent
```

The two Globex people drop at `at-qualified-account` because their company did. The recorded responses keep everyone at `triage`, so Tom Reyes, a staff engineer, is still among the six; armed, the model judges each title and drops him.

That's it. The first file decides which companies, the second decides which people at them, and the group carries the first decision to the second.

## The shape it replaces

**One file that qualifies accounts, pulls their contacts, and picks people changes its type partway down.** Its first steps write company fields and its last steps write people, so the next reader has to trace which records each step sees. The other costs show up when you change it:

- Retuning the account judgment means re-running the whole file, so the contact pulls and picks run again for every account, including the ones whose result didn't change.
- Arming is all or nothing. One dry-run receipt covers both stages, so you can't arm the account list while you hold the contact search.

A common variant keeps the contacts as a list on the company record, which then needs [adapter](/concepts/adapter-tiers) code to walk it. [Judge each record and roll up in SQL](/patterns/roll-up-in-sql) covers that one.

**Going to people and back inside one stage still fits.** A stage that judges companies by their people [traverses](/guides/traverse) to people, asks its questions there, and comes back to companies in SQL before a [filter](/concepts/steps-and-roles) step decides. It starts and ends on companies. A contacts stage that sources `qualified-accounts` and traverses once to people also fits: it changes type at its start and ends on people.

## Why

**The decision record, [ADR-069](/decisions#adr-069), names this the fifth of its pipeline patterns.** The mechanism comes from [ADR-054](/decisions#adr-054): a traverse can change a run's type. A group keeps the type of the records in it, which is the `as company` in the plan output. Split into stages, each one gets its own receipt and dry-run, and you can schedule each on its own. The group holds what the first stage decided until a later run changes it.

Split where a decision ends. ADR-054 also put chains such as people to their posts to the people who reacted in one file. There, the type change is the job itself, and nobody needs to approve anything between the types.

**What it gives up.** You keep two files in order and name a group between them.

A stage that reads the group in SQL, as `at-qualified-account` does, passes nobody until the first stage has run armed, and it shows no error. A simulated run adds nobody to a group. A stage that sources the group by name fails at plan instead with `group "qualified-accounts" does not exist`. That failure is easier to notice, so source from the group where the stage can.

## Where it shows up

- The `account-shape` and `qualify-group-send` bundles are both built one stage per pipeline. `bundles/account-shape/README.md` runs all four of its stages in order.
- [Multi-stage campaigns with groups](/guides/multi-stage) builds a two-stage campaign with a person checking the group between the stages.
