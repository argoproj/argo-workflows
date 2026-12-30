# NOTE: all dependencies changed here must also be changed in the Makefile.

{
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
    flake-parts = { url = "github:hercules-ci/flake-parts"; inputs.nixpkgs-lib.follows = "nixpkgs"; };
    devenv = {
      url = "github:cachix/devenv/v2.1.2";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    nix-filter.url = "github:numtide/nix-filter";
    gomod2nix = {
      url = "github:nix-community/gomod2nix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    treefmt-nix.url = "github:numtide/treefmt-nix";
    rust-overlay.url = "github:oxalica/rust-overlay";
    rust-overlay.inputs.nixpkgs.follows = "nixpkgs";
  };

  outputs = inputs:
    inputs.flake-parts.lib.mkFlake { inherit inputs; } {
      systems = [ "x86_64-linux" "x86_64-darwin" "aarch64-linux" "aarch64-darwin" ];
      imports = [ inputs.treefmt-nix.flakeModule ];
      perSystem = { pkgs, lib, config, system, ... }:
        let
          argoConfig = import ./conf.nix;
          myyarn = pkgs.yarn.override { inherit nodejs; };
          filter = inputs.nix-filter.lib;
          # The Makefile and CI read these with sed: keep each as `name = "version";` on one line.
          toolVersions = {
            # renovate: datasource=github-releases depName=kitproj/kubeauto
            kubeauto = "0.0.7";
            # renovate: datasource=go depName=github.com/vektra/mockery/v3
            mockery = "3.8.1";
            # renovate: datasource=go depName=sigs.k8s.io/controller-tools
            controllerTools = "0.23.0";
            # renovate: datasource=go depName=k8s.io/code-generator
            codeGenerator = "0.38.0";
            # renovate: datasource=go depName=google.golang.org/protobuf
            protocGenGo = "1.36.12";
            # renovate: datasource=go depName=google.golang.org/grpc/cmd/protoc-gen-go-grpc
            protocGenGoGrpc = "1.6.2";
            # renovate: datasource=go depName=github.com/grpc-ecosystem/grpc-gateway/v2
            grpcGateway = "2.35.0";
            kubeOpenapi = "0.0.0-20260821135717-be32def86098";
            # renovate: datasource=go depName=github.com/go-swagger/go-swagger
            goSwagger = "0.33.1";
            # renovate: datasource=go depName=golang.org/x/tools
            goimports = "0.35.0";
            # renovate: datasource=go depName=gotest.tools/gotestsum
            gotestsum = "1.12.3";
            # renovate: datasource=go depName=github.com/bufbuild/buf
            buf = "1.65.0";
            # renovate: datasource=go depName=github.com/mattn/goreman
            goreman = "0.3.11";
            # renovate: datasource=go depName=github.com/stern/stern
            stern = "1.25.0";
            # renovate: datasource=github-releases depName=kaplanelad/snipdoc
            snipdoc = "0.1.12";
            # renovate: datasource=go depName=github.com/golangci/golangci-lint/v2
            golangciLint = "2.15.0";
            # renovate: datasource=github-releases depName=crate-ci/typos
            typos = "1.47.0";
            # renovate: datasource=github-releases depName=k3d-io/k3d
            k3d = "5.9.0";
            # renovate: datasource=npm depName=markdownlint-cli
            markdownlintCli = "0.33.0";
            # renovate: datasource=npm depName=markdown-link-check
            markdownLinkCheck = "3.11.1";
            # renovate: datasource=npm depName=@devcontainers/cli
            devcontainer = "0.75.0";
            # renovate: datasource=pypi depName=properdocs
            properdocs = "1.6.7";
            # renovate: datasource=github-releases depName=sigstore/cosign
            cosign = "3.1.7";
            # renovate: datasource=go depName=sigs.k8s.io/bom
            bom = "0.2.0";
            # renovate: datasource=go depName=github.com/spdx/spdx-sbom-generator
            spdxSbomGenerator = "0.0.13";
            # Only the Makefile's non-Nix install reads these two: the Nix shells take tilt and cspell from flake.lock.
            # renovate: datasource=github-releases depName=tilt-dev/tilt
            tilt = "0.37.7";
            # renovate: datasource=npm depName=cspell
            cspell = "10.7.0";
          };
          goVersion = argoConfig.goVersion;
          goVersionParts = lib.splitString "." goVersion;
          goMajor = builtins.elemAt goVersionParts 0;
          goMinor = builtins.elemAt goVersionParts 1;
          goMajorMinor = "${goMajor}.${goMinor}";
          goPackageAttr = "go_${goMajor}_${goMinor}";
          buildGoModuleAttr = "buildGo${goMajor}${goMinor}Module";
          nixpkgsGo = pkgs.${goPackageAttr} or (throw "go.mod requires Go ${goVersion}, but nixpkgs does not provide ${goPackageAttr}");
          # The shells, the tools built here and the controller use this Go. nixpkgs packages keep nixpkgs' Go, so they come from the binary cache.
          go =
            if lib.versions.majorMinor nixpkgsGo.version != goMajorMinor
            then throw "go.mod requires Go ${goVersion}; nixpkgs ${goPackageAttr} provides ${nixpkgsGo.version}, which is not ${goMajorMinor}.x"
            else nixpkgsGo.overrideAttrs (old: {
              version = goVersion;
              src =
                if nixpkgsGo.version == goVersion then old.src
                else pkgs.fetchurl {
                  url = "https://go.dev/dl/go${goVersion}.src.tar.gz";
                  hash = argoConfig.goSrcHash;
                };
              # The iana-etc patch replaces /etc/services and /etc/protocols with store paths; the mailcap and tzdata patches only add a store path before the host paths.
              patches = builtins.filter (patch: !(lib.hasInfix "iana-etc" (toString patch))) old.patches;
            });
          buildGoModule = (pkgs.${buildGoModuleAttr} or (throw "go.mod requires Go ${goVersion}, but nixpkgs does not provide ${buildGoModuleAttr}")).override { inherit go; };
          # A versioned name stops Nix reusing the old store path when the hash is stale.
          fetchFromGitHub = args: pkgs.fetchFromGitHub ({ name = lib.repoRevToName "versioned" args.repo args.rev null; } // args);

          # dependencies for building the go binaries
          initialFilteredSrc = filter {
            root = ../../.;
            include = [
              "." # Way easier to tell it what to exclude than what to include so include all.
              "devenv.yaml"
            ];
            exclude = [
              ".devcontainer"
              ".git"
              ".github"
              "community"
              "docs"
              "examples"
              "hack"
              "manifests"
              "sdks"
              (filter.matchExt ".md")
              (filter.matchExt ".yaml")
              (filter.matchExt ".yml")
            ];
          };
          package = {
            name = "controller";
            version = argoConfig.version;
          };

          nodejs = pkgs.nodejs_26;
          pythonPkgs = pkgs.python3Packages;
          # ProperDocs is the MkDocs fork we build the docs with (see the Makefile
          # and docs/requirements.txt — keep the version aligned). It is not yet in
          # nixpkgs, so we build it from its PyPI wheel; the Material theme,
          # mkdocs-redirects and pymdown-extensions come from nixpkgs, which also
          # pulls in the `mkdocs` package that those plugins import at runtime.
          properdocs = with pythonPkgs;
            buildPythonPackage rec {
              pname = "properdocs";
              version = toolVersions.properdocs;
              format = "wheel";
              src = fetchPypi {
                inherit pname version format;
                dist = "py3";
                python = "py3";
                hash = "sha256-b6DPouAb8zj2hIksilBs9w6oiufzR5yTO2+iAWgQHL0=";
              };
              propagatedBuildInputs = [
                mergedeep markdown click
                pyyaml
                pyyaml-env-tag
                jinja2
                watchdog
                importlib-metadata
                packaging
                pathspec
                platformdirs
                markupsafe
                ghp-import
              ];
              doCheck = false;
            };
          pythonEnv = pkgs.python3.withPackages (ps: [
            ps.pytest
            ps.typing-extensions
            ps.mypy
            ps.autopep8
            ps.pip
            properdocs
            ps.mkdocs-material
            ps.mkdocs-redirects
          ]);

          # Pin a nixpkgs Go package to another release.
          overrideGoVersion = package: { version, hash, vendorHash, revAttr ? "tag" }: package.overrideAttrs (old: {
            inherit version vendorHash;
            src = old.src.override { name = "${old.pname}-${version}-source"; ${revAttr} = "v${version}"; inherit hash; };
          });
          # Pin a nixpkgs npm package to another release.
          overrideNpmVersion = package: { version, hash, npmDepsHash }: package.overrideAttrs (old: rec {
            inherit version;
            src = old.src.override { name = "${old.pname}-${version}-source"; rev = "v${version}"; inherit hash; };
            npmDeps = pkgs.fetchNpmDeps { inherit src; name = "${old.pname}-${version}-npm-deps"; hash = npmDepsHash; };
          });

          tools = with pkgs; [
            config.packages.mockery
            config.packages.protoc-gen-go
            config.packages.protoc-gen-go-grpc
            config.packages.grpc-ecosystem
            config.packages.go-swagger
            config.packages.controller-tools
            config.packages.k8sio-tools
            config.packages.goreman
            config.packages.stern
            config.packages.buf
            config.packages.openapi-gen
            config.packages.snipdoc
            config.packages.kubeauto
            config.packages.markdownlint-cli
            config.packages.markdown-link-check
            config.packages.devcontainer
            config.packages.typos
            cspell
            gopls
            go
            config.packages.goimports
            jq
            nodejs
            pythonEnv
            protobuf
            myyarn
            diffutils
            kustomize
            config.packages.gomod2nix
            config.packages.gotestsum
            config.packages.golangci-lint
            gotools
            kubectl
            tilt
            config.packages.k3d
            docker
            gettext
            lsof
          ];

          ciPackages = tools ++ [
            pkgs.jdk11
            pkgs.maven
            config.packages.cosign
            config.packages.bom
            config.packages.spdx-sbom-generator
          ];

          mkEnvSerialize = (envKey: envValue: "export ${envKey}=${envValue};");
          mkEnv = (envAttrs:
            lib.concatStrings
              (lib.mapAttrsToList
                mkEnvSerialize
                envAttrs)
          );
          mkExec = (execName: envAttrs: execArgs:
            "${mkEnv envAttrs}${execName} ${execArgs}"
          );
          controllerCmd = mkExec "workflow-controller" argoConfig.controller.env argoConfig.controller.args;
          argoServerCmd = mkExec "argo" argoConfig.argoServer.env argoConfig.argoServer.args;
          uiCmd = mkExec "yarn" argoConfig.ui.env argoConfig.ui.args;
        in
        {
          _module.args = import inputs.nixpkgs {
            inherit system;
            overlays = [
              inputs.gomod2nix.overlays.default
              inputs.rust-overlay.overlays.default
            ];
          };

          packages = {
            ${package.name} = pkgs.buildGoApplication {
              inherit go;
              pname = package.name;
              inherit (package) version;
              src = pkgs.runCommand "${package.name}-src-with-placeholder-ui" {
                  nativeBuildInputs = [ pkgs.coreutils ];
                  inherit initialFilteredSrc;
                } ''
                  echo "Copying original sources to $out ..."
                  cp -rT ${initialFilteredSrc} $out

                  echo "Making copied files writable ..."
                  chmod -R u+w $out

                  echo "Creating placeholder UI in $out/ui/dist/app ..."
                  mkdir -p $out/ui/dist/app
                  echo "<html><body>Placeholder UI for Nix build</body></html>" > $out/ui/dist/app/index.html
                  echo "This is a placeholder file for Nix build." > $out/ui/dist/app/README.txt
                '';
              modules = ./gomod2nix.toml;
              doCheck = false;
            };

            kubeauto = buildGoModule rec {
              pname = "kubeauto";
              version = toolVersions.kubeauto;
              src = fetchFromGitHub {
                owner = "kitproj";
                repo = "kubeauto";
                rev = "v${version}";
                sha256 = "sha256-WbGiTjxQBykwejx6iDctAZ53gwGgr2vAkK42kbQzkeE=";
              };
              vendorHash = "sha256-de5YVcBpU3tNpqilBwx68nuqBzU4e5ca/WNDPCsFPKA=";
            };

            mockery = (pkgs.go-mockery.override { buildGo127Module = buildGoModule; }).overrideAttrs(old: rec {
              version = toolVersions.mockery;
              src = fetchFromGitHub {
                owner = "vektra";
                repo = "mockery";
                rev = "v${version}";
                sha256 = "sha256-HCbnifYWE/3CG85dt0FPWT9hLSQbgOXuOKTBJHO0S2U=";
              };
              vendorHash = "sha256-ksfAHdPdOd8ELS0CSBg+E7KPd5xX/uGeLPn9HiItjdI=";
              # nixpkgs' prePatch rewrites Taskfile.yml test targets that no longer exist in v3.8.x;
              # tests are disabled so the patching is unnecessary.
              prePatch = "";
              doCheck = false;
            });

            protoc-gen-go = buildGoModule rec {
              pname = "protoc-gen-go";
              version = toolVersions.protocGenGo;

              src = fetchFromGitHub {
                owner = "protocolbuffers";
                repo = "protobuf-go";
                rev = "v${version}";
                sha256 = "sha256-1jaQXOwy5x2Yqzkkb5l/kbOhFVUgZ0N1yemDhgq32VE=";
              };
              subPackages = [ "cmd/protoc-gen-go" ];
              doCheck = false;
              vendorHash = "sha256-EAkrbx9pTBhZ0y0ub14PnMINrk1M6yEgnGapzpgXqBU=";
            };
            protoc-gen-go-grpc = buildGoModule rec {
              pname = "protoc-gen-go-grpc";
              version = toolVersions.protocGenGoGrpc;

              src = fetchFromGitHub {
                owner = "grpc";
                repo = "grpc-go";
                rev = "cmd/protoc-gen-go-grpc/v${version}";
                sha256 = "sha256-I1sPfKhpCb/GNznKgEE2BZ11vAwJIc6HYf78/nIDRy4=";
              };
              modRoot = "cmd/protoc-gen-go-grpc";
              doCheck = false;
              vendorHash = "sha256-lBOgdAE2FT5ZQxfG/ugqxtH5RB3946VJYjm+VUT1AEI=";
            };
            grpc-ecosystem = buildGoModule rec {
              pname = "grpc-ecosystem";
              version = toolVersions.grpcGateway;

              src = fetchFromGitHub {
                owner = "grpc-ecosystem";
                repo = "grpc-gateway";
                rev = "v${version}";
                sha256 = "sha256-4xxMNAv15zMD5cQrXeEyM4rsn3cJA0MeOA4VCwMMW2U=";
              };
              subPackages = [ "protoc-gen-grpc-gateway" "protoc-gen-openapiv2" ];
              doCheck = false;
              vendorHash = "sha256-ZClNPKyvDzNFugBD8P8AhScJOQT/GnB7p6u+Gs/EE+k=";
            };

            go-swagger = (pkgs.go-swagger.override { inherit buildGoModule; }).overrideAttrs (old: rec {
              version = toolVersions.goSwagger;
              src = fetchFromGitHub {
                owner = "go-swagger";
                repo = "go-swagger";
                rev = "v${version}";
                sha256 = "sha256-CVfGKkqneNgSJZOptQrywCioSZwJP0XGspVM3S45Q/k=";
              };
              vendorHash = "sha256-x3fTIXmI5NnOKph1D84MHzf1Kod+WLYn1JtnWLr4x+U=";
            });

            controller-tools = (pkgs.kubernetes-controller-tools.override { inherit buildGoModule; }).overrideAttrs (old: rec {
              version = toolVersions.controllerTools;
              src = fetchFromGitHub {
                owner = "kubernetes-sigs";
                repo = "controller-tools";
                rev = "v${version}";
                sha256 = "sha256-BvFMLjxC5iZk9gmTgMA6ZFBHXwGzi35sz63uVB0A+xs=";
              };
              vendorHash = "sha256-eGp5KRangcOwvAEFDJrKBFZGLqB4tqK2AiltFlG4hM0=";
            });

            k8sio-tools = buildGoModule rec {
              pname = "k8sio-tools";
              version = toolVersions.codeGenerator;

              src = fetchFromGitHub {
                owner = "kubernetes";
                repo = "code-generator";
                rev = "v${version}";
                sha256 = "sha256-3hNaaNokKAykjVwDm7x9h05nDPvUscR7KgIChLpG+sE=";
              };
              vendorHash = "sha256-DgOsjmXvLqAgMggOOip62sqgdXXkWFw+cir9f7rvX+U=";
              doCheck = false;
            };

            goreman = buildGoModule rec {
              pname = "goreman";
              version = toolVersions.goreman;
              src = fetchFromGitHub {
                owner = "mattn";
                repo = "goreman";
                rev = "v${version}";
                sha256 = "sha256-TbJfeU94wakI2028kDqU+7dRRmqXuqpPeL4XBaA/HPo=";
              };
              vendorHash = "sha256-87aHBRWm5Odv6LeshZty5N31sC+vdSwGlTYhk3BZkPo=";
              doCheck = false;
            };

            stern = buildGoModule rec {
              pname = "stern";
              version = toolVersions.stern;
              src = fetchFromGitHub {
                owner = "stern";
                repo = "stern";
                rev = "v${version}";
                sha256 = "sha256-E4Hs9FH+6iQ7kv6CmYUHw9HchtJghMq9tnERO2rpL1g=";
              };
              vendorHash = "sha256-+B3cAuV+HllmB1NaPeZitNpX9udWuCKfDFv+mOVHw2Y=";
              doCheck = false;
            };

            buf = buildGoModule rec {
              pname = "buf";
              version = toolVersions.buf;
              src = fetchFromGitHub {
                owner = "bufbuild";
                repo = "buf";
                rev = "v${version}";
                hash = "sha256-uhQhBxjtnWY5gm3vRv/SfLCdzW3cwMt91hHPUC25/O0=";
              };
              vendorHash = "sha256-8Vh6txDsPOGad6rsW9hkahT+3Dku+aECaWpkGHgW7fs=";
              doCheck = false;
            };

            openapi-gen = buildGoModule rec {
              pname = "openapi-gen";
              version = toolVersions.kubeOpenapi;
              src = fetchFromGitHub {
                owner = "kubernetes";
                repo = "kube-openapi";
                rev = lib.last (lib.splitString "-" version);
                hash = "sha256-qOHlpI97/0PLP1qF1RwogcorySTVb2uotOOfeZjfN6w=";
              };
              subPackages = [ "cmd/openapi-gen" ];
              vendorHash = "sha256-N1jTUaAY16/cFIlyNLMrVwir4eitc3ULIH3T4cVd2hg=";
              doCheck = false;
            };

            goimports = buildGoModule rec {
              pname = "goimports";
              version = toolVersions.goimports;
              src = fetchFromGitHub {
                owner = "golang";
                repo = "tools";
                rev = "v${version}";
                hash = "sha256-h53fIvf3pedJXlopOEWYq5Hp7IVNsTIGychuCBPwY1I=";
              };
              subPackages = [ "cmd/goimports" ];
              vendorHash = "sha256-L2VYebgRTdiJyIBW437hvt8RyF4D4P8rjFvjNiDtu6Q=";
              doCheck = false;
            };

            gotestsum = buildGoModule rec {
              pname = "gotestsum";
              version = toolVersions.gotestsum;
              src = fetchFromGitHub {
                owner = "gotestyourself";
                repo = "gotestsum";
                rev = "v${version}";
                hash = "sha256-j8lB0TIHK8/yMzaTB5OOaboEtnB6IsTybz8sJbNoQt4=";
              };
              vendorHash = "sha256-UInHqKzntK0fYsUKZ2jW4akymeRd3sMQKf8+//TQb7g=";
              doCheck = false;
            };

            snipdoc = pkgs.rustPlatform.buildRustPackage rec {
              pname = "snipdoc";
              version = toolVersions.snipdoc;
              src = fetchFromGitHub {
                owner = "kaplanelad";
                repo = "snipdoc";
                rev = "v${version}";
                hash = "sha256-3tF871gZouZMJ3LOzlucaxEy3q8TNoc08GVCT0aYOUk=";
              };
              cargoHash = "sha256-chi8q+zTewc7xpyvQbnMU7Lmd0Y4qFrIFCSh7IBITxU=";
              doCheck = false;
            };

            golangci-lint = overrideGoVersion pkgs.golangci-lint {
              version = toolVersions.golangciLint;
              hash = "sha256-m9PoJHescRuT9DiKsb6LL+lQlc7RKAWDiRyf8pNMffA=";
              vendorHash = "sha256-gWbhZc/BJwuiwyTMaR1ShEBI1lo0bGLCXsdj5n91baw=";
            };

            k3d = overrideGoVersion pkgs.k3d {
              version = toolVersions.k3d;
              hash = "sha256-W/fcpIgpE6kn87EXNVU+K9rFis5QAvVC2LgthI9M6yg=";
              vendorHash = "sha256-QRr8dmiqoNHu30OILwrS9AXK68hnNIqXlKMkASbcKVo=";
            };

            typos = pkgs.typos.overrideAttrs (finalAttrs: old: {
              version = toolVersions.typos;
              src = old.src.override {
                name = "${old.pname}-${finalAttrs.version}-source";
                tag = "v${finalAttrs.version}";
                hash = "sha256-ESKwH9w6TXmn4sqiaZua7cDi6BbwgKtP6dPgedGNhC8=";
              };
              cargoDeps = pkgs.rustPlatform.fetchCargoVendor {
                inherit (finalAttrs) src;
                name = "${finalAttrs.pname}-${finalAttrs.version}-vendor";
                hash = "sha256-0iGunX9HbZXmpwJA5bOr60cBiATcDmnI0+OpNipo0oY=";
              };
            });

            markdownlint-cli = overrideNpmVersion pkgs.markdownlint-cli {
              version = toolVersions.markdownlintCli;
              hash = "sha256-ONiep0fpsgtwSUV8j1HyMl4R/tf0S/+jpd0J9otTTr0=";
              npmDepsHash = "sha256-gG0Xqv5EQqbUP0jdaGO9RqZVAozdIc784zdM5sCT378=";
            };

            markdown-link-check = overrideNpmVersion pkgs.markdown-link-check {
              version = toolVersions.markdownLinkCheck;
              hash = "sha256-FFPW7pvfL9dyrsH51onB1TiaonmydsHFiJQ7fEiY4Yg=";
              npmDepsHash = "sha256-FujfTaDpvfAtqUcVvzOJwqswYjpd9u76HxLC+JuhLWU=";
            };

            devcontainer = pkgs.devcontainer.overrideAttrs (finalAttrs: old: {
              version = toolVersions.devcontainer;
              src = old.src.override {
                name = "${old.pname}-${finalAttrs.version}-source";
                tag = "v${finalAttrs.version}";
                hash = "sha256-mzS5ejiD8HuvcD6aHIgbRU1pi43P8AiuDLaIlwpGllE=";
              };
              yarnOfflineCache = pkgs.fetchYarnDeps {
                name = "devcontainer-${finalAttrs.version}-yarn-deps";
                yarnLock = "${finalAttrs.src}/yarn.lock";
                hash = "sha256-ix9rixdrvt6hYtx4QTvsg3fm2uz3MvZxFZQfKkTDWc8=";
              };
            });

            inherit properdocs;

            cosign = overrideGoVersion pkgs.cosign {
              version = toolVersions.cosign;
              revAttr = "rev";
              hash = "sha256-gPLw5hK7pTiUG4ABwvHwR37IcOqkANyhvsYdclxVMzU=";
              vendorHash = "sha256-ZxQRUdMcmX9Km2MBGOinZ7MuQSmJVBdcYBv8jYhUYs4=";
            };

            bom = (overrideGoVersion pkgs.bom {
              version = toolVersions.bom;
              hash = "sha256-6z8kzWc97O+hqRZAjSjigmP7mJoWqPv40fnnuo5Fcew=";
              vendorHash = "sha256-Y4PtvJ656l1K823Ub/IML+Oj29WvGbFfMjI97XejLKQ=";
            }).overrideAttrs { doInstallCheck = false; };

            spdx-sbom-generator = buildGoModule rec {
              pname = "spdx-sbom-generator";
              version = toolVersions.spdxSbomGenerator;
              src = fetchFromGitHub {
                owner = "spdx";
                repo = "spdx-sbom-generator";
                rev = "v${version}";
                hash = "sha256-vi7GGmX8KFeJmGR5un7F9keW4C+Xy2rWjSCJ+ec7CiU=";
              };
              subPackages = [ "cmd/generator" ];
              vendorHash = "sha256-Br805MrtRU4EBvoC0V7Nh/DPppbIJlYCBfJq5ijJNr0=";
              doCheck = false;
            };
            # tilt and cspell follow flake.lock: nixpkgs builds them with version-specific patches and lockfiles.
            inherit (pkgs) tilt cspell;

            inherit (pkgs) jq protobuf diffutils kustomize gotools kubectl docker gettext lsof jdk11 maven;
            inherit go;
            gomod2nix = pkgs.gomod2nix.override { inherit go; };
            inherit nodejs;
            yarn = myyarn;
            # The ci shell's tools in one profile entry, for the dev container's PATH.
            ci-tools = pkgs.buildEnv {
              name = "ci-tools";
              paths = ciPackages;
              ignoreCollisions = true;
            };

            default = config.packages.${package.name};
          };

          devShells = {
            ${package.name} = pkgs.mkShell {
              inherit (package) name;
              shellHook = ''
                unset GOROOT;
                unset GOPATH;
                # Create the k3d cluster Tilt deploys into (context k3d-k3s-default);
                # idempotent, the same one `make start` uses. Then run `make start`
                # (or `tilt up`) to build and run the stack in-cluster.
                make k3d-up
              '';
              inputsFrom = [
                (pkgs.rust-bin.selectLatestNightlyWith (toolchain: toolchain.default))
                config.packages.${package.name}
              ];
              packages = [
                (pkgs.rust-bin.selectLatestNightlyWith (toolchain: toolchain.default))
                config.packages.${package.name}
              ] ++ tools;
            };

            devEnv = inputs.devenv.lib.mkShell {
              inherit inputs pkgs;
              modules = [
                ({ pkgs, ... }: {
                  env = argoConfig.env;
                  # This is your devenv configuration
                  packages = [ config.packages.${package.name} ] ++ tools;
                  enterShell = ''
                    unset GOPATH;
                    unset GOROOT;
                    ./hack/free-port.sh 9090;
                    ./hack/free-port.sh 2746;
                    ./hack/free-port.sh 8080;
                    yarn --cwd ui install;
                    clear;
                    echo "Development shell is now ready. Run 'make start' (or 'tilt up') to build and run the stack in-cluster via Tilt."
                  '';
                })
              ];
            };
            ci = pkgs.mkShell {
              USE_NIX = "true";
              packages = ciPackages;
            };

            default = config.devShells.controller;
          };

          treefmt = {
            projectRootFile = "flake.nix";
            programs.nixpkgs-fmt.enable = true;
            programs.gofmt.enable = true;
          };
        };
    };

}
