{
  description = "Run Anthropic Messages API and OpenAI Responses API off GitHub Copilot";

  inputs = {
    nixpkgs.url = "github:nixos/nixpkgs/nixos-unstable";

    treefmt-nix = {
      url = "github:numtide/treefmt-nix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    git-hooks = {
      url = "github:cachix/git-hooks.nix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    {
      self,
      nixpkgs,
      treefmt-nix,
      git-hooks,
      ...
    }:
    let
      # Nix dev/build hosts. The Windows release targets are Go cross-compile
      # outputs (GOOS/GOARCH), not Nix systems, so they don't belong here.
      supportedSystems = [
        "x86_64-linux"
        "aarch64-darwin"
      ];
      forSupportedSystems = nixpkgs.lib.genAttrs supportedSystems;
      pkgsFor = forSupportedSystems (system: import nixpkgs { inherit system; });

      # go.mod selects the series; flake.lock selects the patch.
      goSeries =
        let
          lines = nixpkgs.lib.splitString "\n" (builtins.readFile ./go.mod);
          matchGo = builtins.match "[[:space:]]*go[[:space:]]+([0-9]+[.][0-9]+)([.][0-9]+)?[[:space:]]*(//.*)?";
          invalid = throw "Missing or invalid go directive in go.mod";
          directive = nixpkgs.lib.findFirst (m: m != null) invalid (map matchGo lines);
        in
        builtins.head directive;
      goAttr = "go_${builtins.replaceStrings [ "." ] [ "_" ] goSeries}";
      goFor = forSupportedSystems (
        system:
        pkgsFor.${system}.${goAttr}
          or (throw "go.mod requires Go ${goSeries}, but locked nixpkgs does not provide ${goAttr}")
      );

      treefmtEval = forSupportedSystems (
        system:
        treefmt-nix.lib.evalModule pkgsFor.${system} {
          imports = [ ./treefmt.nix ];
          programs.gofmt.package = goFor.${system};
        }
      );

      gitHooksCheck = forSupportedSystems (
        system:
        git-hooks.lib.${system}.run {
          src = ./.;
          hooks = import ./git-hooks.nix {
            treefmtWrapper = treefmtEval.${system}.config.build.wrapper;
          };
        }
      );

      # Version metadata is sourced deterministically from flake attributes (not
      # impure date/VCS calls), so the build stays reproducible. shortRev is
      # absent on a dirty tree, hence the "dirty" fallback.
      commit = self.shortRev or "dirty";
      date = self.lastModifiedDate or "unknown";

      copilotdFor = forSupportedSystems (
        system:
        let
          pkgs = pkgsFor.${system};
        in
        (pkgs.buildGoModule.override { go = goFor.${system}; }) {
          pname = "copilotd";
          version = commit;
          src = ./.;
          # Non-vendored: go.mod/go.sum are the source of truth; a single
          # vendorHash covers the whole fetched dependency set. It changes only
          # when dependencies change.
          vendorHash = "sha256-vkuLVguJnbniPbAg99br0iUV85gKtlTOmFkojtUdiEE=";

          # CGO off -> a truly static binary on Linux. On Darwin, Go always links
          # libSystem (Apple ships no fully-static binaries), so the aarch64-darwin
          # artifact is self-contained except for libSystem. The "single static
          # binary" claim is Linux-precise.
          env.CGO_ENABLED = "0";

          ldflags = [
            "-s"
            "-w"
            # Version is deliberately left at its "dev" default (§8): release
            # binaries are stamped from the pushed tag by
            # .github/workflows/release.yml, which a flake build cannot see.
            # Only Commit and Date are sourced from the flake, so the build
            # stays reproducible.
            "-X github.com/ningw42/copilotd/internal/build.Commit=${commit}"
            "-X github.com/ningw42/copilotd/internal/build.Date=${date}"
          ];

          # doCheck defaults to true, so `go test ./...` runs in the checkPhase
          # during the package build (and therefore under `nix flake check`).

          meta = {
            description = "Run Anthropic Messages API and OpenAI Responses API off GitHub Copilot";
            mainProgram = "copilotd";
          };
        }
      );
    in
    {
      formatter = forSupportedSystems (system: treefmtEval.${system}.config.build.wrapper);

      packages = forSupportedSystems (system: {
        default = copilotdFor.${system};
      });

      # `nix run` launches the binary.
      apps = forSupportedSystems (system: {
        default = {
          type = "app";
          program = "${copilotdFor.${system}}/bin/copilotd";
          meta.description = "Run the copilotd binary";
        };
      });

      checks = forSupportedSystems (system: {
        formatting = treefmtEval.${system}.config.build.check self;
        pre-commit-check = gitHooksCheck.${system};
        # Building the package compiles it and runs the test suite via its
        # checkPhase, so `nix flake check` gives local verification without CI.
        package = copilotdFor.${system};
      });

      # devShell: Go toolchain (pinned) + the treefmt formatter.
      # shellHook installs the git pre-commit hooks via git-hooks.nix.
      # Run `nix develop` once to install hooks; re-run after input or hook changes.
      devShells = forSupportedSystems (
        system:
        let
          pkgs = pkgsFor.${system};
        in
        {
          default = pkgs.mkShell {
            name = "copilotd";
            # Like buildGoModule, don't download a different toolchain at runtime.
            GOTOOLCHAIN = "local";
            inherit (gitHooksCheck.${system}) shellHook;
            buildInputs = gitHooksCheck.${system}.enabledPackages;
            packages = [
              goFor.${system}
              pkgs.gopls
              treefmtEval.${system}.config.build.wrapper
            ]
            ++ (builtins.attrValues treefmtEval.${system}.config.build.programs);
          };
        }
      );
    };
}
