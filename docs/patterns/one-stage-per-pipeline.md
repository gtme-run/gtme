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
    description: Builds a two-stage campaign on real vendors, with a review between the stages
  - to: /guides/traverse
    type: relates-to
    description: Adds a type change to a pipeline, for the stage whose job is the change
  - to: /concepts/campaign-is-a-folder
    type: example-of
    description: The account-shape and qualify-group-send bundles are both built one stage per pipeline
  - to: /reference/bundles
    type: relates-to
    description: The lookup page for the shipped bundles this page runs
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

The `account-shape` [bundle](/concepts/campaign-is-a-folder) ships with gtme and is built this way. Its first stage works on companies and nothing else:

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
  - id: small-enough
    use: sql/filter
    with:
      query: |
        SELECT identity_id FROM current_values WHERE field = 'company_employees' AND CAST(value AS INTEGER) < 200
  - id: judge
    use: ai/filter
    with:
      template: |
        Keep companies likely to have reporting pain: software or manufacturing, small enough that one person owns the stack. Tier a is a clear fit, b is plausible. Say why in one sentence.
    when: small-enough.passed
    uses:
      - company_name
      - company_industry
      - company_employees
    provides:
      rationale: {}
      tier:
        enum:
          - a
          - b
group: qualified-accounts
```

It reads four companies and drops any with 200 or more people in the `small-enough` step. A model sorts the rest in the `judge` step, a [filter](/concepts/steps-and-roles), and every company that finishes joins the [group](/concepts/groups) `qualified-accounts`. `gtme plan` says so in its last line:

```sh
gtme plan .
```

The output is similar to the following:

```
bundle accounts-qualify (frozen from run 01M2EPQWNVTAJD74TSE3DGMGDJ) — hashes verified
pipeline accounts-qualify (version 1)

1. source [source] — csv/source@1
     entity:    company
...
ends in group "qualified-accounts" as company (records that complete the run are added)
```

Armed, the `judge` step calls a model and needs `ANTHROPIC_API_KEY`. The following [receipt](/concepts/runs-and-receipts) came from an armed run on a scratch [ledger](/concepts/ledger), with gtme's offline test engine answering for the model, so it spent $0:

```sh
gtme run .
```

```
run 01MA068V728GQG4V23J0ZTE99R — done
step          adapter     in  out  empty  cached  filtered  failed  cost  avoided
source        csv/source  0   4    -      0       -         -       $0    -
small-enough  sql/filter  4   3    -      0       1         -       $0    -
judge         ai/filter   3   3    -      0       -         -       $0    -
group "qualified-accounts": 3 record(s) added
total: $0 (estimated) spent
```

Globex has 450 people and stops at `small-enough`. The group line is the handoff: three companies now sit in the ledger as a decision the next stage can read.

The second stage works on people:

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

[Simulate](/concepts/gate-ladder) it from the bundle's `2-select` folder. It reads recorded responses only, so it spends nothing and sends nothing:

```sh
gtme run . --simulate
```

The output is similar to the following:

```
run 01MA068V8P3TP8KTQ7XZ5EKS0F — done (SIMULATED — recorded responses only; nothing sent, nothing persisted)
step                  adapter        in  out  empty  cached  filtered  failed  cost  avoided
source                csv/source     0   8    -      0       -         -       $0    -
at-qualified-account  sql/filter     8   6    -      0       2         -       $0    -
triage                ai/filter      6   6    -      0       -         -       $0    -
select                group/deliver  6   0    -      0       -         -       $0    -
select: 6 record(s) would be handed off to group "selected-people" (held back — simulated run)
select: resolved variables for 6 record(s) — review, then run again without --dry-run to arm:
  jane.doe@acme.com
    name: "Jane Doe"
...
total: $0 (estimated) spent
```

Each row of `people.csv` carries a `company_domain`, and the runner writes a `works_at` relation from the person to that company. The `at-qualified-account` step keeps people whose company is in `qualified-accounts`, so the two Globex people drop because their company did. The `triage` step judges each person on their own title, and `select` hands six people to the outreach stage.

That's it. One file decides which accounts, the next decides which people, and the group is the line between them.

## The shape it replaces

**One file that qualifies accounts, pulls their rosters, picks contacts, and turns them into people changes its output type partway down.** Its first steps write company fields and its last steps write people. The costs show up the second time you open it:

- Retuning the account judgment means re-running the whole file, so the roster pulls and contact picks run again for every account, including the ones whose verdict didn't change.
- Arming is all or nothing. One dry-run receipt covers both stages, so you can't approve the account list while you hold the contact search, or put a person between them.
- The next reader finds person-level judgments after company-level filters and has to trace which records each step sees.

A common variant keeps the contacts as a list on the company record, which then needs [adapter](/concepts/adapter-tiers) code to walk it. [Judge each record and roll up in SQL](/patterns/roll-up-in-sql) covers that one.

**Going to people and back inside one stage still fits.** A stage that judges companies by their people [traverses](/guides/traverse) to people, asks its questions there, and comes back to companies in SQL before it filters. It starts and ends on companies. A contacts stage that sources `qualified-accounts` and traverses once to people fits too: it changes type at its start and ends on people.

## Why

**The decision record, [ADR-069](/decisions#adr-069), names this the fifth of its pipeline patterns.** The mechanism is [ADR-054](/decisions#adr-054)'s: a traverse may change a run's type. A group carries the type of the records that landed in it, which is the `as company` in the plan output. A split lets each stage keep its own receipt, its own dry-run, and its own schedule, and the group records what the first stage decided until someone changes it.

ADR-054 also put chains like people to their posts to the people who reacted in one file. There the type change is the job itself, and no decision sits between the legs that a person needs to approve. Split where a decision ends.

**What it gives up.** You keep two files in order and name a group between them. A stage that reads the group in SQL, as `at-qualified-account` does, filters everyone without complaint until the first stage has run armed; a simulated qualify run adds nobody. A stage that sources the group by name fails at plan instead, which is the louder and better failure, so prefer it where the stage can start from the group.

## Where it shows up

- The `account-shape` and `qualify-group-send` bundles in [Bundles](/reference/bundles) are both built one stage per pipeline, and `bundles/account-shape/README.md` runs all four stages in order.
- [Multi-stage campaigns with groups](/guides/multi-stage) builds a two-stage campaign on real vendors, with a review between the stages.
