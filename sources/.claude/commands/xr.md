---
description: Run /code-review on the whole repository, every tracked file, not just the diff, and report every finding
argument-hint: "[medium|high|xhigh|max] [--fix] [--max-findings <n>|all|default]"
disable-model-invocation: true
---

Run the code-review skill on the whole repository, with these arguments: $ARGUMENTS

If an argument is anything but medium, high, xhigh, max, `--fix` or
`--max-findings <n>|all|default`, say that /xr takes only those and stop.

Call the Skill tool with skill `code-review` and args made of, in this order:

1. the level given, if there is one (with none, the review runs at this
   session's effort);
2. this target, word for word: `. — the whole repository: every tracked file
   (git ls-files :/), read in full as it is now, not a diff; there is no base
   to compare against`;
3. the other arguments, plus `--max-findings all` if they don't include
   `--max-findings`.
