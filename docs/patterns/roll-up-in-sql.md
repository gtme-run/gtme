---
name: Judge each record and roll up in SQL
description: Ask a question on the record it's about, then roll the answers up to the record you're deciding on with SQL, so a company qualified by its people stays readable
for: "You want to keep or drop companies by the people who work there, and you're about to store those people as a list on the company record."
learn:
  - "how a stage goes company to person and back to company, and ends on the companies it started with"
  - "why the step back to companies reports its links as already in this run"
  - "where the rollup and the decision live"
  - "what a list of people on a company costs the next reader"
order: 3
roles: [builder]
links:
  - to: /concepts/types-and-traverse
    type: depends-on
    description: What a traverse, a relation, a leg, and coalescing are; this page uses all four
  - to: /guides/traverse
    type: relates-to
    description: The procedure for writing a traverse step in either direction, and reading its receipt line
  - to: /patterns/ai-answers-sql-decides
    type: relates-to
    description: The person answers here come from an AI step in real use, and that page says why they're fields and not verdicts
  - to: /patterns/pipeline-decides
    type: relates-to
    description: The rollup and the filter are pipeline steps because no adapter makes a decision
  - to: /patterns/one-stage-per-pipeline
    type: relates-to
    description: Qualifying companies is one stage, which is why this pipeline starts and ends on companies
  - to: /concepts/steps-and-roles
    type: relates-to
    description: The enrich and filter roles that sql/transform and sql/filter fill
  - to: /concepts/adapter-tiers
    type: relates-to
    description: The binding and process adapter tiers, and which one a list walk would push you into
  - to: /concepts/groups
    type: relates-to
    description: The group the qualified companies land in, typed by the run's last leg
  - to: /concepts/campaign-is-a-folder
    type: relates-to
    description: The bundles that read relations in SQL the same way
  - to: /reference/cli/query
    type: relates-to
    description: Read-only SQL against the ledger, used to check the rolled-up fields
  - to: /decisions#adr-069
    type: decided-by
    description: The five pipeline patterns, of which judging the record the question is about is the third
  - to: /decisions#adr-054
    type: decided-by
    description: The traverse role, relations as facts, and sql/traverse minting nothing
  - to: /spec#10a-the-binding-tier--universal-steps--decided-adr-022027
    type: decided-by
    description: sql/transform, sql/filter, and sql/traverse, and how their results are scoped to the run
---

# Judge each record and roll up in SQL

**Ask each question on the record it's about, then roll the answers up in SQL to the record you're deciding on.** To qualify a company by its people, cross to the people with a [traverse](/concepts/types-and-traverse) step and ask the person questions there. Then cross back to the company and let SQL count and decide.

## The pipeline

Here's a stage that keeps the companies with a data leader. It reads three companies from `companies.csv`: acme.com, globex.com, and initech.com. The [ledger](/concepts/ledger) already holds seven people from an earlier run of a source-only pipeline over `people.csv`, and each row's `company_domain` wrote a `works_at` relation from the person to the company:

```csv
full_name,email,title,company_domain
Ana Ruiz,ana@acme.com,Head of Data,acme.com
Ben Cho,ben@acme.com,Data Engineer,acme.com
Cal Park,cal@acme.com,VP Sales,acme.com
Dee Moss,dee@globex.com,COO,globex.com
Eli Ford,eli@globex.com,CFO,globex.com
Fay Lin,fay@initech.com,Data Analyst,initech.com
Gus Hale,gus@initech.com,VP Marketing,initech.com
```

```yaml
name: qualify
version: 1

source:
  use: csv/source
  with:
    path: companies.csv
    entity_type: company
    columns: { company_name: company_name, company_domain: company_domain }

steps:
  - id: to-people
    use: sql/traverse
    with:
      entity_type: person
      query: >
        SELECT r.from_id AS identity_id, r.to_id AS parent_id
        FROM relations r WHERE r.relation = 'works_at'

  - id: answers
    use: sql/transform
    with:
      provides: [answers.data_role, answers.leader]
      query: |
        SELECT identity_id,
          value LIKE '%Data%' AS "answers.data_role",
          (value LIKE 'Head of%' OR value LIKE 'VP%' OR value LIKE 'C_O') AS "answers.leader"
        FROM current_values WHERE field = 'title'

  - id: to-company
    use: sql/traverse
    with:
      entity_type: company
      query: >
        SELECT r.to_id AS identity_id, r.from_id AS parent_id
        FROM relations r WHERE r.relation = 'works_at'

  - id: rollup
    use: sql/transform
    with:
      provides: [acct.data_people, acct.data_leader]
      query: |
        SELECT r.to_id AS identity_id,
          sum(d.value) AS "acct.data_people",
          max(d.value AND l.value) AS "acct.data_leader"
        FROM relations r
        JOIN current_values d ON d.identity_id = r.from_id AND d.field = 'answers.data_role'
        JOIN current_values l ON l.identity_id = r.from_id AND l.field = 'answers.leader'
        WHERE r.relation = 'works_at'
        GROUP BY r.to_id

  - id: has-data-leader
    use: sql/filter
    with:
      query: >
        SELECT identity_id FROM current_values
        WHERE field = 'acct.data_leader' AND value = 1

group: data-led-accounts
```

