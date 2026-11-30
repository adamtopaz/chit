{
  description = "chit: connects coding agents with each other and with you";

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
          version = "2.0.0-dev";
          # Only the Go program; the hub in hub/ deploys to Cloudflare separately.
          src = nixpkgs.lib.fileset.toSource {
            root = ./.;
            fileset = nixpkgs.lib.fileset.fileFilter (f: f.hasExt "go" || f.name == "go.mod" || f.name == "go.sum") ./.;
          };
          vendorHash = "sha256-1ckWAhiyEgGgIk/9Y/bgj4msc4eNVpsRgyIpxK8hDks=";
          # Static, so it can be copied into containers.
          env.CGO_ENABLED = 0;
          ldflags = [ "-s" "-w" ];
          meta = {
            mainProgram = "chit";
            license = nixpkgs.lib.licenses.asl20;
          };
        };
        default = chit;
      });

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          # wrangler from nixpkgs runs the hub locally on NixOS, where the npm
          # package's prebuilt workerd can't run.
          packages = [ pkgs.go pkgs.gopls pkgs.nodejs pkgs.wrangler ];
        };
      });

      nixosModules.default = import ./module.nix self;
    };
}
