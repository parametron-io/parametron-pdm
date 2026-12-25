{
  description = "Parametron PDM development environment";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs = { self, nixpkgs }:
    let
      system = "x86_64-linux";
      pkgs = import nixpkgs { inherit system; };
    in
    {
      devShells.${system}.default = pkgs.mkShell {
        packages = [
          pkgs.go_1_26
          pkgs.gcc
          pkgs.python3
          pkgs.git
        ];

        shellHook = ''
          echo "Parametron PDM dev shell"
          echo "Go: $(go version)"
          echo "Python: $(python3 --version)"
          echo "Git: $(git --version)"
        '';
      };
    };
}
