{ treefmtWrapper }:
let
  # Keep the -text payloads in .gitattributes byte-exact through commit too.
  textHygiene = {
    enable = true;
    excludes = [
      "^internal/catalog/codexdata/([^/]*[.]json|LICENSE|NOTICE)$"
      "^internal/usage/pricing/modelsdevdata/([^/]*[.]json|LICENSE)$"
      "^internal/usage/reportcli/windowszonesdata/([^/]*[.]json|LICENSE|windowsZones[.]xml)$"
      "(^|/)testdata/.*[.](json|jsonl|sse)$"
    ];
  };
in
{
  # Format everything via treefmt on commit.
  treefmt = {
    enable = true;
    packageOverrides.treefmt = treefmtWrapper;
  };

  # File hygiene for everything treefmt doesn't format (Markdown, config, ...).
  check-merge-conflicts.enable = true;
  trim-trailing-whitespace = textHygiene;
  end-of-file-fixer = textHygiene;
  mixed-line-endings = textHygiene // {
    args = [ "--fix=lf" ];
  };

  # This project handles GitHub tokens and managed API tokens; a credential
  # committed by accident is the worst-case bug. Keep this on from day one.
  detect-private-keys.enable = true;

  # Enforce Conventional Commits (runs at the commit-msg stage).
  convco.enable = true;
}
