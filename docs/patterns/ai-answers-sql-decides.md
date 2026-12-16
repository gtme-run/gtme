---
name: AI answers, SQL decides
description: A model step writes its answers as fields, and the thresholds and knock-outs live in the SQL step that reads them, so a new cut-off runs no model
for: "You're writing a pipeline where a model judges records, and you expect to tune the cut-off or combine several of its answers into one decision."
learn:
  - "how to split a judgment into answer fields and a `sql/filter` that decides"
  - "why changing a threshold in SQL re-runs no model and costs nothing"
  - "why an engine that writes every answer to one field gets every question in one step"
  - "when `ai/filter` on its own is the right step"
order: 2
roles: [builder, agent]
links:
  - to: /patterns/pipeline-decides
    type: depends-on
    description: The parent rule; this page applies it to model steps, which answer while the pipeline decides
  - to: /decisions#adr-069
    type: decided-by
    description: Pattern 2 of the five pipeline patterns, AI steps answer and SQL decides
  - to: /decisions#adr-039
    type: decided-by
    description: The judgment cache, whose signature covers the prompt and output shape and never the SQL after it
  - to: /decisions#adr-033
    type: decided-by
    description: AI steps declare their output fields, which is what lets a model write typed answers
  - to: /concepts/steps-and-roles
    type: relates-to
    description: The compose, filter, and review roles, and the review-then-filter step this pattern generalizes
  - to: /concepts/ledger
    type: relates-to
    description: Answers land as rows in current_values, which the deciding query reads
  - to: /concepts/adapter-tiers
    type: relates-to
    description: What a binding is, and why a registry binding such as typesafe/ask caches by its fields
  - to: /concepts/facts
    type: relates-to
    description: The cache window a binding's answers stay current for
  - to: /guides/iterate
    type: relates-to
    description: Editing a pipeline that has run, where a sql/filter change takes effect at once for $0
  - to: /patterns/roll-up-in-sql
    type: relates-to
    description: The next pattern, which rolls per-person answers up to a company in SQL
---

# AI answers, SQL decides

**A model [step](/concepts/pipeline) writes its answers as fields, and the thresholds and knock-outs live in the `sql/filter` that reads them.** Changing a cut-off is then a SQL edit that runs no model and costs nothing.

## The pipeline

**`ask` writes three answers about each person, and `decide` turns them into a verdict.** This page needs no key, spends $0, and sends nothing past your disk. The fixture engine, the one [simulate](/concepts/gate-ladder) uses, answers `ask` from a scripted file instead of a model, so you can see the cut-off move the same answers. Simulate itself keeps nothing, and this page needs the [ledger](/concepts/ledger) to remember the first run.

Make a folder with its own ledger and four people:

```sh
mkdir -p qualify && cd qualify
export GTME_LEDGER=./ledger.db
cat > leads.csv <<'EOF'
Full Name,Email,Title,Company Website
Jane Doe,jane.doe@acme.com,VP Marketing,acme.com
Bob Stone,bob@globex.com,Head of Growth,globex.com
Carol Reyes,carol@initech.dev,Marketing Operations Manager,initech.dev
Dana Park,dana@umbrella.co,Account Executive,umbrella.co
EOF
```

Save this as `qualify.yaml`:

```yaml
name: qualify
version: 1

source:
  use: csv/source
  with:
    path: leads.csv
    columns: { full_name: Full Name, email: Email, title: Title, company_domain: Company Website }

steps:
  - id: ask
    use: ai/compose
    uses: [title, company_domain]
    provides:
      fit: { type: integer }
      owns_budget: { enum: ["yes", "no", "unclear"] }
      evidence: { type: boolean }
    with:
      template: >
        Answer three questions about this person.
        fit: from 0 to 100, how likely are they to buy outbound tooling?
        owns_budget: do they own the budget for it?
        evidence: do the title and domain give specific evidence for both answers?

  - id: decide
    use: sql/filter
    with:
      query: >
        SELECT identity_id FROM current_values
        WHERE field = 'qualify.fit' AND value >= 70
        INTERSECT
        SELECT identity_id FROM current_values
        WHERE field = 'qualify.owns_budget' AND value = 'yes'
        INTERSECT
        SELECT identity_id FROM current_values
        WHERE field = 'qualify.evidence' AND value = true

  - id: out
    use: csv/deliver
    with:
      path: out.csv
    variables:
      full_name: full_name
      fit: qualify.fit
    idempotency: email
```

Save the scripted answers as `answers.json`, one model reply covering all four people, and point the fixture engine at it:

```json
["[{\"identity_key\":\"jane.doe@acme.com\",\"qualify.fit\":82,\"qualify.owns_budget\":\"yes\",\"qualify.evidence\":true},{\"identity_key\":\"bob@globex.com\",\"qualify.fit\":64,\"qualify.owns_budget\":\"yes\",\"qualify.evidence\":true},{\"identity_key\":\"carol@initech.dev\",\"qualify.fit\":71,\"qualify.owns_budget\":\"unclear\",\"qualify.evidence\":true},{\"identity_key\":\"dana@umbrella.co\",\"qualify.fit\":35,\"qualify.owns_budget\":\"no\",\"qualify.evidence\":false}]"]
```

```sh
export GTME_AI_ENGINE=fixture GTME_AI_FIXTURE=./answers.json
```

Run it:

```sh
gtme run qualify.yaml
```

The output ends with this [receipt](/concepts/runs-and-receipts):

