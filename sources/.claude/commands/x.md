---
description: Ask a panel of 3 to 5 independent expert subagents, check the sources they cite, then answer with the principles they agree on and one pick
argument-hint: "[--low|--medium|--high|--xhigh|--max] <question>"
disable-model-invocation: true
---

Run an expert panel on this question: $ARGUMENTS

If that starts with an effort flag (--low, --medium, --high, --xhigh or
--max), take the flag off the question and use it in step 2. If no question
is given, use the open question in this conversation.

1. First list the angles the question turns on: each a field or concern
   whose experts would cite different sources or weigh a different risk.
   The panel is one expert per angle plus one devil's advocate, 3 to 5 in
   all: with fewer than two angles, look again; with more than four, keep
   the four the pick depends on most. Don't merge angles to keep the count
   down: the user asked for this panel, so its size is not a cost to cut.
2. Launch them all as fresh general-purpose subagents in one message, so
   they run in parallel, at the flag's effort level if one was given. Not
   forks: a fork starts with this conversation and echoes it.
3. Give each the same brief: the question, the constraints, and what this
   conversation already decided. A subagent sees no conversation and no
   memory, so the brief carries everything. Leave your own opinion out.
4. Each expert looks up what experts in its field recommend, with a web
   search, primary sources first: official docs, standards, well-known tools
   and books. It reports in under 300 words: the main principles, each with a
   named source, then one recommendation for this case.
5. When all are back, list every claim from their reports that your answer
   will state, each with the source cited for it. Hand them to one more
   subagent, launched as in step 2, which opens each source and says
   whether it supports the claim, quoting the line that does. Send all of
   them, minor ones too: a claim you didn't send doesn't go in the answer,
   not even as unverified. Drop a claim its source doesn't support or
   doesn't mention, and cut one it supports only in part down to that
   part. Mark a claim whose source couldn't be opened, or that has none, as
   unverified. Experts running on one model share its mistakes, so a claim
   counts for what its source says, not for how many of them make it.
6. Then answer with:
   - the facts the question turns on, such as what each option is and how
     they differ;
   - the principles they agree on, each with its source;
   - where they disagree, and why;
   - one clear pick for this case, as its own last part. If it depends on
     something the question doesn't say, pick for the likeliest case and say
     what would change it.

Use plain words. Don't give a new list of options.
