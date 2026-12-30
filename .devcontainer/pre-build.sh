#!/usr/bin/env bash
set -eux

# Make sure go path is owned by vscode
sudo chown vscode:vscode /home/vscode/go || true
sudo chown vscode:vscode /home/vscode/go/src || true
sudo chown vscode:vscode /home/vscode/go/src/github.com || true

# put the ci shell tools on PATH for the editor; rerun after dev/nix changes
nix profile add ./dev/nix#ci-tools
nix profile upgrade dev/nix

# create the cluster with the minimum tested Kubernetes version, and resolve host.docker.internal inside it
nix develop ./dev/nix#ci --command bash -euxc '
K8S_VERSION=min make k3d-up
kubectl get cm coredns -n kube-system -o yaml | sed "s/  NodeHosts: |/  NodeHosts: |\n    `grep host.docker.internal /etc/hosts`/" | kubectl apply -f -
'
