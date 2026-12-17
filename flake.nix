{
  description = "Base API Go";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  outputs = { self, nixpkgs }:
  let
    system = "x86_64-linux";
		pkgs = import nixpkgs {
		  inherit system;
		  config.allowUnfree = true;
		};
  in {
   devShells.${system}.default = pkgs.mkShell {
      packages = [
        pkgs.git
        pkgs.pre-commit
        pkgs.gitleaks
        pkgs.go
        pkgs.golangci-lint
        pkgs.go-migrate
        pkgs.just
      ];
      shellHook = ''
        if [ -d .git ]; then
          pre-commit install -f --install-hooks --hook-type pre-commit --hook-type commit-msg > /dev/null
        fi
      '';
    };
  };
}