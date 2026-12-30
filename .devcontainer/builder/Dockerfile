FROM mcr.microsoft.com/vscode/devcontainers/base:ubuntu26.04

# The Nix installer fails to load its seccomp filter under the qemu emulation buildx uses for arm64.
ENV NIX_CONFIG="filter-syscalls = false"
