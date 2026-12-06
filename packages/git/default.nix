# git-shim and git-allowlist-hook: the git guard that wrapper.nix puts first on
# claude's PATH, and the PreToolUse hook settings.json runs on each Bash
# command. One Go module, so that both enforce one copy of the allowlist,
# internal/policy, which each build tests too.
{
  pkgs,
  # The git the shim runs once a command passes the allowlist.
  realGit ? "${pkgs.git}/bin/git",
}:
let
  # dir is the binary's main package; go names the binary after it, and
  # postInstall renames it to bin.
  gitTool =
    pname: dir: bin: ldflags:
    pkgs.buildGoModule {
      inherit pname;
      version = "0.1.0";
      src = ./.;
      vendorHash = "sha256-PTDoBIcjAOkc3PbCv7DC9MFZasXiVxixTMtb5I9YFCc=";
      subPackages = [
        dir
        "internal/policy"
      ];
      ldflags = [
        "-s"
        "-w"
      ]
      ++ ldflags;
      postInstall = ''
        mv $out/bin/${dir} $out/bin/${bin}
      '';
      meta.mainProgram = bin;
    };
in
{
  # A binary named `git` that enforces the allowlist, then execs realGit. Named
  # `git` so that, first on claude's PATH, it is what every git lookup there
  # resolves to; it goes on that PATH alone, never on the interactive one.
  git-shim = gitTool "git-shim" "shim" "git" [
    "-X"
    "main.realGit=${realGit}"
  ];
  git-allowlist-hook = gitTool "git-allowlist-hook" "allowlist-hook" "git-allowlist-hook" [ ];
}
