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
          version = (builtins.fromJSON (builtins.readFile ./version.json)).version;
          # Only the Go program (and the README, which it gives agents to
          # read); the hub in hub/ deploys to Cloudflare separately.
          src = nixpkgs.lib.fileset.toSource {
            root = ./.;
            fileset = nixpkgs.lib.fileset.fileFilter (f: f.hasExt "go" || f.name == "go.mod" || f.name == "go.sum" || f.name == "version.json" || f.name == "README.md") ./.;
          };
          vendorHash = "sha256-CvPUeED7FVOwV1rUQHiVr1P4Z1eWC51CuQqLKG4Ise0=";
          # Static, so it can be copied into containers.
          env.CGO_ENABLED = 0;
          ldflags = [ "-s" "-w" "-X main.commit=${self.shortRev or self.dirtyShortRev or ""}" ];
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
