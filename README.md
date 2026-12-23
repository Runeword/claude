# claude

[Claude Code](https://github.com/anthropics/claude-code), wrapped with its configuration as a Nix flake: its settings, rules, commands and plugins (`sources/.claude`), and on its PATH the tools they call: hooks, a status line, a git allowlist, language servers and formatters.

Two of its inputs, `permeance` and `claude-sandbox`, are private repositories fetched over ssh, so building it needs access to them.

## Run it

```sh
nix run github:Runeword/claude
```

That runs `claude-launch`: claude with its profile (`~/.claude-1` unless `CLAUDE_CONFIG_DIR` says otherwise) prepared from the config, its default plugins loaded, and, on Linux, the whole process in a bubblewrap sandbox. Every argument goes to claude. `CLAUDE_PLUGINS` picks other plugins (`claude-plugins` lists them), and `CLAUDE_SANDBOX=0` starts claude unsandboxed. A launch only prepares a profile of its own: to let it manage one you already have, `touch` its `.claude-launch` marker once. The bare wrapper is `bin/claude` in the same package.

On Linux, `packages.openshell` is the same claude for OpenShell's sandboxes, where openshell-nix runs it: without comma, firebase-tools and the Playwright MCP, which a sandbox there can't use, its closure is less than half the default's, so a sandbox starts faster.

## Use it as an input

```nix
{
  inputs.claude.url = "github:Runeword/claude";
  inputs.claude.inputs.nixpkgs.follows = "nixpkgs";

  outputs = { claude, ... }: {
    # The wrapper as it is …
    packages.x86_64-linux.claude = claude.packages.x86_64-linux.default;
    # … or built with your own git behind its git shim.
    packages.x86_64-linux.claude-with-my-git = claude.lib.mkClaude {
      system = "x86_64-linux";
      git = myGit;
    };
  };
}
```

`lib.mkClaude` also takes `configPath`, a config tree to bundle instead of `./sources`, and `lefthookHooks`, the lefthook hooks whose formatters `claude-format` should find on claude's PATH.

## Edit the config live

Claude reads the config bundled into the store. Point `CLAUDE_SOURCES_ROOT` at a checkout's `sources/` to use that tree instead, with no rebuild:

```sh
CLAUDE_SOURCES_ROOT=$HOME/claude/sources claude
```

A session started inside that checkout can then edit the config it runs with, its git allowlist included: CLAUDE.md says why, and how to avoid it.

## The `/x` panel

`/x <question>` (`sources/.claude/commands/x.md`) answers with a panel of subagents: one expert per angle the question turns on and a devil's advocate, 3 to 5 in all, each searching the web from its angle. Before it answers, one more subagent opens the source behind every claim the answer will state, so a claim counts for what its source says, not for how many experts make it. A first argument from `--low` to `--max` sets the subagents' effort. A run with `--high`, three angles and a devil's advocate:

```
 you: /x --high <question>
  │
  ▼
┌──────────────────────────────────────────────────────────────────┐
│ MAIN SESSION, steps 1 to 3: sees the conversation                │
│  • takes --high off the question                                 │
│  • lists the angles: 2 to 4 experts, plus a devil's advocate     │
│  • writes one brief: the question, constraints, what's decided,  │
│    leaving its own opinion out                                   │
│  • launches them all in one message, as fresh general-purpose    │
│    subagents at effort "high"                                    │
└──┬───────────────────────────────────────────────────────────────┘
   │ the brief + one angle each, all at once
   │   ┌────────────────────────┐
   ├──►│ expert: angle A        ├──┐  step 4, each expert:
   │   └────────────────────────┘  │  • searches the web, primary
   │   ┌────────────────────────┐  │    sources first
   ├──►│ expert: angle B        ├──┤  • reports in under 300 words:
   │   └────────────────────────┘  │    principles, each with a
   │   ┌────────────────────────┐  │    source, and one
   ├──►│ expert: angle C        ├──┤    recommendation
   │   └────────────────────────┘  │
   │   ┌────────────────────────┐  │
   └──►│ devil's advocate       ├──┤
       └────────────────────────┘  │
   ┌───────────────────────────────┘ 4 reports
   ▼
┌──────────────────────────────────────────────────────────────────┐
│ MAIN SESSION, step 5                                             │
│  • lists every claim from the reports that the answer will       │
│    state, each with the source cited for it                      │
│  • sends all of them, minor ones too: a claim it doesn't send    │
│    stays out of the answer, even as unverified                   │
└──┬───────────────────────────────────────────────────────────────┘
   │ every claim + its source
   ▼
┌──────────────────────────────────────────────────────────────────┐
│ CHECKER: one more fresh subagent, launched as in step 2          │
│  • opens each source                                             │
│  • says whether it supports the claim, quoting the line          │
└──┬───────────────────────────────────────────────────────────────┘
   │ a verdict per claim
   ▼
┌──────────────────────────────────────────────────────────────────┐
│ MAIN SESSION, step 5                                             │
│   supported ────────────────────► keep it                        │
│   supported only in part ───────► cut it down to that part       │
│   not supported ────────────────► drop it                        │
│   no source, or it won't open ──► keep it, marked unverified     │
│   a claim counts for what its source says, not for how many      │
│   experts make it                                                │
└──┬───────────────────────────────────────────────────────────────┘
   ▼
┌──────────────────────────────────────────────────────────────────┐
│ MAIN SESSION, step 6: the answer                                 │
│   facts → what they agree on, with sources → where they          │
│   disagree, and why → one pick, and what would change it         │
└──┬───────────────────────────────────────────────────────────────┘
   ▼
  you
```
