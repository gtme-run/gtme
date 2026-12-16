---
name: Patterns
description: How to build a pipeline whose YAML and SQL say why a record passed, with adapters that only fetch and send
for: "You can write a pipeline that runs, and you want one the next reader can follow without opening an adapter's code."
learn:
  - "where a decision belongs: in the pipeline's SQL, not in an adapter"
  - "how to judge a company by its people and still end on companies"
  - "when a vendor call belongs in the registry"
  - "where one pipeline should stop and the next begin"
order: 4
roles: [builder, extender, agent]
links:
  - to: /patterns/pipeline-decides
    type: relates-to
    description: The rule the other four follow; adapters fetch and send, and every decision is a SQL step
  - to: /patterns/ai-answers-sql-decides
    type: relates-to
    description: A model step writes answers as fields, and SQL decides on them
  - to: /patterns/roll-up-in-sql
    type: relates-to
    description: Judge people on person records, then roll their answers up to the company in SQL
  - to: /patterns/one-endpoint-one-binding
    type: relates-to
    description: A vendor call that maps to one API endpoint is a registry binding
  - to: /patterns/one-stage-per-pipeline
    type: relates-to
    description: One pipeline does one stage and hands off through a group
  - to: /decisions#adr-069
    type: decided-by
    description: The decision that set these five patterns
---

# Patterns

Each page is one way to build a [pipeline](/concepts/pipeline) so the file says why a record passed. Concepts explain how gtme works; these pages say how to build with it. All five come from one decision, [ADR-069](/decisions#adr-069).

**The logic is YAML and SQL.** [Adapters fetch, the pipeline decides](/patterns/pipeline-decides) is the rule the rest follow. An [adapter](/concepts/adapter-tiers) gets data from a vendor or sends to one, and every filter, score, and pick is a `sql/filter` or `sql/transform` step. [AI answers, SQL decides](/patterns/ai-answers-sql-decides) applies it to model steps.

**Judge the record the question is about.** [Judge each record and roll up in SQL](/patterns/roll-up-in-sql) keeps or drops companies by the people who work there, and the run still starts and ends on companies.

**Shape the files around the rule.** [One endpoint, one binding](/patterns/one-endpoint-one-binding) says when a vendor call belongs in the registry. [One pipeline, one stage](/patterns/one-stage-per-pipeline) says where one pipeline should stop and the next begin.

Each page runs its own example on a scratch [ledger](/concepts/ledger), and none needs a key.
