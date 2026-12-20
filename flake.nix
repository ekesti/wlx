{
  description = "wlx - CGO-free dual-backend Wayland client and DMA-BUF presentation stack for Go";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    { self, nixpkgs }:
    let
      devSystems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
      ];
      forDevSystems = nixpkgs.lib.genAttrs devSystems;
    in
    {
      devShells = forDevSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
        in
        {
          default = pkgs.mkShell (
            {
              packages =
                with pkgs;
                [
                  go_1_27
                  gotools
                  golangci-lint
                  gopls
                  nixpkgs-fmt
                  bun
                ]
                ++ pkgs.lib.optionals pkgs.stdenv.hostPlatform.isLinux [
                  wayland
                  wayland-protocols
                  wlr-protocols
                  wayland-scanner
                  vulkan-loader
                  vulkan-validation-layers
                  libdrm
                ];

              GOTOOLCHAIN = "go1.27.3+auto";
              CGO_ENABLED = "0";
            }
            // pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
              WAYLAND_PROTOCOLS_DIR = "${pkgs.wayland-protocols}/share/wayland-protocols";
              WLR_PROTOCOLS_DIR = "${pkgs.wlr-protocols}/share/wlr-protocols";
              WAYLAND_XML = "${pkgs.wayland-scanner}/share/wayland/wayland.xml";
              VK_LAYER_PATH = "${pkgs.vulkan-validation-layers}/share/vulkan/explicit_layer.d";
              LD_LIBRARY_PATH = pkgs.lib.makeLibraryPath [
                pkgs.wayland
                pkgs.vulkan-loader
                pkgs.vulkan-validation-layers
                pkgs.libdrm
              ];
            }
          );
        }
      );

      formatter = forDevSystems (system: nixpkgs.legacyPackages.${system}.nixfmt-tree);
    };
}
