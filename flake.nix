{
  description = "ace-lab — Pure-Go headless evidence-first multi-project orchestrator for BYO ACP engines";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs =
    { self, nixpkgs }:
    let
      forAllSystems = nixpkgs.lib.genAttrs [
        "x86_64-linux"
        "aarch64-linux"
      ];
      pkgsFor = system: nixpkgs.legacyPackages.${system};
    in
    {
      nixosModules.default = import ./nix/module.nix;

      packages = forAllSystems (system: {
        default = (pkgsFor system).callPackage ./package.nix { };
      });

      devShells = forAllSystems (
        system:
        let
          pkgs = pkgsFor system;
        in
        {
          default = pkgs.mkShell {
            packages = with pkgs; [
              go
              gcc
              git
              sqlite
              nodejs
              typescript
              gopls
              golangci-lint
            ];
          };
        }
      );

      checks = forAllSystems (
        system:
        let
          pkgs = pkgsFor system;
          aceLab = pkgs.callPackage ./package.nix { };
        in
        {
          test = aceLab.overrideAttrs (old: {
            pname = "ace-lab-check-test";
            env = (old.env or { }) // {
              CGO_ENABLED = "1";
              ACE_REQUIRE_NODE = "1";
            };
            nativeCheckInputs = (old.nativeCheckInputs or [ ]) ++ [
              pkgs.git
              pkgs.nodejs
              pkgs.typescript
              pkgs.python3
              pkgs.curl
            ];
            buildPhase = "true";
            doCheck = true;
            checkPhase = ''
              runHook preCheck
              export HOME="$(mktemp -d)" GOCACHE="$(mktemp -d)"
              export XDG_CONFIG_HOME="$HOME/cfg" XDG_DATA_HOME="$HOME/data" XDG_RUNTIME_DIR="$HOME/run"
              mkdir -p "$XDG_RUNTIME_DIR" && chmod 0700 "$XDG_RUNTIME_DIR"
              git config --global user.email "ci@ace-lab.local"
              git config --global user.name "ace-lab-ci"
              export GOFLAGS="''${GOFLAGS//-trimpath/}"
              export GOROOT="$(go env GOROOT)"
              go test -race -count=1 -shuffle=on -timeout=300s ./...
              runHook postCheck
            '';
            installPhase = "touch $out";
          });

          vet = aceLab.overrideAttrs (old: {
            pname = "ace-lab-check-vet";
            buildPhase = "true";
            doCheck = true;
            checkPhase = ''
              runHook preCheck
              export HOME="$(mktemp -d)" GOCACHE="$(mktemp -d)"
              go vet ./...
              runHook postCheck
            '';
            installPhase = "touch $out";
          });

          fmt = pkgs.runCommand "ace-lab-check-fmt" { nativeBuildInputs = [ pkgs.go ]; } ''
            cd ${self}
            UNFMT="$(gofmt -l .)"
            if [ -n "$UNFMT" ]; then
              echo "ERROR: Unformatted Go files:" >&2
              echo "$UNFMT" >&2
              exit 1
            fi
            touch $out
          '';

          check-config = pkgs.runCommand "ace-lab-check-config" { } ''
            export HOME="$(mktemp -d)"
            export XDG_CONFIG_HOME="$HOME/cfg" XDG_DATA_HOME="$HOME/data" XDG_RUNTIME_DIR="$HOME/run"
            mkdir -p "$XDG_CONFIG_HOME" "$XDG_DATA_HOME" "$XDG_RUNTIME_DIR"
            chmod 0700 "$XDG_RUNTIME_DIR"

            ${aceLab}/bin/ace-lab check-config --config-dir ${self}/examples
            checked_profiles=0
            for p in ${self}/profiles/*; do
              if [ -d "$p" ]; then
                checked_profiles=$((checked_profiles + 1))
                ${aceLab}/bin/ace-lab check-config --config-dir "$p" --base-models-dir ${self}/examples/models
                if [ -d "$p/ext-plugins" ]; then
                  ${aceLab}/bin/ace-lab check-config --config-dir "$p" --base-models-dir ${self}/examples/models --plugin-dir "$p/ext-plugins"
                  for ep in "$p/ext-plugins"/*; do
                    if [ -f "$ep/plugin.toml" ]; then
                      ${aceLab}/bin/ace-lab check-config --config-dir "$p" --base-models-dir ${self}/examples/models --plugin-dir "$ep"
                    fi
                  done
                fi
              fi
            done
            if [ "$checked_profiles" -lt 1 ]; then
              echo "ERROR: expected at least 1 profile directory under ${self}/profiles/*" >&2
              exit 1
            fi

            fail_fixture() {
              local label="$1"
              shift
              local rc=0
              ${aceLab}/bin/ace-lab check-config "$@" >"$HOME/out" 2>"$HOME/err" || rc=$?
              if [ "$rc" -ne 1 ] || [ ! -s "$HOME/err" ]; then
                echo "ERROR: expected invalid fixture $label to fail with exit 1 and non-empty stderr, got rc=$rc" >&2
                cat "$HOME/out" >&2
                cat "$HOME/err" >&2
                exit 1
              fi
              echo "OK invalid fixture rejected (rc=1): $label"
            }

            for f in ${self}/tests/config-invalid/*; do
              name="$(basename "$f")"
              work="$HOME/bad-$name"
              cp -r ${self}/examples "$work"
              chmod -R u+w "$work"
              case "$name" in
                *-config.toml)
                  cp "$f" "$work/config.toml"
                  fail_fixture "$name" --config-dir "$work"
                  ;;
                *-routing.toml)
                  cp "$f" "$work/routing.toml"
                  fail_fixture "$name" --config-dir "$work"
                  ;;
                *-project.toml)
                  fail_fixture "$name" --config-dir ${self}/examples --project-toml "$f"
                  ;;
                *-model.toml)
                  cp "$f" "$work/models/$name"
                  fail_fixture "$name" --config-dir "$work"
                  ;;
                depth3-model)
                  cp "$f"/*.toml "$work/models/"
                  fail_fixture "$name" --config-dir "$work"
                  ;;
                *-recipe.toml)
                  mkdir -p "$work/recipes"
                  cp "$f" "$work/recipes/$name"
                  fail_fixture "$name" --config-dir ${self}/examples --recipes-dir "$work/recipes"
                  ;;
                *)
                  echo "ERROR: unrecognized invalid fixture $name" >&2
                  exit 1
                  ;;
              esac
            done
            touch $out
          '';

          static = aceLab.overrideAttrs (old: {
            pname = "ace-lab-check-static";
            env = (old.env or { }) // {
              ACE_REQUIRE_NODE = "1";
            };
            nativeCheckInputs = (old.nativeCheckInputs or [ ]) ++ [
              pkgs.nodejs
              pkgs.typescript
              pkgs.binutils-unwrapped
            ];
            buildPhase = "true";
            doCheck = true;
            checkPhase = ''
              runHook preCheck
              export HOME="$(mktemp -d)" GOCACHE="$(mktemp -d)"
              export GOFLAGS="''${GOFLAGS//-trimpath/}"
              export GOROOT="$(go env GOROOT)"
              test -x ${aceLab}/bin/ace-lab
              elf_prog="$(readelf -l ${aceLab}/bin/ace-lab)"
              if printf '%s\n' "$elf_prog" | grep -q 'INTERP'; then
                echo "ERROR: ${aceLab}/bin/ace-lab contains ELF INTERP (dynamically linked)" >&2
                exit 1
              fi
              elf_dyn="$(readelf -d ${aceLab}/bin/ace-lab)"
              if printf '%s\n' "$elf_dyn" | grep -q 'NEEDED'; then
                echo "ERROR: ${aceLab}/bin/ace-lab contains dynamic NEEDED entries" >&2
                exit 1
              fi
              test ! -e ${aceLab}/bin/ace-fake-acp
              test -L ${aceLab}/bin/ace-ctl && test -L ${aceLab}/bin/ace-migrate
              for js in internal/web/static/js/*.js internal/web/static/app.js; do
                node --check "$js"
              done
              tsc --project internal/web/tsconfig.json --noEmit
              go test -count=1 -run 'TestEmbeddedSPAStaticIntegrityWCAGAndZeroHostLeakage|TestPartIZeroPartIILeakageASTAndTextScan|TestNoSwallowedErrorsAST' ./internal/web ./internal/config
              runHook postCheck
            '';
            installPhase = "touch $out";
          });
        }
      );
    };
}
