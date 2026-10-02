{
  description = "chit: minimal messaging for coding agents";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin" ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      packages = forAllSystems (pkgs: rec {
        chit = pkgs.buildGoModule {
          pname = "chit";
          version = "0.1.0";
          src = ./.;
          vendorHash = "sha256-7IC/p5GlD2EZkDXQzkaZ7E19S/ABKEBsg68vt8pykis=";
          # Pure-Go SQLite, so the binary is static and can be copied into containers.
          env.CGO_ENABLED = 0;
          ldflags = [ "-s" "-w" ];
          # The agent skill, which programs.chit installs for Claude Code and Codex.
          postInstall = ''
            install -Dm644 skills/chit/SKILL.md $out/share/chit/skills/chit/SKILL.md
          '';
          meta = {
            mainProgram = "chit";
            license = nixpkgs.lib.licenses.asl20;
          };
        };
        default = chit;
      });

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [ pkgs.go pkgs.gopls pkgs.sqlite ];
        };
      });

      nixosModules.default = import ./module.nix self;
    };
}
