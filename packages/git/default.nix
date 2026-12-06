# git-shim and git-allowlist-hook: the git guard that wrapper.nix puts first on
# claude's PATH, and the PreToolUse hook settings.json runs on each Bash
# command. One Go module, so that both enforce one copy of the allowlist,
# internal/policy, which each build tests too.
{
  pkgs,
  # The git the shim runs once a command passes the allowlist.
  realGit ? "${pkgs.git}/bin/git",
  # The subcommands both binaries allow on top of their defaults, compiled in,
  # so that nothing at run time can widen them. The build fails on an entry
  # the binaries refuse (package policy's SetExtras) or that git doesn't have.
  allow ? [ ],
}:
let
  inherit (pkgs) lib;
  # Only subcommand names reach -ldflags, where a space would start a flag of
  # its own (-X main.realGit=…).
  notNames = builtins.filter (
    sub: !builtins.isString sub || builtins.match "[a-z][a-z0-9-]*" sub == null
  ) allow;
  extras =
    if notNames != [ ] then
      throw "packages/git: not a git subcommand name in allow: ${builtins.toJSON (builtins.head notNames)}"
    else
      lib.concatStringsSep "," allow;
  # dir is the binary's main package; go names the binary after it, and
  # postInstall renames it to bin. installCheck runs the binary on its list.
  gitTool =
    pname: dir: bin: ldflags: installCheck:
    pkgs.buildGoModule {
      inherit pname;
      version = "0.1.0";
      src = ./.;
      vendorHash = "sha256-AI5r/s5q8nX2tw5r3hnuQd/NYsijOJ0pM0JHcytkVdc=";
      subPackages = [
        dir
        "internal/policy"
      ];
      ldflags = [
        "-s"
        "-w"
        "-X"
        "main.extras=${extras}"
      ]
      ++ ldflags;
      postInstall = ''
        mv $out/bin/${dir} $out/bin/${bin}
      '';
      doInstallCheck = true;
      installCheckPhase = ''
        runHook preInstallCheck
        ${installCheck}
        runHook postInstallCheck
      '';
      meta.mainProgram = bin;
    };
in
{
  # A binary named `git` that enforces the allowlist, then execs realGit. Named
  # `git` so that, first on claude's PATH, it is what every git lookup there
  # resolves to; it goes on that PATH alone, never on the interactive one.
  git-shim =
    gitTool "git-shim" "shim" "git"
      [
        "-X"
        "main.realGit=${realGit}"
      ]
      ''
        # Each extra is a subcommand this git has, so a misspelt one fails here.
        execPath=$(${realGit} --exec-path)
        for sub in ${lib.escapeShellArgs allow}; do
          if [ ! -x "$execPath/git-$sub" ]; then
            echo "git-shim: $sub, in the allowlist, is no subcommand of $(${realGit} --version)" >&2
            exit 1
          fi
        done
        # The shim takes its list and runs git; it exits 128 on a list it refuses.
        $out/bin/git version > /dev/null
      '';
  git-allowlist-hook = gitTool "git-allowlist-hook" "allowlist-hook" "git-allowlist-hook" [ ] ''
    # The hook takes its list and prints what it allows; it exits 1 on a
    # list it refuses.
    $out/bin/git-allowlist-hook --list > /dev/null
  '';
}