```
step    adapter      in  out  empty  cached  filtered  failed  cost  avoided
source  csv/source   0   4    -      0       -         -       $0    -
ask     ai/compose   4   4    -      0       -         -       $0    -
decide  sql/filter   4   1    -      0       3         -       $0    -
out     csv/deliver  1   1    -      0       -         -       $0    -
total: $0 (estimated) spent
```

Jane passes. Bob owns the budget and scores 64, under the cut. Carol scores 71 with an `unclear` budget, and Dana fails all three conditions. The three answers are fields under the pipeline's name, `qualify.fit` and its neighbors, so `gtme query` can read any of them.

Now lower the cut-off. In `decide`, change `value >= 70` to `value >= 60`, and run again:

```sh
gtme run qualify.yaml
```

```
step    adapter      in  out  empty  cached  filtered  failed  cost  avoided
source  csv/source   0   4    -      0       -         -       $0    -
ask     ai/compose   4   0    -      4       -         -       $0    ?
decide  sql/filter   4   2    -      0       2         -       $0    -
out     csv/deliver  2   1    -      0       -         -       $0    -
out: 1 already delivered
total: $0 spent, $0.0000+? avoided via cache (4 records skipped)
```

`ask` asked nobody: all 4 are `cached`. `decide` re-read the stored answers and passed Bob, and `out` wrote him to `out.csv` and skipped Jane, who was already there. Here both runs cost $0 because the answers were scripted. With a real model the first run pays for four judgments, and the second pays for none; the `?` is that model price, which the receipt can't restate.

## One step asks every question

**When an engine writes every answer into one field, ask every question in one step.** The registry [binding](/concepts/adapter-tiers) `typesafe/ask` sends a record and a set of questions to TypeSafe's Jev model and writes all the answers to one field, `typesafe.answers`, keyed by question name. A binding caches by its fields, so a second `typesafe/ask` step on the same record finds `typesafe.answers` current and is skipped. This is a step config, which needs `TYPESAFE_API_KEY` to run, with the filter that reads it:

```yaml
  - id: ask
    use: typesafe/ask
    with:
      questions:
        buyer: { type: noul, instructions: "Would this person buy outbound tooling?" }
        owns_budget: { type: noul, instructions: "Does this person own the budget for outbound tooling?" }
        ev__buyer: { type: noul, instructions: "Is there specific evidence in the state that answers buyer?" }

  - id: decide
    use: sql/filter
    with:
      query: |
        SELECT identity_id FROM current_values
        WHERE field = 'typesafe.answers'
          AND json_extract(value, '$.buyer.noul') >= 0.7
          AND json_extract(value, '$.owns_budget.noul') >= 0.5
          AND json_extract(value, '$.ev__buyer.noul') >= 0.8
```

The step before it builds `typesafe.state`, the JSON the questions are about, with a `sql/transform`. The evidence check is one more question in the same set.

Ask every question of every record, even one whose answer the SQL may ignore. "Only ask about budget if the fit is high" is a decision, and it belongs in the filter. Jev bills input tokens only, $0.042 per million, so a question adds its own words to each call and nothing for the answer. Adding one later costs more: the binding treats `typesafe.answers` as current for its 30-day [cache window](/concepts/facts) whatever the questions were, so you'd set `cache: 0d` and ask every record again. An `ai/*` step behaves the same way for a different reason: a new field in `provides:` changes its judgment signature, and every record is judged again.

## The shape it replaces

**The cut-off goes in the prompt.** The same judgment as one `ai/filter`:

```yaml
  - id: fit
    use: ai/filter
    uses: [title, company_domain]
    with:
      template: >
        Keep people who score 70 or more out of 100 as likely buyers of
        outbound tooling, own the budget for it, and whose title and domain
        give specific evidence for both.
```

Change 70 to 60 and run again under the same fixture engine:

```
fit: 4 in, 4 out, 0 cached, 0 filtered, 0 failed
```

Nothing is cached. The prompt changed, so every record is judged again, and with a model, paid for again. The next reader sees a verdict and a reason per person, and no score. They can't ask how many people sat between 60 and 70, or which condition knocked Carol out, without another paid run.

`ai/filter` is the right step for a single yes-or-no judgment, such as "does this person own outbound tooling decisions?" It writes a pass or fail verdict with a reason, and it can declare fields beside it. This pattern applies when a decision combines several answers, or has a threshold you'll want to tune.

## Why it's this way

**A model's answer is expensive and SQL is free, so the part you'll change goes in SQL.** The decision record [ADR-069](/decisions#adr-069) makes this the second of five patterns, under the rule that [adapters fetch, the pipeline decides](/patterns/pipeline-decides). The judgment cache ([ADR-039](/decisions#adr-039)) keys an AI step's reuse on its adapter, model, prompt, and output shape, and the SQL after it is in none of those. Declared fields ([ADR-033](/decisions#adr-033)) are what let the model write typed answers for SQL to read.

What it gives up: every record pays for every question, including the ones a knock-out drops. The decision is a query instead of a sentence, which is longer to write. And the model never sees the cut-off, so it can't lean a borderline case toward the line.

## Where it shows up

- [Steps and roles](/concepts/steps-and-roles) gates an `ai/review` grade with a `sql/filter` that keeps A and B, the same split for a label.
- [Iterate](/guides/iterate) shows a `sql/filter` edit taking effect on the next run for $0.
- [Judge each record and roll up in SQL](/patterns/roll-up-in-sql) takes per-person answers like these up to a company.
