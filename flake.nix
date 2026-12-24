{
  description = "raidho: a private LLM router with a usage ledger";

  inputs.nixpkgs.url = "github:nixos/nixpkgs/nixos-unstable";

  outputs =
    { self, nixpkgs }:
    let
      inherit (nixpkgs) lib;
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
      ];
      forAllSystems = f: lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      packages = forAllSystems (pkgs: rec {
        raidho = pkgs.callPackage ./nix/package.nix { };
        default = raidho;
      });

      nixosModules.default = import ./nix/module.nix self;

      formatter = forAllSystems (
        pkgs:
        pkgs.writeShellApplication {
          name = "raidho-fmt";
          runtimeInputs = [
            pkgs.gofumpt
            pkgs.nixfmt
          ];
          text = ''
            if [ "$#" -gt 0 ]; then
              for p in "$@"; do
                case "$p" in
                  *.go) gofumpt -w "$p" ;;
                  *.nix) nixfmt "$p" ;;
                esac
              done
            else
              gofumpt -w .
              find . -name '*.nix' -not -path './.git/*' -exec nixfmt {} +
            fi
          '';
        }
      );

      checks = forAllSystems (
        pkgs:
        let
          inherit (pkgs.stdenv.hostPlatform) system;
          package = self.packages.${system}.raidho;
        in
        {
          inherit package;

          # Full Go test suite with race detector + go vet, reusing package's vendored modules.
          tests = package.overrideAttrs (old: {
            name = "${old.pname}-tests";
            buildPhase = ''
              runHook preBuild
              export CGO_ENABLED=1
              go vet ./...
              go test -race -count=1 ./...
              runHook postBuild
            '';
            doCheck = false;
            installPhase = "touch $out";
            fixupPhase = ":";
          });
        }
        // lib.optionalAttrs (system == "x86_64-linux") {
          format =
            pkgs.runCommand "raidho-format"
              {
                nativeBuildInputs = [
                  pkgs.gofumpt
                  pkgs.nixfmt
                ];
              }
              ''
                cd ${self}
                bad=$(gofumpt -l .)
                if [ -n "$bad" ]; then
                  echo "gofumpt needed on:" >&2
                  echo "$bad" >&2
                  exit 1
                fi
                find . -name '*.nix' -exec nixfmt --check {} +
                touch $out
              '';

          web =
            pkgs.runCommand "raidho-web"
              {
                nativeBuildInputs = [ pkgs.nodejs ];
              }
              ''
                for f in ${self}/internal/web/assets/js/*.js; do
                  node --check "$f"
                done
                node ${./nix/web-check.mjs} ${self}/internal/web/assets/js
                touch $out
              '';

          vm = import ./nix/vm-test.nix { inherit pkgs self; };
        }
      );

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [
            pkgs.go
            pkgs.gopls
            pkgs.gofumpt
            pkgs.nixfmt
            pkgs.nodejs
            pkgs.sqlite-interactive
          ];
        };
      });
    };
}