This version spends nothing and sends nothing. Every step is SQL, so it runs without a key. In real use, `to-people` is a vendor traverse, such as a lead search per company, and `answers` is an AI step that reads each person's profile. The shape stays the same.

```sh
gtme run qualify.yaml
```

The [receipt](/concepts/runs-and-receipts) is similar to the following:

```
run 01MA0685NBCSCWVM61M81X00E2 — done
step             adapter        in  out  empty  cached  filtered  failed  cost  avoided
source           csv/source     0   3    -      0       -         -       $0    -
to-people        sql/traverse   3   3    -      0       -         -       $0    -
answers          sql/transform  7   7    -      0       -         -       $0    -
to-company       sql/traverse   7   7    -      0       -         -       $0    -
rollup           sql/transform  3   3    -      0       -         -       $0    -
has-data-leader  sql/filter     3   1    -      0       2         -       $0    -
group "data-led-accounts": 1 record(s) added
to-people: 3 parent(s) in, 3 out, 0 empty — 7 traversed (person), 0 already in this run
to-company: 7 parent(s) in, 7 out, 0 empty — 0 traversed (company), 7 already in this run
total: $0 spent
```

**The step back to companies finds nothing new, and that's what makes the round trip work.** `to-people` took 3 companies to 7 people. `answers` wrote two fields on each person. `to-company` followed each person's `works_at` link to a company, and every one of those companies was already in the run, because it's a source record. So all 7 links count as `already in this run`, and each coalesces into the company it started as.

`rollup` sees 3 records, the same 3 the source read. The stage ends on the companies it started with, which is why its group holds companies.

`rollup` counts data people per company and asks whether any one person is both in data and a leader. `has-data-leader` keeps the companies where that's true. Ask [`gtme query`](/reference/cli/query) what each company carries now:

```sh
gtme query --format table \
    "SELECT i.identity_key AS company,
      max(CASE WHEN v.field = 'acct.data_people' THEN v.value END) AS data_people,
      max(CASE WHEN v.field = 'acct.data_leader' THEN v.value END) AS data_leader
      FROM current_values v JOIN identities i ON i.id = v.identity_id
      WHERE v.field LIKE 'acct.%' GROUP BY 1"
```

The output is the following:

```
company      data_people  data_leader
acme.com     2            1
globex.com   0            0
initech.com  1            0
3 rows
```

Initech has a data analyst and a VP, but they're two people, so it fails. Because each question was answered on one person, the rollup can require both answers on the same person.

## The shape it replaces

**The other way keeps the people as a list on the company.** A vendor step writes the company's staff into one field, a JSON array of names and titles, and the [pipeline](/concepts/pipeline) never leaves company records. Then something has to walk that array, ask the questions once per item, and reduce the answers to a verdict on the company. No SQL step or AI step walks a list item by item, so that walk becomes a [process adapter](/concepts/adapter-tiers): code beside the pipeline.

So what? The decision moved into that code. The YAML says a company passed or didn't, and the reason is in a loop someone has to open and read. The per-person answers never reach the ledger as fields, so you can't query them, cache them, or reuse them in the next stage.

## Why

**The decision record, [ADR-069](/decisions#adr-069), makes this the third of five pipeline patterns.** Questions about people are asked on person records reached by a traverse, and the company stage starts and ends on companies. It came from reviewing a qualifier where most of the custom code existed because people were kept as a list on the company. The round trip uses `sql/traverse` as [ADR-054](/decisions#adr-054) defines it, following a relation the ledger holds and minting nothing ([SPEC §10a](/spec#10a-the-binding-tier--universal-steps--decided-adr-022027)).

What it gives up:

- The run carries every person, so an AI step on the person leg runs once per person. In the list shape, it ran once per company.
- `rollup` is cross-record. Its result applies only to the run's companies, but the join reads every answered person the ledger holds at each one, including people answered in an earlier run.
- The stage has two more steps than a filter on a list field, and both traverse queries name the relation's direction by hand.

## Where it shows up

- [Traverse a relation](/guides/traverse) writes the traverse step in each direction and reads its receipt line.
- [AI answers, SQL decides](/patterns/ai-answers-sql-decides) covers the `answers` step when a model writes it.
- [Adapters fetch, the pipeline decides](/patterns/pipeline-decides) is why `rollup` and `has-data-leader` are steps and not adapter code.
- [One pipeline, one stage](/patterns/one-stage-per-pipeline) hands `data-led-accounts` to the next stage as a [group](/concepts/groups).
- The `account-shape` [bundle](/concepts/campaign-is-a-folder) reads `works_at` in SQL across four pipelines.
