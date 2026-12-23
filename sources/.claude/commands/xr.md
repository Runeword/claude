---
description: Run /code-review on every tracked file of the repository, or of the paths or subject given, not just the diff, and report every finding
argument-hint: "[medium|high|xhigh|max] [--fix] [--max-findings <n>|all|default] [<path>…|<subject>]"
disable-model-invocation: true
---

Run the code-review skill on the whole repository, or the part of it
named, with these arguments: $ARGUMENTS

Besides a level (medium, high, xhigh or max) and the flags `--fix` and
`--max-findings <n>|all|default`, other words are the scope: paths, or a
subject, whose tracked files you list first and take as the paths. If an
argument is low, ultra or another flag, say that /xr doesn't take it and
stop.

Call the Skill tool with skill `code-review` and args made of, in this order:

1. the level given, if there is one (with none, the review runs at this
   session's effort);
2. this target, word for word: `. — the whole repository: every tracked
   file (git ls-files :/)`, or with a scope, `<paths> — every tracked file
   under them`, then `, read in full as it is now, not a diff; there is no
   base to compare against`;
3. the flags given, plus `--max-findings all` if they don't include
   `--max-findings`.
